package config

import (
	"path/filepath"
	"testing"
)

func TestParseFlagsAndDeriveEndpoints(t *testing.T) {
	cfg, err := ParseFlags([]string{
		"--server", "https://sms.example.com/",
		"--enroll-token", "agt_enroll_test123",
		"--agent-id", "Pi Office #1!",
		"--baud", "9600",
		"--device-globs", "/dev/ttyUSB*, /dev/ttyACM*",
	})
	if err != nil {
		t.Fatalf("ParseFlags failed: %v", err)
	}
	if cfg.ServerURL != "https://sms.example.com" {
		t.Fatalf("unexpected ServerURL: %q", cfg.ServerURL)
	}
	if cfg.AgentID != "Pi-Office-1" {
		t.Fatalf("unexpected sanitized AgentID: %q", cfg.AgentID)
	}
	if cfg.BaudRate != 9600 || len(cfg.DeviceGlobs) != 2 {
		t.Fatalf("unexpected baud/globs: %d %v", cfg.BaudRate, cfg.DeviceGlobs)
	}

	ws, httpBase, err := DeriveEndpoints("https://sms.example.com/sub/")
	if err != nil {
		t.Fatalf("DeriveEndpoints failed: %v", err)
	}
	if ws != "wss://sms.example.com/sub/api/agents/ws" || httpBase != "https://sms.example.com/sub/api/agents" {
		t.Fatalf("unexpected endpoints: ws=%q http=%q", ws, httpBase)
	}

	ws2, http2, err := DeriveEndpoints("http://127.0.0.1:8000")
	if err != nil {
		t.Fatalf("DeriveEndpoints http failed: %v", err)
	}
	if ws2 != "ws://127.0.0.1:8000/api/agents/ws" || http2 != "http://127.0.0.1:8000/api/agents" {
		t.Fatalf("unexpected local endpoints: ws=%q http=%q", ws2, http2)
	}
}

func TestCredentialsSaveAndLoad(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "credentials.json")

	loaded, err := LoadCredentials(path)
	if err != nil || loaded != nil {
		t.Fatalf("expected nil credentials for missing file, got %+v err=%v", loaded, err)
	}

	want := &Credentials{
		AgentID:   "rpi-athens-01",
		APIKey:    "agt_secret_key",
		ServerURL: "https://sms.example.com",
	}
	if err := SaveCredentials(path, want); err != nil {
		t.Fatalf("SaveCredentials failed: %v", err)
	}

	got, err := LoadCredentials(path)
	if err != nil || got == nil {
		t.Fatalf("LoadCredentials failed: %v", err)
	}
	if got.AgentID != want.AgentID || got.APIKey != want.APIKey || got.ServerURL != want.ServerURL {
		t.Fatalf("loaded mismatch: got %+v want %+v", got, want)
	}
}
