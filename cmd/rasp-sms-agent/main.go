// Command rasp-sms-agent runs the standalone Go GSM/SIM800 modem daemon,
// discovering local USB serial modems natively without udev or libGammu and
// bridging them to a central RaspSMS server over WebSocket/HTTP.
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

	"github.com/antonatosn/rasp-sms-agent/internal/config"
	"github.com/antonatosn/rasp-sms-agent/internal/discovery"
	"github.com/antonatosn/rasp-sms-agent/internal/modem"
	"github.com/antonatosn/rasp-sms-agent/internal/serial"
	"github.com/antonatosn/rasp-sms-agent/internal/transport"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:]))
}

func run(ctx context.Context, args []string) int {
	cfg, err := config.ParseFlags(args)
	if err != nil {
		slog.Error("flag parse error", "err", err)
		return 2
	}
	if cfg.ShowVersion {
		fmt.Printf("rasp-sms-agent %s\n", config.Version)
		return 0
	}

	level := slog.LevelInfo
	if cfg.Verbose {
		level = slog.LevelDebug
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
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

	// Retry initial enrollment with a clean timer if the cloud server is starting up.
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
		"server", cfg.ServerURL,
		"globs", cfg.DeviceGlobs,
	)

	var wg sync.WaitGroup
	wg.Go(func() { mgr.Run(ctx) })
	wg.Go(func() { client.Run(ctx) })
	wg.Wait()

	mgr.StopAll()
	logger.Info("shutdown complete")
	return 0
}
