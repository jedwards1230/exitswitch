// Package app wires configuration, the gluetun client, swap orchestration and
// the HTTP servers into the exitswitch service.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jedwards1230/exitswitch/internal/config"
	"github.com/jedwards1230/exitswitch/internal/gluetun"
	"github.com/jedwards1230/exitswitch/internal/metrics"
	"github.com/jedwards1230/exitswitch/internal/state"
)

// Errors returned by StartSwap and delivered on its result channel.
var (
	ErrUnknownLocation = errors.New("unknown location id")
	ErrSwapInProgress  = errors.New("a swap is already in progress")
	ErrShuttingDown    = errors.New("exitswitch is shutting down")
	ErrStartingUp      = errors.New("exitswitch is starting up and waiting for gluetun")
	ErrRefused         = errors.New("swap refused")
	ErrGluetun         = errors.New("gluetun rejected or failed the settings change")
	ErrTimeout         = errors.New("timed out waiting for the new exit to come up")
	ErrCanceled        = errors.New("swap canceled")
)

// Timings tunes the service's background loops. Zero values take defaults.
type Timings struct {
	// SwapTimeout bounds the wait for the tunnel after gluetun accepts a PUT.
	SwapTimeout time.Duration
	// PollInterval is the gluetun polling period while waiting for a swap.
	PollInterval time.Duration
	// ProbeInterval is the gluetun reachability probe period (feeds /readyz).
	ProbeInterval time.Duration
	// ReloadInterval is the config file polling period.
	ReloadInterval time.Duration
	// BackoffMin and BackoffMax bound the startup wait for gluetun.
	BackoffMin time.Duration
	BackoffMax time.Duration
	// StatusTimeout bounds each gluetun read made to render status.
	StatusTimeout time.Duration
}

func (t Timings) withDefaults() Timings {
	def := func(v *time.Duration, d time.Duration) {
		if *v <= 0 {
			*v = d
		}
	}
	def(&t.SwapTimeout, 90*time.Second)
	def(&t.PollInterval, 1500*time.Millisecond)
	def(&t.ProbeInterval, 15*time.Second)
	def(&t.ReloadInterval, 10*time.Second)
	def(&t.BackoffMin, time.Second)
	def(&t.BackoffMax, 30*time.Second)
	def(&t.StatusTimeout, 3*time.Second)
	return t
}

// RetryView describes a mismatch reconnect in progress. Attempt counts
// connections: the swap's own connection is attempt 1, so the first
// reconnect is attempt 2 and Max is 1 + swap.mismatchRetries.
type RetryView struct {
	Attempt int    `json:"attempt"`
	Max     int    `json:"max"`
	Country string `json:"country"` // exit country of the previous connection
}

// SwapRecord describes the outcome of the most recent swap.
type SwapRecord struct {
	ID     string    `json:"id"`
	Result string    `json:"result"`
	Error  string    `json:"error,omitempty"`
	At     time.Time `json:"at"`
	By     string    `json:"by,omitempty"`
}

// Service owns the running configuration and serializes location swaps.
type Service struct {
	log     *slog.Logger
	gl      *gluetun.Client
	metrics *metrics.Metrics
	timings Timings

	cfg        atomic.Pointer[config.Config]
	configPath string
	configHash [32]byte // only touched by the reload loop

	reachable atomic.Bool

	// swapMu serializes swaps; StartSwap uses TryLock so a concurrent
	// request fails fast with ErrSwapInProgress.
	swapMu sync.Mutex

	mu         sync.Mutex // guards the fields below
	current    *config.Location
	swapping   bool
	startingUp bool // the startup restore is still waiting for gluetun
	closed     bool // Close was called; no new goroutines may join wg
	lastSwap   *SwapRecord
	stateErr   string     // last state-file write error, "" after a success
	filterErr  string     // why the last swap sent no server allow-list, "" otherwise
	retry      *RetryView // non-nil while a mismatch reconnect runs

	// lifetime is canceled by Close; it bounds swaps that outlive the
	// HTTP request that started them.
	lifetime context.Context
	cancel   context.CancelFunc
	wg       sync.WaitGroup

	// restored is closed when the startup restore has finished (or given up).
	restored chan struct{}
}

// NewService builds a Service from an already validated config.
func NewService(cfg *config.Config, configPath string, configHash [32]byte, gl *gluetun.Client, m *metrics.Metrics, log *slog.Logger, t Timings) *Service {
	ctx, cancel := context.WithCancel(context.Background())
	s := &Service{
		log:        log,
		gl:         gl,
		metrics:    m,
		timings:    t.withDefaults(),
		configPath: configPath,
		configHash: configHash,
		lifetime:   ctx,
		cancel:     cancel,
		restored:   make(chan struct{}),
	}
	s.cfg.Store(cfg)
	m.SetCurrentLocation(cfg.IDs(), "")
	m.GluetunReachable.Set(0)
	return s
}

// Config returns the running configuration.
func (s *Service) Config() *config.Config { return s.cfg.Load() }

// Ready reports whether config is loaded and the last gluetun probe succeeded.
func (s *Service) Ready() bool { return s.cfg.Load() != nil && s.reachable.Load() }

// Close cancels in-flight swaps and background loops and waits for them.
// After Close, StartSwap fails with ErrShuttingDown.
func (s *Service) Close() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.cancel()
	s.wg.Wait()
}

// Start launches the background loops: the startup wait-and-restore, the
// gluetun probe, and the config reload poller. It takes the swap lock for the
// restore before returning, so no user swap can run ahead of the restore.
func (s *Service) Start() {
	s.swapMu.Lock()
	s.mu.Lock()
	s.startingUp = true
	s.mu.Unlock()
	s.goLoop(s.restore)
	s.goLoop(s.probeLoop)
	s.goLoop(s.reloadLoop)
}

// goLoop runs fn on the service lifetime in a tracked goroutine. After Close
// it runs fn inline instead (it returns at once on the canceled context), so
// wg.Add never races Close's wg.Wait.
func (s *Service) goLoop(fn func(context.Context)) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		fn(s.lifetime)
		return
	}
	s.wg.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.wg.Done()
		fn(s.lifetime)
	}()
}

// StartSwap validates id against the running config and starts a swap in the
// background. It fails fast with ErrUnknownLocation, ErrSwapInProgress,
// ErrStartingUp or ErrShuttingDown; otherwise the returned channel receives
// the swap's final error (nil on success) exactly once.
func (s *Service) StartSwap(id, by string) (<-chan error, error) {
	loc, ok := s.cfg.Load().Location(id)
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnknownLocation, id)
	}
	if !s.swapMu.TryLock() {
		s.mu.Lock()
		closed, starting := s.closed, s.startingUp
		s.mu.Unlock()
		switch {
		case closed:
			return nil, ErrShuttingDown
		case starting:
			return nil, ErrStartingUp
		default:
			return nil, ErrSwapInProgress
		}
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		s.swapMu.Unlock()
		return nil, ErrShuttingDown
	}
	s.swapping = true
	s.wg.Add(1)
	s.mu.Unlock()
	done := make(chan error, 1)
	go func() {
		defer s.wg.Done()
		defer s.swapMu.Unlock()
		done <- s.swap(s.lifetime, loc, by)
	}()
	return done, nil
}

// swap applies loc and waits for the new exit. The caller holds swapMu.
func (s *Service) swap(ctx context.Context, loc config.Location, by string) (err error) {
	s.setSwapping(true)
	// Read once per swap so a hot reload applies from the next swap on.
	retries := s.cfg.Load().MismatchRetries()
	result := metrics.ResultSuccess
	log := s.log.With("location", loc.ID, "by", by)
	log.Info("swap started", "countries", loc.Countries, "cities", loc.Cities)
	defer func() {
		s.metrics.Swaps.WithLabelValues(result).Inc()
		rec := &SwapRecord{ID: loc.ID, Result: result, At: time.Now().UTC(), By: by}
		if err != nil {
			rec.Error = err.Error()
			log.Error("swap failed", "result", result, "error", err)
		}
		s.mu.Lock()
		s.swapping = false
		s.retry = nil
		s.lastSwap = rec
		s.mu.Unlock()
	}()

	// Refuse up front when gluetun's settings cannot work with a country
	// switch. Reading the settings may be forbidden by gluetun's auth config;
	// that only costs these safety checks (and the server filter), so carry on.
	managed := s.cfg.Load().Gluetun.ServersFile != ""
	var sel *gluetun.Selection
	if got, serr := s.gl.Selection(ctx); serr != nil {
		log.Debug("could not read gluetun settings before swap", "error", serr)
	} else if rerr := refusal(got, managed); rerr != nil {
		result = metrics.ResultRefused
		return rerr
	} else {
		sel = &got
	}
	u, ferr := s.selectionUpdate(loc, sel)
	s.recordFilter(log, u, ferr)

	preIP := ""
	if ip, perr := s.gl.PublicIP(ctx); perr == nil {
		preIP = ip.IP
	}

	outcome, perr := s.gl.SetSelection(ctx, u)
	if perr != nil {
		// gluetun applies settings on its own context, so when the response
		// is lost (transport error, client timeout, our shutdown) the switch
		// may still have happened. A non-2xx answer is a definite rejection.
		var herr *gluetun.HTTPError
		applied := !errors.As(perr, &herr) && s.selectionApplied(ctx, u)
		switch {
		case applied && ctx.Err() == nil:
			log.Warn("lost gluetun's response to the settings update, but it applied the location; waiting for the tunnel", "error", perr)
		case applied:
			s.persist(loc.ID)
			s.setCurrent(loc)
			result = metrics.ResultCanceled
			return fmt.Errorf("%w (gluetun applied the location anyway): %w", ErrCanceled, perr)
		case ctx.Err() != nil:
			result = metrics.ResultCanceled
			return fmt.Errorf("%w: %w", ErrCanceled, perr)
		default:
			result = metrics.ResultGluetunError
			return fmt.Errorf("%w: %w", ErrGluetun, perr)
		}
	} else {
		log.Info("gluetun accepted settings", "outcome", outcome)
	}

	s.persist(loc.ID)
	s.setCurrent(loc)

	unchanged := strings.EqualFold(outcome, "settings left unchanged")
	ip, werr := s.waitForTunnel(ctx, preIP, unchanged)
	if werr != nil {
		result = failureResult(werr)
		return werr
	}

	// Some servers exit in another country than the one gluetun selected them
	// for. gluetun picks a random matching server on every (re)start, so
	// reconnecting usually lands elsewhere.
	for attempt := 2; mismatched(loc, ip) && attempt <= 1+retries; attempt++ {
		log.Info("exit country is not one of the location's countries; reconnecting for another server",
			"exitCountry", ip.Country, "selected", loc.Countries, "attempt", attempt, "max", 1+retries)
		s.setRetry(&RetryView{Attempt: attempt, Max: 1 + retries, Country: ip.Country})
		s.metrics.MismatchRetries.Inc()
		if ip, werr = s.reconnect(ctx, ip.IP); werr != nil {
			result = failureResult(werr)
			return werr
		}
	}
	s.setRetry(nil)
	if mismatched(loc, ip) {
		log.Warn("exit country differs from the selected location; the provider may route this server elsewhere or the IP lookup may spell the country differently",
			"exitCountry", ip.Country, "selected", loc.Countries, "reconnects", retries)
	}
	log.Info("swap complete", "publicIp", ip.IP, "country", ip.Country, "city", ip.City)
	return nil
}

// waitForTunnel polls gluetun until the VPN is running with a public IP that
// differs from preIP (or was seen empty after the restart, which covers the
// same server being picked again). When gluetun reported "settings left
// unchanged" there is no restart, so any running state with an IP counts.
func (s *Service) waitForTunnel(ctx context.Context, preIP string, unchanged bool) (gluetun.PublicIP, error) {
	ctx, cancel := context.WithTimeout(ctx, s.timings.SwapTimeout)
	defer cancel()
	ticker := time.NewTicker(s.timings.PollInterval)
	defer ticker.Stop()
	sawEmpty := false
	var lastErr error
	for {
		status, serr := s.gl.Status(ctx)
		ip, perr := s.gl.PublicIP(ctx)
		lastErr = errors.Join(serr, perr)
		if perr == nil && ip.IP == "" {
			sawEmpty = true
		}
		if serr == nil && perr == nil && status == "running" && ip.IP != "" &&
			(unchanged || sawEmpty || ip.IP != preIP) {
			return ip, nil
		}
		select {
		case <-ctx.Done():
			if s.lifetime.Err() != nil {
				return gluetun.PublicIP{}, ErrCanceled
			}
			if lastErr != nil {
				return gluetun.PublicIP{}, fmt.Errorf("%w after %s (last error: %w)", ErrTimeout, s.timings.SwapTimeout, lastErr)
			}
			return gluetun.PublicIP{}, fmt.Errorf("%w after %s (last status %q)", ErrTimeout, s.timings.SwapTimeout, status)
		case <-ticker.C:
		}
	}
}

// mismatched reports whether the exit country is known and is not one of the
// location's countries.
func mismatched(loc config.Location, ip gluetun.PublicIP) bool {
	return ip.Country != "" && !countryMatches(loc, ip.Country)
}

// failureResult maps a swap error to its exitswitch_swaps_total result.
func failureResult(err error) string {
	switch {
	case errors.Is(err, ErrTimeout):
		return metrics.ResultTimeout
	case errors.Is(err, ErrCanceled):
		return metrics.ResultCanceled
	default:
		return metrics.ResultGluetunError
	}
}

// reconnect makes gluetun drop the current server and pick a new random one
// among those matching the unchanged selection: PUT /v1/vpn/status stopped,
// then running. Re-sending identical settings would be a no-op ("settings
// left unchanged"). If the loop was not running (for example crashed), the
// calls answer "already <status>" and gluetun's own retry loop reconnects,
// so the tunnel wait applies either way.
func (s *Service) reconnect(ctx context.Context, prevIP string) (gluetun.PublicIP, error) {
	for _, st := range []string{gluetun.StatusStopped, gluetun.StatusRunning} {
		outcome, err := s.gl.SetVPNStatus(ctx, st)
		if err != nil {
			if ctx.Err() != nil {
				return gluetun.PublicIP{}, fmt.Errorf("%w: %w", ErrCanceled, err)
			}
			return gluetun.PublicIP{}, fmt.Errorf("%w: reconnecting: %w", ErrGluetun, err)
		}
		s.log.Debug("gluetun VPN status set", "requested", st, "outcome", outcome)
	}
	return s.waitForTunnel(ctx, prevIP, false)
}

func (s *Service) setRetry(r *RetryView) {
	s.mu.Lock()
	s.retry = r
	s.mu.Unlock()
}

// refusal explains why gluetun's current settings rule out a country
// switch, or returns nil. managedServers reports whether exitswitch owns the
// hostnames and names filters (gluetun.serversFile is set).
func refusal(sel gluetun.Selection, managedServers bool) error {
	if strings.EqualFold(sel.Provider, gluetun.ProviderCustom) {
		return fmt.Errorf("%w: gluetun uses the %q provider, which has no server list to select from", ErrRefused, gluetun.ProviderCustom)
	}
	if f := sel.ForeignFilters(managedServers); len(f) > 0 {
		return fmt.Errorf("%w: gluetun has server filters exitswitch does not manage (%s); they are ANDed with the country and would match no server, so remove them from gluetun's configuration",
			ErrRefused, strings.Join(f, ", "))
	}
	return nil
}

// selectionApplied re-reads gluetun's selection after a PUT whose outcome is
// unknown and reports whether it now equals u. It uses a fresh short
// deadline so it still answers when ctx was canceled.
func (s *Service) selectionApplied(ctx context.Context, u gluetun.Update) bool {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), selectionRecheckTimeout)
	defer cancel()
	sel, err := s.gl.Selection(ctx)
	if err != nil {
		s.log.Debug("could not re-read gluetun's selection after a failed update", "error", err)
		return false
	}
	return updateMatches(u, sel)
}

const selectionRecheckTimeout = 5 * time.Second

// persist writes id to the state file. A failure is logged, counted in
// exitswitch_state_write_failures_total and shown in the status, but does not
// fail the swap: gluetun has already switched.
func (s *Service) persist(id string) {
	path := s.cfg.Load().StateFile
	if path == "" {
		return
	}
	err := state.Save(path, id)
	s.mu.Lock()
	if err != nil {
		s.stateErr = err.Error()
	} else {
		s.stateErr = ""
	}
	s.mu.Unlock()
	if err != nil {
		s.metrics.StateWriteFailures.Inc()
		s.log.Error("could not persist the chosen location; it will not survive a restart", "location", id, "error", err)
	}
}

func (s *Service) setSwapping(v bool) {
	s.mu.Lock()
	s.swapping = v
	s.mu.Unlock()
}

// setCurrent records loc as current and republishes the gauge. The gauge is
// computed under s.mu from the config loaded inside the lock, so it cannot
// interleave with a reload's republish and end up stale.
func (s *Service) setCurrent(loc config.Location) {
	l := loc
	s.mu.Lock()
	defer s.mu.Unlock()
	s.current = &l
	s.metrics.SetCurrentLocation(s.cfg.Load().IDs(), l.ID)
}

// syncCurrentMetric republishes exitswitch_current_location for the running
// config (after a reload).
func (s *Service) syncCurrentMetric() {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur := ""
	if s.current != nil {
		cur = s.current.ID
	}
	s.metrics.SetCurrentLocation(s.cfg.Load().IDs(), cur)
}

func (s *Service) currentID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.current == nil {
		return ""
	}
	return s.current.ID
}

// countryMatches compares the IP-lookup country loosely with the selected
// countries: case-insensitive equality or containment ("Netherlands" vs
// "The Netherlands").
func countryMatches(loc config.Location, country string) bool {
	c := strings.ToLower(strings.TrimSpace(country))
	for _, want := range loc.Countries {
		w := strings.ToLower(want)
		if c == w || strings.Contains(c, w) || strings.Contains(w, c) {
			return true
		}
	}
	return false
}

// restore waits for gluetun and applies the persisted (or default) location
// if gluetun's current selection differs. Start has already taken swapMu for
// it; it is released when restore returns. While gluetun is unreachable user
// swaps get ErrStartingUp; once it answers they get ErrSwapInProgress until
// the restore settles.
func (s *Service) restore(ctx context.Context) {
	defer close(s.restored)
	defer s.swapMu.Unlock()
	defer func() {
		s.mu.Lock()
		s.startingUp, s.swapping = false, false
		s.mu.Unlock()
	}()

	if !s.waitForGluetun(ctx) {
		return
	}
	// gluetun answers: from now on user swaps get ErrSwapInProgress until
	// the restore settles (swap sets swapping if it sends an update).
	s.mu.Lock()
	s.startingUp = false
	s.mu.Unlock()
	cfg := s.cfg.Load()
	desired := s.desiredLocation(cfg)
	log := s.log.With("location", desired.ID)

	sel, err := s.gl.Selection(ctx)
	switch {
	case err != nil:
		log.Warn("could not read gluetun's current selection; applying the desired location anyway", "error", err)
	case strings.EqualFold(sel.Provider, gluetun.ProviderCustom):
		log.Error("gluetun uses the custom provider; exitswitch cannot select locations, skipping restore")
		return
	case desired.Matches(sel.Countries, sel.Cities):
		// With server filtering on, gluetun may run the right location from
		// its own environment (no allow-list, so possibly an excluded
		// server): reapply unless its hostnames and names already match.
		u, ferr := s.selectionUpdate(desired, &sel)
		s.setCurrent(desired)
		if updateMatches(u, sel) {
			s.recordFilter(log, u, ferr)
			log.Info("gluetun already uses the desired location; nothing to restore")
			return
		}
		log.Info("gluetun uses the desired location without the allowed-server filter; reapplying it",
			"hostnames", len(sel.Hostnames), "allowed", len(u.Hostnames))
	default:
		for _, l := range cfg.Locations {
			if l.Matches(sel.Countries, sel.Cities) {
				s.setCurrent(l)
				break
			}
		}
	}
	// The outcome is logged and recorded in lastSwap by swap itself.
	_ = s.swap(ctx, desired, "startup")
}

// desiredLocation is the persisted id if it is still configured, else default.
func (s *Service) desiredLocation(cfg *config.Config) config.Location {
	def, _ := cfg.Location(cfg.Default)
	if cfg.StateFile == "" {
		return def
	}
	id, err := state.Load(cfg.StateFile)
	if err != nil {
		s.log.Warn("could not read the state file; using the default location", "error", err, "default", cfg.Default)
		return def
	}
	if id == "" {
		return def
	}
	loc, ok := cfg.Location(id)
	if !ok {
		s.log.Warn("persisted location is no longer configured; using the default location", "persisted", id, "default", cfg.Default)
		return def
	}
	return loc
}

// waitForGluetun probes gluetun with exponential backoff until it answers or
// ctx ends. It reports whether gluetun became reachable.
func (s *Service) waitForGluetun(ctx context.Context) bool {
	backoff := s.timings.BackoffMin
	for {
		if s.probe(ctx) {
			return true
		}
		s.log.Info("waiting for gluetun", "retryIn", backoff.String())
		t := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			t.Stop()
			return false
		case <-t.C:
		}
		backoff = min(backoff*2, s.timings.BackoffMax)
	}
}

// probe checks gluetun's status route and records reachability.
func (s *Service) probe(ctx context.Context) bool {
	_, err := s.gl.Status(ctx)
	ok := err == nil
	if was := s.reachable.Swap(ok); was != ok {
		if ok {
			s.log.Info("gluetun is reachable")
		} else {
			s.log.Warn("gluetun is unreachable", "error", err)
		}
	}
	if ok {
		s.metrics.GluetunReachable.Set(1)
	} else {
		s.metrics.GluetunReachable.Set(0)
	}
	return ok
}

func (s *Service) probeLoop(ctx context.Context) {
	ticker := time.NewTicker(s.timings.ProbeInterval)
	defer ticker.Stop()
	for {
		s.probe(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// StatusView is the JSON shape of GET /api/v1/status.
type StatusView struct {
	User                string           `json:"user"`
	Location            *config.Location `json:"location"`
	Swapping            bool             `json:"swapping"`
	VPNStatus           string           `json:"vpnStatus"`
	PublicIP            string           `json:"publicIp"`
	Country             string           `json:"country"`
	City                string           `json:"city"`
	ExitCountryMismatch bool             `json:"exitCountryMismatch"`
	GluetunError        string           `json:"gluetunError,omitempty"`
	StateError          string           `json:"stateError,omitempty"`
	ServerFilterError   string           `json:"serverFilterError,omitempty"`
	Retry               *RetryView       `json:"retry"`
	LastSwap            *SwapRecord      `json:"lastSwap"`
}

// Status gathers exitswitch's state plus live gluetun status and public IP.
func (s *Service) Status(ctx context.Context, user string) StatusView {
	s.mu.Lock()
	v := StatusView{User: user, Swapping: s.swapping, StateError: s.stateErr, ServerFilterError: s.filterErr}
	if s.retry != nil {
		r := *s.retry
		v.Retry = &r
	}
	if s.current != nil {
		l := *s.current
		v.Location = &l
	}
	if s.lastSwap != nil {
		r := *s.lastSwap
		v.LastSwap = &r
	}
	s.mu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, s.timings.StatusTimeout)
	defer cancel()
	var (
		wg         sync.WaitGroup
		status     string
		ip         gluetun.PublicIP
		serr, perr error
	)
	wg.Add(2)
	go func() { defer wg.Done(); status, serr = s.gl.Status(ctx) }()
	go func() { defer wg.Done(); ip, perr = s.gl.PublicIP(ctx) }()
	wg.Wait()
	if err := errors.Join(serr, perr); err != nil {
		v.GluetunError = err.Error()
	}
	v.VPNStatus = status
	v.PublicIP, v.Country, v.City = ip.IP, ip.Country, ip.City
	if v.Location != nil && v.Country != "" && !v.Swapping {
		v.ExitCountryMismatch = !countryMatches(*v.Location, v.Country)
	}
	return v
}

// LocationsView is the JSON shape of GET /api/v1/locations.
type LocationsView struct {
	Current   string            `json:"current"`
	Default   string            `json:"default"`
	Locations []config.Location `json:"locations"`
}

// Locations lists the configured locations.
func (s *Service) Locations() LocationsView {
	cfg := s.cfg.Load()
	locs := make([]config.Location, len(cfg.Locations))
	for i, l := range cfg.Locations {
		l.Countries = nonNil(l.Countries)
		l.Cities = nonNil(l.Cities)
		locs[i] = l
	}
	return LocationsView{Current: s.currentID(), Default: cfg.Default, Locations: locs}
}

func nonNil(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}
