// Command exitswitch hot-swaps the exit location of a gluetun VPN container
// through gluetun's HTTP control API and serves a small web page and JSON API
// for it.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/jedwards1230/exitswitch/internal/app"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

const (
	defaultConfigPath = "/etc/exitswitch/config.yaml"
	envConfig         = "EXITSWITCH_CONFIG"
	envAPIKey         = "EXITSWITCH_GLUETUN_APIKEY" //nolint:gosec // G101: an env var name, not a credential
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	code := run(ctx, os.Args[1:], os.Getenv, os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("exitswitch", flag.ContinueOnError)
	fs.SetOutput(stderr)
	configDefault := getenv(envConfig)
	if configDefault == "" {
		configDefault = defaultConfigPath
	}
	configPath := fs.String("config", configDefault, "path to the YAML config file (env "+envConfig+")")
	showVersion := fs.Bool("version", false, "print the version and exit")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "unexpected arguments: %v\n", fs.Args())
		return 2
	}
	if *showVersion {
		_, _ = fmt.Fprintln(stdout, version)
		return 0
	}

	logger := slog.New(slog.NewJSONHandler(stderr, nil))
	slog.SetDefault(logger)
	err := app.Run(ctx, app.Options{
		ConfigPath:    *configPath,
		GluetunAPIKey: getenv(envAPIKey),
		Version:       version,
		Logger:        logger,
	})
	if err != nil {
		logger.Error("exitswitch stopped", "error", err)
		return 1
	}
	return 0
}
