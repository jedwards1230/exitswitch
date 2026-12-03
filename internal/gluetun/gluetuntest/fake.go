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
	// PutBlock, when non-nil, makes the PUT wait until it is closed.
	PutBlock chan struct{}
	// Down makes every route answer 503.
	Down bool
	// EmptyPolls is how many publicip GETs after a PUT report an empty IP
	// before the tunnel "comes up".
	EmptyPolls int
	// NeverUp keeps the public IP empty after a PUT.
	NeverUp bool
	// ExitCountry, when set, overrides the country reported after a PUT.
	ExitCountry string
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
	// PutStarted receives once per PUT as soon as the request arrives.
	PutStarted chan struct{}

	mu        sync.Mutex
	st        State
	requests  []Request
	pending   int // empty publicip polls left after the last PUT
	stale     int // stale publicip polls left after the last PUT
	staleIP   string
	ipCounter int
}

// New starts a fake reporting a running VPN in the Netherlands.
func New() *Fake {
	f := &Fake{
		PutStarted: make(chan struct{}, 16),
		st: State{
			Provider:  "examplevpn",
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
		writeJSON(w, map[string]string{"status": st.VPNStatus})
	case "GET /v1/publicip/ip":
		f.servePublicIP(w)
	case "GET /v1/vpn/settings":
		if st.SettingsGetStatus != 0 {
			http.Error(w, http.StatusText(st.SettingsGetStatus), st.SettingsGetStatus)
			return
		}
		writeJSON(w, map[string]any{
			"type": "wireguard",
			"provider": map[string]any{
				"name": st.Provider,
				"server_selection": map[string]any{
					"countries": st.Countries, "cities": st.Cities,
				},
			},
			"wireguard": map[string]any{"private_key": "fake-secret-private-key"},
		})
	case "PUT /v1/vpn/settings":
		f.servePut(w, body, st)
	default:
		http.Error(w, "route "+r.RequestURI+" not supported", http.StatusBadRequest)
	}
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
			} `json:"server_selection"`
		} `json:"provider"`
	}
	if err := json.Unmarshal(body, &patch); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	sel := patch.Provider.ServerSelection
	f.mu.Lock()
	defer f.mu.Unlock()
	if sliceEqual(f.st.Countries, sel.Countries) && sliceEqual(f.st.Cities, sel.Cities) {
		_, _ = io.WriteString(w, "settings left unchanged")
		return
	}
	if sel.Countries != nil {
		f.st.Countries = sel.Countries
	}
	if sel.Cities != nil {
		f.st.Cities = sel.Cities
	}
	f.st.VPNStatus = "running"
	f.staleIP, f.stale = f.st.IP, f.st.StalePolls
	switch {
	case f.st.SameIP:
		f.st.Country = strings.Join(f.st.Countries, "")
	case f.st.NeverUp:
		f.st.IP, f.st.Country, f.st.City = "", "", ""
	default:
		f.ipCounter++
		f.st.IP = fmt.Sprintf("203.0.113.%d", f.ipCounter)
		f.st.Country = strings.Join(f.st.Countries, "")
		if f.st.ExitCountry != "" {
			f.st.Country = f.st.ExitCountry
		}
		f.st.City = strings.Join(f.st.Cities, "")
	}
	f.pending = f.st.EmptyPolls
	_, _ = io.WriteString(w, "running")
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
