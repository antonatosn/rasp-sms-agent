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

	// Unplug p0 -> ScanOnce should cleanly detach modem.
	_ = os.Remove(p0)
	_ = os.Remove(p1)
	snaps = mgr.ScanOnce(ctx)
	if len(snaps) != 0 {
		t.Fatalf("expected 0 modems after unplug, got %+v", snaps)
	}
}
