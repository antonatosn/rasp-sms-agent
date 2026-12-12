//go:build linux

package serial

import (
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"syscall"
)

func acquirePortLock(path string) (io.Closer, error) {
	clean := filepath.Clean(path)
	// #nosec G304 -- Serial device path comes from local host discovery glob (e.g. /dev/ttyUSB0).
	f, err := os.OpenFile(clean, os.O_RDONLY|syscall.O_NOCTTY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	fd := f.Fd()
	if fd > math.MaxInt {
		_ = f.Close()
		return nil, fmt.Errorf("file descriptor out of range: %d", fd)
	}
	if err := syscall.Flock(int(fd), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}
