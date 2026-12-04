package app

import (
	"errors"
	"fmt"
	"log/slog"

	"github.com/jedwards1230/exitswitch/internal/config"
	"github.com/jedwards1230/exitswitch/internal/gluetun"
	"github.com/jedwards1230/exitswitch/internal/gluetun/serverlist"
	"github.com/jedwards1230/exitswitch/internal/metrics"
)

// filterError explains why a swap carries no server allow-list. reason is
// an exitswitch_server_filter_fallbacks_total label value.
type filterError struct {
	reason string
	err    error
}

func (e *filterError) Error() string { return e.err.Error() }
func (e *filterError) Unwrap() error { return e.err }

// selectionUpdate builds the settings update for loc. sel is gluetun's
// current selection, nil when it could not be read.
//
// With gluetun.serversFile unset the update carries the location's countries
// and cities only, exactly as before server filtering existed. Otherwise it
// also carries the hostnames (and, when hostnames alone are ambiguous, the
// names) of the location's servers that swap.exclude and gluetun's own
// *_only toggles allow, read fresh from the server list (gluetun's updater may
// have rewritten it). When they cannot be computed the update carries empty
// lists, which clear any previous allow-list so it cannot be ANDed with the
// new location, and a *filterError says why.
func (s *Service) selectionUpdate(loc config.Location, sel *gluetun.Selection) (gluetun.Update, error) {
	u := gluetun.Update{Countries: loc.Countries, Cities: loc.Cities}
	cfg := s.cfg.Load()
	if cfg.Gluetun.ServersFile == "" {
		return u, nil
	}
	u.ManageServers = true
	u.Hostnames, u.Names = []string{}, []string{}
	a, err := allowedServers(cfg.Gluetun.ServersFile, cfg.Exclusions(), loc, sel)
	if err != nil {
		return u, err
	}
	u.Hostnames = a.Hostnames
	if a.Names != nil {
		u.Names = a.Names
	}
	return u, nil
}

// allowedServers filters the provider's server list for loc.
func allowedServers(path string, ex config.Exclusions, loc config.Location, sel *gluetun.Selection) (serverlist.Allowed, error) {
	if sel == nil {
		return serverlist.Allowed{}, &filterError{metrics.FallbackSettings,
			errors.New("gluetun's settings could not be read, so its provider and VPN type are unknown")}
	}
	if sel.Provider == "" || sel.VPN == "" {
		return serverlist.Allowed{}, &filterError{metrics.FallbackSettings,
			errors.New("gluetun's settings do not name the provider and VPN type")}
	}
	servers, err := serverlist.Load(path, sel.Provider)
	if err != nil {
		return serverlist.Allowed{}, &filterError{metrics.FallbackServerList, err}
	}
	f := serverlist.Filter{
		VPN:       sel.VPN,
		Countries: loc.Countries,
		Cities:    loc.Cities,
		Require: serverlist.Flags{
			Tor: sel.Only.Tor, SecureCore: sel.Only.SecureCore, Free: sel.Only.Free,
			Premium: sel.Only.Premium, Stream: sel.Only.Stream, PortForward: sel.Only.PortForward,
			Owned: sel.Only.Owned, MultiHop: sel.Only.MultiHop,
		},
		Exclude: serverlist.Flags{Tor: ex.Tor, SecureCore: ex.SecureCore, Free: ex.Free},
	}
	a := serverlist.Select(servers, f)
	if len(a.Hostnames) == 0 {
		return a, &filterError{metrics.FallbackNoMatch, fmt.Errorf(
			"no %s server of %s in location %q passes swap.exclude and gluetun's *_only filters", sel.VPN, sel.Provider, loc.ID)}
	}
	return a, nil
}

// recordFilter publishes the outcome of selectionUpdate. A fallback is
// logged, counted in exitswitch_server_filter_fallbacks_total and shown as
// serverFilterError until a later swap computes an allow-list again.
func (s *Service) recordFilter(log *slog.Logger, u gluetun.Update, err error) {
	if !u.ManageServers {
		return
	}
	msg := ""
	if err != nil {
		reason := metrics.FallbackServerList
		var fe *filterError
		if errors.As(err, &fe) {
			reason = fe.reason
		}
		s.metrics.FilterFallbacks.WithLabelValues(reason).Inc()
		msg = "server filter not applied (gluetun may pick any server of the location, including excluded kinds): " + err.Error()
		log.Warn("could not compute the allowed servers; sending no server allow-list", "reason", reason, "error", err)
	} else {
		log.Info("server filter applied", "hostnames", len(u.Hostnames), "names", len(u.Names))
	}
	s.mu.Lock()
	s.filterErr = msg
	s.mu.Unlock()
}

// updateMatches reports whether gluetun's selection already equals u (set
// equality, case-insensitive; hostnames and names only when exitswitch
// manages them).
func updateMatches(u gluetun.Update, sel gluetun.Selection) bool {
	return config.EqualFoldSets(u.Countries, sel.Countries) &&
		config.EqualFoldSets(u.Cities, sel.Cities) &&
		(!u.ManageServers || (config.EqualFoldSets(u.Hostnames, sel.Hostnames) &&
			config.EqualFoldSets(u.Names, sel.Names)))
}
