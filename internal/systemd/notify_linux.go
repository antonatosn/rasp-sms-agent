//go:build linux

package systemd

import (
	"net"
	"os"
	"strings"
)

func notify(state string) error {
	sock := strings.TrimSpace(os.Getenv("NOTIFY_SOCKET"))
	if sock == "" {
		return nil
	}
	if strings.HasPrefix(sock, "@") {
		sock = "\x00" + sock[1:]
	}
	conn, err := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: sock, Net: "unixgram"})
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	_, err = conn.Write([]byte(state))
	return err
}

// NotifyReady signals systemd that daemon initialization is complete.
func NotifyReady() error { return notify("READY=1") }

// NotifyWatchdog resets the systemd service watchdog timer.
func NotifyWatchdog() error { return notify("WATCHDOG=1") }

// NotifyStopping signals systemd that graceful shutdown has started.
func NotifyStopping() error { return notify("STOPPING=1") }
