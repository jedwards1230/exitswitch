package app

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jedwards1230/exitswitch/internal/gluetun/gluetuntest"
	"github.com/jedwards1230/exitswitch/internal/state"
)

// testServerList is a small synthetic gluetun server list for the harness's
// locations (nl, jp with Tokyo, ca) and the fake's "examplevpn" provider.
const testServerList = `{
  "version": 1,
  "othervpn": {"version": 1, "timestamp": 1, "servers": [
    {"vpn": "wireguard", "country": "Japan", "city": "Tokyo", "hostname": "jp-9.other.example"}
  ]},
  "examplevpn": {"version": 4, "timestamp": 1, "servers": [
    {"vpn": "wireguard", "country": "Netherlands", "city": "Amsterdam", "hostname": "nl-02.example.net"},
    {"vpn": "wireguard", "country": "Netherlands", "city": "Amsterdam", "hostname": "nl-01.example.net", "port_forward": true},
    {"vpn": "wireguard", "country": "Netherlands", "city": "Amsterdam", "hostname": "nl-tor.example.net", "tor": true, "port_forward": true},
    {"vpn": "wireguard", "country": "Netherlands", "city": "Amsterdam", "hostname": "nl-sc.example.net", "secure_core": true},
    {"vpn": "wireguard", "country": "Netherlands", "city": "Amsterdam", "hostname": "nl-free.example.net", "free": true},
    {"vpn": "openvpn", "country": "Netherlands", "city": "Amsterdam", "hostname": "nl-ovpn.example.net", "tcp": true, "udp": true},
    {"vpn": "wireguard", "country": "Japan", "city": "tokyo", "hostname": "jp-01.example.net", "server_name": "JP#1"},
    {"vpn": "wireguard", "country": "Japan", "city": "Tokyo", "hostname": "jp-01.example.net", "server_name": "CH-JP#1", "secure_core": true},
    {"vpn": "wireguard", "country": "Japan", "city": "Tokyo", "hostname": "jp-tor.example.net", "tor": true},
    {"vpn": "wireguard", "country": "Japan", "city": "Osaka", "hostname": "jp-02.example.net"},
    {"vpn": "wireguard", "country": "Canada", "city": "Toronto", "hostname": "ca-free.example.net", "free": true}
  ]}
}`

const filterFallbacks = "exitswitch_server_filter_fallbacks_total"

func TestSwapSendsAllowedHostnames(t *testing.T) {
	tests := []struct {
		name     string
		id       string
		swapYAML string
		gluetun  func(*fakeState)
		wantBody string
	}{
		{
			name:     "tor, secure core and free servers are excluded by default",
			id:       "nl",
			gluetun:  func(s *fakeState) { s.Countries = []string{"Canada"} },
			wantBody: `{"provider":{"server_selection":{"countries":["Netherlands"],"cities":[],"hostnames":["nl-01.example.net","nl-02.example.net"],"names":[]}}}`,
		},
		{
			name:     "cities narrow the list; a secure core entry sharing a hostname adds names",
			id:       "jp",
			wantBody: `{"provider":{"server_selection":{"countries":["Japan"],"cities":["Tokyo"],"hostnames":["jp-01.example.net"],"names":["JP#1"]}}}`,
		},
		{
			name:     "exclusions are configurable",
			id:       "nl",
			swapYAML: "swap:\n  exclude:\n    tor: false\n    free: false\n",
			gluetun:  func(s *fakeState) { s.Countries = []string{"Canada"} },
			wantBody: `{"provider":{"server_selection":{"countries":["Netherlands"],"cities":[],"hostnames":["nl-01.example.net","nl-02.example.net","nl-free.example.net","nl-tor.example.net"],"names":[]}}}`,
		},
		{
			name:     "gluetun's VPN type selects the servers",
			id:       "nl",
			gluetun:  func(s *fakeState) { s.VPN, s.Countries = "openvpn", []string{"Canada"} },
			wantBody: `{"provider":{"server_selection":{"countries":["Netherlands"],"cities":[],"hostnames":["nl-ovpn.example.net"],"names":[]}}}`,
		},
		{
			name: "gluetun's *_only toggles are honored",
			id:   "nl",
			gluetun: func(s *fakeState) {
				s.Countries, s.Only = []string{"Canada"}, map[string]bool{"port_forward_only": true, "tor_only": false}
			},
			wantBody: `{"provider":{"server_selection":{"countries":["Netherlands"],"cities":[],"hostnames":["nl-01.example.net"],"names":[]}}}`,
		},
		{
			name: "hostnames and names exitswitch set earlier are replaced, not refused",
			id:   "jp",
			gluetun: func(s *fakeState) {
				s.Hostnames, s.Names = []string{"nl-01.example.net", "nl-02.example.net"}, []string{"NL#1"}
			},
			wantBody: `{"provider":{"server_selection":{"countries":["Japan"],"cities":["Tokyo"],"hostnames":["jp-01.example.net"],"names":["JP#1"]}}}`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			o := harnessOpts{serverList: testServerList, swapYAML: tc.swapYAML}
			if tc.gluetun != nil {
				o.setup = func(f *gluetuntest.Fake) { f.Update(tc.gluetun) }
			}
			h := newHarness(t, o)
			resp, body := h.putLocation(t, tc.id)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, body %s", resp.StatusCode, body)
			}
			puts := h.fake.Puts()
			if len(puts) != 1 || puts[0].Body != tc.wantBody {
				t.Fatalf("PUTs = %+v\nwant one with body %s", puts, tc.wantBody)
			}
			if strings.Contains(body, "serverFilterError") {
				t.Errorf("status %s reports a server filter error", body)
			}
			for _, r := range []string{"gluetun_settings", "server_list", "no_match"} {
				if v := h.metricValue(t, filterFallbacks, "reason", r); v != 0 {
					t.Errorf("%s{%s} = %v, want 0", filterFallbacks, r, v)
				}
			}
			if !strings.Contains(h.logs.String(), `"msg":"server filter applied"`) {
				t.Error("no log line for the applied server filter")
			}
		})
	}
}

func TestSwapServerFilterFallback(t *testing.T) {
	tests := []struct {
		name       string
		opts       harnessOpts
		gluetun    func(*fakeState)
		id         string
		wantReason string
		wantBody   string
	}{
		{
			name:       "server list missing",
			opts:       harnessOpts{serverListMissing: true},
			id:         "jp",
			wantReason: "server_list",
			wantBody:   `{"provider":{"server_selection":{"countries":["Japan"],"cities":["Tokyo"],"hostnames":[],"names":[]}}}`,
		},
		{
			name:       "server list unparsable",
			opts:       harnessOpts{serverList: `{"examplevpn": [`},
			id:         "jp",
			wantReason: "server_list",
			wantBody:   `{"provider":{"server_selection":{"countries":["Japan"],"cities":["Tokyo"],"hostnames":[],"names":[]}}}`,
		},
		{
			name:       "provider not in the server list",
			opts:       harnessOpts{serverList: testServerList},
			gluetun:    func(s *fakeState) { s.Provider = "nosuchvpn" },
			id:         "jp",
			wantReason: "server_list",
			wantBody:   `{"provider":{"server_selection":{"countries":["Japan"],"cities":["Tokyo"],"hostnames":[],"names":[]}}}`,
		},
		{
			name:       "only excluded servers in the location",
			opts:       harnessOpts{serverList: testServerList},
			id:         "ca",
			wantReason: "no_match",
			wantBody:   `{"provider":{"server_selection":{"countries":["Canada"],"cities":[],"hostnames":[],"names":[]}}}`,
		},
		{
			name:       "settings unreadable, so provider and VPN type are unknown",
			opts:       harnessOpts{serverList: testServerList},
			gluetun:    func(s *fakeState) { s.SettingsGetStatus = http.StatusUnauthorized },
			id:         "jp",
			wantReason: "gluetun_settings",
			wantBody:   `{"provider":{"server_selection":{"countries":["Japan"],"cities":["Tokyo"],"hostnames":[],"names":[]}}}`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			o := tc.opts
			if tc.gluetun != nil {
				o.setup = func(f *gluetuntest.Fake) { f.Update(tc.gluetun) }
			}
			h := newHarness(t, o)
			resp, body := h.putLocation(t, tc.id)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, want 200: a fallback must not fail the swap (%s)", resp.StatusCode, body)
			}
			puts := h.fake.Puts()
			if len(puts) != 1 || puts[0].Body != tc.wantBody {
				t.Fatalf("PUTs = %+v\nwant one with body %s", puts, tc.wantBody)
			}
			var st StatusView
			if err := json.Unmarshal([]byte(body), &st); err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(st.ServerFilterError, "server filter not applied") {
				t.Errorf("serverFilterError = %q", st.ServerFilterError)
			}
			if v := h.metricValue(t, filterFallbacks, "reason", tc.wantReason); v != 1 {
				t.Errorf("%s{%s} = %v, want 1", filterFallbacks, tc.wantReason, v)
			}
			if got, _ := state.Load(h.stateFile); got != tc.id {
				t.Errorf("state id = %q, want %q", got, tc.id)
			}
			_, page := h.do(t, h.request(t, http.MethodGet, "/", ""))
			if !strings.Contains(page, "<dt>Server filter</dt>") {
				t.Error("the page does not show the server filter fallback")
			}
			if strings.Contains(h.logs.String(), "fake-secret-private-key") {
				t.Fatal("gluetun settings body leaked into the logs")
			}
		})
	}
}

func TestServerFilterErrorClearsAfterAFilteredSwap(t *testing.T) {
	h := newHarness(t, harnessOpts{serverList: testServerList})
	if resp, body := h.putLocation(t, "ca"); resp.StatusCode != http.StatusOK || !strings.Contains(body, `"serverFilterError":"`) {
		t.Fatalf("swap to a location without allowed servers = %d %s, want 200 with serverFilterError", resp.StatusCode, body)
	}
	resp, body := h.putLocation(t, "jp")
	if resp.StatusCode != http.StatusOK || strings.Contains(body, "serverFilterError") {
		t.Fatalf("filtered swap = %d %s, want 200 without serverFilterError", resp.StatusCode, body)
	}
	if got := h.fake.Snapshot(); len(got.Hostnames) != 1 || got.Hostnames[0] != "jp-01.example.net" ||
		len(got.Names) != 1 || got.Names[0] != "JP#1" {
		t.Errorf("gluetun hostnames = %v names = %v, want [jp-01.example.net] and [JP#1]", got.Hostnames, got.Names)
	}
}

func TestSwapRefusedForForeignFiltersWithServerFilter(t *testing.T) {
	tests := []struct {
		name  string
		state func(*fakeState)
		want  string
	}{
		{"regions filter", func(s *fakeState) { s.Regions = []string{"Europe"} }, "(regions)"},
		{"regions filter next to managed hostnames and names", func(s *fakeState) {
			s.Regions, s.Names, s.Hostnames = []string{"Europe"}, []string{"NL#1"}, []string{"nl-01.example.net"}
		}, "(regions)"},
		{"custom provider", func(s *fakeState) { s.Provider = "custom" }, "provider, which has no server list"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, harnessOpts{serverList: testServerList, setup: func(f *gluetuntest.Fake) { f.Update(tc.state) }})
			resp, body := h.putLocation(t, "jp")
			if resp.StatusCode != http.StatusBadGateway || !strings.Contains(body, tc.want) {
				t.Fatalf("status = %d body %s, want 502 mentioning %s", resp.StatusCode, body, tc.want)
			}
			if n := len(h.fake.Puts()); n != 0 {
				t.Errorf("sent %d PUTs to gluetun, want 0", n)
			}
		})
	}
}

func TestSwapLostResponseWithServerFilter(t *testing.T) {
	release := make(chan struct{})
	h := newHarness(t, harnessOpts{serverList: testServerList, putTimeout: 50 * time.Millisecond,
		setup: func(f *gluetuntest.Fake) { f.Update(func(s *fakeState) { s.PutHang = release }) }})
	t.Cleanup(func() { close(release) })

	// gluetun applied countries, cities and hostnames, so the re-read
	// selection matches the whole update.
	resp, body := h.putLocation(t, "jp")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", resp.StatusCode, body)
	}
	if got := h.svc.Locations().Current; got != "jp" {
		t.Errorf("current = %q, want jp", got)
	}
}

func TestRestoreReappliesServerFilter(t *testing.T) {
	jpFiltered := `{"provider":{"server_selection":{"countries":["Japan"],"cities":["Tokyo"],"hostnames":["jp-01.example.net"],"names":["JP#1"]}}}`
	tests := []struct {
		name       string
		opts       harnessOpts
		gluetun    func(*fakeState)
		wantPut    string // "" = no PUT
		wantReason string // fallback counted, "" = none
	}{
		{
			name:    "right location from gluetun's environment, no hostnames: reapplied",
			opts:    harnessOpts{serverList: testServerList},
			gluetun: func(s *fakeState) { s.Countries, s.Cities = []string{"Japan"}, []string{"Tokyo"} },
			wantPut: jpFiltered,
		},
		{
			name: "stale hostnames: reapplied",
			opts: harnessOpts{serverList: testServerList},
			gluetun: func(s *fakeState) {
				s.Countries, s.Cities, s.Hostnames = []string{"Japan"}, []string{"Tokyo"}, []string{"jp-01.example.net", "jp-tor.example.net"}
			},
			wantPut: jpFiltered,
		},
		{
			name: "already the allowed hostnames and names (case-insensitive): nothing sent",
			opts: harnessOpts{serverList: testServerList},
			gluetun: func(s *fakeState) {
				s.Countries, s.Cities = []string{"japan"}, []string{"tokyo"}
				s.Hostnames, s.Names = []string{"JP-01.example.net"}, []string{"jp#1"}
			},
		},
		{
			name: "allowed hostnames but names missing: reapplied",
			opts: harnessOpts{serverList: testServerList},
			gluetun: func(s *fakeState) {
				s.Countries, s.Cities, s.Hostnames = []string{"Japan"}, []string{"Tokyo"}, []string{"jp-01.example.net"}
			},
			wantPut: jpFiltered,
		},
		{
			name:       "server list missing and no hostnames: nothing sent, fallback visible",
			opts:       harnessOpts{serverListMissing: true},
			gluetun:    func(s *fakeState) { s.Countries, s.Cities = []string{"Japan"}, []string{"Tokyo"} },
			wantReason: "server_list",
		},
		{
			name:    "different location: applied with hostnames",
			opts:    harnessOpts{serverList: testServerList},
			wantPut: jpFiltered,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			o := tc.opts
			o.state = `{"id":"jp"}`
			if tc.gluetun != nil {
				o.setup = func(f *gluetuntest.Fake) { f.Update(tc.gluetun) }
			}
			h := newHarness(t, o)
			h.svc.Start()
			h.waitRestored(t)

			puts := h.fake.Puts()
			switch {
			case tc.wantPut == "" && len(puts) != 0:
				t.Errorf("sent %d PUTs, want none: %+v", len(puts), puts)
			case tc.wantPut != "" && (len(puts) != 1 || puts[0].Body != tc.wantPut):
				t.Errorf("PUTs = %+v, want one with body %s", puts, tc.wantPut)
			}
			if got := h.svc.Locations().Current; got != "jp" {
				t.Errorf("current = %q, want jp", got)
			}
			st := h.svc.Status(t.Context(), "")
			if tc.wantReason != "" {
				if v := h.metricValue(t, filterFallbacks, "reason", tc.wantReason); v != 1 {
					t.Errorf("%s{%s} = %v, want 1", filterFallbacks, tc.wantReason, v)
				}
				if st.ServerFilterError == "" {
					t.Error("serverFilterError is empty after a fallback during the restore")
				}
			} else if st.ServerFilterError != "" {
				t.Errorf("serverFilterError = %q, want none", st.ServerFilterError)
			}
		})
	}
}
