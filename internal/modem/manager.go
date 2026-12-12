package modem

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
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
	logger            *slog.Logger
	preferredBaud     int
	simPIN            string
	scanInterval      time.Duration
	pollInterval      time.Duration
	idlePollInterval  time.Duration
	telemetryInterval time.Duration
	verbose           bool

	mu          sync.RWMutex
	byPort      map[string]*Worker
	byKey       map[string]*Worker
	portKey     map[string]string
	portInfo    map[string]discovery.PortInfo // cached sysfs metadata for attached/ignored ports
	ignoredPort map[string]string             // secondary tty interface of an already-bound multi-interface modem
	backoffs    map[string]*backoffState
}

// ManagerStats aggregates live operational counts across all attached modems.
type ManagerStats struct {
	Attached    int
	Ready       int
	SMSSent     uint64
	SMSReceived uint64
	SMSFailed   uint64
}

// ManagerConfig holds dependencies and intervals for Manager.
type ManagerConfig struct {
	Scanner           *discovery.Scanner
	Opener            serial.Opener
	Sink              EventSink
	Logger            *slog.Logger
	PreferredBaud     int
	SIMPIN            string
	ScanInterval      time.Duration
	PollInterval      time.Duration
	IdlePollInterval  time.Duration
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
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default().With("component", "modem")
	}
	return &Manager{
		scanner:           cfg.Scanner,
		opener:            cfg.Opener,
		sink:              cfg.Sink,
		logger:            logger,
		preferredBaud:     cfg.PreferredBaud,
		simPIN:            cfg.SIMPIN,
		scanInterval:      cfg.ScanInterval,
		pollInterval:      cfg.PollInterval,
		idlePollInterval:  cfg.IdlePollInterval,
		telemetryInterval: cfg.TelemetryInterval,
		verbose:           cfg.Verbose,
		byPort:            make(map[string]*Worker),
		byKey:             make(map[string]*Worker),
		portKey:           make(map[string]string),
		portInfo:          make(map[string]discovery.PortInfo),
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

// StopAll gracefully shuts down every active modem worker in parallel.
func (m *Manager) StopAll() {
	m.mu.Lock()
	workers := make([]*Worker, 0, len(m.byPort))
	for _, w := range m.byPort {
		workers = append(workers, w)
	}
	clear(m.byPort)
	clear(m.byKey)
	clear(m.portKey)
	clear(m.portInfo)
	m.mu.Unlock()

	var wg sync.WaitGroup
	for _, w := range workers {
		wg.Go(w.Stop)
	}
	wg.Wait()
}

// Stats returns aggregated modem and SMS operational metrics.
func (m *Manager) Stats() ManagerStats {
	m.mu.RLock()
	workers := make([]*Worker, 0, len(m.byKey))
	for _, w := range m.byKey {
		workers = append(workers, w)
	}
	m.mu.RUnlock()

	var st ManagerStats
	st.Attached = len(workers)
	for _, w := range workers {
		if w.Snapshot().Ready {
			st.Ready++
		}
		ws := w.Stats()
		st.SMSSent += ws.SMSSent
		st.SMSReceived += ws.SMSReceived
		st.SMSFailed += ws.SMSFailed
	}
	return st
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
	slices.SortFunc(out, func(a, b transport.ModemSnapshot) int {
		return cmp.Compare(a.ModemKey, b.ModemKey)
	})
	return out
}

// ScanOnce reconciles currently present OS serial ports against active workers.
func (m *Manager) ScanOnce(ctx context.Context) []transport.ModemSnapshot {
	m.mu.RLock()
	known := maps.Clone(m.portInfo)
	m.mu.RUnlock()

	ports := m.scanner.ScanWithCache(known)
	present := make(map[string]discovery.PortInfo, len(ports))
	for _, p := range ports {
		present[p.Path] = p
	}

	// 1. Detach workers whose serial port disappeared + clear backoff/ignored/cache entries for removed ports.
	var removedPorts []string
	m.mu.Lock()
	for portPath := range m.byPort {
		if _, ok := present[portPath]; !ok {
			removedPorts = append(removedPorts, portPath)
		}
	}
	maps.DeleteFunc(m.backoffs, func(portPath string, _ *backoffState) bool {
		_, ok := present[portPath]
		return !ok
	})
	maps.DeleteFunc(m.ignoredPort, func(portPath, _ string) bool {
		_, ok := present[portPath]
		return !ok
	})
	maps.DeleteFunc(m.portInfo, func(portPath string, _ discovery.PortInfo) bool {
		_, ok := present[portPath]
		return !ok
	})
	m.mu.Unlock()

	for _, portPath := range removedPorts {
		m.detachPort(portPath, "device unplugged")
	}

	// 2. Probe any newly appeared ports not currently active, ignored, or in backoff.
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
		m.mu.RUnlock()

		if active || ignored {
			continue
		}
		if bo != nil && now.Before(bo.nextRetry) {
			continue
		}

		probeCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
		w, err := ProbeAndStart(probeCtx, WorkerOptions{
			PortInfo:          p,
			Opener:            m.opener,
			Sink:              sink,
			PreferredBaud:     m.preferredBaud,
			SIMPIN:            m.simPIN,
			PollInterval:      m.pollInterval,
			IdlePollInterval:  m.idlePollInterval,
			TelemetryInterval: m.telemetryInterval,
			Verbose:           m.verbose,
			OnFatal: func(pp, reason string) {
				m.detachPort(pp, reason)
			},
		})
		cancel()

		if err != nil {
			m.recordBackoff(p.Path)
			m.logger.Debug("skipping serial port", "path", p.Path, "err", err)
			continue
		}

		snap := w.Snapshot()
		m.mu.Lock()
		// Deduplicate multi-interface LTE modems exposing the same IMSI/IMEI on multiple ttyUSB ports.
		if existing, dup := m.byKey[snap.ModemKey]; dup && existing != nil {
			m.ignoredPort[p.Path] = snap.ModemKey
			m.portInfo[p.Path] = p
			m.mu.Unlock()
			_ = w.at.Close()
			m.logger.Info("ignoring auxiliary modem port",
				"path", p.Path,
				"modem_key", snap.ModemKey,
				"primary_tty", existing.Snapshot().TTYPath,
			)
			continue
		}
		delete(m.backoffs, p.Path)
		m.byPort[p.Path] = w
		m.byKey[snap.ModemKey] = w
		m.portKey[p.Path] = snap.ModemKey
		m.portInfo[p.Path] = p
		m.mu.Unlock()

		// Decouple worker lifetime from transient command contexts; Manager.StopAll / detachPort owns w.Stop().
		w.Start(context.WithoutCancel(ctx))
		m.logger.Info("attached modem",
			"modem_key", snap.ModemKey,
			"tty", p.Path,
			"imsi", snap.IMSI,
			"imei", snap.IMEI,
			"network", snap.NetName,
		)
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
	switch {
	case bo.failures == 2:
		delay = 15 * time.Second
	case bo.failures >= 3:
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
	// Allow any auxiliary ports for this modem to be re-evaluated if it replugs.
	maps.DeleteFunc(m.ignoredPort, func(_ string, k string) bool {
		return k == key
	})
	sink := m.sink
	m.mu.Unlock()

	w.Stop()
	m.logger.Info("detached modem", "modem_key", key, "tty", portPath, "reason", reason)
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
		// Clear non-modem backoffs on manual scan so freshly ready SIMs are picked up right away.
		m.mu.Lock()
		clear(m.backoffs)
		m.mu.Unlock()
		res.OK = true
		res.Modems = m.ScanOnce(ctx)
		return res
	}

	m.mu.RLock()
	w := m.byKey[cmd.ModemKey]
	m.mu.RUnlock()
	if w == nil {
		res.Error = fmt.Sprintf("modem %q not attached on this agent", cmd.ModemKey)
		return res
	}

	timeout := time.Duration(cmd.TimeoutMS) * time.Millisecond

	switch cmdType {
	case "send_sms":
		tpmrs, ref, parts, err := w.SendSMS(ctx, cmd.Destination, cmd.Text, cmd.Unicode, cmd.RequestDeliveryReport)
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
		res.SIMUsed = used
		res.SIMSize = size
		return res

	case "reinit":
		msg, err := w.Reinit(ctx, cmd.Hard)
		if err != nil {
			res.Error = err.Error()
			return res
		}
		res.OK = true
		res.Message = msg
		return res

	case "hard_reset":
		msg, err := w.Reinit(ctx, true)
		if err != nil {
			res.Error = err.Error()
			return res
		}
		res.OK = true
		res.Message = msg
		return res

	case "poll_now":
		found, err := w.PollSMS(ctx)
		if err != nil {
			res.Error = err.Error()
			return res
		}
		res.OK = true
		res.Found = found
		return res

	default:
		res.Error = fmt.Sprintf("unsupported command %q", cmd.Type)
		return res
	}
}
