package admin

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/antonatosn/rasp-sms-agent/internal/modem"
	"github.com/antonatosn/rasp-sms-agent/internal/transport"
)

func TestAdminEndpointsAndMetrics(t *testing.T) {
	connected := false
	provider := StatusProvider{
		TransportStats: func() transport.ClientStats {
			return transport.ClientStats{
				Connected:    connected,
				WSReconnects: 2,
				EventsSent:   15,
				EventsFailed: 1,
				UptimeSec:    42,
			}
		},
		ModemStats: func() modem.ManagerStats {
			return modem.ManagerStats{
				Attached:    1,
				Ready:       1,
				SMSSent:     4,
				SMSReceived: 9,
				SMSFailed:   1,
			}
		},
		Snapshots: func() []transport.ModemSnapshot {
			return []transport.ModemSnapshot{{
				ModemKey:  "202010000000001",
				NetName:   "Cosmote",
				SIMUsed:   2,
				SignalDBm: new(-69),
				Ready:     true,
			}}
		},
	}

	h := NewHandler(provider, true)

	// /healthz returns 200 JSON.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/healthz status = %d, want 200", rec.Code)
	}
	var hr healthResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &hr); err != nil || hr.Status != "ok" || hr.UptimeSec != 42 {
		t.Fatalf("unexpected /healthz body: %s err=%v", rec.Body.String(), err)
	}

	// /readyz returns 503 when disconnected, 200 when connected.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("/readyz disconnected status = %d, want 503", rec.Code)
	}

	connected = true
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/readyz connected status = %d, want 200", rec.Code)
	}

	// /metrics returns Prometheus text exposition with expected metrics.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/metrics status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"rasp_sms_agent_connected 1",
		"rasp_sms_agent_ws_reconnects_total 2",
		"rasp_sms_agent_sms_received_total 9",
		"rasp_sms_agent_sms_sent_total 4",
		`rasp_sms_agent_modem_signal_dbm{modem_key="202010000000001",network="Cosmote"} -69`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("/metrics missing %q:\n%s", want, body)
		}
	}

	// /debug/pprof/ is mounted when enablePprof is true.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/debug/pprof/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/debug/pprof/ status = %d, want 200", rec.Code)
	}

	// ListenAndServe starts on ephemeral port and shuts down cleanly on cancel.
	ctx, cancel := context.WithTimeout(t.Context(), 80*time.Millisecond)
	defer cancel()
	if err := ListenAndServe(ctx, "127.0.0.1:0", provider, false, nil); err != nil {
		t.Fatalf("ListenAndServe failed: %v", err)
	}
}
