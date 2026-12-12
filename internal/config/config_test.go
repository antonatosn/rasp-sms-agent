package config

import (
	"errors"
	"path/filepath"
	"testing"
)

func TestParseFlagsAndDeriveEndpoints(t *testing.T) {
	t.Run("flags", func(t *testing.T) {
		cfg, err := ParseFlags([]string{
			"--server", "https://sms.example.com/",
			"--enroll-token", "agt_enroll_test123",
			"--agent-id", "Pi Office #1!",
			"--sim-pin", "1234",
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
		if cfg.SIMPIN != "1234" {
			t.Fatalf("unexpected SIMPIN: %q", cfg.SIMPIN)
		}
		if cfg.BaudRate != 9600 || len(cfg.DeviceGlobs) != 2 {
			t.Fatalf("unexpected baud/globs: %d %v", cfg.BaudRate, cfg.DeviceGlobs)
		}

		verCfg, err := ParseFlags([]string{"--version"})
		if err != nil || !verCfg.ShowVersion {
			t.Fatalf("expected --version to set ShowVersion, got %+v err=%v", verCfg, err)
		}
	})

	t.Run("env_defaults", func(t *testing.T) {
		t.Setenv("AGENT_SERVER", "https://env.example.com/")
		t.Setenv("AGENT_SIM_PIN", "4321")
		t.Setenv("AGENT_BAUD", "57600")
		t.Setenv("AGENT_VERBOSE", "true")

		cfg, err := ParseFlags(nil)
		if err != nil {
			t.Fatalf("ParseFlags from env failed: %v", err)
		}
		if cfg.ServerURL != "https://env.example.com" || cfg.SIMPIN != "4321" || cfg.BaudRate != 57600 || !cfg.Verbose {
			t.Fatalf("unexpected env config: %+v", cfg)
		}
	})

	t.Run("derive_endpoints", func(t *testing.T) {
		cases := []struct {
			name     string
			input    string
			wantWS   string
			wantHTTP string
			wantErr  error
		}{
			{
				name:     "https_subpath",
				input:    "https://sms.example.com/sub/",
				wantWS:   "wss://sms.example.com/sub/api/agents/ws",
				wantHTTP: "https://sms.example.com/sub/api/agents",
			},
			{
				name:     "http_local",
				input:    "http://127.0.0.1:8000",
				wantWS:   "ws://127.0.0.1:8000/api/agents/ws",
				wantHTTP: "http://127.0.0.1:8000/api/agents",
			},
			{
				name:    "empty_server",
				input:   "   ",
				wantErr: ErrMissingServerURL,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				ws, httpBase, err := DeriveEndpoints(tc.input)
				if tc.wantErr != nil {
					if !errors.Is(err, tc.wantErr) {
						t.Fatalf("DeriveEndpoints(%q) err = %v, want %v", tc.input, err, tc.wantErr)
					}
					return
				}
				if err != nil {
					t.Fatalf("DeriveEndpoints(%q) failed: %v", tc.input, err)
				}
				if ws != tc.wantWS || httpBase != tc.wantHTTP {
					t.Fatalf("DeriveEndpoints(%q) = (%q, %q), want (%q, %q)", tc.input, ws, httpBase, tc.wantWS, tc.wantHTTP)
				}
			})
		}
	})
}

func TestCredentialsSaveAndLoad(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "credentials.json")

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

	// Verify atomic replacement on overwrite.
	want.APIKey = "agt_rotated_key"
	if err := SaveCredentials(path, want); err != nil {
		t.Fatalf("SaveCredentials overwrite failed: %v", err)
	}
	got2, err := LoadCredentials(path)
	if err != nil || got2 == nil || got2.APIKey != "agt_rotated_key" {
		t.Fatalf("overwrite reload mismatch: got %+v err=%v", got2, err)
	}
}
