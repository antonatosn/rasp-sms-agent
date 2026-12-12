package serial

import (
	"bytes"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// MockStoredSMS represents a PDU slot stored in the simulated SIM memory.
type MockStoredSMS struct {
	Slot   int
	Stat   int // 0=REC UNREAD, 1=REC READ
	PDUHex string
}

// MockModemPort simulates a SIM800C AT/PDU modem over an in-memory serial port.
type MockModemPort struct {
	mu           sync.Mutex
	rxBuf        bytes.Buffer
	rxNotify     chan struct{}
	txAcc        strings.Builder
	awaitingPDU  bool
	closed       bool
	readTimeout  time.Duration

	IMSI         string
	IMEI         string
	ICCID        string
	MSISDN       string
	CPIN         string
	CSQ          int
	CREGStat     int
	NetName      string
	NetCode      string
	SimSize      int
	NextTPMR     int
	USSDReply    string
	StoredSMS    map[int]MockStoredSMS
	SentPDUs     []string
	DeletedSlots []int
	Commands     []string
	HangupCount  int
	ReinitCount  int
}

// NewMockModemPort creates a simulated SIM800 modem ready for AT/PDU tests.
func NewMockModemPort(imsi, imei string) *MockModemPort {
	return &MockModemPort{
		rxNotify:    make(chan struct{}, 32),
		readTimeout: 100 * time.Millisecond,
		IMSI:        imsi,
		IMEI:        imei,
		ICCID:       "8930010000000000001",
		MSISDN:      "+306900000001",
		CPIN:        "READY",
		CSQ:         22,
		CREGStat:    1,
		NetName:     "Cosmote",
		NetCode:     "20201",
		SimSize:     30,
		NextTPMR:    10,
		USSDReply:   `+CUSD: 0,"Your number is +306900000001",15`,
		StoredSMS:   make(map[int]MockStoredSMS),
	}
}

func (m *MockModemPort) enqueueLocked(s string) {
	m.rxBuf.WriteString(s)
	select {
	case m.rxNotify <- struct{}{}:
	default:
	}
}

// InjectURC pushes an unsolicited result code (e.g. +CMTI, +CDS, +CLIP) into the receive stream.
func (m *MockModemPort) InjectURC(raw string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.enqueueLocked(raw)
}

// AddStoredSMS stores a PDU in SIM slot `slot` and optionally emits +CMTI.
func (m *MockModemPort) AddStoredSMS(slot int, pduHex string, emitCMTI bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.StoredSMS[slot] = MockStoredSMS{Slot: slot, Stat: 0, PDUHex: strings.ToUpper(pduHex)}
	if emitCMTI {
		m.enqueueLocked(fmt.Sprintf("\r\n+CMTI: \"SM\",%d\r\n", slot))
	}
}

// SnapshotDeletedSlots returns a copy of deleted SIM slot indices.
func (m *MockModemPort) SnapshotDeletedSlots() []int {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]int, len(m.DeletedSlots))
	copy(out, m.DeletedSlots)
	return out
}

// SnapshotStoredCount returns how many SMS slots remain stored on the mock SIM.
func (m *MockModemPort) SnapshotStoredCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.StoredSMS)
}

// SnapshotSentPDUs returns all transmitted SMS-SUBMIT PDUs.
func (m *MockModemPort) SnapshotSentPDUs() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, len(m.SentPDUs))
	copy(out, m.SentPDUs)
	return out
}

// SnapshotHangupCount returns how many ATH hangups occurred.
func (m *MockModemPort) SnapshotHangupCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.HangupCount
}

func (m *MockModemPort) SetReadTimeout(t time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.readTimeout = t
	return nil
}

func (m *MockModemPort) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closed = true
	select {
	case m.rxNotify <- struct{}{}:
	default:
	}
	return nil
}

func (m *MockModemPort) Read(p []byte) (int, error) {
	m.mu.Lock()
	if m.rxBuf.Len() > 0 {
		n, err := m.rxBuf.Read(p)
		m.mu.Unlock()
		return n, err
	}
	if m.closed {
		m.mu.Unlock()
		return 0, io.EOF
	}
	timeout := m.readTimeout
	if timeout <= 0 {
		timeout = 100 * time.Millisecond
	}
	m.mu.Unlock()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-m.rxNotify:
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.rxBuf.Len() > 0 {
			return m.rxBuf.Read(p)
		}
		if m.closed {
			return 0, io.EOF
		}
		return 0, nil
	case <-timer.C:
		return 0, nil
	}
}

func (m *MockModemPort) Write(p []byte) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return 0, io.EOF
	}
	for _, b := range p {
		if m.awaitingPDU {
			if b == 0x1A { // Ctrl-Z submits PDU
				pduHex := strings.TrimSpace(m.txAcc.String())
				m.txAcc.Reset()
				m.awaitingPDU = false
				m.SentPDUs = append(m.SentPDUs, pduHex)
				tpmr := m.NextTPMR
				m.NextTPMR++
				m.enqueueLocked(fmt.Sprintf("\r\n+CMGS: %d\r\n\r\nOK\r\n", tpmr))
			} else if b == 0x1B { // ESC cancels PDU
				m.txAcc.Reset()
				m.awaitingPDU = false
				m.enqueueLocked("\r\nOK\r\n")
			} else {
				m.txAcc.WriteByte(b)
			}
			continue
		}
		if b == '\r' || b == '\n' {
			cmd := strings.TrimSpace(m.txAcc.String())
			m.txAcc.Reset()
			if cmd != "" {
				m.handleATLocked(cmd)
			}
		} else {
			m.txAcc.WriteByte(b)
		}
	}
	return len(p), nil
}

func (m *MockModemPort) handleATLocked(cmd string) {
	m.Commands = append(m.Commands, cmd)
	up := strings.ToUpper(cmd)

	switch {
	case up == "AT" || up == "ATE0" || strings.HasPrefix(up, "AT+CMEE=") ||
		strings.HasPrefix(up, "AT+CMGF=") || strings.HasPrefix(up, "AT+CNMI=") ||
		strings.HasPrefix(up, "AT+CLIP=") || strings.HasPrefix(up, "AT+CSCS=") ||
		strings.HasPrefix(up, "AT+CPBS="):
		m.enqueueLocked("\r\nOK\r\n")

	case up == "ATZ" || up == "AT+CFUN=1,1":
		m.ReinitCount++
		m.enqueueLocked("\r\nOK\r\n")

	case up == "ATH":
		m.HangupCount++
		m.enqueueLocked("\r\nOK\r\n")

	case up == "AT+CPIN?":
		if m.CPIN == "" {
			m.enqueueLocked("\r\n+CME ERROR: SIM not inserted\r\n")
		} else {
			m.enqueueLocked(fmt.Sprintf("\r\n+CPIN: %s\r\n\r\nOK\r\n", m.CPIN))
		}

	case up == "AT+CIMI":
		if m.IMSI == "" {
			m.enqueueLocked("\r\nERROR\r\n")
		} else {
			m.enqueueLocked(fmt.Sprintf("\r\n%s\r\n\r\nOK\r\n", m.IMSI))
		}

	case up == "AT+GSN" || up == "AT+CGSN":
		m.enqueueLocked(fmt.Sprintf("\r\n%s\r\n\r\nOK\r\n", m.IMEI))

	case up == "AT+CCID" || up == "AT+ICCID":
		m.enqueueLocked(fmt.Sprintf("\r\n%s\r\n\r\nOK\r\n", m.ICCID))

	case up == "AT+CNUM":
		if m.MSISDN != "" {
			m.enqueueLocked(fmt.Sprintf("\r\n+CNUM: \"Own\",\"%s\",145\r\n\r\nOK\r\n", m.MSISDN))
		} else {
			m.enqueueLocked("\r\nOK\r\n")
		}

	case up == "AT+CSQ":
		m.enqueueLocked(fmt.Sprintf("\r\n+CSQ: %d,0\r\n\r\nOK\r\n", m.CSQ))

	case up == "AT+CREG?":
		m.enqueueLocked(fmt.Sprintf("\r\n+CREG: 0,%d\r\n\r\nOK\r\n", m.CREGStat))

	case up == "AT+COPS?":
		if m.NetName != "" {
			m.enqueueLocked(fmt.Sprintf("\r\n+COPS: 0,0,\"%s\"\r\n\r\nOK\r\n", m.NetName))
		} else {
			m.enqueueLocked("\r\n+COPS: 0\r\n\r\nOK\r\n")
		}

	case up == "AT+CPMS?":
		used := len(m.StoredSMS)
		m.enqueueLocked(fmt.Sprintf("\r\n+CPMS: \"SM\",%d,%d,\"SM\",%d,%d,\"SM\",%d,%d\r\n\r\nOK\r\n",
			used, m.SimSize, used, m.SimSize, used, m.SimSize))

	case up == "AT+CMGL=4":
		slots := make([]int, 0, len(m.StoredSMS))
		for k := range m.StoredSMS {
			slots = append(slots, k)
		}
		sort.Ints(slots)
		var out strings.Builder
		for _, sl := range slots {
			sms := m.StoredSMS[sl]
			out.WriteString(fmt.Sprintf("\r\n+CMGL: %d,%d,,%d\r\n%s\r\n", sl, sms.Stat, len(sms.PDUHex)/2-1, sms.PDUHex))
		}
		out.WriteString("\r\nOK\r\n")
		m.enqueueLocked(out.String())

	case strings.HasPrefix(up, "AT+CMGS="):
		m.awaitingPDU = true
		m.enqueueLocked("\r\n> ")

	case up == "AT+CMGD=1,4":
		for sl := range m.StoredSMS {
			m.DeletedSlots = append(m.DeletedSlots, sl)
		}
		m.StoredSMS = make(map[int]MockStoredSMS)
		m.enqueueLocked("\r\nOK\r\n")

	case strings.HasPrefix(up, "AT+CMGD="):
		arg := strings.TrimPrefix(up, "AT+CMGD=")
		if idx := strings.IndexByte(arg, ','); idx >= 0 {
			arg = arg[:idx]
		}
		if slot, err := strconv.Atoi(strings.TrimSpace(arg)); err == nil {
			delete(m.StoredSMS, slot)
			m.DeletedSlots = append(m.DeletedSlots, slot)
		}
		m.enqueueLocked("\r\nOK\r\n")

	case strings.HasPrefix(up, "AT+CUSD="):
		m.enqueueLocked("\r\nOK\r\n")
		if m.USSDReply != "" {
			m.enqueueLocked("\r\n" + m.USSDReply + "\r\n")
		}

	default:
		m.enqueueLocked("\r\nOK\r\n")
	}
}
