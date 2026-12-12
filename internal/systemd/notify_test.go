package systemd

import (
	"context"
	"net"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestWatchdogIntervalAndNotify(t *testing.T) {
	t.Setenv("WATCHDOG_USEC", "")
	if d := WatchdogInterval(); d != 0 {
		t.Fatalf("expected 0 when WATCHDOG_USEC empty, got %v", d)
	}

	t.Setenv("WATCHDOG_USEC", "invalid")
	if d := WatchdogInterval(); d != 0 {
		t.Fatalf("expected 0 when WATCHDOG_USEC invalid, got %v", d)
	}

	t.Setenv("WATCHDOG_USEC", "2000000")
	if d := WatchdogInterval(); d != time.Second {
		t.Fatalf("WatchdogInterval(2s) = %v, want 1s", d)
	}

	// Minimum clamp at 500ms.
	t.Setenv("WATCHDOG_USEC", "100000")
	if d := WatchdogInterval(); d != 500*time.Millisecond {
		t.Fatalf("WatchdogInterval(100ms) = %v, want 500ms", d)
	}

	// No NOTIFY_SOCKET set -> notifications are clean no-ops.
	t.Setenv("NOTIFY_SOCKET", "")
	if err := NotifyReady(); err != nil {
		t.Fatalf("NotifyReady no-op error: %v", err)
	}
	if err := NotifyWatchdog(); err != nil {
		t.Fatalf("NotifyWatchdog no-op error: %v", err)
	}
	if err := NotifyStopping(); err != nil {
		t.Fatalf("NotifyStopping no-op error: %v", err)
	}

	// Verify real unixgram delivery on Linux.
	if runtime.GOOS == "linux" {
		sockPath := filepath.Join(t.TempDir(), "notify.sock")
		pc, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: sockPath, Net: "unixgram"})
		if err != nil {
			t.Fatalf("ListenUnixgram failed: %v", err)
		}
		defer func() { _ = pc.Close() }()
		t.Setenv("NOTIFY_SOCKET", sockPath)

		if err := NotifyReady(); err != nil {
			t.Fatalf("NotifyReady failed: %v", err)
		}
		buf := make([]byte, 64)
		_ = pc.SetReadDeadline(time.Now().Add(time.Second))
		n, _, err := pc.ReadFromUnix(buf)
		if err != nil || string(buf[:n]) != "READY=1" {
			t.Fatalf("expected READY=1, got %q err=%v", string(buf[:n]), err)
		}

		if err := NotifyStopping(); err != nil {
			t.Fatalf("NotifyStopping failed: %v", err)
		}
		n, _, err = pc.ReadFromUnix(buf)
		if err != nil || string(buf[:n]) != "STOPPING=1" {
			t.Fatalf("expected STOPPING=1, got %q err=%v", string(buf[:n]), err)
		}
	}

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	StartWatchdog(ctx)
}
