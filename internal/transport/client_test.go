package transport

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/antonatosn/rasp-sms-agent/internal/config"
)

func TestRegistrationAndWebSocketSession(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}

	var mu sync.Mutex
	var gotHello, gotInventory bool
	var cmdResultCh = make(chan CommandResult, 4)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/agents/register":
			if r.Header.Get("Authorization") != "Bearer agt_enroll_secret" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(RegisterResponse{
				OK:      true,
				AgentID: "rpi-test-01",
				APIKey:  "agt_persisted_key",
			})

		case "/api/agents/ws":
			if r.Header.Get("Authorization") != "Bearer agt_persisted_key" || r.Header.Get("X-Agent-ID") != "rpi-test-01" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			_ = conn.WriteJSON(map[string]any{"type": "hello_ack", "ok": true, "agent_id": "rpi-test-01"})

			for {
				_, raw, err := conn.ReadMessage()
				if err != nil {
					return
				}
				var env map[string]any
				if err := json.Unmarshal(raw, &env); err != nil {
					continue
				}
				switch env["type"] {
				case "hello":
					mu.Lock()
					gotHello = true
					mu.Unlock()
				case "inventory":
					mu.Lock()
					gotInventory = true
					mu.Unlock()
					// Dispatch a test AT command over WS
					_ = conn.WriteJSON(ServerCommand{
						Type:     "at",
						CmdID:    "cmd-ws-1",
						ModemKey: "202010000000001",
						Command:  "AT+CSQ",
					})
				case "sms_received":
					evID, _ := env["event_id"].(string)
					_ = conn.WriteJSON(EventAck{Type: "event_ack", EventID: evID, OK: true, InboxID: 42})
				case "cmd_result":
					var cr CommandResult
					_ = json.Unmarshal(raw, &cr)
					cmdResultCh <- cr
				}
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := &config.Config{
		ServerURL:         srv.URL,
		EnrollToken:       "agt_enroll_secret",
		StateDir:          t.TempDir(),
		TelemetryInterval: 5 * time.Second,
		HeartbeatInterval: 1 * time.Second,
	}

	client, err := NewClient(
		cfg,
		nil,
		func() []ModemSnapshot {
			return []ModemSnapshot{{ModemKey: "202010000000001", IMSI: "202010000000001", TTYPath: "/dev/ttyUSB0", Ready: true}}
		},
		func(_ context.Context, cmd ServerCommand) CommandResult {
			return CommandResult{Type: "cmd_result", CmdID: cmd.CmdID, ModemKey: cmd.ModemKey, OK: true, Response: "+CSQ: 24,0"}
		},
		nil,
	)
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	creds, err := client.EnsureRegistered(ctx)
	if err != nil || creds.AgentID != "rpi-test-01" || creds.APIKey != "agt_persisted_key" {
		t.Fatalf("EnsureRegistered failed: creds=%+v err=%v", creds, err)
	}

	go client.Run(ctx)

	select {
	case res := <-cmdResultCh:
		if !res.OK || res.CmdID != "cmd-ws-1" || !strings.Contains(res.Response, "+CSQ: 24") {
			t.Fatalf("unexpected cmd_result: %+v", res)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for cmd_result over WebSocket")
	}

	// Verify SendEventWaitACK correlates event_ack over WebSocket
	ackCtx, ackCancel := context.WithTimeout(ctx, 2*time.Second)
	defer ackCancel()
	ack, err := client.SendEventWaitACK(ackCtx, "evt_test_1", SmsReceivedEvent{
		Type:     "sms_received",
		EventID:  "evt_test_1",
		ModemKey: "202010000000001",
		Sender:   "+306912345678",
		Text:     "Hello cloud",
	})
	if err != nil || !ack.OK || ack.InboxID != 42 {
		t.Fatalf("SendEventWaitACK failed: ack=%+v err=%v", ack, err)
	}

	mu.Lock()
	h, inv := gotHello, gotInventory
	mu.Unlock()
	if !h || !inv {
		t.Fatalf("expected hello=%v and inventory=%v", h, inv)
	}
}

func TestHTTPFallbackHeartbeatAndEventAck(t *testing.T) {
	var gotCmdResult = make(chan CommandResult, 2)
	sentOnce := false

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/agents/heartbeat":
			var cmds []ServerCommand
			if !sentOnce {
				sentOnce = true
				cmds = []ServerCommand{{Type: "scan", CmdID: "http-scan-1"}}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "commands": cmds})
		case "/api/agents/events":
			var env map[string]any
			_ = json.NewDecoder(r.Body).Decode(&env)
			if env["type"] == "cmd_result" {
				raw, _ := json.Marshal(env)
				var cr CommandResult
				_ = json.Unmarshal(raw, &cr)
				gotCmdResult <- cr
			}
			_ = json.NewEncoder(w).Encode(EventAck{Type: "event_ack", EventID: "evt_http_1", OK: true, InboxID: 99})
		default:
			http.Error(w, "ws disabled", http.StatusForbidden)
		}
	}))
	defer srv.Close()

	cfg := &config.Config{
		ServerURL:         srv.URL,
		AgentID:           "rpi-http",
		APIKey:            "agt_http_key",
		StateDir:          t.TempDir(),
		HeartbeatInterval: 200 * time.Millisecond,
	}
	client, err := NewClient(
		cfg,
		&config.Credentials{AgentID: "rpi-http", APIKey: "agt_http_key", ServerURL: srv.URL},
		func() []ModemSnapshot { return nil },
		func(_ context.Context, cmd ServerCommand) CommandResult {
			return CommandResult{Type: "cmd_result", CmdID: cmd.CmdID, OK: true}
		},
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	client.connMu.Lock()
	client.useHTTP = true
	client.connMu.Unlock()

	client.doHTTPHeartbeat(ctx)
	select {
	case cr := <-gotCmdResult:
		if !cr.OK || cr.CmdID != "http-scan-1" {
			t.Fatalf("unexpected HTTP fallback cmd_result: %+v", cr)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for HTTP fallback cmd_result")
	}

	ack, err := client.SendEventWaitACK(ctx, "evt_http_1", SmsReceivedEvent{
		Type:    "sms_received",
		EventID: "evt_http_1",
		Text:    "via http",
	})
	if err != nil || !ack.OK || ack.InboxID != 99 {
		t.Fatalf("HTTP SendEventWaitACK failed: ack=%+v err=%v", ack, err)
	}
}
