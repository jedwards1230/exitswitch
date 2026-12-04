// Package gluetun is a minimal client for gluetun's HTTP control server.
//
// Only the routes exitswitch needs are implemented. Paths are exact (no
// trailing slash, never a query string) because gluetun's auth middleware
// matches request paths exactly and its v1 handlers route on the raw request
// URI.
package gluetun

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode"
)

// Route paths on gluetun's control server.
const (
	PathVPNSettings = "/v1/vpn/settings"
	PathVPNStatus   = "/v1/vpn/status"
	PathPublicIP    = "/v1/publicip/ip"
)

// APIKeyHeader is the header gluetun's "apikey" auth method reads.
const APIKeyHeader = "X-API-Key" //nolint:gosec // G101: a header name, not a credential

// ProviderCustom is gluetun's provider name for a user-supplied server; it
// has no server list, so country/city selection cannot work with it.
const ProviderCustom = "custom"

const (
	defaultGetTimeout = 10 * time.Second
	// The settings PUT is synchronous in gluetun (stop, then start the VPN).
	defaultPutTimeout = 60 * time.Second
	maxErrorBody      = 512
	maxJSONBody       = 1 << 20
)

// Client talks to one gluetun control server.
type Client struct {
	baseURL    string
	apiKey     string
	http       *http.Client
	getTimeout time.Duration
	putTimeout time.Duration
}

// Option customizes a Client.
type Option func(*Client)

// WithTimeouts overrides the per-request timeouts for GETs and the settings PUT.
func WithTimeouts(get, put time.Duration) Option {
	return func(c *Client) {
		if get > 0 {
			c.getTimeout = get
		}
		if put > 0 {
			c.putTimeout = put
		}
	}
}

// New returns a client for the control server at baseURL (for example
// "http://127.0.0.1:8000"). When apiKey is non-empty it is sent as the
// X-API-Key header on every request.
func New(baseURL, apiKey string, opts ...Option) *Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	// Never route through an environment proxy: the API key must only ever
	// reach gluetun itself.
	tr.Proxy = nil
	c := &Client{
		baseURL:    strings.TrimRight(baseURL, "/"),
		apiKey:     apiKey,
		http:       &http.Client{Transport: tr},
		getTimeout: defaultGetTimeout,
		putTimeout: defaultPutTimeout,
	}
	for _, o := range opts {
		o(c)
	}
	return c
}

// HTTPError is a non-2xx response from gluetun.
type HTTPError struct {
	Method     string
	Path       string
	StatusCode int
	// Body is the truncated, single-line response text (empty for routes
	// whose bodies are never surfaced).
	Body string
}

func (e *HTTPError) Error() string {
	if e.Body == "" {
		return fmt.Sprintf("gluetun %s %s: HTTP %d", e.Method, e.Path, e.StatusCode)
	}
	return fmt.Sprintf("gluetun %s %s: HTTP %d: %s", e.Method, e.Path, e.StatusCode, e.Body)
}

// PublicIP is the subset of gluetun's public IP data exitswitch uses.
type PublicIP struct {
	IP      string `json:"public_ip"`
	Country string `json:"country,omitempty"`
	Region  string `json:"region,omitempty"`
	City    string `json:"city,omitempty"`
}

// Selection is the minimal view of gluetun's VPN settings exitswitch reads.
// None of these fields carry credentials.
type Selection struct {
	Provider string
	// VPN is the VPN type gluetun selects servers for ("wireguard" or
	// "openvpn"), from server_selection.vpn.
	VPN       string
	Countries []string
	Cities    []string
	// Filters exitswitch does not manage (Hostnames and Names only when it
	// does not manage them, see ForeignFilters). gluetun ANDs them with the
	// countries, so a non-empty one makes a country switch match no server.
	Regions   []string
	Hostnames []string
	Names     []string
	Numbers   []uint16
	// Only holds gluetun's *_only toggles, which restrict the selection to
	// servers with that property.
	Only OnlyToggles
}

// OnlyToggles are gluetun's server_selection *_only booleans.
type OnlyToggles struct {
	Tor         bool `json:"tor_only"`
	SecureCore  bool `json:"secure_core_only"`
	Free        bool `json:"free_only"`
	Premium     bool `json:"premium_only"`
	Stream      bool `json:"stream_only"`
	PortForward bool `json:"port_forward_only"`
	Owned       bool `json:"owned_only"`
	MultiHop    bool `json:"multi_hop_only"`
}

// ForeignFilters names the non-empty server filters exitswitch does not
// manage, in a stable order. When managedServers is true exitswitch owns the
// hostnames and names filters (it rewrites both on every swap), so they are
// not reported.
func (s Selection) ForeignFilters(managedServers bool) []string {
	var out []string
	if len(s.Regions) > 0 {
		out = append(out, "regions")
	}
	if len(s.Hostnames) > 0 && !managedServers {
		out = append(out, "hostnames")
	}
	if len(s.Names) > 0 && !managedServers {
		out = append(out, "names")
	}
	if len(s.Numbers) > 0 {
		out = append(out, "numbers")
	}
	return out
}

// Status returns the VPN loop status ("running", "stopped", "crashed", ...).
func (c *Client) Status(ctx context.Context) (string, error) {
	var out struct {
		Status string `json:"status"`
	}
	if err := c.getJSON(ctx, PathVPNStatus, &out, true); err != nil {
		return "", err
	}
	return out.Status, nil
}

// PublicIP returns gluetun's current public IP information. IP is empty while
// the tunnel is down.
func (c *Client) PublicIP(ctx context.Context) (PublicIP, error) {
	var out PublicIP
	if err := c.getJSON(ctx, PathPublicIP, &out, true); err != nil {
		return PublicIP{}, err
	}
	return out, nil
}

// Selection reads GET /v1/vpn/settings and keeps only the provider name and
// the server selection's VPN type, location filters and *_only toggles. That
// response also carries VPN credentials, so nothing else is decoded, retained
// or logged, and error bodies from this route are dropped.
func (c *Client) Selection(ctx context.Context) (Selection, error) {
	var out struct {
		Provider struct {
			Name            string `json:"name"`
			ServerSelection struct {
				VPN       string   `json:"vpn"`
				Countries []string `json:"countries"`
				Cities    []string `json:"cities"`
				Regions   []string `json:"regions"`
				Hostnames []string `json:"hostnames"`
				Names     []string `json:"names"`
				Numbers   []uint16 `json:"numbers"`
				OnlyToggles
			} `json:"server_selection"`
		} `json:"provider"`
	}
	if err := c.getJSON(ctx, PathVPNSettings, &out, false); err != nil {
		return Selection{}, err
	}
	ss := out.Provider.ServerSelection
	return Selection{
		Provider:  out.Provider.Name,
		VPN:       ss.VPN,
		Countries: ss.Countries,
		Cities:    ss.Cities,
		Regions:   ss.Regions,
		Hostnames: ss.Hostnames,
		Names:     ss.Names,
		Numbers:   ss.Numbers,
		Only:      ss.OnlyToggles,
	}, nil
}

// Update is the server selection a swap sends with PUT /v1/vpn/settings.
type Update struct {
	Countries []string
	Cities    []string
	// Hostnames and Names are sent only when ManageServers is true; an empty
	// list then clears that gluetun filter.
	Hostnames     []string
	Names         []string
	ManageServers bool
}

// settingsPatch is the partial body sent to PUT /v1/vpn/settings. Countries
// and cities are always non-nil: gluetun keeps the current value for an
// absent or null list and replaces it for any array, including [] (which
// clears it). Hostnames and names are absent unless exitswitch manages them,
// and then always arrays.
type settingsPatch struct {
	Provider struct {
		ServerSelection struct {
			Countries []string  `json:"countries"`
			Cities    []string  `json:"cities"`
			Hostnames *[]string `json:"hostnames,omitempty"`
			Names     *[]string `json:"names,omitempty"`
		} `json:"server_selection"`
	} `json:"provider"`
}

// SelectionBody returns the exact JSON body SetSelection sends.
func SelectionBody(u Update) ([]byte, error) {
	var p settingsPatch
	ss := &p.Provider.ServerSelection
	ss.Countries = append(make([]string, 0, len(u.Countries)), u.Countries...)
	ss.Cities = append(make([]string, 0, len(u.Cities)), u.Cities...)
	if u.ManageServers {
		h := append(make([]string, 0, len(u.Hostnames)), u.Hostnames...)
		n := append(make([]string, 0, len(u.Names)), u.Names...)
		ss.Hostnames, ss.Names = &h, &n
	}
	b, err := json.Marshal(p)
	if err != nil {
		return nil, fmt.Errorf("encoding settings patch: %w", err)
	}
	return b, nil
}

// SetSelection sends PUT /v1/vpn/settings with only the server-selection
// countries and cities, plus the hostnames and names when u.ManageServers is
// set.
// gluetun answers 200 with a plain-text outcome ("running", "crashed",
// "settings left unchanged", ...), which is returned.
func (c *Client) SetSelection(ctx context.Context, u Update) (string, error) {
	body, err := SelectionBody(u)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, c.putTimeout)
	defer cancel()
	req, err := c.newRequest(ctx, http.MethodPut, PathVPNSettings, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("gluetun PUT %s: %w", PathVPNSettings, err)
	}
	defer func() {
		drain(resp.Body)
		_ = resp.Body.Close()
	}()
	text, err := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
	if err != nil {
		return "", fmt.Errorf("gluetun PUT %s: reading response: %w", PathVPNSettings, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return "", &HTTPError{Method: http.MethodPut, Path: PathVPNSettings, StatusCode: resp.StatusCode, Body: sanitize(text)}
	}
	return sanitize(text), nil
}

// VPN loop statuses accepted by SetVPNStatus.
const (
	StatusStopped = "stopped"
	StatusRunning = "running"
)

// SetVPNStatus sends PUT /v1/vpn/status with {"status":"stopped"} or
// {"status":"running"}. gluetun applies it synchronously and answers
// {"outcome":"..."}: the new status, or "already <status>" when the loop
// was not in a state the request acts on. Stopping and then starting the
// loop makes gluetun pick a new random server among those matching the
// current selection (re-sending identical settings does not reconnect).
func (c *Client) SetVPNStatus(ctx context.Context, status string) (string, error) {
	body, err := json.Marshal(struct {
		Status string `json:"status"`
	}{status})
	if err != nil {
		return "", fmt.Errorf("encoding status: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, c.putTimeout)
	defer cancel()
	req, err := c.newRequest(ctx, http.MethodPut, PathVPNStatus, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("gluetun PUT %s: %w", PathVPNStatus, err)
	}
	defer func() {
		drain(resp.Body)
		_ = resp.Body.Close()
	}()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		text, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
		return "", &HTTPError{Method: http.MethodPut, Path: PathVPNStatus, StatusCode: resp.StatusCode, Body: sanitize(text)}
	}
	var out struct {
		Outcome string `json:"outcome"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxJSONBody)).Decode(&out); err != nil {
		return "", fmt.Errorf("gluetun PUT %s: decoding response: %w", PathVPNStatus, err)
	}
	return out.Outcome, nil
}

func (c *Client) getJSON(ctx context.Context, path string, out any, exposeErrorBody bool) error {
	ctx, cancel := context.WithTimeout(ctx, c.getTimeout)
	defer cancel()
	req, err := c.newRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("gluetun GET %s: %w", path, err)
	}
	defer func() {
		drain(resp.Body)
		_ = resp.Body.Close()
	}()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		e := &HTTPError{Method: http.MethodGet, Path: path, StatusCode: resp.StatusCode}
		if exposeErrorBody {
			text, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
			e.Body = sanitize(text)
		}
		return e
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxJSONBody)).Decode(out); err != nil {
		return fmt.Errorf("gluetun GET %s: decoding response: %w", path, err)
	}
	return nil
}

func (c *Client) newRequest(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return nil, fmt.Errorf("building gluetun request %s %s: %w", method, path, err)
	}
	req.Header.Set("Accept", "application/json, text/plain")
	if c.apiKey != "" {
		req.Header.Set(APIKeyHeader, c.apiKey)
	}
	return req, nil
}

// drain discards a bounded remainder so the connection can be reused.
func drain(r io.Reader) {
	_, _ = io.Copy(io.Discard, io.LimitReader(r, maxJSONBody))
}

// sanitize trims a response text and folds control characters to spaces so
// it is safe to embed in a single-line error message.
func sanitize(b []byte) string {
	s := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, string(b))
	return strings.TrimSpace(s)
}
