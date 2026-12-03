package app

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const swedenLocation = `  - id: se
    label: Sweden
    countries: ["Sweden"]
`

func TestHotReloadValid(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	if h.svc.reloadOnce() {
		t.Fatal("reloadOnce applied a config whose content did not change")
	}

	next := testConfig(h.fake.URL(), h.stateFile, "[bob]") + swedenLocation
	next = strings.Replace(next, "default: nl", "default: se", 1)
	writeFile(t, h.cfgPath, next)
	if !h.svc.reloadOnce() {
		t.Fatal("reloadOnce did not apply a valid new config")
	}

	locs := h.svc.Locations()
	if locs.Default != "se" || len(locs.Locations) != 4 || locs.Locations[3].ID != "se" {
		t.Errorf("locations after reload = %+v", locs)
	}
	if v := h.metricValue(t, "exitswitch_current_location", "location", "se"); v != 0 {
		t.Errorf("current_location{se} = %v, want a 0 series for the new location", v)
	}

	// The allow list changed from [] to [bob]: alice is now refused.
	resp, _ := h.do(t, h.request(t, http.MethodGet, "/api/v1/status", ""))
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("alice after reload = %d, want 403", resp.StatusCode)
	}
	req := h.request(t, http.MethodPut, "/api/v1/location", `{"id":"se"}`)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Tailscale-User-Login", "bob")
	if resp, body := h.do(t, req); resp.StatusCode != http.StatusOK {
		t.Errorf("bob swapping to the reloaded location = %d, want 200 (%s)", resp.StatusCode, body)
	}
	if v := h.metricValue(t, "exitswitch_config_reload_failures_total"); v != 0 {
		t.Errorf("reload failures = %v, want 0", v)
	}
}

func TestHotReloadInvalidKeepsOldConfig(t *testing.T) {
	tests := []struct {
		name    string
		content func(h *harness) string
	}{
		{name: "default not in locations", content: func(h *harness) string {
			return strings.Replace(testConfig(h.fake.URL(), h.stateFile, "[]"), "default: nl", "default: zz", 1)
		}},
		{name: "duplicate id", content: func(h *harness) string {
			return testConfig(h.fake.URL(), h.stateFile, "[]") + "  - id: nl\n    countries: [\"Sweden\"]\n"
		}},
		{name: "location without countries", content: func(h *harness) string {
			return testConfig(h.fake.URL(), h.stateFile, "[]") + "  - id: se\n    label: Sweden\n"
		}},
		{name: "unknown key", content: func(h *harness) string {
			return testConfig(h.fake.URL(), h.stateFile, "[]") + "typo: true\n"
		}},
		{name: "not YAML", content: func(*harness) string { return "{{{" }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, harnessOpts{})
			before := h.svc.Config()
			writeFile(t, h.cfgPath, tc.content(h))
			if h.svc.reloadOnce() {
				t.Fatal("reloadOnce applied an invalid config")
			}
			if h.svc.Config() != before {
				t.Error("the running config changed after an invalid reload")
			}
			if v := h.metricValue(t, "exitswitch_config_reload_failures_total"); v != 1 {
				t.Errorf("reload failures = %v, want 1", v)
			}
			// The same broken content is not counted again on the next poll.
			h.svc.reloadOnce()
			if v := h.metricValue(t, "exitswitch_config_reload_failures_total"); v != 1 {
				t.Errorf("reload failures after a repeat poll = %v, want 1", v)
			}
			if !strings.Contains(h.logs.String(), `"msg":"config reload failed; keeping the running config"`) {
				t.Error("expected an error log for the rejected reload")
			}
			if resp, _ := h.putLocation(t, "jp"); resp.StatusCode != http.StatusOK {
				t.Errorf("swaps still work with the old config: got %d", resp.StatusCode)
			}
		})
	}
}

func TestHotReloadMissingFile(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	if err := os.Remove(h.cfgPath); err != nil {
		t.Fatal(err)
	}
	h.svc.reloadOnce()
	h.svc.reloadOnce()
	if v := h.metricValue(t, "exitswitch_config_reload_failures_total"); v != 1 {
		t.Errorf("reload failures = %v, want 1 for one run of read errors", v)
	}
	if len(h.svc.Config().Locations) != 3 {
		t.Error("running config lost after the file disappeared")
	}
}

func TestHotReloadRestartRequiredFieldsNotApplied(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	before := *h.svc.Config()
	next := `listen: "127.0.0.1:9999"
opsListen: "127.0.0.1:9998"
gluetun:
  url: "http://127.0.0.1:1"
stateFile: "` + filepath.Join(h.dir, "other.json") + `"
auth:
  identityHeader: X-Other-User
  allow: [alice]
default: jp
locations:
  - id: nl
    label: Netherlands
    countries: ["Netherlands"]
  - id: jp
    label: Japan
    countries: ["Japan"]
`
	writeFile(t, h.cfgPath, next)
	if !h.svc.reloadOnce() {
		t.Fatal("reload with restart-only changes should still apply the reloadable fields")
	}
	got := h.svc.Config()
	if got.Listen != before.Listen || got.OpsListen != before.OpsListen || got.Gluetun.URL != before.Gluetun.URL ||
		got.StateFile != before.StateFile || got.Auth.IdentityHeader != before.Auth.IdentityHeader {
		t.Errorf("restart-only fields changed at runtime: %+v", got)
	}
	if got.Default != "jp" || len(got.Locations) != 2 || len(got.Auth.Allow) != 1 {
		t.Errorf("reloadable fields not applied: %+v", got)
	}
	logs := h.logs.String()
	for _, field := range []string{"listen", "opsListen", "gluetun.url", "stateFile", "auth.identityHeader"} {
		if !strings.Contains(logs, `restart required to apply it, keeping the running value","field":"`+field+`"`) {
			t.Errorf("no restart-required log for %s", field)
		}
	}
	// The running identity header is still the one enforced.
	if resp, _ := h.do(t, h.request(t, http.MethodGet, "/api/v1/status", "")); resp.StatusCode != http.StatusOK {
		t.Errorf("request with the original identity header = %d, want 200", resp.StatusCode)
	}
}

// TestHotReloadConfigMapSymlinkSwap mimics a Kubernetes ConfigMap volume:
// config.yaml -> ..data/config.yaml, and an update atomically repoints ..data.
func TestHotReloadConfigMapSymlinkSwap(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	mount := filepath.Join(h.dir, "mount")
	v1, v2 := filepath.Join(mount, "..v1"), filepath.Join(mount, "..v2")
	for _, d := range []string{v1, v2} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	original, err := os.ReadFile(h.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(v1, "config.yaml"), string(original))
	writeFile(t, filepath.Join(v2, "config.yaml"), string(original)+swedenLocation)
	must(t, os.Symlink("..v1", filepath.Join(mount, "..data")))
	must(t, os.Symlink(filepath.Join("..data", "config.yaml"), filepath.Join(mount, "config.yaml")))
	h.svc.configPath = filepath.Join(mount, "config.yaml")

	if h.svc.reloadOnce() {
		t.Fatal("identical content behind the symlink must not count as a change")
	}
	must(t, os.Symlink("..v2", filepath.Join(mount, "..data_tmp")))
	must(t, os.Rename(filepath.Join(mount, "..data_tmp"), filepath.Join(mount, "..data")))
	if !h.svc.reloadOnce() {
		t.Fatal("symlink swap was not detected")
	}
	if _, ok := h.svc.Config().Location("se"); !ok {
		t.Error("location from the swapped ConfigMap content is missing")
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
