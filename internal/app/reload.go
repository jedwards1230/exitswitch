package app

import (
	"context"
	"crypto/sha256"
	"time"

	"github.com/jedwards1230/exitswitch/internal/config"
)

// reloadLoop polls the config file and hot-reloads it when its content changes.
func (s *Service) reloadLoop(ctx context.Context) {
	ticker := time.NewTicker(s.timings.ReloadInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.reloadOnce()
		}
	}
}

// reloadOnce re-reads the config file and applies it if its SHA-256 changed.
// The content hash is authoritative: Kubernetes ConfigMap updates swap a
// symlink, which mtime alone does not reliably reveal. It returns true when a
// new config was applied.
//
// Only locations, default and auth.allow are hot-reloaded. A change to a
// restart-only field is logged and the running value is kept. An unreadable
// or invalid file keeps the old config and increments
// exitswitch_config_reload_failures_total once per distinct content.
func (s *Service) reloadOnce() bool {
	data, err := config.ReadFile(s.configPath)
	if err != nil {
		// A transient read error (for example mid-symlink-swap) is retried on
		// the next tick; count it only once per run of failures.
		if s.configHash != ([32]byte{}) {
			s.log.Error("config reload failed; keeping the running config", "path", s.configPath, "error", err)
			s.metrics.ReloadFailures.Inc()
			s.configHash = [32]byte{}
		}
		return false
	}
	sum := sha256.Sum256(data)
	if sum == s.configHash {
		return false
	}
	s.configHash = sum

	next, err := config.Parse(data)
	if err != nil {
		s.log.Error("config reload failed; keeping the running config", "path", s.configPath, "error", err)
		s.metrics.ReloadFailures.Inc()
		return false
	}
	running := s.cfg.Load()
	for _, field := range config.RestartRequiredChanges(running, next) {
		s.log.Warn("config field changed; restart required to apply it, keeping the running value", "field", field)
	}
	effective := next.WithRestartFieldsFrom(running)
	s.cfg.Store(effective)
	s.metrics.SetCurrentLocation(effective.IDs(), s.currentID())
	s.log.Info("config reloaded", "path", s.configPath, "locations", len(effective.Locations), "default", effective.Default)
	return true
}
