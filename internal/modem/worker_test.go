package modem

import (
	"context"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/antonatosn/rasp-sms-agent/internal/discovery"
	"github.com/antonatosn/rasp-sms-agent/internal/pdu"
	"github.com/antonatosn/rasp-sms-agent/internal/serial"
	"github.com/antonatosn/rasp-sms-agent/internal/transport"
)

type fakeOpener struct {
	mu    sync.Mutex
	ports map[string]*serial.MockModemPort
}

func (f *fakeOpener) Open(path string, _ int) (serial.Port, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.ports[path]
	if !ok {
		return nil, os.ErrNotExist
	}
	return p, nil
}

type fakeSink struct {
	mu      sync.Mutex
	ackOK   atomic.Bool
	acked   []any
	async   []any
	eventCh chan any
}

func newFakeSink(ackOK bool) *fakeSink {
	s := &fakeSink{eventCh: make(chan any, 32)}
	s.ackOK.Store(ackOK)
	return s
}

func (s *fakeSink) SendEventWaitACK(_ context.Context, eventID string, payload any) (transport.EventAck, error) {
	s.mu.Lock()
	s.acked = append(s.acked, payload)
	s.mu.Unlock()
	select {
	case s.eventCh <- payload:
	default:
	}
	ok := s.ackOK.Load()
	return transport.EventAck{Type: "event_ack", EventID: eventID, OK: ok}, nil
}

func (s *fakeSink) SendAsync(payload any) {
	s.mu.Lock()
	s.async = append(s.async, payload)
	s.mu.Unlock()
	select {
	case s.eventCh <- payload:
	default:
	}
}

func makeDeliverHex(senderAddrHex string, text string, udh *pdu.ConcatUDH) string {
	var first byte = 0x04
	var ud []byte
	var udl byte
	var dcs byte = 0x00

	if !pdu.IsGSM7(text) {
		dcs = 0x08
		if udh != nil {
			first |= 0x40
			ud = append(ud, pdu.BuildConcatUDH8(byte(udh.Ref), udh.Total, udh.Part)...)
		}
		ud = append(ud, pdu.EncodeUCS2(text)...)
		udl = byte(len(ud))
	} else {
		septets, _ := pdu.EncodeGSM7Septets(text)
		if udh != nil {
			first |= 0x40
			udhBytes := pdu.BuildConcatUDH8(byte(udh.Ref), udh.Total, udh.Part)
			fill := (7 - (len(udhBytes)*8)%7) % 7
			udhSeptets := (len(udhBytes)*8 + fill) / 7
			udl = byte(udhSeptets + len(septets))
			ud = append(ud, udhBytes...)
			ud = append(ud, pdu.PackGSM7(septets, fill)...)
		} else {
			udl = byte(len(septets))
			ud = pdu.PackGSM7(septets, 0)
		}
	}

	senderBytes, _ := hex.DecodeString(senderAddrHex)
	var out []byte
	out = append(out, 0x00, first)
	out = append(out, senderBytes...)
	out = append(out, 0x00, dcs)
	out = append(out, 0x62, 0x21, 0x21, 0x01, 0x55, 0x00, 0x80)
	out = append(out, udl)
	out = append(out, ud...)
	return strings.ToUpper(hex.EncodeToString(out))
}

func TestWorkerAckGatedSimDurabilityAndCommands(t *testing.T) {
	mockPort := serial.NewMockModemPort("202010000000001", "861234567890123")
	opener := &fakeOpener{ports: map[string]*serial.MockModemPort{"/dev/ttyUSB0": mockPort}}

	// Start with ACK=false (cloud unreachable) to prove SMS is NOT deleted from SIM.
	sink := newFakeSink(false)
	ctx := t.Context()

	w, err := ProbeAndStart(ctx, WorkerOptions{
		PortInfo:          discovery.PortInfo{Path: "/dev/ttyUSB0", TTYName: "ttyUSB0", USBVID: "1a86", USBPID: "7523"},
		Opener:            opener,
		Sink:              sink,
		PreferredBaud:     115200,
		PollInterval:      50 * time.Millisecond,
		TelemetryInterval: 5 * time.Second,
		MultipartTimeout:  200 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("ProbeAndStart failed: %v", err)
	}

	snap := w.Snapshot()
	if snap.ModemKey != "202010000000001" || snap.IMEI != "861234567890123" || snap.NetName != "Cosmote" || !snap.Ready {
		t.Fatalf("unexpected initial snapshot: %+v", snap)
	}
	if snap.CSQRSSI == nil || *snap.CSQRSSI != 22 || snap.SignalDBm == nil || *snap.SignalDBm != -69 {
		t.Fatalf("unexpected signal pointers in snapshot: %+v", snap)
	}

	// Add 1 SMS on SIM; poll while cloud ACK is false -> slot MUST remain on SIM.
	pdu1 := makeDeliverHex("0C91039621436587", "Important OTP 9999", nil)
	mockPort.AddStoredSMS(1, pdu1, false)

	found, err := w.PollSMS(ctx)
	if err != nil {
		t.Fatalf("PollSMS failed: %v", err)
	}
	if found != 0 {
		t.Fatalf("expected 0 delivered when ACK=false, got %d", found)
	}
	if mockPort.SnapshotStoredCount() != 1 || len(mockPort.SnapshotDeletedSlots()) != 0 {
		t.Fatalf("SIM slot MUST NOT be deleted before server ACK! stored=%d deleted=%v",
			mockPort.SnapshotStoredCount(), mockPort.SnapshotDeletedSlots())
	}

	// Now cloud comes back online (ACK=true) -> next poll delivers & deletes slot 1.
	sink.ackOK.Store(true)
	found, err = w.PollSMS(ctx)
	if err != nil || found != 1 {
		t.Fatalf("expected 1 delivered when ACK=true, got found=%d err=%v", found, err)
	}
	if mockPort.SnapshotStoredCount() != 0 {
		t.Fatalf("expected SIM slot deleted after ACK, still stored=%d", mockPort.SnapshotStoredCount())
	}

	// Test multipart SMS reassembly across slots 2 & 3.
	mp1 := makeDeliverHex("0C91039621436587", "Hello part one ", &pdu.ConcatUDH{Ref: 7, Total: 2, Part: 1})
	mp2 := makeDeliverHex("0C91039621436587", "and part two!", &pdu.ConcatUDH{Ref: 7, Total: 2, Part: 2})
	mockPort.AddStoredSMS(2, mp1, false)
	// Poll with only 1 of 2 parts -> must wait (not deliver prematurely).
	found, _ = w.PollSMS(ctx)
	if found != 0 || mockPort.SnapshotStoredCount() != 1 {
		t.Fatalf("expected multipart wait on 1/2 parts, got found=%d stored=%d", found, mockPort.SnapshotStoredCount())
	}
	// Part 2 arrives -> assembled and both slots deleted after ACK.
	mockPort.AddStoredSMS(3, mp2, false)
	found, err = w.PollSMS(ctx)
	if err != nil || found != 1 || mockPort.SnapshotStoredCount() != 0 {
		t.Fatalf("expected assembled multipart delivery, found=%d err=%v stored=%d", found, err, mockPort.SnapshotStoredCount())
	}
	sink.mu.Lock()
	lastMsg, ok := sink.acked[len(sink.acked)-1].(transport.SMSReceivedEvent)
	sink.mu.Unlock()
	if !ok || lastMsg.Text != "Hello part one and part two!" || lastMsg.PartsCount != 2 {
		t.Fatalf("unexpected assembled multipart event: %+v", lastMsg)
	}

	// Test SendSMS (single & multipart).
	tpmrs, _, parts, err := w.SendSMS(ctx, "+306912345678", "Test outbound SMS", false, true)
	if err != nil || parts != 1 || len(tpmrs) != 1 || tpmrs[0] != 10 {
		t.Fatalf("SendSMS failed: tpmrs=%v parts=%d err=%v", tpmrs, parts, err)
	}

	// Test USSD & Raw AT & FlushSIM & Reinit.
	ussdReply, err := w.SendUSSD(ctx, "*133#", 3*time.Second)
	if err != nil || !strings.Contains(ussdReply, "+306900000001") {
		t.Fatalf("SendUSSD unexpected: reply=%q err=%v", ussdReply, err)
	}
	atReply, err := w.RawAT(ctx, "AT+CSQ", 3*time.Second)
	if err != nil || !strings.Contains(atReply, "+CSQ: 22") {
		t.Fatalf("RawAT unexpected: reply=%q err=%v", atReply, err)
	}
	mockPort.AddStoredSMS(5, pdu1, false)
	if _, used, _, err := w.FlushSIM(ctx); err != nil || used != 0 {
		t.Fatalf("FlushSIM failed: used=%d err=%v", used, err)
	}
	if msg, err := w.Reinit(ctx, false); err != nil || !strings.Contains(msg, "ATZ") {
		t.Fatalf("Reinit failed: msg=%q err=%v", msg, err)
	}

	// Start worker loop to test unsolicited +CDS and +CLIP auto-hangup.
	w.Start(ctx)
	defer w.Stop()

	// Inject live +CDS delivery report.
	cdsHex := "00060A0C91039621436587622121110000806221211100508000"
	mockPort.InjectURC("\r\n+CDS: 25\r\n" + cdsHex + "\r\n")
	// Inject incoming call +CLIP -> should emit call_ring & send ATH.
	mockPort.InjectURC("\r\nRING\r\n+CLIP: \"+306987654321\",145\r\n")

	deadline := time.After(2 * time.Second)
	gotCDS, gotCall := false, false
	for !gotCDS || !gotCall {
		select {
		case ev := <-sink.eventCh:
			switch e := ev.(type) {
			case transport.DeliveryReportEvent:
				if e.TPMR == 10 && e.StatusText == "Delivered" {
					gotCDS = true
				}
			case transport.CallRingEvent:
				if e.Caller == "+306987654321" {
					gotCall = true
				}
			}
		case <-deadline:
			t.Fatalf("timed out waiting for URCs: gotCDS=%v gotCall=%v", gotCDS, gotCall)
		}
	}

	// Wait briefly for ATH hangup.
	time.Sleep(100 * time.Millisecond)
	if mockPort.SnapshotHangupCount() < 1 {
		t.Fatal("expected ATH hangup after incoming +CLIP")
	}
}

func TestWorkerStopBeforeStartAndMultipartTimeoutSynctest(t *testing.T) {
	// Using Go's testing/synctest bubble, a 15-second multipart timeout and a
	// 30-second cancelled sleep execute deterministically in virtual time (<1ms real)
	// while also asserting zero goroutine leaks on teardown.
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()

		// Verify context-aware sleep cancels cleanly in virtual time.
		cancelCtx, cancel := context.WithTimeout(ctx, 1*time.Second)
		defer cancel()
		if err := sleepContext(cancelCtx, 30*time.Second); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("sleepContext err = %v, want DeadlineExceeded", err)
		}

		mockPort := serial.NewMockModemPort("202010000000077", "861234567890777")
		opener := &fakeOpener{ports: map[string]*serial.MockModemPort{"/dev/ttyUSB7": mockPort}}
		sink := newFakeSink(true)

		w, err := ProbeAndStart(ctx, WorkerOptions{
			PortInfo:         discovery.PortInfo{Path: "/dev/ttyUSB7", TTYName: "ttyUSB7"},
			Opener:           opener,
			Sink:             sink,
			PreferredBaud:    115200,
			MultipartTimeout: 15 * time.Second,
		})
		if err != nil {
			t.Fatalf("ProbeAndStart failed: %v", err)
		}
		// Ensure Stop() is idempotent and safe even if Start() was never called.
		defer func() {
			w.Stop()
			w.Stop()
		}()

		part1 := makeDeliverHex("0C91039621436587", "Partial segment 1", &pdu.ConcatUDH{Ref: 42, Total: 2, Part: 1})
		mockPort.AddStoredSMS(1, part1, false)

		found, err := w.PollSMS(ctx)
		if err != nil || found != 0 {
			t.Fatalf("expected initial wait for part 2, got found=%d err=%v", found, err)
		}

		// Advance virtual clock by 10s (still under 15s timeout).
		time.Sleep(10 * time.Second)
		found, err = w.PollSMS(ctx)
		if err != nil || found != 0 {
			t.Fatalf("expected wait at t=10s, got found=%d err=%v", found, err)
		}

		// Advance virtual clock past the 15s MultipartTimeout -> delivers partial SMS & deletes slot.
		time.Sleep(6 * time.Second)
		found, err = w.PollSMS(ctx)
		if err != nil || found != 1 || mockPort.SnapshotStoredCount() != 0 {
			t.Fatalf("expected partial delivery at t=16s, got found=%d err=%v stored=%d",
				found, err, mockPort.SnapshotStoredCount())
		}
	})
}

func TestManagerHotplugAndMultiInterfaceDedup(t *testing.T) {
	tmp := t.TempDir()
	p0 := filepath.Join(tmp, "ttyUSB0")
	p1 := filepath.Join(tmp, "ttyUSB1") // simulates second AT interface of same LTE modem (same IMSI!)
	_ = os.WriteFile(p0, nil, 0o600)
	_ = os.WriteFile(p1, nil, 0o600)

	m0 := serial.NewMockModemPort("202010000000099", "869999999999999")
	m1 := serial.NewMockModemPort("202010000000099", "869999999999999")
	opener := &fakeOpener{ports: map[string]*serial.MockModemPort{p0: m0, p1: m1}}
	sink := newFakeSink(true)

	sc := discovery.NewScanner([]string{filepath.Join(tmp, "ttyUSB*")})
	sc.SysTTYDir = ""
	mgr := NewManager(ManagerConfig{
		Scanner:           sc,
		Opener:            opener,
		Sink:              sink,
		PreferredBaud:     115200,
		ScanInterval:      50 * time.Millisecond,
		PollInterval:      100 * time.Millisecond,
		TelemetryInterval: 5 * time.Second,
	})

	ctx := t.Context()
	defer mgr.StopAll()

	snaps := mgr.ScanOnce(ctx)
	if len(snaps) != 1 || snaps[0].ModemKey != "202010000000099" {
		t.Fatalf("expected multi-interface dedup to 1 modem, got %+v", snaps)
	}

	// Command routing through Manager.
	res := mgr.HandleCommand(ctx, transport.ServerCommand{
		Type:                  "send_sms",
		CmdID:                 "cmd-1",
		ModemKey:              "202010000000099",
		Destination:           "+306911111111",
		Text:                  "via manager",
		RequestDeliveryReport: true,
	})
	if !res.OK || len(res.TPMRs) != 1 {
		t.Fatalf("HandleCommand send_sms failed: %+v", res)
	}

	// Test all remaining HandleCommand types.
	if r := mgr.HandleCommand(ctx, transport.ServerCommand{Type: "scan", CmdID: "c-scan"}); !r.OK || len(r.Modems) != 1 {
		t.Fatalf("scan command failed: %+v", r)
	}
	if r := mgr.HandleCommand(ctx, transport.ServerCommand{Type: "at", CmdID: "c-at1", ModemKey: "202010000000099", Command: "AT+CSQ"}); !r.OK || !strings.Contains(r.Response, "+CSQ:") {
		t.Fatalf("at(Command) failed: %+v", r)
	}
	if r := mgr.HandleCommand(ctx, transport.ServerCommand{Type: "at", CmdID: "c-at2", ModemKey: "202010000000099", Cmd: "AT"}); !r.OK {
		t.Fatalf("at(Cmd) failed: %+v", r)
	}
	if r := mgr.HandleCommand(ctx, transport.ServerCommand{Type: "at", CmdID: "c-at-empty", ModemKey: "202010000000099"}); r.OK || !strings.Contains(r.Error, "missing AT") {
		t.Fatalf("expected missing AT error, got: %+v", r)
	}
	if r := mgr.HandleCommand(ctx, transport.ServerCommand{Type: "ussd", CmdID: "c-ussd", ModemKey: "202010000000099", Code: "*133#"}); !r.OK || !strings.Contains(r.Response, "+306900000001") {
		t.Fatalf("ussd command failed: %+v", r)
	}
	if r := mgr.HandleCommand(ctx, transport.ServerCommand{Type: "send_ussd", CmdID: "c-ussd-empty", ModemKey: "202010000000099"}); r.OK || !strings.Contains(r.Error, "missing USSD") {
		t.Fatalf("expected missing USSD error, got: %+v", r)
	}
	if r := mgr.HandleCommand(ctx, transport.ServerCommand{Type: "flush_sim", CmdID: "c-flush", ModemKey: "202010000000099"}); !r.OK {
		t.Fatalf("flush_sim command failed: %+v", r)
	}
	if r := mgr.HandleCommand(ctx, transport.ServerCommand{Type: "poll_now", CmdID: "c-poll", ModemKey: "202010000000099"}); !r.OK {
		t.Fatalf("poll_now command failed: %+v", r)
	}
	if r := mgr.HandleCommand(ctx, transport.ServerCommand{Type: "reinit", CmdID: "c-reinit", ModemKey: "202010000000099"}); !r.OK || !strings.Contains(r.Message, "ATZ") {
		t.Fatalf("reinit command failed: %+v", r)
	}
	if r := mgr.HandleCommand(ctx, transport.ServerCommand{Type: "send_sms", CmdID: "c-bad-dest", ModemKey: "202010000000099", Destination: "", Text: "hi"}); r.OK {
		t.Fatalf("expected send_sms error on empty destination, got: %+v", r)
	}
	if r := mgr.HandleCommand(ctx, transport.ServerCommand{Type: "unknown_op", CmdID: "c-unk", ModemKey: "202010000000099"}); r.OK || !strings.Contains(r.Error, "unsupported") {
		t.Fatalf("expected unsupported error, got: %+v", r)
	}
	if r := mgr.HandleCommand(ctx, transport.ServerCommand{Type: "poll_now", CmdID: "c-miss", ModemKey: "no-such-modem"}); r.OK || !strings.Contains(r.Error, "not attached") {
		t.Fatalf("expected not attached error, got: %+v", r)
	}

	// SetSink, WakeAll, Stats, and Manager.Run cancellation.
	mgr.SetSink(sink)
	mgr.WakeAll()
	if st := mgr.Stats(); st.Attached != 1 || st.Ready != 1 || st.SMSSent < 1 {
		t.Fatalf("unexpected Manager.Stats: %+v", st)
	}

	// Unplug p0 -> ScanOnce should cleanly detach modem.
	_ = os.Remove(p0)
	_ = os.Remove(p1)
	snaps = mgr.ScanOnce(ctx)
	if len(snaps) != 0 {
		t.Fatalf("expected 0 modems after unplug, got %+v", snaps)
	}

	// Failing port triggers backoff; subsequent ScanOnce skips until manual scan clears backoffs.
	pBad := filepath.Join(tmp, "ttyUSB9")
	_ = os.WriteFile(pBad, nil, 0o600)
	_ = mgr.ScanOnce(ctx)
	mgr.mu.RLock()
	bo := mgr.backoffs[pBad]
	mgr.mu.RUnlock()
	if bo == nil || bo.failures < 1 {
		t.Fatalf("expected backoff recorded for failing port, got %+v", bo)
	}
	// Run loop briefly and cancel cleanly.
	runCtx, runCancel := context.WithTimeout(ctx, 80*time.Millisecond)
	defer runCancel()
	mgr.Run(runCtx)
}

func TestWorkerEdgeCasesAndATClientErrors(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()

		// Test hard_reset (3s sleep) and SIM status report + CREG states + MCC/MNC fallback in virtual time.
		m := serial.NewMockModemPort("202010000000055", "861234567890055")
		m.NetName = "" // Force MCC+MNC lookup ("20201" -> "Cosmote")
		m.CREGStat = 5 // Roaming
		opener := &fakeOpener{ports: map[string]*serial.MockModemPort{"/dev/ttyUSB5": m}}
		sink := newFakeSink(true)

		fatalCh := make(chan string, 1)
		w, err := ProbeAndStart(ctx, WorkerOptions{
			PortInfo:      discovery.PortInfo{Path: "/dev/ttyUSB5", TTYName: "ttyUSB5"},
			Opener:        opener,
			Sink:          sink,
			PreferredBaud: 115200,
			OnFatal: func(portPath, reason string) {
				fatalCh <- portPath + ":" + reason
			},
		})
		if err != nil {
			t.Fatalf("ProbeAndStart failed: %v", err)
		}

		snap := w.Snapshot()
		if snap.NetName != "Cosmote" || snap.NetworkState != "Roaming" {
			t.Fatalf("expected Cosmote/Roaming, got %+v", snap)
		}

		// Exercise remaining CREG states (0, 2, 3, 4).
		for stat, want := range map[int]string{
			0: "Not Registered",
			2: "Searching...",
			3: "Registration Denied",
			4: "Unknown",
		} {
			m.CREGStat = stat
			if err := w.RefreshTelemetry(ctx); err != nil {
				t.Fatalf("RefreshTelemetry(CREG=%d) failed: %v", stat, err)
			}
			if got := w.Snapshot().NetworkState; got != want {
				t.Fatalf("CREG=%d -> %q, want %q", stat, got, want)
			}
		}

		// Stored StatusReport PDU on SIM is decoded, ACKed, and deleted.
		cdsHex := "00060A0C91039621436587622121110000806221211100508000"
		m.AddStoredSMS(1, cdsHex, true)
		found, err := w.PollSMS(ctx)
		if err != nil || found != 1 || m.SnapshotStoredCount() != 0 {
			t.Fatalf("expected stored StatusReport delivery, found=%d err=%v stored=%d", found, err, m.SnapshotStoredCount())
		}

		// Hard reset (3s virtual sleep via synctest).
		if msg, err := w.Reinit(ctx, true); err != nil || !strings.Contains(msg, "AT+CFUN=1,1") {
			t.Fatalf("hard Reinit failed: msg=%q err=%v", msg, err)
		}

		// Test SIM not inserted / IMEI-only fallback.
		mNoSIM := serial.NewMockModemPort("", "869900112233445")
		mNoSIM.CPIN = ""
		opener.ports["/dev/ttyUSB6"] = mNoSIM
		wNoSIM, err := ProbeAndStart(ctx, WorkerOptions{
			PortInfo: discovery.PortInfo{Path: "/dev/ttyUSB6", TTYName: "ttyUSB6"},
			Opener:   opener,
			Sink:     sink,
		})
		if err != nil {
			t.Fatalf("IMEI-only ProbeAndStart failed: %v", err)
		}
		if s := wNoSIM.Snapshot(); s.ModemKey != "imei:869900112233445" || s.Ready {
			t.Fatalf("unexpected IMEI-only snapshot: %+v", s)
		}
		wNoSIM.Stop()

		// Closing underlying serial port triggers OnFatal callback and ATClient closed errors.
		_ = m.Close()
		select {
		case msg := <-fatalCh:
			if !strings.Contains(msg, "/dev/ttyUSB5") {
				t.Fatalf("unexpected fatal msg: %q", msg)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for OnFatal callback")
		}

		w.Stop()
		if _, err := w.at.Exec(ctx, "AT", time.Second); !errors.Is(err, ErrPortClosed) {
			t.Fatalf("expected ErrPortClosed after Stop, got %v", err)
		}
		if _, err := w.at.SendPDU(ctx, 10, "0011", time.Second); !errors.Is(err, ErrPortClosed) {
			t.Fatalf("expected ErrPortClosed on SendPDU after Stop, got %v", err)
		}
		if _, err := w.at.ExecUSSD(ctx, "*133#", time.Second); !errors.Is(err, ErrPortClosed) {
			t.Fatalf("expected ErrPortClosed on ExecUSSD after Stop, got %v", err)
		}
	})
}
