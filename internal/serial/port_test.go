package serial

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

type stubPort struct {
	readData  []byte
	written   []byte
	timeout   time.Duration
	closeErr  error
	closeCall bool
}

func (s *stubPort) Read(p []byte) (int, error) {
	n := copy(p, s.readData)
	return n, nil
}

func (s *stubPort) Write(p []byte) (int, error) {
	s.written = append(s.written, p...)
	return len(p), nil
}

func (s *stubPort) SetReadTimeout(t time.Duration) error {
	s.timeout = t
	return nil
}

func (s *stubPort) Close() error {
	s.closeCall = true
	return s.closeErr
}

type stubCloser struct {
	err    error
	closed bool
}

func (c *stubCloser) Close() error {
	c.closed = true
	return c.err
}

func readAllAvailable(t *testing.T, p Port) string {
	t.Helper()
	var out strings.Builder
	buf := make([]byte, 512)
	for range 10 {
		n, err := p.Read(buf)
		if n > 0 {
			out.Write(buf[:n])
		}
		if err != nil || n == 0 {
			break
		}
	}
	return out.String()
}

func TestLockedPortAndRealOpener(t *testing.T) {
	errPort := errors.New("port close error")
	errLock := errors.New("lock close error")
	sp := &stubPort{readData: []byte("OK\r\n"), closeErr: errPort}
	lc := &stubCloser{err: errLock}

	lp := &lockedPort{port: sp, lock: lc}
	if err := lp.SetReadTimeout(150 * time.Millisecond); err != nil || sp.timeout != 150*time.Millisecond {
		t.Fatalf("SetReadTimeout failed: timeout=%v err=%v", sp.timeout, err)
	}
	if _, err := lp.Write([]byte("AT\r")); err != nil || string(sp.written) != "AT\r" {
		t.Fatalf("Write failed: written=%q err=%v", sp.written, err)
	}
	buf := make([]byte, 16)
	n, err := lp.Read(buf)
	if err != nil || string(buf[:n]) != "OK\r\n" {
		t.Fatalf("Read failed: %q err=%v", buf[:n], err)
	}
	closeErr := lp.Close()
	if !errors.Is(closeErr, errPort) || !errors.Is(closeErr, errLock) || !sp.closeCall || !lc.closed {
		t.Fatalf("Close did not join errors properly: %v", closeErr)
	}

	// RealOpener fails cleanly on a nonexistent device path.
	if _, err := (RealOpener{}).Open(filepath.Join(t.TempDir(), "nonexistent-tty"), 115200); err == nil {
		t.Fatal("expected RealOpener.Open to fail for nonexistent path")
	}

	// Test acquirePortLock directly on a temporary file.
	lockPath := filepath.Join(t.TempDir(), "ttyMock0")
	if err := os.WriteFile(lockPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	lock1, err := acquirePortLock(lockPath)
	if err != nil {
		t.Fatalf("acquirePortLock first call failed: %v", err)
	}
	if runtime.GOOS == "linux" {
		if lock1 == nil {
			t.Fatal("expected non-nil lock on linux")
		}
		if _, err := acquirePortLock(lockPath); err == nil {
			t.Fatal("expected second exclusive flock to fail while held")
		}
		if err := lock1.Close(); err != nil {
			t.Fatalf("unlock failed: %v", err)
		}
		lock2, err := acquirePortLock(lockPath)
		if err != nil {
			t.Fatalf("re-lock after close failed: %v", err)
		}
		_ = lock2.Close()
	}
}

func TestMockModemPortCommandsAndIO(t *testing.T) {
	m := NewMockModemPort("202010000000123", "861234567890999")
	if err := m.SetReadTimeout(15 * time.Millisecond); err != nil {
		t.Fatalf("SetReadTimeout failed: %v", err)
	}

	// Timeout read on empty buffer returns (0, nil).
	buf := make([]byte, 64)
	if n, err := m.Read(buf); n != 0 || err != nil {
		t.Fatalf("expected (0, nil) on empty read timeout, got (%d, %v)", n, err)
	}

	sendAT := func(cmd string) string {
		if _, err := m.Write([]byte(cmd + "\r")); err != nil {
			t.Fatalf("Write(%q) failed: %v", cmd, err)
		}
		return readAllAvailable(t, m)
	}

	for _, tc := range []struct {
		cmd  string
		want string
	}{
		{"AT", "OK"},
		{"ATE0", "OK"},
		{"AT+CPIN?", "+CPIN: READY"},
		{"AT+CIMI", "202010000000123"},
		{"AT+GSN", "861234567890999"},
		{"AT+CCID", "8930010000000000001"},
		{"AT+CNUM", "+306900000001"},
		{"AT+CSQ", "+CSQ: 22,0"},
		{"AT+CREG?", "+CREG: 0,1"},
		{"AT+COPS?", `"Cosmote"`},
		{"AT+CPMS?", `+CPMS: "SM",0,30`},
		{"ATZ", "OK"},
		{"ATH", "OK"},
		{`AT+CUSD=1,"*133#",15`, "+CUSD:"},
		{"AT+UNKNOWN", "OK"},
	} {
		got := sendAT(tc.cmd)
		if !strings.Contains(got, tc.want) {
			t.Fatalf("cmd %q -> %q, want substring %q", tc.cmd, got, tc.want)
		}
	}
	if m.SnapshotHangupCount() != 1 || m.ReinitCount != 1 {
		t.Fatalf("unexpected hangup=%d reinit=%d", m.SnapshotHangupCount(), m.ReinitCount)
	}

	// Empty SIM / network / MSISDN branches.
	m.CPIN = ""
	if got := sendAT("AT+CPIN?"); !strings.Contains(got, "SIM not inserted") {
		t.Fatalf("expected SIM not inserted, got %q", got)
	}
	m.IMSI = ""
	if got := sendAT("AT+CIMI"); !strings.Contains(got, "ERROR") {
		t.Fatalf("expected ERROR for empty IMSI, got %q", got)
	}
	m.MSISDN = ""
	if got := sendAT("AT+CNUM"); !strings.Contains(got, "OK") {
		t.Fatalf("expected OK for empty MSISDN, got %q", got)
	}
	m.NetName = ""
	if got := sendAT("AT+COPS?"); !strings.Contains(got, "+COPS: 0") {
		t.Fatalf("expected +COPS: 0 for empty NetName, got %q", got)
	}

	// Stored SMS, +CMTI URC, CMGL, CMGD single and bulk flush.
	m.AddStoredSMS(2, "0004AABB", true)
	m.AddStoredSMS(1, "0004CCDD", false)
	if urc := readAllAvailable(t, m); !strings.Contains(urc, `+CMTI: "SM",2`) {
		t.Fatalf("expected +CMTI URC, got %q", urc)
	}
	cmgl := sendAT("AT+CMGL=4")
	if strings.Index(cmgl, "+CMGL: 1,") > strings.Index(cmgl, "+CMGL: 2,") {
		t.Fatalf("expected sorted CMGL slots, got %q", cmgl)
	}
	_ = sendAT("AT+CMGD=1,0")
	if m.SnapshotStoredCount() != 1 {
		t.Fatalf("expected 1 stored SMS after deleting slot 1, got %d", m.SnapshotStoredCount())
	}
	_ = sendAT("AT+CMGD=1,4")
	if m.SnapshotStoredCount() != 0 || len(m.SnapshotDeletedSlots()) != 2 {
		t.Fatalf("expected bulk delete, stored=%d deleted=%v", m.SnapshotStoredCount(), m.SnapshotDeletedSlots())
	}

	// AT+CMGS submit with Ctrl-Z and cancel with ESC.
	if prompt := sendAT("AT+CMGS=12"); !strings.Contains(prompt, ">") {
		t.Fatalf("expected prompt, got %q", prompt)
	}
	if _, err := m.Write([]byte("0011000B\x1A")); err != nil {
		t.Fatal(err)
	}
	if resp := readAllAvailable(t, m); !strings.Contains(resp, "+CMGS: 10") {
		t.Fatalf("expected +CMGS: 10, got %q", resp)
	}
	if len(m.SnapshotSentPDUs()) != 1 || m.SnapshotSentPDUs()[0] != "0011000B" {
		t.Fatalf("unexpected SentPDUs: %v", m.SnapshotSentPDUs())
	}

	_ = sendAT("AT+CMGS=5")
	if _, err := m.Write([]byte("ABCD\x1B")); err != nil {
		t.Fatal(err)
	}
	if resp := readAllAvailable(t, m); !strings.Contains(resp, "OK") {
		t.Fatalf("expected OK after ESC cancel, got %q", resp)
	}

	// InjectURC and Close -> subsequent Read/Write return io.EOF.
	m.InjectURC("\r\nRING\r\n")
	if urc := readAllAvailable(t, m); !strings.Contains(urc, "RING") {
		t.Fatalf("expected RING URC, got %q", urc)
	}
	if err := m.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	if _, err := m.Read(buf); !errors.Is(err, io.EOF) {
		t.Fatalf("expected io.EOF after Close on Read, got %v", err)
	}
	if _, err := m.Write([]byte("AT\r")); !errors.Is(err, io.EOF) {
		t.Fatalf("expected io.EOF after Close on Write, got %v", err)
	}
}
