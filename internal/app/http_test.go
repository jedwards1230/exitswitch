package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"
)

func TestAuthIdentityHeader(t *testing.T) {
	tests := []struct {
		name   string
		allow  string
		values []string // identity header values; nil = header absent
		want   int
	}{
		{name: "header missing", values: nil, want: http.StatusForbidden},
		{name: "header empty", values: []string{"  "}, want: http.StatusForbidden},
		{name: "header repeated", values: []string{"alice", "bob"}, want: http.StatusForbidden},
		{name: "empty allow list admits any login", values: []string{"bob"}, want: http.StatusOK},
		{name: "login not in allow list", allow: "[alice]", values: []string{"bob"}, want: http.StatusForbidden},
		{name: "login in allow list", allow: "[alice]", values: []string{"alice"}, want: http.StatusOK},
		{name: "allow list is case-insensitive", allow: "[Alice]", values: []string{"ALICE"}, want: http.StatusOK},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, harnessOpts{allow: tc.allow})
			for _, path := range []string{"/", "/api/v1/status", "/api/v1/locations"} {
				req := h.request(t, http.MethodGet, path, "")
				req.Header.Del("Tailscale-User-Login")
				for _, v := range tc.values {
					req.Header.Add("Tailscale-User-Login", v)
				}
				resp, body := h.do(t, req)
				if resp.StatusCode != tc.want {
					t.Errorf("GET %s = %d, want %d (%s)", path, resp.StatusCode, tc.want, body)
				}
			}
			// State-changing routes are guarded the same way, before any swap.
			req := h.request(t, http.MethodPut, "/api/v1/location", `{"id":"jp"}`)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Del("Tailscale-User-Login")
			for _, v := range tc.values {
				req.Header.Add("Tailscale-User-Login", v)
			}
			if resp, _ := h.do(t, req); tc.want == http.StatusForbidden && resp.StatusCode != http.StatusForbidden {
				t.Errorf("PUT /api/v1/location = %d, want 403", resp.StatusCode)
			}
			if tc.want == http.StatusForbidden && len(h.fake.Puts()) != 0 {
				t.Errorf("a forbidden request reached gluetun")
			}
		})
	}
}

func TestNoIdentityHeaderOnLoopback(t *testing.T) {
	h := newHarness(t, harnessOpts{yaml: func(u, st string) string {
		return strings.Replace(testConfig(u, st, "[]"), "  identityHeader: Tailscale-User-Login\n", "", 1)
	}})
	tests := []struct {
		host string
		want int
	}{
		{"127.0.0.1:8080", http.StatusOK},
		{"localhost:8080", http.StatusOK},
		{"[::1]:8080", http.StatusOK},
		{"localhost", http.StatusOK},
		{"127.0.0.1", http.StatusOK},
		// DNS rebinding: an attacker's name resolving to 127.0.0.1.
		{"rebind.attacker.example:8080", http.StatusForbidden},
		{"rebind.attacker.example", http.StatusForbidden},
		{"10.0.0.5:8080", http.StatusForbidden},
		{"localhost.attacker.example:8080", http.StatusForbidden},
	}
	for _, tc := range tests {
		for _, path := range []string{"/", "/api/v1/status"} {
			req := h.request(t, http.MethodGet, path, "")
			req.Header.Del("Tailscale-User-Login")
			req.Host = tc.host
			resp, body := h.do(t, req)
			if resp.StatusCode != tc.want {
				t.Errorf("Host %s GET %s = %d, want %d", tc.host, path, resp.StatusCode, tc.want)
			}
			if path == "/api/v1/status" && tc.want == http.StatusOK && !strings.Contains(body, `"user":""`) {
				t.Errorf("status body %s, want an empty user", body)
			}
		}
	}
	req := h.request(t, http.MethodPut, "/api/v1/location", `{"id":"jp"}`)
	req.Header.Set("Content-Type", "application/json")
	req.Host = "rebind.attacker.example:8080"
	if resp, _ := h.do(t, req); resp.StatusCode != http.StatusForbidden || len(h.fake.Puts()) != 0 {
		t.Errorf("rebinding swap = %d, want 403 and no PUT", resp.StatusCode)
	}
}

func TestFormSelectErrorPages(t *testing.T) {
	tests := []struct {
		name    string
		prepare func(t *testing.T, h *harness)
		body    string
		want    int
		message string
	}{
		{name: "unknown id", body: "id=zz", want: http.StatusNotFound, message: "Unknown location."},
		{name: "oversized form", body: "id=" + strings.Repeat("a", 8<<10), want: http.StatusBadRequest, message: "Could not read the form."},
		{name: "starting up", prepare: func(_ *testing.T, h *harness) {
			h.fake.Update(func(s *fakeState) { s.Down = true })
			h.svc.Start()
		}, body: "id=jp", want: http.StatusServiceUnavailable, message: "starting up and waiting for gluetun"},
		{name: "shutting down", prepare: func(_ *testing.T, h *harness) { h.svc.Close() },
			body: "id=jp", want: http.StatusServiceUnavailable, message: "shutting down"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, harnessOpts{})
			if tc.prepare != nil {
				tc.prepare(t, h)
			}
			req := h.request(t, http.MethodPost, "/select", tc.body)
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			resp, body := h.do(t, req)
			if resp.StatusCode != tc.want {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tc.want)
			}
			if !strings.Contains(body, `<div class="card msg" role="alert">`) || !strings.Contains(body, tc.message) {
				t.Errorf("error page lacks the visible message %q", tc.message)
			}
			if !strings.Contains(body, `<form method="post" action="/select">`) {
				t.Error("error page lacks the swap buttons")
			}
			if len(h.fake.Puts()) != 0 {
				t.Error("a rejected form reached gluetun")
			}
		})
	}
}

func TestCrossSiteRequestsRejected(t *testing.T) {
	tests := []struct {
		name    string
		headers map[string]string
		allowed bool
	}{
		{name: "no browser headers (CLI client)", allowed: true},
		{name: "Sec-Fetch-Site same-origin", headers: map[string]string{"Sec-Fetch-Site": "same-origin"}, allowed: true},
		{name: "Sec-Fetch-Site none", headers: map[string]string{"Sec-Fetch-Site": "none"}, allowed: true},
		{name: "Sec-Fetch-Site cross-site", headers: map[string]string{"Sec-Fetch-Site": "cross-site"}},
		{name: "Sec-Fetch-Site same-site", headers: map[string]string{"Sec-Fetch-Site": "same-site"}},
		{name: "Sec-Fetch-Site wins over a matching Origin", headers: map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "{self}"}},
		{name: "Origin matches Host", headers: map[string]string{"Origin": "{self}"}, allowed: true},
		{name: "Origin mismatch", headers: map[string]string{"Origin": "https://attacker.example"}},
		{name: "Origin null", headers: map[string]string{"Origin": "null"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, harnessOpts{})
			apply := func(req *http.Request) {
				for k, v := range tc.headers {
					req.Header.Set(k, strings.ReplaceAll(v, "{self}", h.srv.URL))
				}
			}

			form := h.request(t, http.MethodPost, "/select", "id=nl")
			form.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			apply(form)
			resp, _ := h.do(t, form)
			if tc.allowed && resp.StatusCode != http.StatusSeeOther {
				t.Errorf("POST /select = %d, want 303", resp.StatusCode)
			}
			if !tc.allowed && resp.StatusCode != http.StatusForbidden {
				t.Errorf("POST /select = %d, want 403", resp.StatusCode)
			}
			if tc.allowed {
				h.waitIdle(t)
			}

			api := h.request(t, http.MethodPut, "/api/v1/location", `{"id":"nl"}`)
			api.Header.Set("Content-Type", "application/json")
			apply(api)
			resp, body := h.do(t, api)
			if tc.allowed && resp.StatusCode != http.StatusOK {
				t.Errorf("PUT /api/v1/location = %d, want 200 (%s)", resp.StatusCode, body)
			}
			if !tc.allowed {
				if resp.StatusCode != http.StatusForbidden {
					t.Errorf("PUT /api/v1/location = %d, want 403", resp.StatusCode)
				}
				if n := len(h.fake.Puts()); n != 0 {
					t.Errorf("cross-site requests sent %d PUTs to gluetun", n)
				}
			}
		})
	}
}

func TestPutLocationRequestValidation(t *testing.T) {
	tests := []struct {
		name        string
		contentType string
		body        string
		want        int
	}{
		{name: "missing content type", body: `{"id":"nl"}`, want: http.StatusUnsupportedMediaType},
		{name: "form content type", contentType: "application/x-www-form-urlencoded", body: `{"id":"nl"}`, want: http.StatusUnsupportedMediaType},
		{name: "text/plain", contentType: "text/plain", body: `{"id":"nl"}`, want: http.StatusUnsupportedMediaType},
		{name: "json with charset", contentType: "application/json; charset=utf-8", body: `{"id":"nl"}`, want: http.StatusOK},
		{name: "malformed JSON", contentType: "application/json", body: `{"id":`, want: http.StatusBadRequest},
		{name: "unknown field", contentType: "application/json", body: `{"id":"nl","countries":["Japan"]}`, want: http.StatusBadRequest},
		{name: "trailing data", contentType: "application/json", body: `{"id":"nl"}{"id":"jp"}`, want: http.StatusBadRequest},
		{name: "missing id", contentType: "application/json", body: `{}`, want: http.StatusBadRequest},
		{name: "oversized body", contentType: "application/json", body: `{"id":"` + strings.Repeat("a", 8<<10) + `"}`, want: http.StatusBadRequest},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, harnessOpts{})
			req := h.request(t, http.MethodPut, "/api/v1/location", tc.body)
			if tc.contentType != "" {
				req.Header.Set("Content-Type", tc.contentType)
			}
			resp, body := h.do(t, req)
			if resp.StatusCode != tc.want {
				t.Fatalf("status = %d, want %d (%s)", resp.StatusCode, tc.want, body)
			}
			if resp.StatusCode != http.StatusOK {
				var e struct {
					Error string `json:"error"`
				}
				if err := json.Unmarshal([]byte(body), &e); err != nil || e.Error == "" {
					t.Errorf("error body %q is not {\"error\": ...}", body)
				}
				if n := len(h.fake.Puts()); n != 0 {
					t.Errorf("a rejected request sent %d PUTs to gluetun", n)
				}
			}
		})
	}
}

func TestRoutingAndMethods(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	tests := []struct {
		method, path string
		want         int
	}{
		{http.MethodGet, "/nope", http.StatusNotFound},
		{http.MethodGet, "/select", http.StatusMethodNotAllowed},
		{http.MethodDelete, "/api/v1/location", http.StatusMethodNotAllowed},
		{http.MethodPost, "/api/v1/status", http.StatusMethodNotAllowed},
		{http.MethodGet, "/metrics", http.StatusNotFound}, // ops-only
		{http.MethodGet, "/healthz", http.StatusNotFound}, // ops-only
	}
	for _, tc := range tests {
		resp, _ := h.do(t, h.request(t, tc.method, tc.path, ""))
		if resp.StatusCode != tc.want {
			t.Errorf("%s %s = %d, want %d", tc.method, tc.path, resp.StatusCode, tc.want)
		}
	}
}

func TestIndexPage(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	resp, body := h.do(t, h.request(t, http.MethodGet, "/", ""))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	for _, want := range []string{
		"Signed in as alice",
		`<form method="post" action="/select">`,
		`<input type="hidden" name="id" value="jp">`,
		">Netherlands</button>", ">Japan</button>", ">Canada</button>",
		"203.0.113.1", "running",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("page is missing %q", want)
		}
	}
	if strings.Contains(body, "<script") {
		t.Errorf("page must work without JavaScript")
	}
	for k, want := range map[string]string{
		"X-Content-Type-Options": "nosniff",
		"Referrer-Policy":        "no-referrer",
		"Content-Type":           "text/html; charset=utf-8",
	} {
		if got := resp.Header.Get(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	csp := resp.Header.Get("Content-Security-Policy")
	m := regexp.MustCompile(`style-src 'nonce-([^']+)'`).FindStringSubmatch(csp)
	if m == nil || !strings.Contains(csp, "frame-ancestors 'none'") || !strings.Contains(csp, "default-src 'none'") {
		t.Fatalf("CSP %q lacks a style nonce, default-src 'none' or frame-ancestors 'none'", csp)
	}
	if !strings.Contains(body, fmt.Sprintf(`<style nonce="%s">`, m[1])) {
		t.Errorf("inline style does not carry the CSP nonce")
	}
}

func TestIndexPageEscapesIdentity(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	req := h.request(t, http.MethodGet, "/", "")
	req.Header.Set("Tailscale-User-Login", `<img src=x>`)
	_, body := h.do(t, req)
	if strings.Contains(body, "<img") {
		t.Errorf("identity header value was not HTML-escaped")
	}
}

func TestStatusAndLocationsJSON(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	_, body := h.do(t, h.request(t, http.MethodGet, "/api/v1/locations", ""))
	want := `{"current":"","default":"nl","locations":[` +
		`{"id":"nl","label":"Netherlands","countries":["Netherlands"],"cities":[]},` +
		`{"id":"jp","label":"Japan","countries":["Japan"],"cities":["Tokyo"]},` +
		`{"id":"ca","label":"Canada","countries":["Canada"],"cities":[]}]}` + "\n"
	if body != want {
		t.Errorf("locations =\n%s\nwant\n%s", body, want)
	}

	_, body = h.do(t, h.request(t, http.MethodGet, "/api/v1/status", ""))
	var raw map[string]any
	if err := json.Unmarshal([]byte(body), &raw); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"user", "location", "swapping", "vpnStatus", "publicIp", "country", "city", "exitCountryMismatch", "lastSwap"} {
		if _, ok := raw[k]; !ok {
			t.Errorf("status is missing key %q: %s", k, body)
		}
	}
	if raw["location"] != nil || raw["lastSwap"] != nil || raw["vpnStatus"] != "running" || raw["user"] != testUser {
		t.Errorf("status = %s", body)
	}

	h.fake.Update(func(s *fakeState) { s.Down = true })
	_, body = h.do(t, h.request(t, http.MethodGet, "/api/v1/status", ""))
	if !strings.Contains(body, `"gluetunError":"gluetun GET`) {
		t.Errorf("status should report the gluetun error: %s", body)
	}
}
