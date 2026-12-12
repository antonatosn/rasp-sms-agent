package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
		if got := cfg.CredentialsPath(); !strings.HasSuffix(got, "credentials.json") {
			t.Fatalf("unexpected CredentialsPath: %q", got)
		}

		verCfg, err := ParseFlags([]string{"--version"})
		if err != nil || !verCfg.ShowVersion {
			t.Fatalf("expected --version to set ShowVersion, got %+v err=%v", verCfg, err)
		}
		if info := BuildInfoString(); !strings.HasPrefix(info, "rasp-sms-agent ") {
			t.Fatalf("unexpected BuildInfoString: %q", info)
		}
		if DefaultStateDir() == "" || DefaultDeviceGlobsCSV() == "" {
			t.Fatal("expected non-empty OS defaults")
		}
	})

	t.Run("env_defaults_and_fallbacks", func(t *testing.T) {
		t.Setenv("AGENT_SERVER", "https://env.example.com/")
		t.Setenv("AGENT_SIM_PIN", "4321")
		t.Setenv("AGENT_BAUD", "not-an-int")
		t.Setenv("AGENT_SCAN_INTERVAL", "5s")
		t.Setenv("AGENT_POLL_INTERVAL", "bad-duration")
		t.Setenv("AGENT_VERBOSE", "yes")
		t.Setenv("AGENT_TLS_INSECURE", "1")
		t.Setenv("AGENT_LOG_FORMAT", "JSON")
		t.Setenv("AGENT_METRICS_ADDR", "127.0.0.1:9108")
		t.Setenv("AGENT_PPROF", "true")
		t.Setenv("AGENT_IDLE_POLL_INTERVAL", "20s")
		t.Setenv("AGENT_DEVICE_GLOBS", " , ")

		cfg, err := ParseFlags(nil)
		if err != nil {
			t.Fatalf("ParseFlags from env failed: %v", err)
		}
		if cfg.ServerURL != "https://env.example.com" || cfg.SIMPIN != "4321" {
			t.Fatalf("unexpected server/pin: %+v", cfg)
		}
		if cfg.BaudRate != 115200 || cfg.ScanInterval != 5*time.Second || cfg.PollInterval != 2*time.Second || cfg.IdlePollInterval != 20*time.Second {
			t.Fatalf("unexpected fallback values: baud=%d scan=%v poll=%v idle=%v", cfg.BaudRate, cfg.ScanInterval, cfg.PollInterval, cfg.IdlePollInterval)
		}
		if !cfg.Verbose || !cfg.TLSInsecure || len(cfg.DeviceGlobs) == 0 || cfg.LogFormat != "json" || cfg.MetricsAddr != "127.0.0.1:9108" || !cfg.EnablePprof {
			t.Fatalf("unexpected bool/glob/admin defaults: %+v", cfg)
		}
	})

	t.Run("parse_error", func(t *testing.T) {
		if _, err := ParseFlags([]string{"--unknown-flag"}); err == nil {
			t.Fatal("expected error for unknown flag")
		}
	})

	t.Run("derive_endpoints", func(t *testing.T) {
		cases := []struct {
			name     string
			input    string
			wantWS   string
			wantHTTP string
			wantErr  error
			anyErr   bool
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
				name:     "bare_host_defaults_https",
				input:    "sms.example.com/api/agents/ws",
				wantWS:   "wss://sms.example.com/api/agents/ws",
				wantHTTP: "https://sms.example.com/api/agents",
			},
			{
				name:     "ws_scheme_strips_api_agents",
				input:    "ws://10.0.0.2:8080/api/agents",
				wantWS:   "ws://10.0.0.2:8080/api/agents/ws",
				wantHTTP: "http://10.0.0.2:8080/api/agents",
			},
			{
				name:    "empty_server",
				input:   "   ",
				wantErr: ErrMissingServerURL,
			},
			{
				name:   "unsupported_scheme",
				input:  "ftp://sms.example.com",
				anyErr: true,
			},
			{
				name:   "missing_host",
				input:  "https://",
				anyErr: true,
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
				if tc.anyErr {
					if err == nil {
						t.Fatalf("DeriveEndpoints(%q) expected error, got nil", tc.input)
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

func TestIdentityAndHostHelpers(t *testing.T) {
	if got := SanitizeAgentID("   "); got != "" {
		t.Fatalf("expected empty sanitized ID, got %q", got)
	}
	longID := strings.Repeat("a", 80)
	if got := SanitizeAgentID(longID); len(got) != 64 {
		t.Fatalf("expected 64-char truncation, got %d", len(got))
	}

	if got := DefaultAgentID("rpi-office", "abcdef123456"); got != "rpi-office" {
		t.Fatalf("unexpected DefaultAgentID from hostname: %q", got)
	}
	if got := DefaultAgentID("x", "abcdef123456"); got != "agent-abcdef12" {
		t.Fatalf("unexpected DefaultAgentID from machineID: %q", got)
	}
	if got := DefaultAgentID("", "short"); got != "sms-agent" {
		t.Fatalf("unexpected fallback DefaultAgentID: %q", got)
	}

	mid := MachineID()
	if len(mid) != 32 {
		t.Fatalf("expected 32-char hex MachineID, got %q", mid)
	}
	if ip := LocalIP(); ip == "" {
		t.Fatal("expected non-empty LocalIP")
	}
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

	// Incomplete JSON credentials return (nil, nil).
	incompletePath := filepath.Join(dir, "incomplete.json")
	if err := os.WriteFile(incompletePath, []byte(`{"agent_id":"only"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if inc, err := LoadCredentials(incompletePath); err != nil || inc != nil {
		t.Fatalf("expected (nil, nil) for incomplete credentials, got (%+v, %v)", inc, err)
	}

	// Corrupt JSON returns an error.
	corruptPath := filepath.Join(dir, "corrupt.json")
	if err := os.WriteFile(corruptPath, []byte(`{broken`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadCredentials(corruptPath); err == nil {
		t.Fatal("expected parse error for corrupt JSON")
	}

	// Missing file in an existing directory returns (nil, nil).
	if miss, err := LoadCredentials(filepath.Join(dir, "does-not-exist.json")); err != nil || miss != nil {
		t.Fatalf("expected (nil, nil) for missing file in existing dir, got (%+v, %v)", miss, err)
	}

	// SaveCredentials fails when parent directory is actually a file.
	blocker := filepath.Join(dir, "file-not-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SaveCredentials(filepath.Join(blocker, "credentials.json"), want); err == nil {
		t.Fatal("expected SaveCredentials to fail when parent is a file")
	}
}
