package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/jedwards1230/exitswitch/internal/config"
	"github.com/jedwards1230/exitswitch/internal/gluetun"
	"github.com/jedwards1230/exitswitch/internal/metrics"
)

const shutdownTimeout = 10 * time.Second

// Options configures Run.
type Options struct {
	ConfigPath    string
	GluetunAPIKey string
	Version       string
	Logger        *slog.Logger
	Timings       Timings
}

// Run loads the config and serves until ctx is canceled. The ops listener
// starts first so /healthz answers while gluetun is still unreachable; the
// startup restore then waits for gluetun in the background.
func Run(ctx context.Context, opts Options) error {
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}
	cfg, hash, err := config.LoadFile(opts.ConfigPath)
	if err != nil {
		return err
	}
	t := opts.Timings.withDefaults()
	gl := gluetun.New(cfg.Gluetun.URL, opts.GluetunAPIKey)
	svc := NewService(cfg, opts.ConfigPath, hash, gl, metrics.New(), log, t)

	errCh := make(chan error, 2)
	var lc net.ListenConfig
	var servers []*http.Server

	if cfg.OpsListen != "" {
		ln, lerr := lc.Listen(ctx, "tcp", cfg.OpsListen)
		if lerr != nil {
			svc.Close()
			return fmt.Errorf("ops listener: %w", lerr)
		}
		srv := &http.Server{
			Handler:           svc.OpsHandler(),
			ReadHeaderTimeout: 5 * time.Second,
			ReadTimeout:       10 * time.Second,
			WriteTimeout:      30 * time.Second,
			IdleTimeout:       60 * time.Second,
		}
		servers = append(servers, srv)
		go serve(srv, ln, errCh)
		log.Info("ops listener started", "addr", ln.Addr().String())
	}

	ln, err := lc.Listen(ctx, "tcp", cfg.Listen)
	if err != nil {
		shutdown(ctx, servers)
		svc.Close()
		return fmt.Errorf("listener: %w", err)
	}
	srv := &http.Server{
		Handler:           svc.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		// PUT /api/v1/location lifts this per request: it long-polls a swap
		// that bounds itself (see handlePutLocation).
		WriteTimeout: 30 * time.Second,
		IdleTimeout:  60 * time.Second,
	}
	servers = append(servers, srv)
	// Start takes the swap lock for the startup restore before the control
	// listener serves its first request.
	svc.Start()
	go serve(srv, ln, errCh)
	log.Info("exitswitch started", "version", opts.Version, "addr", ln.Addr().String(),
		"gluetun", cfg.Gluetun.URL, "serversFile", cfg.Gluetun.ServersFile, "identityHeader", cfg.Auth.IdentityHeader, "locations", len(cfg.Locations))

	select {
	case <-ctx.Done():
		log.Info("shutting down")
		err = nil
	case err = <-errCh:
		log.Error("server failed; shutting down", "error", err)
	}
	// Cancel in-flight swaps first so blocked API handlers return promptly.
	svc.Close()
	shutdown(ctx, servers)
	return err
}

func serve(srv *http.Server, ln net.Listener, errCh chan<- error) {
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		errCh <- err
	}
}

// shutdown gracefully stops the servers. ctx is usually already canceled, so
// only its values are kept and a fresh deadline bounds the drain.
func shutdown(ctx context.Context, servers []*http.Server) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancel()
	for _, s := range servers {
		_ = s.Shutdown(ctx)
	}
}
