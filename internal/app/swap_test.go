package app

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jedwards1230/exitswitch/internal/gluetun/gluetuntest"
	"github.com/jedwards1230/exitswitch/internal/state"
)

func TestSwapHappyPath(t *testing.T) {
	tests := []struct {
		name     string
		apiKey   string
		id       string
		wantBody string
		wantCity string
	}{
		{
			name:     "location with a city, API key set",
			apiKey:   "test-key",
			id:       "jp",
			wantBody: `{"provider":{"server_selection":{"countries":["Japan"],"cities":["Tokyo"]}}}`,
			wantCity: "Tokyo",
		},
		{
			name:     "location without cities sends an empty list to clear them",
			apiKey:   "",
			id:       "ca",
			wantBody: `{"provider":{"server_selection":{"countries":["Canada"],"cities":[]}}}`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, harnessOpts{apiKey: tc.apiKey, setup: func(f *gluetuntest.Fake) {
				f.Update(func(s *gluetuntest.State) {
					s.APIKey = tc.apiKey
					s.EmptyPolls = 2 // the tunnel takes a few polls to come up
				})
			}})

			resp, body := h.putLocation(t, tc.id)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, body %s", resp.StatusCode, body)
			}
			var st StatusView
			if err := json.Unmarshal([]byte(body), &st); err != nil {
				t.Fatalf("decoding status: %v (%s)", err, body)
			}
			if st.Location == nil || st.Location.ID != tc.id || st.Swapping {
				t.Errorf("status location = %+v swapping=%v, want %s settled", st.Location, st.Swapping, tc.id)
			}
			if st.PublicIP == "" || st.PublicIP == "203.0.113.1" {
				t.Errorf("publicIp = %q, want a new IP", st.PublicIP)
			}
			if st.City != tc.wantCity || st.User != testUser || st.LastSwap == nil || st.LastSwap.Result != "success" {
				t.Errorf("status = %+v", st)
			}

			puts := h.fake.Puts()
			if len(puts) != 1 {
				t.Fatalf("got %d PUTs, want 1", len(puts))
			}
			if puts[0].Body != tc.wantBody {
				t.Errorf("PUT body = %s\nwant       %s", puts[0].Body, tc.wantBody)
			}
			for _, r := range h.fake.Requests() {
				if r.APIKey != tc.apiKey {
					t.Errorf("%s %s sent X-API-Key %q, want %q", r.Method, r.Path, r.APIKey, tc.apiKey)
				}
				if r.RawQuery != "" || strings.HasSuffix(r.Path, "/") {
					t.Errorf("%s %s?%s: gluetun paths must be exact with no query", r.Method, r.Path, r.RawQuery)
				}
			}

			got, err := state.Load(h.stateFile)
			if err != nil || got != tc.id {
				t.Errorf("state file id = %q (%v), want %q", got, err, tc.id)
			}
			if v := h.metricValue(t, "exitswitch_swaps_total", "result", "success"); v != 1 {
				t.Errorf("swaps_total{success} = %v, want 1", v)
			}
			if v := h.metricValue(t, "exitswitch_current_location", "location", tc.id); v != 1 {
				t.Errorf("current_location{%s} = %v, want 1", tc.id, v)
			}
			if v := h.metricValue(t, "exitswitch_current_location", "location", "nl"); v != 0 {
				t.Errorf("current_location{nl} = %v, want 0", v)
			}
		})
	}
}

func TestSwapWaitsForTheNewTunnel(t *testing.T) {
	tests := []struct {
		name   string
		state  func(*fakeState)
		wantIP string
	}{
		{
			name:   "old IP still reported right after the PUT is not taken as success",
			state:  func(s *fakeState) { s.StalePolls, s.EmptyPolls = 3, 1 },
			wantIP: "203.0.113.2",
		},
		{
			name:   "status still starting with a new IP is not taken as success",
			state:  func(s *fakeState) { s.StartingPolls = 3 },
			wantIP: "203.0.113.2",
		},
		{
			name:   "same IP after the tunnel went down counts as success",
			state:  func(s *fakeState) { s.SameIP, s.EmptyPolls = true, 2 },
			wantIP: "203.0.113.1",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, harnessOpts{setup: func(f *gluetuntest.Fake) { f.Update(tc.state) }})
			resp, body := h.putLocation(t, "jp")
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, want 200 (%s)", resp.StatusCode, body)
			}
			var st StatusView
			if err := json.Unmarshal([]byte(body), &st); err != nil {
				t.Fatal(err)
			}
			if st.PublicIP != tc.wantIP || st.Country != "Japan" || st.VPNStatus != "running" {
				t.Errorf("after swap publicIp = %q country %q status %q, want %q in Japan, running", st.PublicIP, st.Country, st.VPNStatus, tc.wantIP)
			}
		})
	}
}

func TestSwapGluetunError(t *testing.T) {
	h := newHarness(t, harnessOpts{setup: func(f *gluetuntest.Fake) {
		f.Update(func(s *gluetuntest.State) {
			s.PutStatus = http.StatusBadRequest
			s.PutBody = "the country specified is not valid: Japan"
		})
	}})

	resp, body := h.putLocation(t, "jp")
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 (%s)", resp.StatusCode, body)
	}
	if !strings.Contains(body, "HTTP 400") || !strings.Contains(body, "the country specified is not valid") {
		t.Errorf("error body %s should carry gluetun's status and text", body)
	}
	if _, err := os.Stat(h.stateFile); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("state file must not be written when gluetun rejects the PUT (stat err %v)", err)
	}
	if v := h.metricValue(t, "exitswitch_swaps_total", "result", "gluetun_error"); v != 1 {
		t.Errorf("swaps_total{gluetun_error} = %v, want 1", v)
	}
	if v := h.metricValue(t, "exitswitch_swaps_total", "result", "success"); v != 0 {
		t.Errorf("swaps_total{success} = %v, want 0", v)
	}
	if cur := h.svc.Locations().Current; cur != "" {
		t.Errorf("current = %q, want unknown after a failed swap", cur)
	}
}

func TestSwapTimeout(t *testing.T) {
	h := newHarness(t, harnessOpts{setup: func(f *gluetuntest.Fake) {
		f.Update(func(s *gluetuntest.State) { s.NeverUp = true })
	}})
	resp, body := h.putLocation(t, "jp")
	if resp.StatusCode != http.StatusGatewayTimeout {
		t.Fatalf("status = %d, want 504 (%s)", resp.StatusCode, body)
	}
	if v := h.metricValue(t, "exitswitch_swaps_total", "result", "timeout"); v != 1 {
		t.Errorf("swaps_total{timeout} = %v, want 1", v)
	}
	// gluetun accepted the settings, so the choice is persisted and current.
	if got, _ := state.Load(h.stateFile); got != "jp" {
		t.Errorf("state id = %q, want jp", got)
	}
	if cur := h.svc.Locations().Current; cur != "jp" {
		t.Errorf("current = %q, want jp", cur)
	}
}

func TestSwapRefusedForIncompatibleGluetunSettings(t *testing.T) {
	tests := []struct {
		name  string
		state func(*fakeState)
		want  string
	}{
		{"custom provider", func(s *fakeState) { s.Provider = "custom" }, "provider, which has no server list"},
		{"regions filter", func(s *fakeState) { s.Regions = []string{"Europe"} }, "(regions)"},
		{"hostnames filter", func(s *fakeState) { s.Hostnames = []string{"nl1.example"} }, "(hostnames)"},
		{"names and regions filters", func(s *fakeState) { s.Names, s.Regions = []string{"nl1"}, []string{"Europe"} }, "(regions, names)"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, harnessOpts{setup: func(f *gluetuntest.Fake) { f.Update(tc.state) }})
			resp, body := h.putLocation(t, "jp")
			if resp.StatusCode != http.StatusBadGateway || !strings.Contains(body, tc.want) {
				t.Fatalf("status = %d body %s, want 502 mentioning %s", resp.StatusCode, body, tc.want)
			}
			if n := len(h.fake.Puts()); n != 0 {
				t.Errorf("sent %d PUTs to gluetun, want 0", n)
			}
			if v := h.metricValue(t, "exitswitch_swaps_total", "result", "refused"); v != 1 {
				t.Errorf("swaps_total{refused} = %v, want 1", v)
			}
		})
	}
}

func TestSwapLostGluetunResponse(t *testing.T) {
	tests := []struct {
		name        string
		hang        bool // gluetun applies, then never answers
		wantCode    int
		wantResult  string
		wantCurrent string
	}{
		{name: "applied despite the lost response", hang: true, wantCode: http.StatusOK, wantResult: "success", wantCurrent: "jp"},
		{name: "not applied", hang: false, wantCode: http.StatusBadGateway, wantResult: "gluetun_error", wantCurrent: ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			release := make(chan struct{})
			h := newHarness(t, harnessOpts{putTimeout: 50 * time.Millisecond, setup: func(f *gluetuntest.Fake) {
				f.Update(func(s *fakeState) {
					if tc.hang {
						s.PutHang = release
					} else {
						s.PutBlock = release
					}
				})
			}})
			t.Cleanup(func() { close(release) }) // runs before the harness closes the fake

			resp, body := h.putLocation(t, "jp")
			if resp.StatusCode != tc.wantCode {
				t.Fatalf("status = %d, want %d (%s)", resp.StatusCode, tc.wantCode, body)
			}
			if v := h.metricValue(t, "exitswitch_swaps_total", "result", tc.wantResult); v != 1 {
				t.Errorf("swaps_total{%s} = %v, want 1", tc.wantResult, v)
			}
			if got := h.svc.Locations().Current; got != tc.wantCurrent {
				t.Errorf("current = %q, want %q", got, tc.wantCurrent)
			}
			if got, _ := state.Load(h.stateFile); got != tc.wantCurrent {
				t.Errorf("state id = %q, want %q", got, tc.wantCurrent)
			}
		})
	}
}

func TestShutdownDuringSwap(t *testing.T) {
	block := make(chan struct{})
	h := newHarness(t, harnessOpts{setup: func(f *gluetuntest.Fake) {
		f.Update(func(s *fakeState) { s.PutBlock = block })
	}})
	t.Cleanup(func() { close(block) })

	type result struct {
		code int
		body string
	}
	first := make(chan result, 1)
	req := h.request(t, http.MethodPut, "/api/v1/location", `{"id":"jp"}`)
	req.Header.Set("Content-Type", "application/json")
	go func() {
		resp, err := h.client.Do(req)
		if err != nil {
			first <- result{body: err.Error()}
			return
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		first <- result{code: resp.StatusCode, body: string(b)}
	}()
	<-h.fake.PutStarted

	h.svc.Close()
	r := <-first
	if r.code != http.StatusServiceUnavailable || !strings.Contains(r.body, "canceled") {
		t.Errorf("blocked swap after Close = %d %s, want 503 canceled", r.code, r.body)
	}
	if v := h.metricValue(t, "exitswitch_swaps_total", "result", "canceled"); v != 1 {
		t.Errorf("swaps_total{canceled} = %v, want 1", v)
	}
	if _, err := os.Stat(h.stateFile); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("state file written for a swap gluetun never applied (stat err %v)", err)
	}
	if resp, body := h.putLocation(t, "ca"); resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(body, "shutting down") {
		t.Errorf("swap after Close = %d %s, want 503 shutting down", resp.StatusCode, body)
	}
}

func TestStateWriteFailure(t *testing.T) {
	h := newHarness(t, harnessOpts{yaml: func(u, st string) string {
		return testConfig(u, filepath.Join(filepath.Dir(st), "missing-dir", "state.json"), "[]")
	}})
	resp, body := h.putLocation(t, "jp")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200: a state write failure must not fail the swap (%s)", resp.StatusCode, body)
	}
	if !strings.Contains(body, `"stateError":"`) {
		t.Errorf("status %s should carry stateError", body)
	}
	if v := h.metricValue(t, "exitswitch_state_write_failures_total"); v != 1 {
		t.Errorf("state_write_failures_total = %v, want 1", v)
	}
}

func TestSwapSettingsLeftUnchanged(t *testing.T) {
	// gluetun already runs the Netherlands selection: it answers "settings
	// left unchanged" without restarting, so the IP does not change.
	h := newHarness(t, harnessOpts{})
	resp, body := h.putLocation(t, "nl")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", resp.StatusCode, body)
	}
	if !strings.Contains(body, `"publicIp":"203.0.113.1"`) {
		t.Errorf("status %s should keep the unchanged IP", body)
	}
}

func TestSwapExitCountryMismatch(t *testing.T) {
	h := newHarness(t, harnessOpts{setup: func(f *gluetuntest.Fake) {
		f.Update(func(s *gluetuntest.State) { s.ExitCountry = "Norway" })
	}})
	resp, body := h.putLocation(t, "jp")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200: a mismatch must not fail the swap (%s)", resp.StatusCode, body)
	}
	if !strings.Contains(body, `"exitCountryMismatch":true`) {
		t.Errorf("status %s should flag exitCountryMismatch", body)
	}
	if !strings.Contains(h.logs.String(), `"level":"WARN","msg":"exit country differs`) {
		t.Errorf("expected a warning log about the exit country")
	}
}

func TestConcurrentSwapConflict(t *testing.T) {
	block := make(chan struct{})
	h := newHarness(t, harnessOpts{setup: func(f *gluetuntest.Fake) {
		f.Update(func(s *gluetuntest.State) { s.PutBlock = block })
	}})

	type result struct {
		code int
		body string
	}
	first := make(chan result, 1)
	req := h.request(t, http.MethodPut, "/api/v1/location", `{"id":"jp"}`)
	req.Header.Set("Content-Type", "application/json")
	go func() {
		resp, err := h.client.Do(req)
		if err != nil {
			first <- result{body: err.Error()}
			return
		}
		defer func() { _ = resp.Body.Close() }()
		first <- result{code: resp.StatusCode}
	}()
	<-h.fake.PutStarted // the first swap is now inside gluetun's PUT

	resp, body := h.putLocation(t, "ca")
	if resp.StatusCode != http.StatusConflict {
		t.Errorf("concurrent API swap status = %d, want 409 (%s)", resp.StatusCode, body)
	}
	resp, body = h.postSelect(t, "ca")
	if resp.StatusCode != http.StatusConflict || !strings.Contains(body, "already in progress") {
		t.Errorf("concurrent form swap status = %d, want 409 with a visible message", resp.StatusCode)
	}
	// The page is rendered at /select; its auto-refresh must go back to /
	// (a bare refresh would re-request GET /select and get 405).
	if !strings.Contains(body, `<meta http-equiv="refresh" content="3; url=/">`) {
		t.Errorf("409 page refresh does not target /: %s", body)
	}

	close(block)
	if r := <-first; r.code != http.StatusOK {
		t.Fatalf("first swap status = %d (%s), want 200", r.code, r.body)
	}
	if n := len(h.fake.Puts()); n != 1 {
		t.Errorf("gluetun got %d PUTs, want only the first swap's", n)
	}
}

func TestUnknownIDRejected(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	for _, id := range []string{"zz", "NL", "../nl", `nl","countries":["x`} {
		t.Run("api "+id, func(t *testing.T) {
			resp, body := h.putLocation(t, id)
			if resp.StatusCode != http.StatusNotFound {
				t.Errorf("status = %d, want 404 (%s)", resp.StatusCode, body)
			}
		})
	}
	t.Run("form", func(t *testing.T) {
		resp, body := h.postSelect(t, "zz")
		if resp.StatusCode != http.StatusNotFound || !strings.Contains(body, "Unknown location") {
			t.Errorf("status = %d, want 404 with a message", resp.StatusCode)
		}
	})
	if n := len(h.fake.Puts()); n != 0 {
		t.Errorf("unknown ids sent %d PUTs to gluetun, want 0", n)
	}
}

func TestFormSwapRedirects(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	resp, _ := h.postSelect(t, "jp")
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/" {
		t.Fatalf("status = %d location %q, want 303 to /", resp.StatusCode, resp.Header.Get("Location"))
	}
	waitFor(t, "the background swap", func() bool {
		st := h.svc.Status(t.Context(), "")
		return st.LastSwap != nil && !st.Swapping
	})
	if st := h.svc.Status(t.Context(), ""); st.LastSwap.Result != "success" || st.LastSwap.By != testUser {
		t.Errorf("last swap = %+v, want success by %s", st.LastSwap, testUser)
	}
}
