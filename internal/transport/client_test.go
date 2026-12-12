package transport

import (
	"context"
	"encoding/json/v2"
	"errors"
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
	cmdResultCh := make(chan CommandResult, 4)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/agents/register":
			if r.Header.Get("Authorization") != "Bearer agt_enroll_secret" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			_ = json.MarshalWrite(w, RegisterResponse{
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
			defer func() { _ = conn.Close() }()
			writeFrame := func(v any) {
				if raw, err := json.Marshal(v); err == nil {
					_ = conn.WriteMessage(websocket.TextMessage, raw)
				}
			}
			writeFrame(map[string]any{"type": "hello_ack", "ok": true, "agent_id": "rpi-test-01"})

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
					// Dispatch a test AT command over WS.
					writeFrame(ServerCommand{
						Type:     "at",
						CmdID:    "cmd-ws-1",
						ModemKey: "202010000000001",
						Command:  "AT+CSQ",
					})
				case "sms_received":
					evID, _ := env["event_id"].(string)
					writeFrame(EventAck{Type: "event_ack", EventID: evID, OK: true, InboxID: 42})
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

	ctx, cancel := context.WithCancel(t.Context())

	creds, err := client.EnsureRegistered(ctx)
	if err != nil || creds.AgentID != "rpi-test-01" || creds.APIKey != "agt_persisted_key" {
		t.Fatalf("EnsureRegistered failed: creds=%+v err=%v", creds, err)
	}

	var runWG sync.WaitGroup
	runWG.Go(func() {
		client.Run(ctx)
	})
	defer func() {
		cancel()
		runWG.Wait()
	}()

	select {
	case res := <-cmdResultCh:
		if !res.OK || res.CmdID != "cmd-ws-1" || !strings.Contains(res.Response, "+CSQ: 24") {
			t.Fatalf("unexpected cmd_result: %+v", res)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for cmd_result over WebSocket")
	}

	// Verify SendEventWaitACK correlates event_ack over WebSocket.
	ackCtx, ackCancel := context.WithTimeout(ctx, 2*time.Second)
	defer ackCancel()
	ack, err := client.SendEventWaitACK(ackCtx, "evt_test_1", SMSReceivedEvent{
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
	gotCmdResult := make(chan CommandResult, 2)
	sentOnce := false

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/agents/heartbeat":
			var cmds []ServerCommand
			if !sentOnce {
				sentOnce = true
				cmds = []ServerCommand{{Type: "scan", CmdID: "http-scan-1"}}
			}
			_ = json.MarshalWrite(w, HeartbeatResponse{OK: true, Commands: cmds})
		case "/api/agents/events":
			var env map[string]any
			_ = json.UnmarshalRead(r.Body, &env)
			if env["type"] == "cmd_result" {
				raw, _ := json.Marshal(env)
				var cr CommandResult
				_ = json.Unmarshal(raw, &cr)
				gotCmdResult <- cr
			}
			_ = json.MarshalWrite(w, EventAck{Type: "event_ack", EventID: "evt_http_1", OK: true, InboxID: 99})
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

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()

	// Disconnected SendEventWaitACK returns ErrNotConnected.
	if _, err := client.SendEventWaitACK(ctx, "evt_offline", SMSReceivedEvent{Type: "sms_received"}); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("expected ErrNotConnected, got %v", err)
	}

	client.connMu.Lock()
	client.useHTTP = true
	client.connMu.Unlock()

	var wg sync.WaitGroup
	client.doHTTPHeartbeat(ctx, &wg)
	select {
	case cr := <-gotCmdResult:
		if !cr.OK || cr.CmdID != "http-scan-1" {
			t.Fatalf("unexpected HTTP fallback cmd_result: %+v", cr)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for HTTP fallback cmd_result")
	}
	wg.Wait()

	ack, err := client.SendEventWaitACK(ctx, "evt_http_1", SMSReceivedEvent{
		Type:    "sms_received",
		EventID: "evt_http_1",
		Text:    "via http",
	})
	if err != nil || !ack.OK || ack.InboxID != 99 {
		t.Fatalf("HTTP SendEventWaitACK failed: ack=%+v err=%v", ack, err)
	}
}

func TestProtocolJSONWireCompatibility(t *testing.T) {
	// Verify embedded HostInfo flattens into top-level JSON fields, Go 1.27
	// embedded struct literals work cleanly, and nil slices marshal as [].
	ev := HelloEvent{
		Type:         "hello",
		Hostname:     "pi-edge-01",
		OS:           "linux",
		Arch:         "arm64",
		AgentVersion: "1.1.0",
		UptimeSec:    120,
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		t.Fatalf("json.Marshal(HelloEvent) failed: %v", err)
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatalf("json.Unmarshal failed: %v", err)
	}
	if obj["type"] != "hello" || obj["hostname"] != "pi-edge-01" || obj["agent_version"] != "1.1.0" {
		t.Fatalf("unexpected flattened HelloEvent JSON: %s", raw)
	}
	if _, ok := obj["label"]; ok {
		t.Fatalf("expected empty label to be omitted via omitzero: %s", raw)
	}

	// Verify nil Modems slice encodes as [] in encoding/json/v2.
	invRaw, err := json.Marshal(InventoryEvent{Type: "inventory", Modems: nil})
	if err != nil {
		t.Fatalf("json.Marshal(InventoryEvent) failed: %v", err)
	}
	if !strings.Contains(string(invRaw), `"modems":[]`) {
		t.Fatalf("expected nil Modems to marshal as [], got %s", invRaw)
	}

	// Verify SIM wire field names match rasp-sms-backend schema.
	snapRaw, err := json.Marshal(ModemSnapshot{
		ModemKey: "202010000000001",
		SIMUsed:  2,
		SIMSize:  30,
		Ready:    true,
	})
	if err != nil {
		t.Fatalf("json.Marshal(ModemSnapshot) failed: %v", err)
	}
	s := string(snapRaw)
	if !strings.Contains(s, `"sim_used":2`) || !strings.Contains(s, `"sim_size":30`) {
		t.Fatalf("unexpected ModemSnapshot wire JSON: %s", s)
	}
}

func TestRegistrationModesErrorsAndHTTPFallbackWindow(t *testing.T) {
	t.Run("missing_credentials_error", func(t *testing.T) {
		c, err := NewClient(&config.Config{ServerURL: "http://127.0.0.1:9999", StateDir: t.TempDir()}, nil, nil, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.EnsureRegistered(t.Context()); !errors.Is(err, ErrMissingCredentials) {
			t.Fatalf("expected ErrMissingCredentials, got %v", err)
		}
		if _, err := c.postHTTPEvent(t.Context(), map[string]string{"type": "ping"}); !errors.Is(err, ErrNotRegistered) {
			t.Fatalf("expected ErrNotRegistered, got %v", err)
		}
	})

	t.Run("invalid_server_url", func(t *testing.T) {
		if _, err := NewClient(&config.Config{ServerURL: "ftp://bad.local"}, nil, nil, nil, nil); err == nil {
			t.Fatal("expected error for unsupported scheme")
		}
	})

	t.Run("preissued_api_key_and_override_urls", func(t *testing.T) {
		c, err := NewClient(
			&config.Config{
				ServerURL: "https://sms.example.com",
				AgentID:   "preissued-01",
				APIKey:    "agt_preissued_secret",
				StateDir:  t.TempDir(),
			},
			&config.Credentials{
				ServerURL: "https://sms.example.com",
				WSURL:     "wss://custom.example.com/ws",
				HTTPBase:  "https://custom.example.com/api",
			},
			nil, nil, nil,
		)
		if err != nil {
			t.Fatal(err)
		}
		if c.wsURL != "wss://custom.example.com/ws" || c.httpBase != "https://custom.example.com/api" {
			t.Fatalf("expected credential endpoint overrides, got ws=%q http=%q", c.wsURL, c.httpBase)
		}
		creds, err := c.EnsureRegistered(t.Context())
		if err != nil || creds.AgentID != "preissued-01" || creds.APIKey != "agt_preissued_secret" {
			t.Fatalf("preissued EnsureRegistered failed: creds=%+v err=%v", creds, err)
		}
		// Second call returns cached credentials immediately.
		creds2, err := c.EnsureRegistered(t.Context())
		if err != nil || creds2 != creds {
			t.Fatalf("cached EnsureRegistered mismatch: %+v err=%v", creds2, err)
		}
	})

	t.Run("register_server_errors", func(t *testing.T) {
		mode := "http500"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch mode {
			case "http500":
				http.Error(w, "boom", http.StatusInternalServerError)
			case "not_ok":
				_ = json.MarshalWrite(w, RegisterResponse{OK: false, Detail: "expired token"})
			case "event500":
				http.Error(w, "db down", http.StatusServiceUnavailable)
			}
		}))
		defer srv.Close()

		c, err := NewClient(&config.Config{
			ServerURL:   srv.URL,
			EnrollToken: "agt_enroll_bad",
			StateDir:    t.TempDir(),
		}, nil, nil, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.EnsureRegistered(t.Context()); err == nil || !strings.Contains(err.Error(), "500") {
			t.Fatalf("expected HTTP 500 error, got %v", err)
		}

		mode = "not_ok"
		if _, err := c.EnsureRegistered(t.Context()); err == nil || !strings.Contains(err.Error(), "expired token") {
			t.Fatalf("expected register detail error, got %v", err)
		}

		mode = "event500"
		c.creds = &config.Credentials{AgentID: "a1", APIKey: "k1", ServerURL: srv.URL}
		if _, err := c.postHTTPEvent(t.Context(), PingEvent{Type: "ping"}); err == nil || !strings.Contains(err.Error(), "503") {
			t.Fatalf("expected 503 error on postHTTPEvent, got %v", err)
		}
	})

	t.Run("run_enters_http_fallback_window_and_unblocks_waiters", func(t *testing.T) {
		hbHit := make(chan struct{}, 4)
		reconnectHit := make(chan struct{}, 2)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/agents/ws":
				http.Error(w, "ws blocked", http.StatusForbidden)
			case "/api/agents/heartbeat":
				select {
				case hbHit <- struct{}{}:
				default:
				}
				_ = json.MarshalWrite(w, HeartbeatResponse{OK: true})
			case "/api/agents/events":
				_ = json.MarshalWrite(w, EventAck{Type: "event_ack", OK: true})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		c, err := NewClient(
			&config.Config{
				ServerURL:         srv.URL,
				StateDir:          t.TempDir(),
				HeartbeatInterval: 40 * time.Millisecond,
			},
			&config.Credentials{AgentID: "fb-1", APIKey: "agt_fb", ServerURL: srv.URL},
			func() []ModemSnapshot { return nil },
			nil,
			func() {
				select {
				case reconnectHit <- struct{}{}:
				default:
				}
			},
		)
		if err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(t.Context())
		var wg sync.WaitGroup
		wg.Go(func() {
			c.runHTTPFallbackWindow(ctx, 2*time.Second)
		})

		select {
		case <-hbHit:
		case <-time.After(2 * time.Second):
			cancel()
			t.Fatal("timed out waiting for HTTP fallback heartbeat")
		}
		select {
		case <-reconnectHit:
		case <-time.After(2 * time.Second):
			cancel()
			t.Fatal("timed out waiting for reconnect hook in HTTP fallback")
		}

		// Also verify failAllAckWaiters unblocks pending waiters and Stats/SendAsync bounded behavior.
		waiter := make(chan EventAck, 1)
		c.ackMu.Lock()
		c.ackWaiters["evt_pending"] = waiter
		c.ackMu.Unlock()
		c.failAllAckWaiters("disconnected")
		ack := <-waiter
		if ack.OK || ack.Error != "disconnected" {
			t.Fatalf("unexpected failed ack: %+v", ack)
		}
		if st := c.Stats(); !st.Connected {
			t.Fatalf("expected Connected=true during HTTP fallback, got %+v", st)
		}
		// Ephemeral AT logs are skipped when offline and bounded dispatcher accepts events without blocking.
		c.SendAsync(ATLogEvent{Type: "at_log", Line: "trace"})
		c.asyncRunning.Store(true)
		for range 140 {
			c.SendAsync(PingEvent{Type: "ping"})
		}
		c.asyncRunning.Store(false)

		cancel()
		wg.Wait()
	})
}
