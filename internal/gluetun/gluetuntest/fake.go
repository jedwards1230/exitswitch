// Package gluetuntest provides an in-memory fake of gluetun's control server
// for tests. It records every request and can be told to fail or block.
package gluetuntest

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
)

// Request is one recorded request.
type Request struct {
	Method   string
	Path     string
	RawQuery string
	APIKey   string
	Body     string
}

// State is the fake's mutable behavior. Mutate it with Fake.Update.
type State struct {
	// APIKey, when non-empty, is required in the X-API-Key header (else 401).
	APIKey string
	// Provider, Countries and Cities are what GET /v1/vpn/settings reports.
	Provider  string
	Countries []string
	Cities    []string
	// VPN is the server_selection.vpn type GET /v1/vpn/settings reports.
	VPN string
	// Regions, Hostnames and Names are extra server filters reported by
	// GET /v1/vpn/settings (exitswitch refuses to swap when any is set,
	// except Hostnames and Names when it manages them). A PUT that carries
	// hostnames or names replaces them.
	Regions   []string
	Hostnames []string
	Names     []string
	// Only holds server_selection *_only toggles by their JSON name (for
	// example "port_forward_only"), reported by GET /v1/vpn/settings.
	Only map[string]bool
	// VPNStatus is reported by GET /v1/vpn/status.
	VPNStatus string
	// IP, Country and City are reported by GET /v1/publicip/ip.
	IP      string
	Country string
	City    string

	// SettingsGetStatus, when non-zero, is returned for GET /v1/vpn/settings.
	SettingsGetStatus int
	// PutStatus and PutBody, when PutStatus is non-zero, fail the PUT.
	PutStatus int
	PutBody   string
	// PutBlock, when non-nil, makes the PUT wait until it is closed, before
	// applying anything.
	PutBlock chan struct{}
	// PutHang, when non-nil, makes the PUT apply the settings and then wait
	// until it is closed before answering, like a gluetun whose response is
	// lost after it switched.
	PutHang chan struct{}
	// StartingPolls is how many status GETs after a PUT report "starting".
	StartingPolls int
	// Down makes every route answer 503.
	Down bool
	// EmptyPolls is how many publicip GETs after a PUT report an empty IP
	// before the tunnel "comes up".
	EmptyPolls int
	// NeverUp keeps the public IP empty after a PUT.
	NeverUp bool
	// ExitCountry, when set, overrides the country reported after a PUT.
	ExitCountry string
	// ExitCountries scripts the exit country of successive connections
	// (settings PUT or status restart); each connection consumes the first
	// entry. When empty, ExitCountry or the selected countries apply.
	ExitCountries []string
	// StatusPutBlock, when non-nil, makes PUT /v1/vpn/status wait until it
	// is closed before acting.
	StatusPutBlock chan struct{}
	// StatusPutStatus, when non-zero, fails PUT /v1/vpn/status with it.
	StatusPutStatus int
	// StalePolls is how many publicip GETs after a PUT still report the
	// pre-PUT IP (before the EmptyPolls window).
	StalePolls int
	// SameIP keeps the pre-PUT IP after the tunnel comes back up, as when
	// the same server is picked again.
	SameIP bool
}

// Fake is a fake gluetun control server.
type Fake struct {
	Server *httptest.Server
	// PutStarted receives once per settings PUT as soon as it arrives.
	PutStarted chan struct{}
	// StatusPutStarted receives once per PUT /v1/vpn/status as it arrives.
	StatusPutStarted chan struct{}

	mu        sync.Mutex
	st        State
	requests  []Request
	pending   int // empty publicip polls left after the last PUT
	stale     int // stale publicip polls left after the last PUT
	starting  int // "starting" status polls left after the last PUT
	staleIP   string
	ipCounter int
}

// New starts a fake reporting a running VPN in the Netherlands.
func New() *Fake {
	f := &Fake{
		PutStarted:       make(chan struct{}, 16),
		StatusPutStarted: make(chan struct{}, 16),
		st: State{
			Provider:  "examplevpn",
			VPN:       "wireguard",
			Countries: []string{"Netherlands"},
			VPNStatus: "running",
			IP:        "203.0.113.1",
			Country:   "Netherlands",
		},
		ipCounter: 1,
	}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	return f
}

// URL is the fake's base URL.
func (f *Fake) URL() string { return f.Server.URL }

// Close stops the server.
func (f *Fake) Close() { f.Server.Close() }

// Update mutates the fake's state under its lock.
func (f *Fake) Update(fn func(*State)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(&f.st)
}

// Snapshot returns a copy of the current state.
func (f *Fake) Snapshot() State {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.st
}

// Requests returns a copy of the recorded requests.
func (f *Fake) Requests() []Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Request(nil), f.requests...)
}

// StatusPuts returns the bodies of the recorded PUT /v1/vpn/status requests.
func (f *Fake) StatusPuts() []string {
	var out []string
	for _, r := range f.Requests() {
		if r.Method == http.MethodPut && r.Path == "/v1/vpn/status" {
			out = append(out, r.Body)
		}
	}
	return out
}

// Puts returns only the recorded PUT /v1/vpn/settings requests.
func (f *Fake) Puts() []Request {
	var out []Request
	for _, r := range f.Requests() {
		if r.Method == http.MethodPut && r.Path == "/v1/vpn/settings" {
			out = append(out, r)
		}
	}
	return out
}

func (f *Fake) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.requests = append(f.requests, Request{
		Method: r.Method, Path: r.URL.Path, RawQuery: r.URL.RawQuery,
		APIKey: r.Header.Get("X-API-Key"), Body: string(body),
	})
	st := f.st
	f.mu.Unlock()

	if st.Down {
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
		return
	}
	if st.APIKey != "" && r.Header.Get("X-API-Key") != st.APIKey {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	// Like gluetun, route on the raw request URI so query strings break.
	switch r.Method + " " + r.RequestURI {
	case "GET /v1/vpn/status":
		f.serveStatus(w)
	case "PUT /v1/vpn/status":
		f.serveStatusPut(w, body, st)
	case "GET /v1/publicip/ip":
		f.servePublicIP(w)
	case "GET /v1/vpn/settings":
		if st.SettingsGetStatus != 0 {
			http.Error(w, http.StatusText(st.SettingsGetStatus), st.SettingsGetStatus)
			return
		}
		sel := map[string]any{
			"vpn":       st.VPN,
			"countries": st.Countries, "cities": st.Cities,
			"regions": st.Regions, "hostnames": st.Hostnames, "names": st.Names,
		}
		for k, v := range st.Only {
			sel[k] = v
		}
		writeJSON(w, map[string]any{
			"type": st.VPN,
			"provider": map[string]any{
				"name":             st.Provider,
				"server_selection": sel,
			},
			"wireguard": map[string]any{"private_key": "fake-secret-private-key"},
		})
	case "PUT /v1/vpn/settings":
		f.servePut(w, body, st)
	default:
		http.Error(w, "route "+r.RequestURI+" not supported", http.StatusBadRequest)
	}
}

func (f *Fake) serveStatus(w http.ResponseWriter) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.starting > 0 {
		f.starting--
		writeJSON(w, map[string]string{"status": "starting"})
		return
	}
	writeJSON(w, map[string]string{"status": f.st.VPNStatus})
}

func (f *Fake) servePublicIP(w http.ResponseWriter) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.stale > 0 {
		f.stale--
		writeJSON(w, map[string]string{"public_ip": f.staleIP})
		return
	}
	if f.pending > 0 {
		f.pending--
		writeJSON(w, map[string]string{"public_ip": ""})
		return
	}
	writeJSON(w, map[string]string{"public_ip": f.st.IP, "country": f.st.Country, "city": f.st.City})
}

func (f *Fake) servePut(w http.ResponseWriter, body []byte, st State) {
	select {
	case f.PutStarted <- struct{}{}:
	default:
	}
	if st.PutBlock != nil {
		<-st.PutBlock
	}
	if st.PutStatus != 0 {
		http.Error(w, st.PutBody, st.PutStatus)
		return
	}
	var patch struct {
		Provider struct {
			ServerSelection struct {
				Countries []string `json:"countries"`
				Cities    []string `json:"cities"`
				Hostnames []string `json:"hostnames"`
				Names     []string `json:"names"`
			} `json:"server_selection"`
		} `json:"provider"`
	}
	if err := json.Unmarshal(body, &patch); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	ss := patch.Provider.ServerSelection
	outcome := f.apply(ss.Countries, ss.Cities, ss.Hostnames, ss.Names)
	if st.PutHang != nil {
		<-st.PutHang
	}
	_, _ = io.WriteString(w, outcome)
}

// apply stores a new selection like gluetun's patch (an absent or null list
// keeps the current one, any array replaces it) and simulates the VPN
// restart, unless nothing changed.
func (f *Fake) apply(countries, cities, hostnames, names []string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	patched := func(cur, next []string) []string {
		if next == nil {
			return cur
		}
		return next
	}
	countries = patched(f.st.Countries, countries)
	cities = patched(f.st.Cities, cities)
	hostnames = patched(f.st.Hostnames, hostnames)
	names = patched(f.st.Names, names)
	if sliceEqual(f.st.Countries, countries) && sliceEqual(f.st.Cities, cities) &&
		sliceEqual(f.st.Hostnames, hostnames) && sliceEqual(f.st.Names, names) {
		return "settings left unchanged"
	}
	f.st.Countries, f.st.Cities, f.st.Hostnames, f.st.Names = countries, cities, hostnames, names
	f.connect()
	return "running"
}

// serveStatusPut mimics gluetun's ApplyStatus: "stopped" acts only from
// running, "running" only from stopped or completed; otherwise the outcome
// is "already <status>". Starting picks a new connection.
func (f *Fake) serveStatusPut(w http.ResponseWriter, body []byte, st State) {
	select {
	case f.StatusPutStarted <- struct{}{}:
	default:
	}
	if st.StatusPutBlock != nil {
		<-st.StatusPutBlock
	}
	if st.StatusPutStatus != 0 {
		http.Error(w, "status change failed", st.StatusPutStatus)
		return
	}
	var req struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	cur := f.st.VPNStatus
	outcome := "already " + cur
	switch req.Status {
	case "stopped":
		if cur == "running" {
			f.st.VPNStatus = "stopped"
			f.st.IP, f.st.Country, f.st.City = "", "", ""
			f.stale, f.pending, f.starting = 0, 0, 0
			outcome = "stopped"
		}
	case "running":
		if cur == "stopped" || cur == "completed" {
			f.connect()
			outcome = "running"
		}
	default:
		f.mu.Unlock()
		http.Error(w, "invalid status: "+req.Status, http.StatusBadRequest)
		return
	}
	f.mu.Unlock()
	writeJSON(w, map[string]string{"outcome": outcome})
}

// connect simulates the VPN loop (re)starting with a server matching the
// current selection. f.mu must be held.
func (f *Fake) connect() {
	f.st.VPNStatus = "running"
	f.staleIP, f.stale = f.st.IP, f.st.StalePolls
	switch {
	case f.st.SameIP:
		f.st.Country = f.nextCountry()
	case f.st.NeverUp:
		f.st.IP, f.st.Country, f.st.City = "", "", ""
	default:
		f.ipCounter++
		f.st.IP = fmt.Sprintf("203.0.113.%d", f.ipCounter)
		f.st.Country = f.nextCountry()
		f.st.City = strings.Join(f.st.Cities, "")
	}
	f.pending = f.st.EmptyPolls
	f.starting = f.st.StartingPolls
}

// nextCountry returns the exit country of a new connection. f.mu must be held.
func (f *Fake) nextCountry() string {
	if len(f.st.ExitCountries) > 0 {
		c := f.st.ExitCountries[0]
		f.st.ExitCountries = f.st.ExitCountries[1:]
		return c
	}
	if f.st.ExitCountry != "" {
		return f.st.ExitCountry
	}
	return strings.Join(f.st.Countries, "")
}

func sliceEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !strings.EqualFold(a[i], b[i]) {
			return false
		}
	}
	return true
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
