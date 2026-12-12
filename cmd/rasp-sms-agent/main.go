// Command rasp-sms-agent runs the standalone Go GSM/SIM800 modem daemon,
// discovering local USB serial modems natively and bridging them to a central
// RaspSMS server over WebSocket/HTTP.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/antonatosn/rasp-sms-agent/internal/admin"
	"github.com/antonatosn/rasp-sms-agent/internal/config"
	"github.com/antonatosn/rasp-sms-agent/internal/discovery"
	"github.com/antonatosn/rasp-sms-agent/internal/modem"
	"github.com/antonatosn/rasp-sms-agent/internal/serial"
	"github.com/antonatosn/rasp-sms-agent/internal/systemd"
	"github.com/antonatosn/rasp-sms-agent/internal/transport"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:]))
}

func newLogger(format string, verbose bool) *slog.Logger {
	level := slog.LevelInfo
	if verbose {
		level = slog.LevelDebug
	}
	opts := &slog.HandlerOptions{Level: level}
	if format == "json" {
		return slog.New(slog.NewJSONHandler(os.Stderr, opts))
	}
	return slog.New(slog.NewTextHandler(os.Stderr, opts))
}

func run(ctx context.Context, args []string) int {
	cfg, err := config.ParseFlags(args)
	if err != nil {
		slog.Error("flag parse error", "err", err)
		return 2
	}
	if cfg.ShowVersion {
		fmt.Println(config.BuildInfoString())
		return 0
	}

	logger := newLogger(cfg.LogFormat, cfg.Verbose)
	slog.SetDefault(logger)

	creds, err := config.LoadCredentials(cfg.CredentialsPath())
	if err != nil {
		logger.Warn("failed loading persisted credentials", "path", cfg.CredentialsPath(), "err", err)
	}
	if cfg.ServerURL == "" && creds != nil {
		cfg.ServerURL = creds.ServerURL
	}
	if cfg.ServerURL == "" {
		logger.Error("missing --server (or AGENT_SERVER) URL")
		return 2
	}

	scanner := discovery.NewScanner(cfg.DeviceGlobs)
	mgr := modem.NewManager(modem.ManagerConfig{
		Scanner:           scanner,
		Opener:            serial.RealOpener{},
		Logger:            logger.With("component", "modem"),
		PreferredBaud:     cfg.BaudRate,
		SIMPIN:            cfg.SIMPIN,
		ScanInterval:      cfg.ScanInterval,
		PollInterval:      cfg.PollInterval,
		IdlePollInterval:  cfg.IdlePollInterval,
		TelemetryInterval: cfg.TelemetryInterval,
		Verbose:           cfg.Verbose,
	})

	client, err := transport.NewClient(
		cfg,
		creds,
		mgr.Snapshots,
		mgr.HandleCommand,
		mgr.WakeAll,
	)
	if err != nil {
		logger.Error("transport init error", "err", err)
		return 1
	}
	mgr.SetSink(client)

	// Retry initial enrollment with a clean timer if the server is starting up.
	for {
		regCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		_, regErr := client.EnsureRegistered(regCtx)
		cancel()
		if regErr == nil {
			break
		}
		if ctx.Err() != nil {
			return 0
		}
		logger.Warn("registration attempt failed; retrying", "err", regErr, "retry_in", 5*time.Second)
		retryTimer := time.NewTimer(5 * time.Second)
		select {
		case <-ctx.Done():
			retryTimer.Stop()
			return 0
		case <-retryTimer.C:
		}
	}

	logger.Info("starting rasp-sms-agent",
		"version", config.Version,
		"commit", config.Commit,
		"server", cfg.ServerURL,
		"globs", cfg.DeviceGlobs,
	)

	if err := systemd.NotifyReady(); err != nil {
		logger.Debug("systemd ready notify failed", "err", err)
	}

	var wg sync.WaitGroup
	wg.Go(func() { mgr.Run(ctx) })
	wg.Go(func() { client.Run(ctx) })
	wg.Go(func() { systemd.StartWatchdog(ctx) })

	if cfg.MetricsAddr != "" {
		provider := admin.StatusProvider{
			TransportStats: client.Stats,
			ModemStats:     mgr.Stats,
			Snapshots:      mgr.Snapshots,
		}
		wg.Go(func() {
			if err := admin.ListenAndServe(ctx, cfg.MetricsAddr, provider, cfg.EnablePprof, logger.With("component", "admin")); err != nil {
				logger.Warn("admin HTTP server exited with error", "err", err)
			}
		})
	}

	wg.Wait()

	_ = systemd.NotifyStopping()
	mgr.StopAll()
	logger.Info("shutdown complete")
	return 0
}
