//go:build !linux

package systemd

// NotifyReady is a no-op outside Linux systemd environments.
func NotifyReady() error { return nil }

// NotifyWatchdog is a no-op outside Linux systemd environments.
func NotifyWatchdog() error { return nil }

// NotifyStopping is a no-op outside Linux systemd environments.
func NotifyStopping() error { return nil }
