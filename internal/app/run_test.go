package app

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestOpsEndpoints(t *testing.T) {
	h := newHarness(t, harnessOpts{})

	if code, _ := h.opsGet(t, "/healthz"); code != http.StatusOK {
		t.Errorf("healthz = %d, want 200", code)
	}
	// No probe has succeeded yet.
	if code, _ := h.opsGet(t, "/readyz"); code != http.StatusServiceUnavailable {
		t.Errorf("readyz before any probe = %d, want 503", code)
	}

	h.fake.Update(func(s *fakeState) { s.Down = true })
	h.svc.probe(t.Context())
	if code, _ := h.opsGet(t, "/readyz"); code != http.StatusServiceUnavailable {
		t.Errorf("readyz with gluetun down = %d, want 503", code)
	}
	if v := h.metricValue(t, "exitswitch_gluetun_reachable"); v != 0 {
		t.Errorf("gluetun_reachable = %v, want 0", v)
	}

	h.fake.Update(func(s *fakeState) { s.Down = false })
	h.svc.probe(t.Context())
	if code, _ := h.opsGet(t, "/readyz"); code != http.StatusOK {
		t.Errorf("readyz with gluetun up = %d, want 200", code)
	}
	if v := h.metricValue(t, "exitswitch_gluetun_reachable"); v != 1 {
		t.Errorf("gluetun_reachable = %v, want 1", v)
	}

	code, body := h.opsGet(t, "/metrics")
	if code != http.StatusOK {
		t.Fatalf("metrics = %d", code)
	}
	for _, name := range []string{
		`exitswitch_current_location{location="nl"} 0`,
		`exitswitch_swaps_total{result="success"} 0`,
		`exitswitch_swaps_total{result="gluetun_error"} 0`,
		`exitswitch_swaps_total{result="timeout"} 0`,
		"exitswitch_config_reload_failures_total 0",
		"exitswitch_swap_mismatch_retries_total 0",
		"exitswitch_state_write_failures_total 0",
		"exitswitch_gluetun_reachable 1",
		`exitswitch_server_filter_fallbacks_total{reason="gluetun_settings"} 0`,
		`exitswitch_server_filter_fallbacks_total{reason="server_list"} 0`,
		`exitswitch_server_filter_fallbacks_total{reason="no_match"} 0`,
		"go_goroutines",
	} {
		if !strings.Contains(body, name) {
			t.Errorf("metrics output is missing %q", name)
		}
	}
	if code, _ := h.opsGet(t, "/api/v1/status"); code != http.StatusNotFound {
		t.Errorf("ops listener served the control API: %d", code)
	}
}

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

// TestRunHealthzBeforeGluetun starts the full service against an unreachable
// gluetun: healthz must answer, readyz must not be 200, and canceling the
// context shuts it down cleanly.
func TestRunHealthzBeforeGluetun(t *testing.T) {
	dir := t.TempDir()
	listen, ops := freeAddr(t), freeAddr(t)
	cfgPath := filepath.Join(dir, "config.yaml")
	writeFile(t, cfgPath, `listen: "`+listen+`"
opsListen: "`+ops+`"
gluetun:
  url: "http://`+freeAddr(t)+`"
stateFile: "`+filepath.Join(dir, "state.json")+`"
auth:
  identityHeader: Tailscale-User-Login
default: nl
locations:
  - id: nl
    countries: ["Netherlands"]
`)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Options{
			ConfigPath: cfgPath,
			Logger:     slog.New(slog.NewJSONHandler(io.Discard, nil)),
			Timings:    fastTimings,
		})
	}()

	client := &http.Client{Timeout: time.Second}
	get := func(url string) int {
		resp, err := client.Get(url)
		if err != nil {
			return 0
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	waitFor(t, "healthz", func() bool { return get("http://"+ops+"/healthz") == http.StatusOK })
	if code := get("http://" + ops + "/readyz"); code != http.StatusServiceUnavailable {
		t.Errorf("readyz with gluetun unreachable = %d, want 503", code)
	}
	if code := get("http://" + listen + "/api/v1/locations"); code != http.StatusForbidden {
		t.Errorf("control API without identity = %d, want 403", code)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Run returned %v after cancellation, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not shut down")
	}
}

func TestRunRefusesUnauthenticatedNonLoopbackListen(t *testing.T) {
	for _, listen := range []string{"0.0.0.0:0", ":0", "[::]:0", "10.0.0.1:0"} {
		t.Run(listen, func(t *testing.T) {
			cfgPath := filepath.Join(t.TempDir(), "config.yaml")
			writeFile(t, cfgPath, `listen: "`+listen+`"
default: nl
locations:
  - id: nl
    countries: ["Netherlands"]
`)
			err := Run(t.Context(), Options{ConfigPath: cfgPath, Logger: slog.New(slog.NewJSONHandler(io.Discard, nil))})
			if err == nil || !strings.Contains(err.Error(), "not a loopback address") {
				t.Fatalf("Run = %v, want a refusal to start", err)
			}
		})
	}
}
