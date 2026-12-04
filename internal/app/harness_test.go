package app

import (
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jedwards1230/exitswitch/internal/config"
	"github.com/jedwards1230/exitswitch/internal/gluetun"
	"github.com/jedwards1230/exitswitch/internal/gluetun/gluetuntest"
	"github.com/jedwards1230/exitswitch/internal/metrics"
)

const testUser = "alice"

type fakeState = gluetuntest.State

// testConfig renders a config for the harness. allow is a YAML flow list.
func testConfig(gluetunURL, stateFile, allow string) string {
	return fmt.Sprintf(`listen: "127.0.0.1:8080"
gluetun:
  url: %q
stateFile: %q
auth:
  identityHeader: Tailscale-User-Login
  allow: %s
default: nl
locations:
  - id: nl
    label: Netherlands
    countries: ["Netherlands"]
  - id: jp
    label: Japan
    countries: ["Japan"]
    cities: ["Tokyo"]
  - id: ca
    label: Canada
    countries: ["Canada"]
`, gluetunURL, stateFile, allow)
}

var fastTimings = Timings{
	SwapTimeout:    2 * time.Second,
	PollInterval:   5 * time.Millisecond,
	ProbeInterval:  20 * time.Millisecond,
	ReloadInterval: time.Hour, // tests call reloadOnce directly
	BackoffMin:     5 * time.Millisecond,
	BackoffMax:     20 * time.Millisecond,
	StatusTimeout:  time.Second,
}

type harness struct {
	fake      *gluetuntest.Fake
	svc       *Service
	metrics   *metrics.Metrics
	srv       *httptest.Server
	ops       *httptest.Server
	client    *http.Client
	dir       string
	cfgPath   string
	stateFile string
	logs      *syncBuffer
}

type harnessOpts struct {
	apiKey string
	allow  string                                // YAML flow list, default []
	yaml   func(gluetunURL, state string) string // overrides the config text
	setup  func(*gluetuntest.Fake)
	state  string // initial state file content, if non-empty
	// putTimeout overrides the gluetun client's PUT timeout (default 2s).
	putTimeout time.Duration
	// serverList, when non-empty, is written to <dir>/gluetun/servers.json
	// and set as gluetun.serversFile. serverListMissing sets the key to a
	// path that does not exist instead.
	serverList        string
	serverListMissing bool
	// swapYAML, when non-empty, is a YAML "swap:" block appended to the config.
	swapYAML string
}

func newHarness(t *testing.T, o harnessOpts) *harness {
	t.Helper()
	h := &harness{fake: gluetuntest.New(), dir: t.TempDir(), logs: &syncBuffer{}}
	if o.setup != nil {
		o.setup(h.fake)
	}
	h.stateFile = filepath.Join(h.dir, "state", "state.json")
	if err := os.MkdirAll(filepath.Dir(h.stateFile), 0o750); err != nil {
		t.Fatal(err)
	}
	if o.state != "" {
		writeFile(t, h.stateFile, o.state)
	}
	allow := o.allow
	if allow == "" {
		allow = "[]"
	}
	text := testConfig(h.fake.URL(), h.stateFile, allow)
	if o.yaml != nil {
		text = o.yaml(h.fake.URL(), h.stateFile)
	}
	if o.serverList != "" || o.serverListMissing {
		path := filepath.Join(h.dir, "gluetun", "servers.json")
		if o.serverList != "" {
			if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
				t.Fatal(err)
			}
			writeFile(t, path, o.serverList)
		}
		text = strings.Replace(text, "\nstateFile:", fmt.Sprintf("\n  serversFile: %q\nstateFile:", path), 1)
	}
	text += o.swapYAML
	h.cfgPath = filepath.Join(h.dir, "config.yaml")
	writeFile(t, h.cfgPath, text)
	cfg, sum, err := config.LoadFile(h.cfgPath)
	if err != nil {
		t.Fatalf("loading test config: %v", err)
	}
	log := slog.New(slog.NewJSONHandler(h.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	h.metrics = metrics.New()
	putTimeout := o.putTimeout
	if putTimeout == 0 {
		putTimeout = 2 * time.Second
	}
	gl := gluetun.New(cfg.Gluetun.URL, o.apiKey, gluetun.WithTimeouts(time.Second, putTimeout))
	h.svc = NewService(cfg, h.cfgPath, sum, gl, h.metrics, log, fastTimings)
	h.srv = httptest.NewServer(h.svc.Handler())
	h.ops = httptest.NewServer(h.svc.OpsHandler())
	h.client = &http.Client{
		Timeout:       10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	t.Cleanup(func() {
		h.srv.Close()
		h.ops.Close()
		h.svc.Close()
		h.fake.Close()
		if t.Failed() {
			t.Logf("service logs:\n%s", h.logs.String())
		}
	})
	return h
}

// request builds a request to the UI/API server carrying the test identity.
func (h *harness) request(t *testing.T, method, path, body string) *http.Request {
	t.Helper()
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, h.srv.URL+path, r)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Tailscale-User-Login", testUser)
	return req
}

// response is the part of an *http.Response the tests inspect; do has
// already read and closed the body.
type response struct {
	StatusCode int
	Header     http.Header
}

func (h *harness) do(t *testing.T, req *http.Request) (*response, string) {
	t.Helper()
	resp, err := h.client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", req.Method, req.URL.Path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return &response{StatusCode: resp.StatusCode, Header: resp.Header}, string(b)
}

// putLocation calls PUT /api/v1/location as the test user.
func (h *harness) putLocation(t *testing.T, id string) (*response, string) {
	t.Helper()
	req := h.request(t, http.MethodPut, "/api/v1/location", fmt.Sprintf(`{"id":%q}`, id))
	req.Header.Set("Content-Type", "application/json")
	return h.do(t, req)
}

// postSelect submits the swap form as the test user.
func (h *harness) postSelect(t *testing.T, id string) (*response, string) {
	t.Helper()
	req := h.request(t, http.MethodPost, "/select", "id="+id)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return h.do(t, req)
}

func (h *harness) opsGet(t *testing.T, path string) (int, string) {
	t.Helper()
	resp, err := h.client.Get(h.ops.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// waitRestored waits for the startup restore started by svc.Start.
func (h *harness) waitRestored(t *testing.T) {
	t.Helper()
	select {
	case <-h.svc.restored:
	case <-time.After(5 * time.Second):
		t.Fatal("startup restore did not finish")
	}
}

// waitIdle waits until a swap has been recorded and the swap lock is free.
func (h *harness) waitIdle(t *testing.T) {
	t.Helper()
	waitFor(t, "the swap to finish", func() bool {
		if h.svc.Status(t.Context(), "").LastSwap == nil || !h.svc.swapMu.TryLock() {
			return false
		}
		h.svc.swapMu.Unlock()
		return true
	})
}

// waitFor polls cond until it holds or the deadline passes.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// metricValue reads a gauge or counter from the registry; labels are
// name/value pairs. It returns -1 when the series does not exist.
func (h *harness) metricValue(t *testing.T, name string, labels ...string) float64 {
	t.Helper()
	families, err := h.metrics.Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() != name {
			continue
		}
		for _, m := range f.GetMetric() {
			have := map[string]string{}
			for _, lp := range m.GetLabel() {
				have[lp.GetName()] = lp.GetValue()
			}
			match := true
			for i := 0; i+1 < len(labels); i += 2 {
				if have[labels[i]] != labels[i+1] {
					match = false
				}
			}
			if match {
				if m.GetCounter() != nil {
					return m.GetCounter().GetValue()
				}
				return m.GetGauge().GetValue()
			}
		}
	}
	return -1
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
