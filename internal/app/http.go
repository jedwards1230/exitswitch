package app

import (
	"context"
	"crypto/rand"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/jedwards1230/exitswitch/internal/config"
)

//go:embed templates/*.html
var templateFS embed.FS

var pageTemplate = template.Must(template.ParseFS(templateFS, "templates/index.html"))

const maxRequestBody = 4 << 10

type ctxKey int

const userKey ctxKey = iota

func userFrom(ctx context.Context) string {
	u, _ := ctx.Value(userKey).(string)
	return u
}

// Handler returns the UI + JSON API handler served on the listen address.
func (s *Service) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.handleIndex)
	mux.HandleFunc("POST /select", s.handleSelect)
	mux.HandleFunc("GET /api/v1/status", s.handleStatus)
	mux.HandleFunc("GET /api/v1/locations", s.handleLocations)
	mux.HandleFunc("PUT /api/v1/location", s.handlePutLocation)
	return securityHeaders(s.authenticate(mux))
}

// OpsHandler returns the handler for the ops listener: /healthz, /readyz and
// /metrics only.
func (s *Service) OpsHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeText(w, http.StatusOK, "ok")
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		if s.Ready() {
			writeText(w, http.StatusOK, "ready")
			return
		}
		writeText(w, http.StatusServiceUnavailable, "not ready: gluetun unreachable")
	})
	mux.Handle("GET /metrics", s.metrics.Handler())
	return mux
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Cache-Control", "no-store")
		h.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		next.ServeHTTP(w, r)
	})
}

// authenticate enforces auth.identityHeader and auth.allow (see CONTRACT.md).
func (s *Service) authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cfg := s.cfg.Load()
		header := cfg.Auth.IdentityHeader
		if header == "" {
			// No identity header means a loopback-only listen. Also require a
			// loopback Host so a DNS-rebinding page cannot reach the API
			// through the victim's browser.
			if !config.HostIsLoopback(r.Host) {
				s.log.Warn("request rejected: non-loopback Host without an identity header", "path", r.URL.Path)
				s.forbidden(w, r, "host not allowed")
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		values := r.Header.Values(header)
		if len(values) != 1 || strings.TrimSpace(values[0]) == "" {
			s.log.Warn("request rejected: missing or ambiguous identity header", "path", r.URL.Path, "header", header)
			s.forbidden(w, r, "missing identity")
			return
		}
		login := strings.TrimSpace(values[0])
		if !cfg.Allowed(login) {
			s.log.Warn("request rejected: login not in auth.allow", "path", r.URL.Path, "user", login)
			s.forbidden(w, r, "login not allowed")
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), userKey, login)))
	})
}

func (s *Service) forbidden(w http.ResponseWriter, r *http.Request, msg string) {
	if strings.HasPrefix(r.URL.Path, "/api/") {
		writeJSONError(w, http.StatusForbidden, msg)
		return
	}
	writeText(w, http.StatusForbidden, "forbidden: "+msg)
}

var (
	errCrossSite   = errors.New("cross-site request rejected (Sec-Fetch-Site)")
	errCrossOrigin = errors.New("cross-origin request rejected (Origin does not match Host)")
)

// checkSameOrigin rejects cross-site state-changing requests. Sec-Fetch-Site,
// when present, must be same-origin or none. Otherwise Origin, when present,
// must name the request's Host. Requests with neither header (non-browser
// clients) pass.
func checkSameOrigin(r *http.Request) error {
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" {
		if site == "same-origin" || site == "none" {
			return nil
		}
		return errCrossSite
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return nil
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" || !strings.EqualFold(u.Host, r.Host) {
		return errCrossOrigin
	}
	return nil
}

func (s *Service) handleIndex(w http.ResponseWriter, r *http.Request) {
	s.renderPage(w, r, http.StatusOK, "")
}

func (s *Service) handleSelect(w http.ResponseWriter, r *http.Request) {
	if err := checkSameOrigin(r); err != nil {
		writeText(w, http.StatusForbidden, err.Error())
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBody)
	if err := r.ParseForm(); err != nil {
		s.renderPage(w, r, http.StatusBadRequest, "Could not read the form.")
		return
	}
	id := r.PostForm.Get("id")
	user := userFrom(r.Context())
	if _, err := s.StartSwap(id, user); err != nil {
		switch {
		case errors.Is(err, ErrUnknownLocation):
			s.renderPage(w, r, http.StatusNotFound, "Unknown location.")
		case errors.Is(err, ErrSwapInProgress):
			s.renderPage(w, r, http.StatusConflict, "A swap is already in progress. Try again when it finishes.")
		case errors.Is(err, ErrStartingUp):
			s.renderPage(w, r, http.StatusServiceUnavailable, "exitswitch is starting up and waiting for gluetun. Try again shortly.")
		default:
			s.renderPage(w, r, http.StatusServiceUnavailable, "exitswitch is shutting down.")
		}
		return
	}
	// The swap continues in the background; the page refreshes while it runs.
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Service) handleStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.Status(r.Context(), userFrom(r.Context())))
}

func (s *Service) handleLocations(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.Locations())
}

func (s *Service) handlePutLocation(w http.ResponseWriter, r *http.Request) {
	if err := checkSameOrigin(r); err != nil {
		writeJSONError(w, http.StatusForbidden, err.Error())
		return
	}
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "application/json" {
		writeJSONError(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
		return
	}
	var req struct {
		ID string `json:"id"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBody))
	dec.DisallowUnknownFields()
	if dec.Decode(&req) != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON body: expected {\"id\":\"<location id>\"}")
		return
	}
	if dec.Decode(&struct{}{}) != io.EOF {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON body: trailing data")
		return
	}
	if req.ID == "" {
		writeJSONError(w, http.StatusBadRequest, "id is required")
		return
	}
	user := userFrom(r.Context())
	done, err := s.StartSwap(req.ID, user)
	if err == nil {
		// This handler long-polls the swap, whose duration grows with
		// swap.mismatchRetries; the swap bounds itself with its own
		// timeouts, so lift the server's write deadline for this response.
		if derr := http.NewResponseController(w).SetWriteDeadline(time.Time{}); derr != nil {
			s.log.Debug("could not clear the write deadline", "error", derr)
		}
	}
	if err != nil {
		switch {
		case errors.Is(err, ErrUnknownLocation):
			writeJSONError(w, http.StatusNotFound, "unknown location id")
		case errors.Is(err, ErrSwapInProgress):
			writeJSONError(w, http.StatusConflict, err.Error())
		case errors.Is(err, ErrStartingUp):
			w.Header().Set("Retry-After", "5")
			writeJSONError(w, http.StatusServiceUnavailable, err.Error())
		default: // ErrShuttingDown
			writeJSONError(w, http.StatusServiceUnavailable, err.Error())
		}
		return
	}
	select {
	case <-r.Context().Done():
		// The client went away; the swap continues in the background.
		return
	case err = <-done:
	}
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, s.Status(r.Context(), user))
	case errors.Is(err, ErrTimeout):
		writeJSONError(w, http.StatusGatewayTimeout, err.Error())
	case errors.Is(err, ErrCanceled):
		writeJSONError(w, http.StatusServiceUnavailable, err.Error())
	default: // ErrGluetun, ErrRefused
		writeJSONError(w, http.StatusBadGateway, err.Error())
	}
}

type pageData struct {
	Status    StatusView
	Locations []pageLocation
	Message   string
	Nonce     string
}

type pageLocation struct {
	ID, Label string
	Current   bool
}

func (s *Service) renderPage(w http.ResponseWriter, r *http.Request, code int, msg string) {
	st := s.Status(r.Context(), userFrom(r.Context()))
	cfg := s.cfg.Load()
	data := pageData{Status: st, Message: msg, Nonce: newNonce()}
	for _, l := range cfg.Locations {
		data.Locations = append(data.Locations, pageLocation{
			ID: l.ID, Label: l.Label, Current: st.Location != nil && st.Location.ID == l.ID,
		})
	}
	var buf strings.Builder
	if err := pageTemplate.Execute(&buf, data); err != nil {
		s.log.Error("rendering page", "error", err)
		writeText(w, http.StatusInternalServerError, "internal error")
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'nonce-"+data.Nonce+"'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
	w.WriteHeader(code)
	_, _ = io.WriteString(w, buf.String())
}

func newNonce() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b) // crypto/rand.Read never returns an error
	// URL-safe alphabet: html/template would entity-escape '+' in the
	// attribute, and CSP accepts base64url nonces.
	return base64.RawURLEncoding.EncodeToString(b)
}

func writeText(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(code)
	_, _ = io.WriteString(w, msg+"\n")
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		slog.Debug("writing JSON response", "error", err)
	}
}

func writeJSONError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}
