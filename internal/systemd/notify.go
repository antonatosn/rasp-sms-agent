// Package systemd implements lightweight, dependency-free systemd sd_notify
// readiness and watchdog reporting on Linux (no-op on other platforms).
package systemd

import (
	"context"
	"os"
	"strconv"
	"strings"
	"time"
)

// WatchdogInterval parses WATCHDOG_USEC and returns the recommended heartbeat
// interval (half the configured watchdog timeout). Returns 0 if disabled.
func WatchdogInterval() time.Duration {
	raw := strings.TrimSpace(os.Getenv("WATCHDOG_USEC"))
	if raw == "" {
		return 0
	}
	usec, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || usec <= 0 {
		return 0
	}
	return max(time.Duration(usec)*time.Microsecond/2, 500*time.Millisecond)
}

// StartWatchdog periodically sends WATCHDOG=1 notifications until ctx is
// cancelled when systemd has configured WATCHDOG_USEC.
func StartWatchdog(ctx context.Context) {
	interval := WatchdogInterval()
	if interval <= 0 {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_ = NotifyWatchdog()
		}
	}
}
