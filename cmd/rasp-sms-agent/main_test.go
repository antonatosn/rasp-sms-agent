package main

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/antonatosn/rasp-sms-agent/internal/config"
	"github.com/antonatosn/rasp-sms-agent/internal/transport"
)

func TestRunFlagsAndValidation(t *testing.T) {
	t.Run("version_flag", func(t *testing.T) {
		if code := run(t.Context(), []string{"--version"}); code != 0 {
			t.Fatalf("run(--version) = %d, want 0", code)
		}
	})

	t.Run("invalid_flag", func(t *testing.T) {
		if code := run(t.Context(), []string{"--not-a-real-flag"}); code != 2 {
			t.Fatalf("run(invalid flag) = %d, want 2", code)
		}
	})

	t.Run("missing_server_url", func(t *testing.T) {
		t.Setenv("AGENT_SERVER", "")
		if code := run(t.Context(), []string{"--state-dir", t.TempDir()}); code != 2 {
			t.Fatalf("run(missing server) = %d, want 2", code)
		}
	})

	t.Run("corrupt_credentials_and_bad_server_scheme", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "credentials.json"), []byte("{bad json"), 0o600); err != nil {
			t.Fatal(err)
		}
		if code := run(t.Context(), []string{"--server", "ftp://invalid.example.com", "--state-dir", dir}); code != 1 {
			t.Fatalf("run(bad scheme) = %d, want 1", code)
		}
	})
}

func TestRunRegistrationRetryAndGracefulShutdown(t *testing.T) {
	t.Run("registration_cancelled_during_retry", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		}))
		defer srv.Close()

		ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
		defer cancel()

		code := run(ctx, []string{
			"--server", srv.URL,
			"--enroll-token", "agt_enroll_retry",
			"--state-dir", t.TempDir(),
			"--device-globs", filepath.Join(t.TempDir(), "none*"),
			"--verbose",
		})
		if code != 0 {
			t.Fatalf("expected clean exit 0 on cancel, got %d", code)
		}
	})

	t.Run("full_enroll_ws_and_shutdown_with_persisted_server", func(t *testing.T) {
		upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
		wsConnected := make(chan struct{}, 1)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/agents/register":
				_ = json.MarshalWrite(w, transport.RegisterResponse{
					OK:      true,
					AgentID: "main-test-agent",
					APIKey:  "agt_main_key",
				})
			case "/api/agents/ws":
				conn, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					return
				}
				defer func() { _ = conn.Close() }()
				select {
				case wsConnected <- struct{}{}:
				default:
				}
				for {
					if _, _, err := conn.ReadMessage(); err != nil {
						return
					}
				}
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		stateDir := t.TempDir()
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan int, 1)
		go func() {
			done <- run(ctx, []string{
				"--server", srv.URL,
				"--enroll-token", "agt_enroll_ok",
				"--state-dir", stateDir,
				"--device-globs", filepath.Join(t.TempDir(), "ttyNONE*"),
				"--scan-interval", "200ms",
				"--telemetry-interval", "1s",
				"--log-format", "json",
				"--metrics-addr", "127.0.0.1:0",
			})
		}()

		select {
		case <-wsConnected:
		case <-time.After(3 * time.Second):
			cancel()
			t.Fatal("timed out waiting for agent WS connection")
		}
		cancel()

		select {
		case code := <-done:
			if code != 0 {
				t.Fatalf("expected exit 0 on graceful shutdown, got %d", code)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for agent shutdown")
		}

		// Verify second run loads server URL directly from persisted credentials.json.
		creds, err := config.LoadCredentials(filepath.Join(stateDir, "credentials.json"))
		if err != nil || creds == nil || creds.AgentID != "main-test-agent" {
			t.Fatalf("expected persisted credentials, got %+v err=%v", creds, err)
		}

		ctx2, cancel2 := context.WithCancel(t.Context())
		done2 := make(chan int, 1)
		t.Setenv("AGENT_SERVER", "")
		go func() {
			done2 <- run(ctx2, []string{
				"--state-dir", stateDir,
				"--device-globs", filepath.Join(t.TempDir(), "ttyNONE*"),
			})
		}()

		select {
		case <-wsConnected:
		case <-time.After(3 * time.Second):
			cancel2()
			t.Fatal("timed out waiting for second run WS connection")
		}
		cancel2()

		if code := <-done2; code != 0 {
			t.Fatalf("expected exit 0 on second run shutdown, got %d", code)
		}
	})
}
