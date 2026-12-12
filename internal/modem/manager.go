package modem

import (
	"context"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/antonatosn/rasp-sms-agent/internal/discovery"
	"github.com/antonatosn/rasp-sms-agent/internal/serial"
	"github.com/antonatosn/rasp-sms-agent/internal/transport"
)

type backoffState struct {
	failures  int
	nextRetry time.Time
}

// Manager discovers serial modems natively (no udev), supervises one Worker per modem,
// deduplicates multi-interface USB modems by IMSI/IMEI, and routes server commands.
type Manager struct {
	scanner           *discovery.Scanner
	opener            serial.Opener
	sink              EventSink
	preferredBaud     int
	simPIN            string
	scanInterval      time.Duration
	pollInterval      time.Duration
	telemetryInterval time.Duration
	verbose           bool

	mu          sync.RWMutex
	byPort      map[string]*Worker
	byKey       map[string]*Worker
	portKey     map[string]string
	ignoredPort map[string]string // secondary tty interface of an already-bound multi-interface modem
	backoffs    map[string]*backoffState
	runCtx      context.Context
}

// ManagerConfig holds dependencies and intervals for Manager.
type ManagerConfig struct {
	Scanner           *discovery.Scanner
	Opener            serial.Opener
	Sink              EventSink
	PreferredBaud     int
	SimPIN            string
	ScanInterval      time.Duration
	PollInterval      time.Duration
	TelemetryInterval time.Duration
	Verbose           bool
}

// NewManager creates a multi-modem Manager.
func NewManager(cfg ManagerConfig) *Manager {
	if cfg.ScanInterval <= 0 {
		cfg.ScanInterval = 3 * time.Second
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = 2 * time.Second
	}
	if cfg.TelemetryInterval <= 0 {
		cfg.TelemetryInterval = 15 * time.Second
	}
	return &Manager{
		scanner:           cfg.Scanner,
		opener:            cfg.Opener,
		sink:              cfg.Sink,
		preferredBaud:     cfg.PreferredBaud,
		simPIN:            cfg.SimPIN,
		scanInterval:      cfg.ScanInterval,
		pollInterval:      cfg.PollInterval,
		telemetryInterval: cfg.TelemetryInterval,
		verbose:           cfg.Verbose,
		byPort:            make(map[string]*Worker),
		byKey:             make(map[string]*Worker),
		portKey:           make(map[string]string),
		ignoredPort:       make(map[string]string),
		backoffs:          make(map[string]*backoffState),
	}
}

// SetSink updates the EventSink (useful when wiring Transport and Manager together).
func (m *Manager) SetSink(sink EventSink) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sink = sink
}

// Run starts continuous serial hotplug discovery until ctx is cancelled.
func (m *Manager) Run(ctx context.Context) {
	m.mu.Lock()
	m.runCtx = ctx
	m.mu.Unlock()

	m.ScanOnce(ctx)

	ticker := time.NewTicker(m.scanInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			m.StopAll()
			return
		case <-ticker.C:
			m.ScanOnce(ctx)
		}
	}
}

// StopAll gracefully shuts down every active modem worker.
func (m *Manager) StopAll() {
	m.mu.Lock()
	workers := make([]*Worker, 0, len(m.byPort))
	for _, w := range m.byPort {
		workers = append(workers, w)
	}
	m.byPort = make(map[string]*Worker)
	m.byKey = make(map[string]*Worker)
	m.portKey = make(map[string]string)
	m.mu.Unlock()

	for _, w := range workers {
		w.Stop()
	}
}

// WakeAll wakes all active workers (e.g. immediately after reconnecting to the cloud server).
func (m *Manager) WakeAll() {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, w := range m.byPort {
		w.Wake()
	}
}

// Snapshots returns a deterministic sorted snapshot of all active modems on this host.
func (m *Manager) Snapshots() []transport.ModemSnapshot {
	m.mu.RLock()
	out := make([]transport.ModemSnapshot, 0, len(m.byKey))
	for _, w := range m.byKey {
		out = append(out, w.Snapshot())
	}
	m.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool {
		return out[i].ModemKey < out[j].ModemKey
	})
	return out
}

// ScanOnce reconciles currently present OS serial ports against active workers.
func (m *Manager) ScanOnce(ctx context.Context) []transport.ModemSnapshot {
	ports := m.scanner.Scan()
	present := make(map[string]discovery.PortInfo, len(ports))
	for _, p := range ports {
		present[p.Path] = p
	}

	// 1. Detach workers whose serial port disappeared + clear backoff/ignored entries for removed ports
	var removedPorts []string
	m.mu.Lock()
	for portPath := range m.byPort {
		if _, ok := present[portPath]; !ok {
			removedPorts = append(removedPorts, portPath)
		}
	}
	for portPath := range m.backoffs {
		if _, ok := present[portPath]; !ok {
			delete(m.backoffs, portPath)
		}
	}
	for portPath := range m.ignoredPort {
		if _, ok := present[portPath]; !ok {
			delete(m.ignoredPort, portPath)
		}
	}
	m.mu.Unlock()

	for _, portPath := range removedPorts {
		m.detachPort(portPath, "device unplugged")
	}

	// 2. Probe any newly appeared ports not currently active, ignored, or in backoff
	now := time.Now()
	for _, p := range ports {
		if ctx.Err() != nil {
			break
		}
		m.mu.RLock()
		_, active := m.byPort[p.Path]
		_, ignored := m.ignoredPort[p.Path]
		bo := m.backoffs[p.Path]
		sink := m.sink
		runCtx := m.runCtx
		m.mu.RUnlock()

		if active || ignored {
			continue
		}
		if bo != nil && now.Before(bo.nextRetry) {
			continue
		}
		if runCtx == nil {
			runCtx = ctx
		}

		probeCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
		w, err := ProbeAndStart(probeCtx, WorkerOptions{
			PortInfo:          p,
			Opener:            m.opener,
			Sink:              sink,
			PreferredBaud:     m.preferredBaud,
			SimPIN:            m.simPIN,
			PollInterval:      m.pollInterval,
			TelemetryInterval: m.telemetryInterval,
			Verbose:           m.verbose,
			OnFatal: func(pp string, reason string) {
				m.detachPort(pp, reason)
			},
		})
		cancel()

		if err != nil {
			m.recordBackoff(p.Path)
			log.Printf("[discovery] skipping %s: %v", p.Path, err)
			continue
		}

		snap := w.Snapshot()
		m.mu.Lock()
		// Deduplicate multi-interface LTE modems exposing the same IMSI/IMEI on multiple ttyUSB ports
		if existing, dup := m.byKey[snap.ModemKey]; dup && existing != nil {
			m.ignoredPort[p.Path] = snap.ModemKey
			m.mu.Unlock()
			_ = w.at.Close()
			log.Printf("[discovery] ignoring auxiliary port %s (duplicate modem_key=%s already on %s)",
				p.Path, snap.ModemKey, existing.Snapshot().TTYPath)
			continue
		}
		delete(m.backoffs, p.Path)
		m.byPort[p.Path] = w
		m.byKey[snap.ModemKey] = w
		m.portKey[p.Path] = snap.ModemKey
		m.mu.Unlock()

		w.Start(runCtx)
		log.Printf("[discovery] attached modem %s on %s (IMSI=%s IMEI=%s Net=%s)",
			snap.ModemKey, p.Path, snap.IMSI, snap.IMEI, snap.NetName)
		if sink != nil {
			sink.SendAsync(transport.ModemAttachedEvent{
				Type:  "modem_attached",
				Modem: snap,
			})
		}
	}

	return m.Snapshots()
}

func (m *Manager) recordBackoff(portPath string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	bo := m.backoffs[portPath]
	if bo == nil {
		bo = &backoffState{}
		m.backoffs[portPath] = bo
	}
	bo.failures++
	delay := 5 * time.Second
	if bo.failures == 2 {
		delay = 15 * time.Second
	} else if bo.failures >= 3 {
		delay = 60 * time.Second
	}
	bo.nextRetry = time.Now().Add(delay)
}

func (m *Manager) detachPort(portPath, reason string) {
	m.mu.Lock()
	w, ok := m.byPort[portPath]
	if !ok {
		m.mu.Unlock()
		return
	}
	key := m.portKey[portPath]
	delete(m.byPort, portPath)
	delete(m.portKey, portPath)
	if m.byKey[key] == w {
		delete(m.byKey, key)
	}
	// Allow any auxiliary ports for this modem to be re-evaluated if it replugs
	for p, k := range m.ignoredPort {
		if k == key {
			delete(m.ignoredPort, p)
		}
	}
	sink := m.sink
	m.mu.Unlock()

	w.Stop()
	log.Printf("[discovery] detached modem %s (%s): %s", key, portPath, reason)
	if sink != nil {
		sink.SendAsync(transport.ModemDetachedEvent{
			Type:     "modem_detached",
			ModemKey: key,
			TTYPath:  portPath,
			Reason:   reason,
		})
	}
}

// HandleCommand executes a server-dispatched command targeted at the host or a specific modem_key.
func (m *Manager) HandleCommand(ctx context.Context, cmd transport.ServerCommand) transport.CommandResult {
	res := transport.CommandResult{
		Type:     "cmd_result",
		CmdID:    cmd.CmdID,
		ModemKey: cmd.ModemKey,
	}

	cmdType := strings.ToLower(strings.TrimSpace(cmd.Type))
	if cmdType == "scan" {
		// Clear non-modem backoffs on manual scan so freshly ready SIMs are picked up right away
		m.mu.Lock()
		m.backoffs = make(map[string]*backoffState)
		m.mu.Unlock()
		snaps := m.ScanOnce(ctx)
		res.OK = true
		res.Modems = snaps
		return res
	}

	m.mu.RLock()
	w := m.byKey[cmd.ModemKey]
	m.mu.RUnlock()
	if w == nil {
		res.Error = fmt.Sprintf("modem %q not attached on this agent", cmd.ModemKey)
		return res
	}

	timeout := time.Duration(cmd.TimeoutMs) * time.Millisecond

	switch cmdType {
	case "send_sms":
		reqDR := cmd.RequestDeliveryReport
		tpmrs, ref, parts, err := w.SendSMS(ctx, cmd.Destination, cmd.Text, cmd.Unicode, reqDR)
		if err != nil {
			res.Error = err.Error()
			return res
		}
		res.OK = true
		res.TPMRs = tpmrs
		res.UDHRef = ref
		res.Parts = parts
		return res

	case "at":
		rawCmd := strings.TrimSpace(cmd.Command)
		if rawCmd == "" {
			rawCmd = strings.TrimSpace(cmd.Cmd)
		}
		if rawCmd == "" {
			res.Error = "missing AT command"
			return res
		}
		reply, err := w.RawAT(ctx, rawCmd, timeout)
		res.Response = reply
		if err != nil {
			res.Error = err.Error()
			return res
		}
		res.OK = true
		return res

	case "ussd", "send_ussd":
		code := strings.TrimSpace(cmd.Code)
		if code == "" {
			res.Error = "missing USSD code"
			return res
		}
		reply, err := w.SendUSSD(ctx, code, timeout)
		res.Response = reply
		if err != nil {
			res.Error = err.Error()
			return res
		}
		res.OK = true
		return res

	case "flush_sim":
		del, used, size, err := w.FlushSIM(ctx)
		if err != nil {
			res.Error = err.Error()
			return res
		}
		res.OK = true
		res.Deleted = del
		res.SimUsed = used
		res.SimSize = size
		return res

	case "reinit", "hard_reset", "reset_modem":
		hard := cmd.Hard || cmdType == "hard_reset" || cmdType == "reset_modem"
		msg, err := w.Reinit(ctx, hard)
		if err != nil {
			res.Error = err.Error()
			return res
		}
		res.OK = true
		res.Message = msg
		return res

	case "poll_sms":
		found, err := w.PollSMS(ctx)
		if err != nil {
			res.Error = err.Error()
			return res
		}
		res.OK = true
		res.Found = found
		return res

	default:
		res.Error = fmt.Sprintf("unsupported command type %q", cmd.Type)
		return res
	}
}
