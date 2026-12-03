package app

import (
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/jedwards1230/exitswitch/internal/gluetun/gluetuntest"
	"github.com/jedwards1230/exitswitch/internal/state"
)

var (
	stopBody    = `{"status":"stopped"}`
	runningBody = `{"status":"running"}`
)

// reconnects returns n stop+start pairs, the status PUTs of n reconnects.
func reconnects(n int) []string {
	var out []string
	for range n {
		out = append(out, stopBody, runningBody)
	}
	return out
}

func withRetries(n string) func(u, st string) string {
	return func(u, st string) string {
		return testConfig(u, st, "[]") + "swap:\n  mismatchRetries: " + n + "\n"
	}
}

func decodeStatus(t *testing.T, body string) StatusView {
	t.Helper()
	var st StatusView
	if err := json.Unmarshal([]byte(body), &st); err != nil {
		t.Fatalf("decoding status %s: %v", body, err)
	}
	return st
}

func TestMismatchRetryThenMatch(t *testing.T) {
	h := newHarness(t, harnessOpts{setup: func(f *gluetuntest.Fake) {
		// The first server exits in Norway; the next one in Japan.
		f.Update(func(s *fakeState) { s.ExitCountries, s.EmptyPolls = []string{"Norway"}, 1 })
	}})
	resp, body := h.putLocation(t, "jp")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", resp.StatusCode, body)
	}
	st := decodeStatus(t, body)
	if st.Country != "Japan" || st.ExitCountryMismatch || st.Retry != nil {
		t.Errorf("after retry: country %q mismatch %v retry %+v, want Japan, no mismatch, no retry", st.Country, st.ExitCountryMismatch, st.Retry)
	}
	if got := h.fake.StatusPuts(); !reflect.DeepEqual(got, reconnects(1)) {
		t.Errorf("status PUTs = %v, want one stop+start", got)
	}
	if n := len(h.fake.Puts()); n != 1 {
		t.Errorf("settings PUTs = %d, want 1 (a reconnect must not re-send settings)", n)
	}
	if v := h.metricValue(t, "exitswitch_swap_mismatch_retries_total"); v != 1 {
		t.Errorf("mismatch retries = %v, want 1", v)
	}
	if v := h.metricValue(t, "exitswitch_swaps_total", "result", "success"); v != 1 {
		t.Errorf("swaps_total{success} = %v, want 1", v)
	}
	logs := h.logs.String()
	if !strings.Contains(logs, `"msg":"exit country is not one of the location's countries; reconnecting for another server"`) ||
		!strings.Contains(logs, `"exitCountry":"Norway"`) {
		t.Error("expected an info log per retry naming the exit country")
	}
	if strings.Contains(logs, "exit country differs") {
		t.Error("no mismatch warning expected once a retry matched")
	}
}

func TestMismatchRetriesExhausted(t *testing.T) {
	h := newHarness(t, harnessOpts{yaml: withRetries("2"), setup: func(f *gluetuntest.Fake) {
		f.Update(func(s *fakeState) { s.ExitCountry = "Norway" })
	}})
	resp, body := h.putLocation(t, "jp")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200: exhausting retries only warns (%s)", resp.StatusCode, body)
	}
	if st := decodeStatus(t, body); !st.ExitCountryMismatch || st.LastSwap.Result != "success" || st.Retry != nil {
		t.Errorf("status = %+v, want exitCountryMismatch, result success, no retry", st)
	}
	if got := h.fake.StatusPuts(); !reflect.DeepEqual(got, reconnects(2)) {
		t.Errorf("status PUTs = %v, want two stop+start pairs", got)
	}
	if v := h.metricValue(t, "exitswitch_swap_mismatch_retries_total"); v != 2 {
		t.Errorf("mismatch retries = %v, want 2", v)
	}
	if !strings.Contains(h.logs.String(), `"level":"WARN","msg":"exit country differs`) {
		t.Error("expected the mismatch warning after the last retry")
	}
}

func TestMismatchRetriesDisabled(t *testing.T) {
	h := newHarness(t, harnessOpts{yaml: withRetries("0"), setup: func(f *gluetuntest.Fake) {
		f.Update(func(s *fakeState) { s.ExitCountry = "Norway" })
	}})
	resp, body := h.putLocation(t, "jp")
	if resp.StatusCode != http.StatusOK || !decodeStatus(t, body).ExitCountryMismatch {
		t.Fatalf("status = %d %s, want 200 with exitCountryMismatch", resp.StatusCode, body)
	}
	if got := h.fake.StatusPuts(); len(got) != 0 {
		t.Errorf("status PUTs = %v, want none with mismatchRetries 0", got)
	}
	if v := h.metricValue(t, "exitswitch_swap_mismatch_retries_total"); v != 0 {
		t.Errorf("mismatch retries = %v, want 0", v)
	}
}

func TestMismatchRetryFailureEndsSwap(t *testing.T) {
	h := newHarness(t, harnessOpts{setup: func(f *gluetuntest.Fake) {
		f.Update(func(s *fakeState) { s.ExitCountry, s.StatusPutStatus = "Norway", http.StatusInternalServerError })
	}})
	resp, body := h.putLocation(t, "jp")
	if resp.StatusCode != http.StatusBadGateway || !strings.Contains(body, "reconnecting") {
		t.Fatalf("status = %d %s, want 502 from the failed reconnect", resp.StatusCode, body)
	}
	if v := h.metricValue(t, "exitswitch_swaps_total", "result", "gluetun_error"); v != 1 {
		t.Errorf("swaps_total{gluetun_error} = %v, want 1", v)
	}
	// The settings PUT was accepted, so the choice stays persisted.
	if id, _ := state.Load(h.stateFile); id != "jp" {
		t.Errorf("state id = %q, want jp", id)
	}
}

func TestConcurrentSwapDuringMismatchRetry(t *testing.T) {
	block := make(chan struct{})
	h := newHarness(t, harnessOpts{setup: func(f *gluetuntest.Fake) {
		f.Update(func(s *fakeState) { s.ExitCountries, s.StatusPutBlock = []string{"Norway"}, block })
	}})
	first := make(chan int, 1)
	req := h.request(t, http.MethodPut, "/api/v1/location", `{"id":"jp"}`)
	req.Header.Set("Content-Type", "application/json")
	go func() {
		resp, err := h.client.Do(req)
		if err != nil {
			first <- 0
			return
		}
		_ = resp.Body.Close()
		first <- resp.StatusCode
	}()
	<-h.fake.StatusPutStarted // the reconnect's stop is blocked inside gluetun

	_, body := h.do(t, h.request(t, http.MethodGet, "/api/v1/status", ""))
	if !strings.Contains(body, `"retry":{"attempt":2,"max":3,"country":"Norway"}`) || !strings.Contains(body, `"swapping":true`) {
		t.Errorf("status during the retry = %s", body)
	}
	_, page := h.do(t, h.request(t, http.MethodGet, "/", ""))
	if !strings.Contains(page, "Exit landed in Norway, reconnecting for another server (attempt 2 of 3)") ||
		!strings.Contains(page, `http-equiv="refresh"`) {
		t.Error("page does not show the retry progress with auto-refresh")
	}
	if resp, body := h.putLocation(t, "ca"); resp.StatusCode != http.StatusConflict {
		t.Errorf("swap during a retry = %d %s, want 409", resp.StatusCode, body)
	}

	close(block)
	if code := <-first; code != http.StatusOK {
		t.Fatalf("first swap = %d, want 200", code)
	}
	if st := h.svc.Status(t.Context(), ""); st.Country != "Japan" || st.Retry != nil {
		t.Errorf("after the retry: country %q retry %+v", st.Country, st.Retry)
	}
}

func TestMismatchRetriesHotReload(t *testing.T) {
	h := newHarness(t, harnessOpts{setup: func(f *gluetuntest.Fake) {
		f.Update(func(s *fakeState) { s.ExitCountry = "Norway" })
	}})
	if resp, _ := h.putLocation(t, "jp"); resp.StatusCode != http.StatusOK {
		t.Fatal("first swap failed")
	}
	if n := len(h.fake.StatusPuts()); n != 4 {
		t.Fatalf("status PUTs with the default (2 retries) = %d, want 4", n)
	}

	writeFile(t, h.cfgPath, withRetries("0")(h.fake.URL(), h.stateFile))
	if !h.svc.reloadOnce() {
		t.Fatal("reload of swap.mismatchRetries was not applied")
	}
	if resp, _ := h.putLocation(t, "ca"); resp.StatusCode != http.StatusOK {
		t.Fatal("second swap failed")
	}
	if n := len(h.fake.StatusPuts()); n != 4 {
		t.Errorf("status PUTs after reloading mismatchRetries: 0 = %d, want still 4", n)
	}

	writeFile(t, h.cfgPath, withRetries("1")(h.fake.URL(), h.stateFile))
	if !h.svc.reloadOnce() {
		t.Fatal("second reload was not applied")
	}
	if resp, _ := h.putLocation(t, "nl"); resp.StatusCode != http.StatusOK {
		t.Fatal("third swap failed")
	}
	if n := len(h.fake.StatusPuts()); n != 6 {
		t.Errorf("status PUTs after reloading mismatchRetries: 1 = %d, want 6", n)
	}
}

func TestShutdownDuringMismatchRetry(t *testing.T) {
	block := make(chan struct{})
	h := newHarness(t, harnessOpts{setup: func(f *gluetuntest.Fake) {
		f.Update(func(s *fakeState) { s.ExitCountry, s.StatusPutBlock = "Norway", block })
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
		first <- result{resp.StatusCode, string(b)}
	}()
	<-h.fake.StatusPutStarted

	h.svc.Close()
	r := <-first
	if r.code != http.StatusServiceUnavailable || !strings.Contains(r.body, "canceled") {
		t.Errorf("swap canceled mid-retry = %d %s, want 503 canceled", r.code, r.body)
	}
	if v := h.metricValue(t, "exitswitch_swaps_total", "result", "canceled"); v != 1 {
		t.Errorf("swaps_total{canceled} = %v, want 1", v)
	}
	if v := h.metricValue(t, "exitswitch_swap_mismatch_retries_total"); v != 1 {
		t.Errorf("mismatch retries = %v, want 1", v)
	}
	if id, _ := state.Load(h.stateFile); id != "jp" {
		t.Errorf("state id = %q, want jp (persisted when gluetun accepted the settings)", id)
	}
}
