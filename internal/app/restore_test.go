package app

import (
	"net/http"
	"strings"
	"testing"

	"github.com/jedwards1230/exitswitch/internal/gluetun/gluetuntest"
	"github.com/jedwards1230/exitswitch/internal/state"
)

func TestStateRestoreOnStartup(t *testing.T) {
	tests := []struct {
		name        string
		state       string // initial state file content ("" = no file)
		noStateFile bool   // config has stateFile: ""
		gluetun     func(*fakeState)
		wantPut     string // expected PUT body ("" = no PUT)
		wantCurrent string
	}{
		{
			name:        "persisted id is applied",
			state:       `{"id":"jp"}`,
			wantPut:     `{"provider":{"server_selection":{"countries":["Japan"],"cities":["Tokyo"]}}}`,
			wantCurrent: "jp",
		},
		{
			name:        "persisted id no longer configured falls back to default",
			state:       `{"id":"gone"}`,
			gluetun:     func(s *fakeState) { s.Countries, s.Cities = []string{"Canada"}, nil },
			wantPut:     `{"provider":{"server_selection":{"countries":["Netherlands"],"cities":[]}}}`,
			wantCurrent: "nl",
		},
		{
			name:        "no state file and gluetun already on default",
			wantCurrent: "nl",
		},
		{
			name:        "malformed state file falls back to default",
			state:       `not json`,
			wantCurrent: "nl",
		},
		{
			name:        "already matching (case-insensitive) sends no PUT",
			state:       `{"id":"jp"}`,
			gluetun:     func(s *fakeState) { s.Countries, s.Cities = []string{"japan"}, []string{"TOKYO"} },
			wantCurrent: "jp",
		},
		{
			name:        "city differs so the location is re-applied",
			state:       `{"id":"jp"}`,
			gluetun:     func(s *fakeState) { s.Countries, s.Cities = []string{"Japan"}, []string{"Osaka"} },
			wantPut:     `{"provider":{"server_selection":{"countries":["Japan"],"cities":["Tokyo"]}}}`,
			wantCurrent: "jp",
		},
		{
			name:        "settings not readable (401) applies the desired location anyway",
			state:       `{"id":"ca"}`,
			gluetun:     func(s *fakeState) { s.SettingsGetStatus = http.StatusUnauthorized },
			wantPut:     `{"provider":{"server_selection":{"countries":["Canada"],"cities":[]}}}`,
			wantCurrent: "ca",
		},
		{
			name:        "persistence disabled uses default",
			noStateFile: true,
			gluetun:     func(s *fakeState) { s.Countries = []string{"Japan"} },
			wantPut:     `{"provider":{"server_selection":{"countries":["Netherlands"],"cities":[]}}}`,
			wantCurrent: "nl",
		},
		{
			name:    "custom provider is never switched",
			state:   `{"id":"jp"}`,
			gluetun: func(s *fakeState) { s.Provider = "custom" },
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			o := harnessOpts{state: tc.state}
			if tc.gluetun != nil {
				o.setup = func(f *gluetuntest.Fake) { f.Update(tc.gluetun) }
			}
			if tc.noStateFile {
				o.yaml = func(u, _ string) string { return testConfig(u, "", "[]") }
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
			if got := h.svc.Locations().Current; got != tc.wantCurrent {
				t.Errorf("current = %q, want %q", got, tc.wantCurrent)
			}
			if tc.wantPut != "" && !tc.noStateFile {
				if id, _ := state.Load(h.stateFile); id != tc.wantCurrent {
					t.Errorf("state file id = %q, want %q", id, tc.wantCurrent)
				}
			}
			if strings.Contains(h.logs.String(), "fake-secret-private-key") {
				t.Fatal("gluetun settings body leaked into the logs")
			}
		})
	}
}

func TestRestoreWaitsForGluetunAndBlocksSwaps(t *testing.T) {
	h := newHarness(t, harnessOpts{state: `{"id":"jp"}`, setup: func(f *gluetuntest.Fake) {
		f.Update(func(s *fakeState) { s.Down = true })
	}})
	h.svc.Start()
	waitFor(t, "a few failed probes", func() bool {
		return strings.Count(h.logs.String(), `"msg":"waiting for gluetun"`) >= 2
	})

	resp, body := h.putLocation(t, "ca")
	if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(body, "starting up") || resp.Header.Get("Retry-After") == "" {
		t.Errorf("swap while waiting for gluetun = %d %q, want 503 starting up with Retry-After", resp.StatusCode, body)
	}
	if st := h.svc.Status(t.Context(), ""); st.Swapping {
		t.Error("status reports a swap in progress while the restore is only waiting for gluetun")
	}
	_, page := h.do(t, h.request(t, http.MethodGet, "/", ""))
	if strings.Contains(page, `http-equiv="refresh"`) {
		t.Error("the page auto-refreshes while no swap is running")
	}
	if code, _ := h.opsGet(t, "/readyz"); code != http.StatusServiceUnavailable {
		t.Errorf("readyz while gluetun is down = %d, want 503", code)
	}

	h.fake.Update(func(s *fakeState) { s.Down = false })
	h.waitRestored(t)
	if got := h.svc.Locations().Current; got != "jp" {
		t.Errorf("current after restore = %q, want jp", got)
	}
	if code, _ := h.opsGet(t, "/readyz"); code != http.StatusOK {
		t.Errorf("readyz after gluetun came up = %d, want 200", code)
	}
	if resp, _ := h.putLocation(t, "ca"); resp.StatusCode != http.StatusOK {
		t.Errorf("swap after the restore = %d, want 200", resp.StatusCode)
	}
}
