package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/antonatosn/rasp-sms-agent/internal/config"
	"github.com/antonatosn/rasp-sms-agent/internal/discovery"
	"github.com/antonatosn/rasp-sms-agent/internal/modem"
	"github.com/antonatosn/rasp-sms-agent/internal/serial"
	"github.com/antonatosn/rasp-sms-agent/internal/transport"
)

func main() {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("[rasp-sms-agent] ")

	cfg, err := config.ParseFlags(os.Args[1:])
	if err != nil {
		log.Fatalf("flag parse error: %v", err)
	}

	creds, err := config.LoadCredentials(cfg.CredentialsPath())
	if err != nil {
		log.Printf("warning: failed loading %s: %v", cfg.CredentialsPath(), err)
	}
	if cfg.ServerURL == "" && creds != nil {
		cfg.ServerURL = creds.ServerURL
	}
	if cfg.ServerURL == "" {
		log.Fatal("missing --server (or AGENT_SERVER) URL")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	scanner := discovery.NewScanner(cfg.DeviceGlobs)
	mgr := modem.NewManager(modem.ManagerConfig{
		Scanner:           scanner,
		Opener:            serial.RealOpener{},
		PreferredBaud:     cfg.BaudRate,
		SimPIN:            cfg.SimPIN,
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
		log.Fatalf("transport init error: %v", err)
	}
	mgr.SetSink(client)

	// Retry initial enrollment with backoff if the cloud server is starting up
	for {
		regCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		_, regErr := client.EnsureRegistered(regCtx)
		cancel()
		if regErr == nil {
			break
		}
		if ctx.Err() != nil {
			return
		}
		log.Printf("registration attempt failed (%v); retrying in 5s...", regErr)
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}

	log.Printf("starting rasp-sms-agent v%s (server=%s globs=%v)", config.Version, cfg.ServerURL, cfg.DeviceGlobs)

	go mgr.Run(ctx)
	client.Run(ctx)

	mgr.StopAll()
	log.Printf("shutdown complete")
}
