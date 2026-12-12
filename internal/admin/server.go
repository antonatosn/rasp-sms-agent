// Package admin serves an optional loopback-friendly HTTP server exposing
// /healthz, /readyz, Prometheus /metrics, and opt-in /debug/pprof endpoints.
package admin

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/pprof"
	"strings"
	"time"

	"github.com/antonatosn/rasp-sms-agent/internal/config"
	"github.com/antonatosn/rasp-sms-agent/internal/modem"
	"github.com/antonatosn/rasp-sms-agent/internal/transport"
)

// StatusProvider supplies live runtime metrics and modem snapshots to admin endpoints.
type StatusProvider struct {
	TransportStats func() transport.ClientStats
	ModemStats     func() modem.ManagerStats
	Snapshots      func() []transport.ModemSnapshot
}

type healthResponse struct {
	Status    string `json:"status"`
	Version   string `json:"version"`
	Commit    string `json:"commit"`
	BuildDate string `json:"build_date"`
	UptimeSec int64  `json:"uptime_sec"`
}

type readyResponse struct {
	Ready          bool `json:"ready"`
	Connected      bool `json:"connected"`
	ModemsAttached int  `json:"modems_attached"`
	ModemsReady    int  `json:"modems_ready"`
}

// NewHandler constructs an isolated http.Handler (never mutating http.DefaultServeMux).
func NewHandler(p StatusProvider, enablePprof bool) http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		var uptime int64
		if p.TransportStats != nil {
			uptime = p.TransportStats().UptimeSec
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.MarshalWrite(w, healthResponse{
			Status:    "ok",
			Version:   config.Version,
			Commit:    config.Commit,
			BuildDate: config.BuildDate,
			UptimeSec: uptime,
		})
	})

	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		var ts transport.ClientStats
		if p.TransportStats != nil {
			ts = p.TransportStats()
		}
		var ms modem.ManagerStats
		if p.ModemStats != nil {
			ms = p.ModemStats()
		}
		resp := readyResponse{
			Ready:          ts.Connected,
			Connected:      ts.Connected,
			ModemsAttached: ms.Attached,
			ModemsReady:    ms.Ready,
		}
		w.Header().Set("Content-Type", "application/json")
		if !resp.Ready {
			w.WriteHeader(http.StatusServiceUnavailable)
		} else {
			w.WriteHeader(http.StatusOK)
		}
		_ = json.MarshalWrite(w, resp)
	})

	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, _ *http.Request) {
		var ts transport.ClientStats
		if p.TransportStats != nil {
			ts = p.TransportStats()
		}
		var ms modem.ManagerStats
		if p.ModemStats != nil {
			ms = p.ModemStats()
		}
		var snaps []transport.ModemSnapshot
		if p.Snapshots != nil {
			snaps = p.Snapshots()
		}

		var b strings.Builder
		b.Grow(1024)
		fmt.Fprintf(&b, "# HELP rasp_sms_agent_info Agent build information.\n# TYPE rasp_sms_agent_info gauge\n")
		fmt.Fprintf(&b, "rasp_sms_agent_info{version=%q,commit=%q} 1\n", promEscape(config.Version), promEscape(config.Commit))
		fmt.Fprintf(&b, "# HELP rasp_sms_agent_connected Whether the agent is connected to the RaspSMS server (1=yes, 0=no).\n# TYPE rasp_sms_agent_connected gauge\n")
		if ts.Connected {
			b.WriteString("rasp_sms_agent_connected 1\n")
		} else {
			b.WriteString("rasp_sms_agent_connected 0\n")
		}
		fmt.Fprintf(&b, "# HELP rasp_sms_agent_uptime_seconds Agent uptime in seconds.\n# TYPE rasp_sms_agent_uptime_seconds gauge\n")
		fmt.Fprintf(&b, "rasp_sms_agent_uptime_seconds %d\n", ts.UptimeSec)
		fmt.Fprintf(&b, "# HELP rasp_sms_agent_ws_reconnects_total Total WebSocket reconnection attempts.\n# TYPE rasp_sms_agent_ws_reconnects_total counter\n")
		fmt.Fprintf(&b, "rasp_sms_agent_ws_reconnects_total %d\n", ts.WSReconnects)
		fmt.Fprintf(&b, "# HELP rasp_sms_agent_events_sent_total Total events delivered to the server.\n# TYPE rasp_sms_agent_events_sent_total counter\n")
		fmt.Fprintf(&b, "rasp_sms_agent_events_sent_total %d\n", ts.EventsSent)
		fmt.Fprintf(&b, "# HELP rasp_sms_agent_events_failed_total Total event delivery failures.\n# TYPE rasp_sms_agent_events_failed_total counter\n")
		fmt.Fprintf(&b, "rasp_sms_agent_events_failed_total %d\n", ts.EventsFailed)
		fmt.Fprintf(&b, "# HELP rasp_sms_agent_modems_attached Number of attached USB modems.\n# TYPE rasp_sms_agent_modems_attached gauge\n")
		fmt.Fprintf(&b, "rasp_sms_agent_modems_attached %d\n", ms.Attached)
		fmt.Fprintf(&b, "# HELP rasp_sms_agent_modems_ready Number of SIM-ready USB modems.\n# TYPE rasp_sms_agent_modems_ready gauge\n")
		fmt.Fprintf(&b, "rasp_sms_agent_modems_ready %d\n", ms.Ready)
		fmt.Fprintf(&b, "# HELP rasp_sms_agent_sms_received_total Total inbound SMS acknowledged by the server.\n# TYPE rasp_sms_agent_sms_received_total counter\n")
		fmt.Fprintf(&b, "rasp_sms_agent_sms_received_total %d\n", ms.SMSReceived)
		fmt.Fprintf(&b, "# HELP rasp_sms_agent_sms_sent_total Total outbound SMS transmitted.\n# TYPE rasp_sms_agent_sms_sent_total counter\n")
		fmt.Fprintf(&b, "rasp_sms_agent_sms_sent_total %d\n", ms.SMSSent)
		fmt.Fprintf(&b, "# HELP rasp_sms_agent_sms_failed_total Total outbound SMS send failures.\n# TYPE rasp_sms_agent_sms_failed_total counter\n")
		fmt.Fprintf(&b, "rasp_sms_agent_sms_failed_total %d\n", ms.SMSFailed)

		if len(snaps) > 0 {
			b.WriteString("# HELP rasp_sms_agent_modem_sim_used Stored SMS count on SIM.\n# TYPE rasp_sms_agent_modem_sim_used gauge\n")
			for _, s := range snaps {
				fmt.Fprintf(&b, "rasp_sms_agent_modem_sim_used{modem_key=%q,network=%q} %d\n",
					promEscape(s.ModemKey), promEscape(s.NetName), s.SIMUsed)
			}
			b.WriteString("# HELP rasp_sms_agent_modem_signal_dbm Modem RF signal strength in dBm.\n# TYPE rasp_sms_agent_modem_signal_dbm gauge\n")
			for _, s := range snaps {
				if s.SignalDBm != nil {
					fmt.Fprintf(&b, "rasp_sms_agent_modem_signal_dbm{modem_key=%q,network=%q} %d\n",
						promEscape(s.ModemKey), promEscape(s.NetName), *s.SignalDBm)
				}
			}
		}

		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(b.String()))
	})

	if enablePprof {
		mux.HandleFunc("GET /debug/pprof/", pprof.Index)
		mux.HandleFunc("GET /debug/pprof/cmdline", pprof.Cmdline)
		mux.HandleFunc("GET /debug/pprof/profile", pprof.Profile)
		mux.HandleFunc("GET /debug/pprof/symbol", pprof.Symbol)
		mux.HandleFunc("GET /debug/pprof/trace", pprof.Trace)
	}

	return mux
}

func promEscape(v string) string {
	v = strings.ReplaceAll(v, `\`, `\\`)
	v = strings.ReplaceAll(v, "\n", `\n`)
	return strings.ReplaceAll(v, `"`, `\"`)
}

// ListenAndServe runs the admin HTTP server until ctx is cancelled, shutting down gracefully.
func ListenAndServe(ctx context.Context, addr string, p StatusProvider, enablePprof bool, logger *slog.Logger) error {
	if logger == nil {
		logger = slog.Default().With("component", "admin")
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("listen admin %s: %w", addr, err)
	}

	srv := &http.Server{
		Handler:           NewHandler(p, enablePprof),
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      35 * time.Second, // Allows 30s CPU pprof captures when enabled.
		IdleTimeout:       30 * time.Second,
	}

	stop := context.AfterFunc(ctx, func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	})
	defer stop()

	logger.Info("admin HTTP server listening", "addr", ln.Addr().String(), "pprof", enablePprof)
	err = srv.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
