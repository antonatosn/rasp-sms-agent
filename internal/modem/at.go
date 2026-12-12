// Package modem implements AT command/URC demultiplexing, ACK-gated SIM SMS
// polling, multipart reassembly, and multi-modem hotplug supervision.
package modem

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/antonatosn/rasp-sms-agent/internal/serial"
)

var (
	// ErrPortClosed is returned when executing an AT command against a closed serial port.
	ErrPortClosed = errors.New("serial port closed")
	// ErrReaderStopped is returned when the serial reader goroutine exits mid-command.
	ErrReaderStopped = errors.New("serial reader stopped")

	cmtiRe = regexp.MustCompile(`^\+CMTI:\s*"[^"]*"\s*,\s*(\d+)`)
	clipRe = regexp.MustCompile(`^\+CLIP:\s*"([^"]*)"`)
	cmgsRe = regexp.MustCompile(`^\+CMGS:\s*(\d+)`)
)

// URCHandler receives unsolicited result codes asynchronously from the AT reader goroutine.
type URCHandler struct {
	OnCMTI  func(slot int)
	OnCDS   func(pduHex string)
	OnCLIP  func(caller string)
	OnRing  func()
	OnCUSD  func(line string)
	OnFatal func(err error)
}

// ATClient manages synchronized AT command execution and concurrent URC demultiplexing
// over a single serial port.
type ATClient struct {
	port    serial.Port
	urc     URCHandler
	verbose bool
	logFn   func(string)

	cmdMu     sync.Mutex
	stateMu   sync.Mutex
	closed    bool
	doneCh    chan struct{}
	wg        sync.WaitGroup
	waitLines chan string
	waitPmt   chan struct{}
	inCmd     bool
	cusdCh    chan string
}

// NewATClient starts the background serial reader loop on port.
func NewATClient(port serial.Port, urc URCHandler, verbose bool, logFn func(string)) *ATClient {
	c := &ATClient{
		port:      port,
		urc:       urc,
		verbose:   verbose,
		logFn:     logFn,
		doneCh:    make(chan struct{}),
		waitLines: make(chan string, 128),
		waitPmt:   make(chan struct{}, 4),
	}
	c.wg.Go(c.readLoop)
	return c
}

// Close closes the underlying serial port and waits for the reader goroutine to exit.
func (c *ATClient) Close() error {
	c.stateMu.Lock()
	if c.closed {
		c.stateMu.Unlock()
		return nil
	}
	c.closed = true
	c.stateMu.Unlock()

	err := c.port.Close()
	c.wg.Wait()
	return err
}

func (c *ATClient) isClosed() bool {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	return c.closed
}

func (c *ATClient) readLoop() {
	defer close(c.doneCh)
	buf := make([]byte, 512)
	var lineAcc strings.Builder
	lineAcc.Grow(256)
	expectCDSHex := false

	for {
		n, err := c.port.Read(buf)
		if err != nil {
			if !c.isClosed() && c.urc.OnFatal != nil {
				c.urc.OnFatal(err)
			}
			return
		}
		if n == 0 {
			if c.isClosed() {
				return
			}
			continue
		}

		for i := range n {
			b := buf[i]
			if b == '\r' || b == '\n' {
				line := strings.TrimSpace(lineAcc.String())
				lineAcc.Reset()
				if line != "" {
					expectCDSHex = c.dispatchLine(line, expectCDSHex)
				}
				continue
			}
			lineAcc.WriteByte(b)
			// Detect SMS PDU prompt "> " (no trailing newline).
			if lineAcc.Len() <= 2 {
				if cur := lineAcc.String(); cur == ">" || cur == "> " {
					c.stateMu.Lock()
					inCmd := c.inCmd
					c.stateMu.Unlock()
					if inCmd {
						lineAcc.Reset()
						select {
						case c.waitPmt <- struct{}{}:
						default:
						}
					}
				}
			}
		}
	}
}

func (c *ATClient) dispatchLine(line string, expectCDSHex bool) bool {
	if c.verbose && c.logFn != nil {
		c.logFn("<< " + line)
	}

	if expectCDSHex {
		if c.urc.OnCDS != nil {
			c.urc.OnCDS(line)
		}
		return false
	}

	switch {
	case hasPrefixFold(line, "+CDS:"):
		// SIM800 emits `+CDS: <len>` followed by the hex PDU on the next line.
		return true

	case hasPrefixFold(line, "+CMTI:"):
		if m := cmtiRe.FindStringSubmatch(line); len(m) == 2 {
			if slot, err := strconv.Atoi(m[1]); err == nil && c.urc.OnCMTI != nil {
				c.urc.OnCMTI(slot)
			}
		}
		return false

	case hasPrefixFold(line, "+CLIP:"):
		if m := clipRe.FindStringSubmatch(line); len(m) == 2 && c.urc.OnCLIP != nil {
			c.urc.OnCLIP(m[1])
		}
		return false

	case strings.EqualFold(line, "RING"):
		if c.urc.OnRing != nil {
			c.urc.OnRing()
		}
		return false

	case hasPrefixFold(line, "+CUSD:"):
		c.stateMu.Lock()
		ch := c.cusdCh
		c.stateMu.Unlock()
		if ch != nil {
			select {
			case ch <- line:
			default:
			}
		} else if c.urc.OnCUSD != nil {
			c.urc.OnCUSD(line)
		}
		return false
	}

	c.stateMu.Lock()
	inCmd := c.inCmd
	c.stateMu.Unlock()
	if inCmd {
		select {
		case c.waitLines <- line:
		default:
		}
	}
	return false
}

func hasPrefixFold(s, prefix string) bool {
	return len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix)
}

func isTerminalATLine(line string) (terminal, isErr bool) {
	trimmed := strings.TrimSpace(line)
	if strings.EqualFold(trimmed, "OK") {
		return true, false
	}
	if strings.EqualFold(trimmed, "ERROR") ||
		hasPrefixFold(trimmed, "+CME ERROR") ||
		hasPrefixFold(trimmed, "+CMS ERROR") ||
		strings.EqualFold(trimmed, "NO CARRIER") ||
		strings.EqualFold(trimmed, "BUSY") ||
		strings.EqualFold(trimmed, "NO DIALTONE") {
		return true, true
	}
	return false, false
}

func (c *ATClient) drainChannels() {
	for {
		select {
		case <-c.waitLines:
		case <-c.waitPmt:
		default:
			return
		}
	}
}

// Exec sends an AT command and collects all response lines until OK / ERROR or timeout.
func (c *ATClient) Exec(ctx context.Context, cmd string, timeout time.Duration) ([]string, error) {
	c.cmdMu.Lock()
	defer c.cmdMu.Unlock()

	if c.isClosed() {
		return nil, ErrPortClosed
	}

	c.drainChannels()
	c.stateMu.Lock()
	c.inCmd = true
	c.stateMu.Unlock()
	defer func() {
		c.stateMu.Lock()
		c.inCmd = false
		c.stateMu.Unlock()
	}()

	if c.verbose && c.logFn != nil {
		c.logFn(">> " + cmd)
	}
	if _, err := c.port.Write([]byte(cmd + "\r")); err != nil {
		return nil, fmt.Errorf("write AT %q: %w", cmd, err)
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	var lines []string
	for {
		select {
		case <-ctx.Done():
			return lines, ctx.Err()
		case <-c.doneCh:
			return lines, ErrReaderStopped
		case <-timer.C:
			return lines, fmt.Errorf("AT command %q timed out after %s", cmd, timeout)
		case line := <-c.waitLines:
			// Ignore echoed command line if echo happens to be enabled.
			if strings.EqualFold(strings.TrimSpace(line), strings.TrimSpace(cmd)) {
				continue
			}
			term, isErr := isTerminalATLine(line)
			if term {
				if isErr {
					return lines, fmt.Errorf("AT %q failed: %s", cmd, line)
				}
				return lines, nil
			}
			lines = append(lines, line)
		}
	}
}

// SendPDU sends a hex SMS-SUBMIT PDU via AT+CMGS=<tpduLen> and returns the carrier TPMR.
func (c *ATClient) SendPDU(ctx context.Context, tpduLen int, pduHex string, timeout time.Duration) (int, error) {
	c.cmdMu.Lock()
	defer c.cmdMu.Unlock()

	if c.isClosed() {
		return -1, ErrPortClosed
	}

	c.drainChannels()
	c.stateMu.Lock()
	c.inCmd = true
	c.stateMu.Unlock()
	defer func() {
		c.stateMu.Lock()
		c.inCmd = false
		c.stateMu.Unlock()
	}()

	cmd := fmt.Sprintf("AT+CMGS=%d", tpduLen)
	if _, err := c.port.Write([]byte(cmd + "\r")); err != nil {
		return -1, fmt.Errorf("write %s: %w", cmd, err)
	}

	promptTimer := time.NewTimer(5 * time.Second)
	defer promptTimer.Stop()

	gotPrompt := false
	for !gotPrompt {
		select {
		case <-ctx.Done():
			_, _ = c.port.Write([]byte{0x1B})
			return -1, ctx.Err()
		case <-c.doneCh:
			return -1, ErrReaderStopped
		case <-promptTimer.C:
			_, _ = c.port.Write([]byte{0x1B})
			return -1, fmt.Errorf("timed out waiting for '>' prompt on %s", cmd)
		case <-c.waitPmt:
			gotPrompt = true
		case line := <-c.waitLines:
			if term, isErr := isTerminalATLine(line); term && isErr {
				return -1, fmt.Errorf("%s rejected: %s", cmd, line)
			}
		}
	}

	if _, err := c.port.Write(append([]byte(pduHex), 0x1A)); err != nil {
		return -1, fmt.Errorf("write PDU body: %w", err)
	}

	sendTimer := time.NewTimer(timeout)
	defer sendTimer.Stop()

	tpmr := -1
	for {
		select {
		case <-ctx.Done():
			return tpmr, ctx.Err()
		case <-c.doneCh:
			return tpmr, ErrReaderStopped
		case <-sendTimer.C:
			return tpmr, fmt.Errorf("AT+CMGS timed out waiting for network ACK (%s)", timeout)
		case line := <-c.waitLines:
			if m := cmgsRe.FindStringSubmatch(line); len(m) == 2 {
				if v, err := strconv.Atoi(m[1]); err == nil {
					tpmr = v
				}
				continue
			}
			if term, isErr := isTerminalATLine(line); term {
				if isErr {
					return tpmr, fmt.Errorf("AT+CMGS error: %s", line)
				}
				return tpmr, nil
			}
		}
	}
}

// ExecUSSD sends AT+CUSD=1,"<code>",15 and waits for the asynchronous +CUSD reply.
func (c *ATClient) ExecUSSD(ctx context.Context, code string, timeout time.Duration) (string, error) {
	ch := make(chan string, 4)
	c.stateMu.Lock()
	c.cusdCh = ch
	c.stateMu.Unlock()
	defer func() {
		c.stateMu.Lock()
		c.cusdCh = nil
		c.stateMu.Unlock()
	}()

	cmd := fmt.Sprintf(`AT+CUSD=1,"%s",15`, code)
	lines, err := c.Exec(ctx, cmd, 8*time.Second)
	if err != nil {
		return strings.Join(lines, "\n"), err
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-c.doneCh:
		return "", ErrReaderStopped
	case reply := <-ch:
		return reply, nil
	case <-timer.C:
		return strings.Join(lines, "\n"), fmt.Errorf("USSD %q timed out after %s", code, timeout)
	}
}
