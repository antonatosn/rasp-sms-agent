package modem

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/antonatosn/rasp-sms-agent/internal/discovery"
	"github.com/antonatosn/rasp-sms-agent/internal/pdu"
	"github.com/antonatosn/rasp-sms-agent/internal/serial"
	"github.com/antonatosn/rasp-sms-agent/internal/transport"
)

var (
	digits14to16Re = regexp.MustCompile(`\b(\d{14,16})\b`)
	iccidRe        = regexp.MustCompile(`\b(89\d{16,20})\b`)
	csqRe          = regexp.MustCompile(`\+CSQ:\s*(\d+)`)
	cregRe         = regexp.MustCompile(`\+CREG:\s*\d+\s*,\s*(\d+)`)
	copsRe         = regexp.MustCompile(`\+COPS:\s*\d+\s*,\s*\d+\s*,\s*"([^"]+)"`)
	cpmsRe         = regexp.MustCompile(`\+CPMS:\s*"[^"]*"\s*,\s*(\d+)\s*,\s*(\d+)`)
	cmglRe         = regexp.MustCompile(`^\+CMGL:\s*(\d+)\s*,\s*(\d+)`)
	quotedRe       = regexp.MustCompile(`"([^"]*)"`)
	msisdnRe       = regexp.MustCompile(`^\+?\d{9,15}$`)
)

// Common MCC+MNC fallback table matching backend GSM_NETWORK_NAMES.
var mccMncNames = map[string]string{
	"20201":  "Cosmote",
	"20202":  "Cosmote",
	"20205":  "Vodafone GR",
	"20209":  "Nova",
	"20210":  "Nova",
	"23410":  "O2",
	"23415":  "Vodafone",
	"23430":  "EE",
	"26201":  "Telekom",
	"26202":  "Vodafone",
	"310260": "T-Mobile",
}

// EventSink abstracts server communication for a modem worker.
type EventSink interface {
	SendEventWaitACK(ctx context.Context, eventID string, payload any) (transport.EventAck, error)
	SendAsync(payload any)
}

type mpKey struct {
	sender string
	ref    int
	total  int
}

type storedPart struct {
	slot int
	dec  *pdu.DecodedPDU
}

// WorkerOptions configures a single serial modem worker.
type WorkerOptions struct {
	PortInfo          discovery.PortInfo
	Opener            serial.Opener
	Sink              EventSink
	PreferredBaud     int
	SIMPIN            string
	PollInterval      time.Duration
	IdlePollInterval  time.Duration
	TelemetryInterval time.Duration
	MultipartTimeout  time.Duration
	StopDrainTimeout  time.Duration
	Verbose           bool
	OnFatal           func(portPath string, reason string)
}

// WorkerStats holds atomic counters exported by a single modem Worker.
type WorkerStats struct {
	SMSSent     uint64
	SMSReceived uint64
	SMSFailed   uint64
}

// Worker owns one serial GSM modem from probe through steady-state SMS/telemetry/command handling.
type Worker struct {
	opts WorkerOptions
	at   *ATClient

	mu     sync.RWMutex
	snap   transport.ModemSnapshot
	refSeq atomic.Uint32

	wakeCh        chan struct{}
	hangupPending atomic.Bool
	fatalOnce     sync.Once

	lifeMu     sync.Mutex
	cancel     context.CancelFunc
	started    bool
	wg         sync.WaitGroup
	inFlightWG sync.WaitGroup

	smsSent     atomic.Uint64
	smsReceived atomic.Uint64
	smsFailed   atomic.Uint64

	mpFirstSeen map[mpKey]time.Time
	cdsMu       sync.Mutex
	pendingCDS  []transport.DeliveryReportEvent
}

// ProbeAndStart opens the serial port (auto-detecting baud rate), validates AT responsiveness,
// reads SIM/modem identity (IMSI, IMEI, ICCID, MSISDN), and prepares the Worker for Start().
func ProbeAndStart(ctx context.Context, opts WorkerOptions) (*Worker, error) {
	if opts.PollInterval <= 0 {
		opts.PollInterval = 2 * time.Second
	}
	if opts.IdlePollInterval <= 0 {
		if opts.PollInterval >= time.Second {
			opts.IdlePollInterval = max(opts.PollInterval*5, 15*time.Second)
		} else {
			opts.IdlePollInterval = opts.PollInterval
		}
	}
	if opts.IdlePollInterval < opts.PollInterval {
		opts.IdlePollInterval = opts.PollInterval
	}
	if opts.TelemetryInterval <= 0 {
		opts.TelemetryInterval = 15 * time.Second
	}
	if opts.MultipartTimeout <= 0 {
		opts.MultipartTimeout = 15 * time.Second
	}
	if opts.StopDrainTimeout <= 0 {
		opts.StopDrainTimeout = 5 * time.Second
	}

	w := &Worker{
		opts:        opts,
		wakeCh:      make(chan struct{}, 8),
		mpFirstSeen: make(map[mpKey]time.Time),
		snap: transport.ModemSnapshot{
			TTYPath:      opts.PortInfo.Path,
			USBVID:       opts.PortInfo.USBVID,
			USBPID:       opts.PortInfo.USBPID,
			USBProduct:   opts.PortInfo.USBProduct,
			USBPath:      opts.PortInfo.USBPath,
			SIMSize:      30,
			ModemState:   "Connecting...",
			NetworkState: "Searching...",
		},
	}

	bauds := buildBaudOrder(opts.PreferredBaud)
	var at *ATClient
	var lastErr error

	for _, baud := range bauds {
		port, err := opts.Opener.Open(opts.PortInfo.Path, baud)
		if err != nil {
			lastErr = err
			return nil, fmt.Errorf("open %s: %w", opts.PortInfo.Path, err)
		}
		client := NewATClient(port, w.urcHandler(), opts.Verbose, w.emitLog)
		if _, err := client.Exec(ctx, "AT", 1200*time.Millisecond); err == nil {
			at = client
			break
		} else {
			lastErr = err
			_ = client.Close()
		}
	}

	if at == nil {
		return nil, fmt.Errorf("no AT response on %s: %w", opts.PortInfo.Path, lastErr)
	}
	w.at = at

	if err := w.initializeModem(ctx); err != nil {
		_ = w.at.Close()
		return nil, err
	}

	return w, nil
}

func buildBaudOrder(preferred int) []int {
	candidates := []int{preferred, 115200, 9600, 57600, 38400, 19200}
	seen := make(map[int]struct{}, len(candidates))
	out := make([]int, 0, len(candidates))
	for _, b := range candidates {
		if b <= 0 {
			continue
		}
		if _, ok := seen[b]; ok {
			continue
		}
		seen[b] = struct{}{}
		out = append(out, b)
	}
	return out
}

func (w *Worker) urcHandler() URCHandler {
	return URCHandler{
		OnCMTI: func(slot int) {
			w.emitLog(fmt.Sprintf("<< +CMTI slot=%d (incoming SMS alert)", slot))
			w.Wake()
		},
		OnCDS: func(pduHex string) {
			w.handleLiveCDS(pduHex)
		},
		OnCLIP: func(caller string) {
			w.handleIncomingCall(caller)
		},
		OnRing: func() {
			w.hangupPending.Store(true)
			w.Wake()
		},
		OnFatal: func(err error) {
			w.signalFatal(err.Error())
		},
	}
}

func (w *Worker) signalFatal(reason string) {
	w.fatalOnce.Do(func() {
		w.mu.Lock()
		w.snap.ModemState = "Serial Disconnected"
		w.snap.Ready = false
		w.mu.Unlock()
		if w.opts.OnFatal != nil {
			go w.opts.OnFatal(w.opts.PortInfo.Path, reason)
		}
	})
}

func (w *Worker) emitLog(line string) {
	if w.opts.Sink == nil {
		return
	}
	w.mu.RLock()
	mk := w.snap.ModemKey
	st := w.snap.ModemState
	w.mu.RUnlock()
	if mk == "" {
		return
	}
	w.opts.Sink.SendAsync(transport.ATLogEvent{
		Type:       "at_log",
		ModemKey:   mk,
		Line:       line,
		ModemState: st,
	})
}

func (w *Worker) initializeModem(ctx context.Context) error {
	_, _ = w.at.Exec(ctx, "ATE0", 2*time.Second)
	_, _ = w.at.Exec(ctx, "AT+CMEE=2", 2*time.Second)
	_, _ = w.at.Exec(ctx, "AT+CMGF=0", 2*time.Second)
	_, _ = w.at.Exec(ctx, `AT+CSCS="GSM"`, 2*time.Second)

	// Query SIM PIN status (retry once if freshly booted).
	cpin := w.probeCPIN(ctx)
	if cpin == "SIM PIN" && w.opts.SIMPIN != "" {
		if _, err := w.at.Exec(ctx, fmt.Sprintf(`AT+CPIN="%s"`, w.opts.SIMPIN), 5*time.Second); err == nil {
			if err := sleepContext(ctx, 1500*time.Millisecond); err != nil {
				return err
			}
			cpin = w.probeCPIN(ctx)
		}
	}

	imei := w.probeDigits(ctx, "AT+GSN")
	if imei == "" {
		imei = w.probeDigits(ctx, "AT+CGSN")
	}

	var imsi, iccid, msisdn string
	if cpin == "READY" {
		imsi = w.probeDigits(ctx, "AT+CIMI")
		if imsi == "" {
			if err := sleepContext(ctx, 500*time.Millisecond); err != nil {
				return err
			}
			imsi = w.probeDigits(ctx, "AT+CIMI")
		}
		iccid = w.probeICCID(ctx)
		msisdn = w.probeCNUM(ctx)
	}

	if imsi == "" && imei == "" {
		return fmt.Errorf("device on %s did not return IMEI or IMSI", w.opts.PortInfo.Path)
	}

	modemKey := imsi
	if modemKey == "" {
		modemKey = "imei:" + imei
	}

	// Enable unsolicited +CMTI SMS alerts, +CDS delivery reports, and +CLIP caller ID
	_, _ = w.at.Exec(ctx, "AT+CNMI=2,1,0,1,0", 2*time.Second)
	_, _ = w.at.Exec(ctx, "AT+CLIP=1", 2*time.Second)

	w.mu.Lock()
	w.snap.ModemKey = modemKey
	w.snap.IMSI = imsi
	w.snap.IMEI = imei
	w.snap.ICCID = iccid
	w.snap.MSISDN = msisdn
	w.snap.CPIN = cpin
	w.snap.Ready = (cpin == "READY")
	if cpin == "READY" {
		w.snap.ModemState = "Idle"
	} else if cpin != "" {
		w.snap.ModemState = "SIM " + cpin
	} else {
		w.snap.ModemState = "No SIM"
	}
	w.mu.Unlock()

	_ = w.RefreshTelemetry(ctx)
	return nil
}

func (w *Worker) probeCPIN(ctx context.Context) string {
	for attempt := range 2 {
		lines, err := w.at.Exec(ctx, "AT+CPIN?", 2500*time.Millisecond)
		for _, ln := range lines {
			if rest, ok := strings.CutPrefix(strings.ToUpper(ln), "+CPIN:"); ok {
				return strings.TrimSpace(rest)
			}
		}
		if err != nil && strings.Contains(strings.ToUpper(err.Error()), "SIM NOT INSERTED") {
			return "NOT INSERTED"
		}
		if attempt == 0 {
			if err := sleepContext(ctx, 400*time.Millisecond); err != nil {
				return ""
			}
		}
	}
	return ""
}

func (w *Worker) probeDigits(ctx context.Context, cmd string) string {
	lines, err := w.at.Exec(ctx, cmd, 2500*time.Millisecond)
	if err != nil && len(lines) == 0 {
		return ""
	}
	for _, ln := range lines {
		s := strings.TrimSpace(ln)
		if m := digits14to16Re.FindStringSubmatch(s); len(m) == 2 {
			return m[1]
		}
	}
	return ""
}

func (w *Worker) probeICCID(ctx context.Context) string {
	for _, cmd := range []string{"AT+CCID", "AT+ICCID"} {
		lines, err := w.at.Exec(ctx, cmd, 2*time.Second)
		if err != nil && len(lines) == 0 {
			continue
		}
		for _, ln := range lines {
			if m := iccidRe.FindStringSubmatch(ln); len(m) == 2 {
				return m[1]
			}
		}
	}
	return ""
}

func (w *Worker) probeCNUM(ctx context.Context) string {
	lines, err := w.at.Exec(ctx, "AT+CNUM", 2500*time.Millisecond)
	if err != nil {
		return ""
	}
	for _, ln := range lines {
		if !strings.HasPrefix(strings.ToUpper(ln), "+CNUM:") {
			continue
		}
		matches := quotedRe.FindAllStringSubmatch(ln, -1)
		for _, m := range matches {
			cand := strings.TrimSpace(m[1])
			if msisdnRe.MatchString(cand) {
				return cand
			}
		}
	}
	return ""
}

// Snapshot returns a thread-safe copy of the modem's current identity and telemetry.
func (w *Worker) Snapshot() transport.ModemSnapshot {
	w.mu.RLock()
	defer w.mu.RUnlock()
	cp := w.snap
	if w.snap.CSQRSSI != nil {
		cp.CSQRSSI = new(*w.snap.CSQRSSI)
	}
	if w.snap.Signal != nil {
		cp.Signal = new(*w.snap.Signal)
	}
	if w.snap.SignalDBm != nil {
		cp.SignalDBm = new(*w.snap.SignalDBm)
	}
	return cp
}

// Wake prompts the worker loop to poll immediately (e.g. after +CMTI or reconnect).
func (w *Worker) Wake() {
	select {
	case w.wakeCh <- struct{}{}:
	default:
	}
}

// Start launches the per-modem background polling and telemetry goroutine.
// Calling Start more than once is a no-op.
func (w *Worker) Start(parentCtx context.Context) {
	w.lifeMu.Lock()
	if w.started {
		w.lifeMu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(parentCtx)
	w.cancel = cancel
	w.started = true
	w.lifeMu.Unlock()

	w.wg.Go(func() {
		w.runLoop(ctx)
	})
}

// Stats returns cumulative SMS counters for this modem worker.
func (w *Worker) Stats() WorkerStats {
	return WorkerStats{
		SMSSent:     w.smsSent.Load(),
		SMSReceived: w.smsReceived.Load(),
		SMSFailed:   w.smsFailed.Load(),
	}
}

// Stop stops the worker goroutine, waits briefly for any in-flight SMS send to
// complete, and closes the serial port. Stop is idempotent and safe to call
// even if Start was never invoked.
func (w *Worker) Stop() {
	w.lifeMu.Lock()
	cancel := w.cancel
	w.cancel = nil
	w.lifeMu.Unlock()

	if cancel != nil {
		cancel()
	}

	// Wait up to StopDrainTimeout for active AT+CMGS sends before tearing down the port.
	drainDone := make(chan struct{})
	go func() {
		w.inFlightWG.Wait()
		close(drainDone)
	}()
	drainTimer := time.NewTimer(w.opts.StopDrainTimeout)
	select {
	case <-drainDone:
		drainTimer.Stop()
	case <-drainTimer.C:
	}

	if w.at != nil {
		_ = w.at.Close()
	}
	w.wg.Wait()
}

func (w *Worker) hasPendingWork() bool {
	if len(w.mpFirstSeen) > 0 || w.hangupPending.Load() {
		return true
	}
	w.cdsMu.Lock()
	hasCDS := len(w.pendingCDS) > 0
	w.cdsMu.Unlock()
	if hasCDS {
		return true
	}
	w.mu.RLock()
	used := w.snap.SIMUsed
	w.mu.RUnlock()
	return used > 0
}

func (w *Worker) nextPollDelay() time.Duration {
	if w.hasPendingWork() {
		return w.opts.PollInterval
	}
	return w.opts.IdlePollInterval
}

func (w *Worker) runLoop(ctx context.Context) {
	telTicker := time.NewTicker(w.opts.TelemetryInterval)
	defer telTicker.Stop()

	// Initial poll immediately on startup to drain any SMS that arrived while offline.
	w.stepPoll(ctx)

	pollTimer := time.NewTimer(w.nextPollDelay())
	defer pollTimer.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-w.wakeCh:
			if !pollTimer.Stop() {
				select {
				case <-pollTimer.C:
				default:
				}
			}
			w.stepPoll(ctx)
			pollTimer.Reset(w.nextPollDelay())
		case <-pollTimer.C:
			w.stepPoll(ctx)
			pollTimer.Reset(w.nextPollDelay())
		case <-telTicker.C:
			_ = w.RefreshTelemetry(ctx)
		}
	}
}

func (w *Worker) stepPoll(ctx context.Context) {
	if w.hangupPending.Swap(false) {
		_, _ = w.at.Exec(ctx, "ATH", 3*time.Second)
	}
	w.flushPendingCDS(ctx)
	_, _ = w.PollSMS(ctx)
}

// RefreshTelemetry reads CSQ, CREG, COPS, and CPMS from the modem.
func (w *Worker) RefreshTelemetry(ctx context.Context) error {
	var csqPtr, sigPtr, dbmPtr *int
	if lines, err := w.at.Exec(ctx, "AT+CSQ", 2500*time.Millisecond); err == nil {
		for _, ln := range lines {
			if m := csqRe.FindStringSubmatch(ln); len(m) == 2 {
				if rssi, err := strconv.Atoi(m[1]); err == nil && rssi >= 0 && rssi <= 31 {
					csqPtr = new(rssi)
					dbmPtr = new(-113 + 2*rssi)
					sigPtr = new(int(float64(rssi)/31.0*100.0 + 0.5))
				}
			}
		}
	}

	netState := "Searching..."
	if lines, err := w.at.Exec(ctx, "AT+CREG?", 2500*time.Millisecond); err == nil {
		for _, ln := range lines {
			if m := cregRe.FindStringSubmatch(ln); len(m) == 2 {
				switch m[1] {
				case "0":
					netState = "Not Registered"
				case "1":
					netState = "Registered (Home)"
				case "2":
					netState = "Searching..."
				case "3":
					netState = "Registration Denied"
				case "4":
					netState = "Unknown"
				case "5":
					netState = "Roaming"
				}
			}
		}
	}

	netName := ""
	if lines, err := w.at.Exec(ctx, "AT+COPS?", 3*time.Second); err == nil {
		for _, ln := range lines {
			if m := copsRe.FindStringSubmatch(ln); len(m) == 2 {
				netName = strings.TrimSpace(m[1])
			}
		}
	}

	simUsed, simSize := -1, -1
	if lines, err := w.at.Exec(ctx, "AT+CPMS?", 2500*time.Millisecond); err == nil {
		for _, ln := range lines {
			if m := cpmsRe.FindStringSubmatch(ln); len(m) == 3 {
				if u, err := strconv.Atoi(m[1]); err == nil {
					simUsed = u
				}
				if sz, err := strconv.Atoi(m[2]); err == nil && sz > 0 {
					simSize = sz
				}
			}
		}
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	netCode := ""
	if len(w.snap.IMSI) >= 5 {
		netCode = w.snap.IMSI[:5]
		if netName == "" {
			if mapped, ok := mccMncNames[netCode]; ok {
				netName = mapped
			}
		}
	}
	w.snap.CSQRSSI = csqPtr
	w.snap.Signal = sigPtr
	w.snap.SignalDBm = dbmPtr
	w.snap.NetworkState = netState
	w.snap.NetCode = netCode
	if netName != "" {
		w.snap.NetName = netName
	}
	if simUsed >= 0 {
		w.snap.SIMUsed = simUsed
	}
	if simSize > 0 {
		w.snap.SIMSize = simSize
	}
	return nil
}

func (w *Worker) handleIncomingCall(caller string) {
	w.hangupPending.Store(true)
	w.Wake()

	clean := strings.TrimSpace(caller)
	if clean == "" {
		clean = "Unknown"
	}
	w.emitLog(fmt.Sprintf("<< RING / +CLIP from %s (auto-hangup)", clean))
	if w.opts.Sink != nil {
		w.mu.RLock()
		mk, imsi := w.snap.ModemKey, w.snap.IMSI
		w.mu.RUnlock()
		w.opts.Sink.SendAsync(transport.CallRingEvent{
			Type:     "call_ring",
			ModemKey: mk,
			IMSI:     imsi,
			Caller:   clean,
			Action:   "hangup",
		})
	}
}

func (w *Worker) handleLiveCDS(pduHex string) {
	dec, err := pdu.DecodePDU(pduHex)
	if err != nil {
		w.emitLog(fmt.Sprintf("<< +CDS decode error: %v", err))
		return
	}
	w.mu.RLock()
	mk, imsi := w.snap.ModemKey, w.snap.IMSI
	w.mu.RUnlock()

	ev := transport.DeliveryReportEvent{
		Type:           "delivery_report",
		EventID:        deterministicEventID("cds", mk, dec.Sender, strconv.Itoa(dec.TPMR), dec.DischargeTime.UTC().Format(time.RFC3339)),
		ModemKey:       mk,
		IMSI:           imsi,
		TPMR:           dec.TPMR,
		Destination:    dec.Sender,
		StatusText:     dec.StatusText,
		DeliveryStatus: dec.DeliveryStatus,
		SMSCDateTime:   dec.DischargeTime.UTC().Format(time.RFC3339),
	}

	w.cdsMu.Lock()
	if len(w.pendingCDS) >= 500 {
		w.pendingCDS = w.pendingCDS[1:]
	}
	w.pendingCDS = append(w.pendingCDS, ev)
	w.cdsMu.Unlock()
	w.Wake()
}

func (w *Worker) flushPendingCDS(ctx context.Context) {
	if w.opts.Sink == nil {
		return
	}
	w.cdsMu.Lock()
	if len(w.pendingCDS) == 0 {
		w.cdsMu.Unlock()
		return
	}
	batch := slices.Clone(w.pendingCDS)
	w.cdsMu.Unlock()

	var remaining []transport.DeliveryReportEvent
	for _, ev := range batch {
		ackCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		ack, err := w.opts.Sink.SendEventWaitACK(ackCtx, ev.EventID, ev)
		cancel()
		if err != nil || !ack.OK {
			remaining = append(remaining, ev)
		}
	}

	w.cdsMu.Lock()
	// Keep any newly appended items plus unACKed items
	extra := w.pendingCDS[len(batch):]
	w.pendingCDS = append(remaining, extra...)
	w.cdsMu.Unlock()
}

// PollSMS reads all stored PDUs via AT+CMGL=4, reassembles multipart messages, emits them
// to the server, and deletes SIM slots via AT+CMGD ONLY after server ACK confirms durability.
func (w *Worker) PollSMS(ctx context.Context) (int, error) {
	w.mu.RLock()
	ready := w.snap.Ready
	mk := w.snap.ModemKey
	imsi := w.snap.IMSI
	w.mu.RUnlock()
	if !ready || mk == "" {
		return 0, nil
	}

	w.mu.Lock()
	w.snap.ModemState = "Polling SIM"
	w.mu.Unlock()
	defer func() {
		w.mu.Lock()
		if w.snap.ModemState == "Polling SIM" {
			w.snap.ModemState = "Idle"
		}
		w.mu.Unlock()
	}()

	lines, err := w.at.Exec(ctx, "AT+CMGL=4", 10*time.Second)
	if err != nil {
		return 0, err
	}

	type rawSlot struct {
		slot   int
		stat   int
		pduHex string
	}
	var slots []rawSlot
	for i := 0; i < len(lines); i++ {
		m := cmglRe.FindStringSubmatch(lines[i])
		if len(m) != 3 {
			continue
		}
		slotNum, _ := strconv.Atoi(m[1])
		statNum, _ := strconv.Atoi(m[2])
		if i+1 < len(lines) {
			i++
			// Only process received messages (0=REC UNREAD, 1=REC READ); ignore stored drafts/sent (2, 3)
			if statNum == 0 || statNum == 1 {
				slots = append(slots, rawSlot{slot: slotNum, stat: statNum, pduHex: strings.TrimSpace(lines[i])})
			}
		}
	}

	if len(slots) == 0 {
		clear(w.mpFirstSeen)
		w.mu.Lock()
		w.snap.SIMUsed = 0
		w.mu.Unlock()
		return 0, nil
	}

	deliveredCount := 0
	mpGroups := make(map[mpKey][]storedPart)

	for _, rs := range slots {
		dec, err := pdu.DecodePDU(rs.pduHex)
		if err != nil {
			w.emitLog(fmt.Sprintf("Skipping undecodable PDU in SIM slot %d: %v", rs.slot, err))
			continue
		}

		if dec.Type == pdu.TypeStatusReport {
			ev := transport.DeliveryReportEvent{
				Type:           "delivery_report",
				EventID:        deterministicEventID("sr", mk, dec.Sender, strconv.Itoa(dec.TPMR), dec.DischargeTime.UTC().Format(time.RFC3339)),
				ModemKey:       mk,
				IMSI:           imsi,
				TPMR:           dec.TPMR,
				Destination:    dec.Sender,
				StatusText:     dec.StatusText,
				DeliveryStatus: dec.DeliveryStatus,
				SMSCDateTime:   dec.DischargeTime.UTC().Format(time.RFC3339),
				SIMSlots:       []int{rs.slot},
			}
			if w.emitAndDeleteSlots(ctx, ev.EventID, ev, []int{rs.slot}) {
				deliveredCount++
			}
			continue
		}

		if dec.UDH == nil || dec.UDH.Total <= 1 {
			ev := transport.SMSReceivedEvent{
				Type:       "sms_received",
				EventID:    deterministicEventID("sms", mk, dec.Sender, dec.Timestamp.UTC().Format(time.RFC3339), dec.Text),
				ModemKey:   mk,
				IMSI:       imsi,
				Sender:     dec.Sender,
				Text:       dec.Text,
				ReceivedAt: dec.Timestamp.UTC().Format(time.RFC3339),
				Coding:     dec.Coding,
				SMSC:       dec.SMSC,
				ClassCode:  dec.Class,
				PartsCount: 1,
				SIMSlots:   []int{rs.slot},
			}
			if w.emitAndDeleteSlots(ctx, ev.EventID, ev, []int{rs.slot}) {
				deliveredCount++
			}
			continue
		}

		key := mpKey{sender: dec.Sender, ref: dec.UDH.Ref, total: dec.UDH.Total}
		mpGroups[key] = append(mpGroups[key], storedPart{slot: rs.slot, dec: dec})
	}

	// Clean stale multipart timers for groups no longer on SIM.
	maps.DeleteFunc(w.mpFirstSeen, func(k mpKey, _ time.Time) bool {
		_, exists := mpGroups[k]
		return !exists
	})

	now := time.Now()
	for key, group := range mpGroups {
		firstSeen, ok := w.mpFirstSeen[key]
		if !ok {
			w.mpFirstSeen[key] = now
			firstSeen = now
		}

		byPart := make(map[int]storedPart, len(group))
		var allSlots []int
		for _, item := range group {
			allSlots = append(allSlots, item.slot)
			if _, exists := byPart[item.dec.UDH.Part]; !exists {
				byPart[item.dec.UDH.Part] = item
			}
		}

		if len(byPart) < key.total && now.Sub(firstSeen) < w.opts.MultipartTimeout {
			// Crash-safe wait: leave parts untouched on SIM until remaining segments arrive
			continue
		}

		partNums := slices.Sorted(maps.Keys(byPart))

		var body strings.Builder
		for _, pn := range partNums {
			body.WriteString(byPart[pn].dec.Text)
		}
		firstPart := byPart[partNums[0]].dec
		lastPart := byPart[partNums[len(partNums)-1]].dec
		fullText := body.String()

		ev := transport.SMSReceivedEvent{
			Type:       "sms_received",
			EventID:    deterministicEventID("mp", mk, key.sender, strconv.Itoa(key.ref), firstPart.Timestamp.UTC().Format(time.RFC3339), fullText),
			ModemKey:   mk,
			IMSI:       imsi,
			Sender:     key.sender,
			Text:       fullText,
			ReceivedAt: lastPart.Timestamp.UTC().Format(time.RFC3339),
			Coding:     firstPart.Coding,
			SMSC:       firstPart.SMSC,
			ClassCode:  firstPart.Class,
			PartsCount: len(partNums),
			SIMSlots:   allSlots,
		}
		if w.emitAndDeleteSlots(ctx, ev.EventID, ev, allSlots) {
			delete(w.mpFirstSeen, key)
			deliveredCount++
		}
	}

	if deliveredCount > 0 {
		w.smsReceived.Add(uint64(deliveredCount))
	}
	return deliveredCount, nil
}

// emitAndDeleteSlots sends an event to the main server and executes AT+CMGD ONLY after ACK.
func (w *Worker) emitAndDeleteSlots(ctx context.Context, eventID string, payload any, slots []int) bool {
	if w.opts.Sink == nil {
		return false
	}
	ackCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	ack, err := w.opts.Sink.SendEventWaitACK(ackCtx, eventID, payload)
	cancel()
	if err != nil || !ack.OK {
		return false
	}
	for _, slot := range slots {
		_, _ = w.at.Exec(ctx, fmt.Sprintf("AT+CMGD=%d", slot), 4*time.Second)
	}
	return true
}

// SendSMS encodes text into 1..N SMS-SUBMIT PDUs and transmits them via AT+CMGS.
func (w *Worker) SendSMS(
	ctx context.Context,
	destination string,
	text string,
	forceUnicode bool,
	requestDeliveryReport bool,
) (tpmrs []int, udhRef int, partsCount int, err error) {
	w.inFlightWG.Add(1)
	defer w.inFlightWG.Done()

	ref := byte(w.refSeq.Add(1) & 0xFF)
	if ref == 0 {
		ref = byte(w.refSeq.Add(1) & 0xFF)
	}

	parts, err := pdu.EncodeSubmitPDUs(destination, text, forceUnicode, requestDeliveryReport, ref)
	if err != nil {
		w.smsFailed.Add(1)
		return nil, 0, 0, err
	}

	w.mu.Lock()
	w.snap.ModemState = "Busy (Sending SMS)"
	w.mu.Unlock()
	defer func() {
		w.mu.Lock()
		if w.snap.ModemState == "Busy (Sending SMS)" {
			w.snap.ModemState = "Idle"
		}
		w.mu.Unlock()
	}()

	tpmrs = make([]int, 0, len(parts))
	for _, p := range parts {
		w.emitLog(fmt.Sprintf(">> AT+CMGS=%d (part %d/%d -> %s, %s)", p.TPDULen, p.SeqPos, p.Total, destination, p.Coding))
		tpmr, sendErr := w.at.SendPDU(ctx, p.TPDULen, p.PDUHex, 30*time.Second)
		if sendErr != nil {
			w.smsFailed.Add(1)
			w.emitLog(fmt.Sprintf("<< AT+CMGS ERROR: %v", sendErr))
			return tpmrs, int(ref), len(parts), sendErr
		}
		w.emitLog(fmt.Sprintf("<< +CMGS: %d OK", tpmr))
		tpmrs = append(tpmrs, tpmr)
	}
	w.smsSent.Add(1)
	return tpmrs, int(ref), len(parts), nil
}

// RawAT runs an arbitrary diagnostic AT command and returns the raw response text.
func (w *Worker) RawAT(ctx context.Context, cmd string, timeout time.Duration) (string, error) {
	if timeout <= 0 {
		timeout = 8 * time.Second
	}
	lines, err := w.at.Exec(ctx, cmd, timeout)
	out := strings.Join(lines, "\n")
	if out == "" && err == nil {
		out = "OK"
	}
	return out, err
}

// SendUSSD executes an interactive AT+CUSD USSD request.
func (w *Worker) SendUSSD(ctx context.Context, code string, timeout time.Duration) (string, error) {
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	return w.at.ExecUSSD(ctx, code, timeout)
}

// FlushSIM deletes all messages from SIM storage and refreshes storage counters.
func (w *Worker) FlushSIM(ctx context.Context) (deleted int, simUsed int, simSize int, err error) {
	w.mu.RLock()
	before := w.snap.SIMUsed
	sz := w.snap.SIMSize
	w.mu.RUnlock()

	if _, err = w.at.Exec(ctx, "AT+CMGD=1,4", 10*time.Second); err != nil {
		// Fallback: list and delete individually
		lines, lErr := w.at.Exec(ctx, "AT+CMGL=4", 8*time.Second)
		if lErr != nil {
			return 0, before, sz, err
		}
		for _, ln := range lines {
			if m := cmglRe.FindStringSubmatch(ln); len(m) == 3 {
				if _, dErr := w.at.Exec(ctx, "AT+CMGD="+m[1], 3*time.Second); dErr == nil {
					deleted++
				}
			}
		}
		err = nil
	} else {
		deleted = before
	}

	clear(w.mpFirstSeen)
	_ = w.RefreshTelemetry(ctx)
	w.mu.RLock()
	simUsed, simSize = w.snap.SIMUsed, w.snap.SIMSize
	w.mu.RUnlock()
	return deleted, simUsed, simSize, err
}

// Reinit soft-resets (ATZ) or hard-restarts (AT+CFUN=1,1) the modem and re-initializes it.
func (w *Worker) Reinit(ctx context.Context, hard bool) (string, error) {
	cmd := "ATZ"
	delay := 500 * time.Millisecond
	if hard {
		cmd = "AT+CFUN=1,1"
		delay = 3 * time.Second
	}
	if _, err := w.at.Exec(ctx, cmd, 8*time.Second); err != nil {
		return "", err
	}
	if err := sleepContext(ctx, delay); err != nil {
		return "", err
	}
	if err := w.initializeModem(ctx); err != nil {
		return "", err
	}
	return fmt.Sprintf("%s complete (state=%s)", cmd, w.Snapshot().ModemState), nil
}

func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func deterministicEventID(parts ...string) string {
	h := sha256.New()
	for i, p := range parts {
		if i > 0 {
			_, _ = h.Write([]byte{'|'})
		}
		_, _ = h.Write([]byte(p))
	}
	return "evt_" + hex.EncodeToString(h.Sum(nil)[:12])
}
