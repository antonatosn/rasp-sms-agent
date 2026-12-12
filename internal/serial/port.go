package serial

import (
	"fmt"
	"io"
	"time"

	bugserial "go.bug.st/serial"
)

// Port abstracts a serial device for real hardware and mock testing.
type Port interface {
	io.ReadWriteCloser
	SetReadTimeout(t time.Duration) error
}

// Opener opens a serial port at a specified baud rate.
type Opener interface {
	Open(path string, baud int) (Port, error)
}

// RealOpener opens physical OS serial ports via go.bug.st/serial with advisory locking on Linux.
type RealOpener struct{}

type lockedPort struct {
	port bugserial.Port
	lock io.Closer
}

func (l *lockedPort) Read(p []byte) (int, error)          { return l.port.Read(p) }
func (l *lockedPort) Write(p []byte) (int, error)         { return l.port.Write(p) }
func (l *lockedPort) SetReadTimeout(t time.Duration) error { return l.port.SetReadTimeout(t) }
func (l *lockedPort) Close() error {
	err1 := l.port.Close()
	if l.lock != nil {
		_ = l.lock.Close()
	}
	return err1
}

// Open opens path at baud rate (8N1) with a short read timeout for clean cancellation.
func (RealOpener) Open(path string, baud int) (Port, error) {
	lock, err := acquirePortLock(path)
	if err != nil {
		return nil, fmt.Errorf("port %s busy: %w", path, err)
	}
	mode := &bugserial.Mode{
		BaudRate: baud,
		DataBits: 8,
		Parity:   bugserial.NoParity,
		StopBits: bugserial.OneStopBit,
	}
	p, err := bugserial.Open(path, mode)
	if err != nil {
		if lock != nil {
			_ = lock.Close()
		}
		return nil, err
	}
	_ = p.SetReadTimeout(200 * time.Millisecond)
	return &lockedPort{port: p, lock: lock}, nil
}
