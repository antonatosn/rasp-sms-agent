// Package config parses CLI flags and environment variables, derives server
// endpoints, and atomically persists agent credentials on disk.
package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Build metadata reported by --version, enrollment, and heartbeats.
// Production release builds override these via -ldflags "-X ...".
var (
	Version   = "1.2.0"
	Commit    = "dev"
	BuildDate = "unknown"
)

// BuildInfoString returns a single-line human-readable version banner.
func BuildInfoString() string {
	return fmt.Sprintf("rasp-sms-agent %s (commit=%s, built=%s, %s/%s)",
		Version, Commit, BuildDate, runtime.GOOS, runtime.GOARCH)
}

var (
	// ErrMissingServerURL is returned when no server URL is configured via flag, env, or credentials.
	ErrMissingServerURL = errors.New("server URL is required")

	sanitizeIDRe = regexp.MustCompile(`[^a-zA-Z0-9_-]+`)
)

// Config holds runtime configuration for the rasp-sms-agent daemon.
type Config struct {
	ServerURL         string
	EnrollToken       string
	AgentID           string
	APIKey            string
	Label             string
	StateDir          string
	DeviceGlobs       []string
	BaudRate          int
	SIMPIN            string
	TLSInsecure       bool
	ScanInterval      time.Duration
	PollInterval      time.Duration
	IdlePollInterval  time.Duration
	TelemetryInterval time.Duration
	HeartbeatInterval time.Duration
	LogFormat         string
	MetricsAddr       string
	EnablePprof       bool
	Verbose           bool
	ShowVersion       bool
}

// Credentials represents the persisted credentials.json file written after enrollment.
type Credentials struct {
	AgentID   string `json:"agent_id"`
	APIKey    string `json:"api_key"`
	ServerURL string `json:"server_url"`
	WSURL     string `json:"ws_url,omitzero"`
	HTTPBase  string `json:"http_base,omitzero"`
	SavedAt   string `json:"saved_at,omitzero"`
}

func envOrDefault(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func envBool(key string, def bool) bool {
	v := strings.TrimSpace(strings.ToLower(os.Getenv(key)))
	if v == "" {
		return def
	}
	return v == "1" || v == "true" || v == "yes"
}

func envInt(key string, def int) int {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def
	}
	return n
}

func envDuration(key string, def time.Duration) time.Duration {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return def
	}
	return d
}

// ParseFlags parses CLI flags with environment variable fallbacks.
func ParseFlags(args []string) (*Config, error) {
	fs := flag.NewFlagSet("rasp-sms-agent", flag.ContinueOnError)

	defaultStateDir := envOrDefault("AGENT_STATE_DIR", DefaultStateDir())
	defaultGlobs := envOrDefault("AGENT_DEVICE_GLOBS", DefaultDeviceGlobsCSV())

	cfg := &Config{}
	var globsCSV string

	fs.StringVar(&cfg.ServerURL, "server", envOrDefault("AGENT_SERVER", ""), "Main server URL (e.g. https://sms.example.com)")
	fs.StringVar(&cfg.EnrollToken, "enroll-token", envOrDefault("AGENT_ENROLL_TOKEN", ""), "One-time or fleet enrollment token (agt_enroll_...)")
	fs.StringVar(&cfg.AgentID, "agent-id", envOrDefault("AGENT_ID", ""), "Optional explicit agent_id (defaults to sanitized hostname)")
	fs.StringVar(&cfg.APIKey, "api-key", envOrDefault("AGENT_API_KEY", ""), "Optional pre-issued agent API key (agt_...)")
	fs.StringVar(&cfg.Label, "label", envOrDefault("AGENT_LABEL", ""), "Human-friendly label for this agent host")
	fs.StringVar(&cfg.StateDir, "state-dir", defaultStateDir, "Directory for credentials.json persistence")
	fs.StringVar(&globsCSV, "device-globs", defaultGlobs, "Comma-separated serial device globs to scan")
	fs.IntVar(&cfg.BaudRate, "baud", envInt("AGENT_BAUD", 115200), "Preferred serial baud rate (auto-fallback enabled)")
	fs.StringVar(&cfg.SIMPIN, "sim-pin", envOrDefault("AGENT_SIM_PIN", ""), "Optional SIM PIN code to unlock PIN-protected SIMs")
	fs.BoolVar(&cfg.TLSInsecure, "tls-insecure", envBool("AGENT_TLS_INSECURE", false), "Skip TLS certificate verification (dev only)")
	fs.DurationVar(&cfg.ScanInterval, "scan-interval", envDuration("AGENT_SCAN_INTERVAL", 3*time.Second), "Serial device hotplug scan interval")
	fs.DurationVar(&cfg.PollInterval, "poll-interval", envDuration("AGENT_POLL_INTERVAL", 2*time.Second), "Active SIM SMS polling interval when pending messages exist")
	fs.DurationVar(&cfg.IdlePollInterval, "idle-poll-interval", envDuration("AGENT_IDLE_POLL_INTERVAL", 15*time.Second), "Idle SIM SMS safety-net polling interval (+CMTI still wakes immediately)")
	fs.DurationVar(&cfg.TelemetryInterval, "telemetry-interval", envDuration("AGENT_TELEMETRY_INTERVAL", 15*time.Second), "Modem telemetry refresh interval")
	fs.DurationVar(&cfg.HeartbeatInterval, "heartbeat-interval", envDuration("AGENT_HEARTBEAT_INTERVAL", 10*time.Second), "HTTP fallback heartbeat interval")
	fs.StringVar(&cfg.LogFormat, "log-format", envOrDefault("AGENT_LOG_FORMAT", "text"), "Log output format: text or json")
	fs.StringVar(&cfg.MetricsAddr, "metrics-addr", envOrDefault("AGENT_METRICS_ADDR", ""), "Optional HTTP bind address for /healthz, /readyz, and /metrics (e.g. 127.0.0.1:9108)")
	fs.BoolVar(&cfg.EnablePprof, "pprof", envBool("AGENT_PPROF", false), "Expose /debug/pprof on --metrics-addr (for profiling and PGO)")
	fs.BoolVar(&cfg.Verbose, "verbose", envBool("AGENT_VERBOSE", false), "Enable verbose AT serial logging")
	fs.BoolVar(&cfg.ShowVersion, "version", false, "Print agent version and exit")

	if err := fs.Parse(args); err != nil {
		return nil, err
	}

	for part := range strings.SplitSeq(globsCSV, ",") {
		if p := strings.TrimSpace(part); p != "" {
			cfg.DeviceGlobs = append(cfg.DeviceGlobs, p)
		}
	}
	if len(cfg.DeviceGlobs) == 0 {
		for part := range strings.SplitSeq(DefaultDeviceGlobsCSV(), ",") {
			if p := strings.TrimSpace(part); p != "" {
				cfg.DeviceGlobs = append(cfg.DeviceGlobs, p)
			}
		}
	}

	cfg.ServerURL = strings.TrimRight(strings.TrimSpace(cfg.ServerURL), "/")
	cfg.EnrollToken = strings.TrimSpace(cfg.EnrollToken)
	cfg.AgentID = SanitizeAgentID(cfg.AgentID)
	cfg.APIKey = strings.TrimSpace(cfg.APIKey)
	cfg.LogFormat = strings.ToLower(strings.TrimSpace(cfg.LogFormat))
	cfg.MetricsAddr = strings.TrimSpace(cfg.MetricsAddr)

	return cfg, nil
}

// DefaultStateDir returns the OS-appropriate default directory for persisted credentials.
func DefaultStateDir() string {
	if runtime.GOOS == "windows" {
		if pd := strings.TrimSpace(os.Getenv("ProgramData")); pd != "" {
			return filepath.Join(pd, "rasp-sms-agent")
		}
		return filepath.Join(".", "state")
	}
	return "/var/lib/rasp-sms-agent"
}

// DefaultDeviceGlobsCSV returns the OS-appropriate default serial port patterns.
func DefaultDeviceGlobsCSV() string {
	if runtime.GOOS == "windows" {
		return "COM*"
	}
	return "/dev/ttyUSB*,/dev/ttyACM*"
}

// CredentialsPath returns the path to the persisted credentials.json file.
func (c *Config) CredentialsPath() string {
	return filepath.Join(c.StateDir, "credentials.json")
}

// LoadCredentials reads credentials.json within its parent directory via os.Root
// if it exists. A missing file returns (nil, nil).
func LoadCredentials(path string) (*Credentials, error) {
	dir, name := filepath.Dir(path), filepath.Base(path)
	root, err := os.OpenRoot(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("open state dir %s: %w", dir, err)
	}
	defer func() { _ = root.Close() }()

	raw, err := root.ReadFile(name)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read credentials %s: %w", path, err)
	}

	var creds Credentials
	if err := json.Unmarshal(raw, &creds); err != nil {
		return nil, fmt.Errorf("parse credentials %s: %w", path, err)
	}
	if creds.AgentID == "" || creds.APIKey == "" {
		return nil, nil
	}
	return &creds, nil
}

// SaveCredentials atomically writes credentials.json with 0600 permissions.
func SaveCredentials(path string, creds *Credentials) error {
	dir, name := filepath.Dir(path), filepath.Base(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("mkdir state dir %s: %w", dir, err)
	}
	if creds.SavedAt == "" {
		creds.SavedAt = time.Now().UTC().Format(time.RFC3339)
	}

	data, err := json.Marshal(creds, jsontext.WithIndent("  "))
	if err != nil {
		return fmt.Errorf("marshal credentials: %w", err)
	}
	data = append(data, '\n')

	tmpFile, err := os.CreateTemp(dir, ".credentials-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp credentials: %w", err)
	}
	tmpPath := tmpFile.Name()
	tmpName := filepath.Base(tmpPath)

	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmpFile.Chmod(0o600); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("chmod temp credentials: %w", err)
	}
	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("write temp credentials: %w", err)
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("sync temp credentials: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("close temp credentials: %w", err)
	}

	root, err := os.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("open state dir %s: %w", dir, err)
	}
	defer func() { _ = root.Close() }()

	if err := root.Rename(tmpName, name); err != nil {
		return fmt.Errorf("rename credentials: %w", err)
	}
	cleanup = false
	return nil
}

// SanitizeAgentID normalizes an agent identifier to 2..64 safe ASCII characters.
func SanitizeAgentID(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = sanitizeIDRe.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-_")
	if len(s) > 64 {
		s = s[:64]
	}
	return s
}

// DefaultAgentID builds a deterministic default agent_id from hostname and machineID.
func DefaultAgentID(hostname, machineID string) string {
	base := SanitizeAgentID(hostname)
	if len(base) >= 2 {
		return base
	}
	if len(machineID) >= 8 {
		return "agent-" + machineID[:8]
	}
	return "sms-agent"
}

// MachineID returns a stable hashed host identifier from /etc/machine-id or hostname fallback.
func MachineID() string {
	if id := readLinuxMachineID(); id != "" {
		sum := sha256.Sum256([]byte("rasp-sms-agent:" + id))
		return hex.EncodeToString(sum[:16])
	}
	host, _ := os.Hostname()
	sum := sha256.Sum256([]byte("rasp-sms-agent-host:" + host))
	return hex.EncodeToString(sum[:16])
}

func readLinuxMachineID() string {
	if data, err := os.ReadFile("/etc/machine-id"); err == nil {
		if trimmed := strings.TrimSpace(string(data)); trimmed != "" {
			return trimmed
		}
	}
	if data, err := os.ReadFile("/var/lib/dbus/machine-id"); err == nil {
		if trimmed := strings.TrimSpace(string(data)); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// LocalIP returns the preferred non-loopback IPv4 address for host diagnostics.
func LocalIP() string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			var ip net.IP
			switch v := addr.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			if ip == nil || ip.IsLoopback() {
				continue
			}
			if v4 := ip.To4(); v4 != nil {
				return v4.String()
			}
		}
	}
	return "127.0.0.1"
}

// DeriveEndpoints returns (wsURL, httpBase) given a base server origin URL.
func DeriveEndpoints(serverURL string) (wsURL, httpBase string, err error) {
	raw := strings.TrimSpace(serverURL)
	if raw == "" {
		return "", "", ErrMissingServerURL
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "", "", fmt.Errorf("invalid server URL %q", serverURL)
	}

	var httpScheme, wsScheme string
	switch strings.ToLower(u.Scheme) {
	case "http", "ws":
		httpScheme, wsScheme = "http", "ws"
	case "https", "wss":
		httpScheme, wsScheme = "https", "wss"
	default:
		return "", "", fmt.Errorf("unsupported URL scheme %q", u.Scheme)
	}

	basePath := strings.TrimRight(u.Path, "/")
	basePath = strings.TrimSuffix(basePath, "/api/agents/ws")
	basePath = strings.TrimSuffix(basePath, "/api/agents")

	wsURL = fmt.Sprintf("%s://%s%s/api/agents/ws", wsScheme, u.Host, basePath)
	httpBase = fmt.Sprintf("%s://%s%s/api/agents", httpScheme, u.Host, basePath)
	return wsURL, httpBase, nil
}
