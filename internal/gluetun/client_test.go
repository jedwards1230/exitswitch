package gluetun

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestSelectionBody(t *testing.T) {
	tests := []struct {
		name string
		u    Update
		want string
	}{
		{"nil cities become an empty list", Update{Countries: []string{"Netherlands"}}, `{"provider":{"server_selection":{"countries":["Netherlands"],"cities":[]}}}`},
		{"empty cities stay an empty list", Update{Countries: []string{"Canada"}, Cities: []string{}}, `{"provider":{"server_selection":{"countries":["Canada"],"cities":[]}}}`},
		{"cities are sent", Update{Countries: []string{"Japan"}, Cities: []string{"Tokyo"}}, `{"provider":{"server_selection":{"countries":["Japan"],"cities":["Tokyo"]}}}`},
		{"multiple countries", Update{Countries: []string{"Sweden", "Netherlands"}}, `{"provider":{"server_selection":{"countries":["Sweden","Netherlands"],"cities":[]}}}`},
		{"unmanaged hostnames and names are never sent", Update{Countries: []string{"Japan"}, Hostnames: []string{"jp-1.example"}, Names: []string{"JP#1"}}, `{"provider":{"server_selection":{"countries":["Japan"],"cities":[]}}}`},
		{"managed hostnames and names are sent", Update{Countries: []string{"Japan"}, Hostnames: []string{"jp-1.example", "jp-2.example"}, Names: []string{"JP#1"}, ManageServers: true}, `{"provider":{"server_selection":{"countries":["Japan"],"cities":[],"hostnames":["jp-1.example","jp-2.example"],"names":["JP#1"]}}}`},
		{"managed without names clears them", Update{Countries: []string{"Japan"}, Hostnames: []string{"jp-1.example"}, ManageServers: true}, `{"provider":{"server_selection":{"countries":["Japan"],"cities":[],"hostnames":["jp-1.example"],"names":[]}}}`},
		{"managed but none sends empty lists to clear them", Update{Countries: []string{"Japan"}, ManageServers: true}, `{"provider":{"server_selection":{"countries":["Japan"],"cities":[],"hostnames":[],"names":[]}}}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := SelectionBody(tc.u)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tc.want {
				t.Errorf("body = %s\nwant   %s", got, tc.want)
			}
		})
	}
}

type recorded struct {
	method, uri, apiKey, contentType, body string
}

func newServer(t *testing.T, handler func(w http.ResponseWriter, r *http.Request)) (*httptest.Server, func() []recorded) {
	t.Helper()
	var mu sync.Mutex
	var reqs []recorded
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		reqs = append(reqs, recorded{r.Method, r.RequestURI, r.Header.Get("X-API-Key"), r.Header.Get("Content-Type"), string(b)})
		mu.Unlock()
		handler(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []recorded {
		mu.Lock()
		defer mu.Unlock()
		return append([]recorded(nil), reqs...)
	}
}

func TestAPIKeyHeader(t *testing.T) {
	for _, key := range []string{"", "s3cret"} {
		t.Run("key="+key, func(t *testing.T) {
			srv, reqs := newServer(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case PathVPNStatus:
					_, _ = io.WriteString(w, `{"status":"running"}`)
				case PathPublicIP:
					_, _ = io.WriteString(w, `{"public_ip":"203.0.113.9","country":"Sweden"}`)
				default:
					_, _ = io.WriteString(w, "running")
				}
			})
			// A trailing slash on the base URL must not leak into paths.
			c := New(srv.URL+"/", key)
			ctx := t.Context()
			if s, err := c.Status(ctx); err != nil || s != "running" {
				t.Fatalf("Status = %q, %v", s, err)
			}
			if ip, err := c.PublicIP(ctx); err != nil || ip.IP != "203.0.113.9" || ip.Country != "Sweden" {
				t.Fatalf("PublicIP = %+v, %v", ip, err)
			}
			if out, err := c.SetSelection(ctx, Update{Countries: []string{"Sweden"}}); err != nil || out != "running" {
				t.Fatalf("SetSelection = %q, %v", out, err)
			}
			wantURIs := []string{PathVPNStatus, PathPublicIP, PathVPNSettings}
			got := reqs()
			for i, r := range got {
				if r.uri != wantURIs[i] {
					t.Errorf("request %d URI = %q, want %q (exact path, no query)", i, r.uri, wantURIs[i])
				}
				if r.apiKey != key {
					t.Errorf("request %d X-API-Key = %q, want %q", i, r.apiKey, key)
				}
			}
			if put := got[2]; put.method != http.MethodPut || put.contentType != "application/json" ||
				put.body != `{"provider":{"server_selection":{"countries":["Sweden"],"cities":[]}}}` {
				t.Errorf("PUT = %+v", put)
			}
		})
	}
}

func TestSetSelectionErrors(t *testing.T) {
	long := "the country specified is not valid: " + strings.Repeat("x", 2000)
	tests := []struct {
		name     string
		status   int
		body     string
		wantText string
	}{
		{"validation error text is surfaced", http.StatusBadRequest, "the country specified is not valid: Atlantis\n", "HTTP 400: the country specified is not valid: Atlantis"},
		{"long text is truncated", http.StatusBadRequest, long, "HTTP 400: the country specified is not valid: xxx"},
		{"unauthorized", http.StatusUnauthorized, "Unauthorized\n", "HTTP 401: Unauthorized"},
		{"newlines are folded", http.StatusBadRequest, "line one\nline two", "line one line two"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := newServer(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			})
			_, err := New(srv.URL, "").SetSelection(t.Context(), Update{Countries: []string{"Japan"}})
			var he *HTTPError
			if !errors.As(err, &he) || he.StatusCode != tc.status {
				t.Fatalf("err = %v, want an *HTTPError with status %d", err, tc.status)
			}
			if !strings.Contains(err.Error(), tc.wantText) {
				t.Errorf("err = %q, want it to contain %q", err, tc.wantText)
			}
			if len(he.Body) > maxErrorBody {
				t.Errorf("error body is %d bytes, want at most %d", len(he.Body), maxErrorBody)
			}
		})
	}
}

func TestSetVPNStatus(t *testing.T) {
	tests := []struct {
		name        string
		status      int
		body        string
		wantOutcome string
		wantErr     string
	}{
		{name: "outcome decoded", status: http.StatusOK, body: `{"outcome":"stopped"}` + "\n", wantOutcome: "stopped"},
		{name: "already outcome", status: http.StatusOK, body: `{"outcome":"already crashed"}`, wantOutcome: "already crashed"},
		{name: "400 text surfaced", status: http.StatusBadRequest, body: "invalid status: paused\n", wantErr: "HTTP 400: invalid status: paused"},
		{name: "bad JSON", status: http.StatusOK, body: "stopped", wantErr: "decoding response"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv, reqs := newServer(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			})
			out, err := New(srv.URL, "k").SetVPNStatus(t.Context(), StatusStopped)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
			} else if err != nil || out != tc.wantOutcome {
				t.Fatalf("SetVPNStatus = %q, %v, want %q", out, err, tc.wantOutcome)
			}
			r := reqs()[0]
			if r.method != http.MethodPut || r.uri != PathVPNStatus || r.body != `{"status":"stopped"}` ||
				r.contentType != "application/json" || r.apiKey != "k" {
				t.Errorf("request = %+v", r)
			}
		})
	}
}

func TestSetSelectionTimeout(t *testing.T) {
	release := make(chan struct{})
	srv, _ := newServer(t, func(http.ResponseWriter, *http.Request) { <-release })
	defer close(release)
	c := New(srv.URL, "", WithTimeouts(time.Second, 20*time.Millisecond))
	if _, err := c.SetSelection(t.Context(), Update{Countries: []string{"Japan"}}); err == nil {
		t.Fatal("SetSelection should time out")
	}
}

func TestSelectionReadsOnlyTheServerSelection(t *testing.T) {
	srv, _ := newServer(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"type":"wireguard","provider":{"name":"examplevpn","server_selection":`+
			`{"vpn":"wireguard","countries":["Japan"],"cities":["Tokyo"],"hostnames":["h1"],`+
			`"tor_only":false,"secure_core_only":true,"port_forward_only":true,"free_only":null}},`+
			`"wireguard":{"private_key":"secret"}}`)
	})
	sel, err := New(srv.URL, "").Selection(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if sel.Provider != "examplevpn" || sel.VPN != "wireguard" || len(sel.Countries) != 1 || sel.Countries[0] != "Japan" || sel.Cities[0] != "Tokyo" {
		t.Errorf("Selection = %+v", sel)
	}
	if want := (OnlyToggles{SecureCore: true, PortForward: true}); sel.Only != want {
		t.Errorf("Only = %+v, want %+v", sel.Only, want)
	}
	if got := sel.ForeignFilters(false); len(got) != 1 || got[0] != "hostnames" {
		t.Errorf("ForeignFilters = %v, want [hostnames]", got)
	}
}

func TestForeignFilters(t *testing.T) {
	if got := (Selection{Countries: []string{"Japan"}, Cities: []string{}}).ForeignFilters(false); got != nil {
		t.Errorf("countries and cities only: %v, want none", got)
	}
	all := Selection{Regions: []string{"r"}, Hostnames: []string{"h"}, Names: []string{"n"}, Numbers: []uint16{1}}
	if got := all.ForeignFilters(false); strings.Join(got, ",") != "regions,hostnames,names,numbers" {
		t.Errorf("ForeignFilters(false) = %v", got)
	}
	if got := all.ForeignFilters(true); strings.Join(got, ",") != "regions,numbers" {
		t.Errorf("ForeignFilters(true) = %v, want hostnames and names left out when exitswitch manages them", got)
	}
	if got := (Selection{Hostnames: []string{"h"}, Names: []string{"n"}}).ForeignFilters(true); got != nil {
		t.Errorf("managed hostnames and names only: %v, want none", got)
	}
}

func TestClientIgnoresEnvironmentProxy(t *testing.T) {
	tr, ok := New("http://127.0.0.1:8000", "k").http.Transport.(*http.Transport)
	if !ok || tr.Proxy != nil {
		t.Error("the gluetun transport must not use a proxy, so X-API-Key only reaches gluetun")
	}
}

func TestSelectionErrorHidesBody(t *testing.T) {
	srv, _ := newServer(t, func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "something that must not be echoed", http.StatusForbidden)
	})
	_, err := New(srv.URL, "").Selection(t.Context())
	if err == nil || strings.Contains(err.Error(), "must not be echoed") || !strings.Contains(err.Error(), "HTTP 403") {
		t.Errorf("err = %v, want the status without the body", err)
	}
}

func TestGetErrors(t *testing.T) {
	srv, _ := newServer(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "not json")
	})
	if _, err := New(srv.URL, "").Status(t.Context()); err == nil || !strings.Contains(err.Error(), "decoding") {
		t.Errorf("Status with a bad body = %v", err)
	}
	srv.Close()
	if _, err := New(srv.URL, "").PublicIP(t.Context()); err == nil {
		t.Error("PublicIP against a closed server should fail")
	}
}
