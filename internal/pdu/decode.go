package pdu

import (
	"encoding/hex"
	"fmt"
	"strings"
	"time"
)

// PDUType distinguishes SMS-DELIVER from SMS-STATUS-REPORT (+CDS).
type PDUType string

const (
	TypeDeliver      PDUType = "deliver"
	TypeStatusReport PDUType = "status_report"
)

// DecodedPDU holds all parsed fields from a 3GPP TS 23.040 PDU.
type DecodedPDU struct {
	Type           PDUType
	SMSC           string
	Sender         string // Sender (for deliver) or Recipient (for status_report)
	Text           string
	Timestamp      time.Time // TP-SCTS
	DischargeTime  time.Time // TP-DT (for status_report)
	Coding         string    // Default_No_Compression | Unicode_No_Compression | 8bit
	Class          int       // -1 if no explicit message class
	UDH            *ConcatUDH
	TPMR           int    // Message reference (for status_report)
	DeliveryStatus int    // TP-ST (0..127 for status_report)
	StatusText     string // Delivered | Pending | Failed
}

func decodeSemiOctetBCD(data []byte) string {
	var b strings.Builder
	for _, oct := range data {
		lo := oct & 0x0F
		hi := (oct >> 4) & 0x0F
		if lo <= 9 {
			b.WriteByte('0' + lo)
		} else if lo == 0x0A {
			b.WriteByte('*')
		} else if lo == 0x0B {
			b.WriteByte('#')
		}
		if hi == 0x0F {
			break
		}
		if hi <= 9 {
			b.WriteByte('0' + hi)
		} else if hi == 0x0A {
			b.WriteByte('*')
		} else if hi == 0x0B {
			b.WriteByte('#')
		}
	}
	return b.String()
}

func decodeBCDPair(oct byte) int {
	lo := int(oct & 0x0F)
	hi := int((oct >> 4) & 0x0F)
	return lo*10 + hi
}

func decodeSCTS(data []byte) time.Time {
	if len(data) < 7 {
		return time.Now().UTC()
	}
	year := 2000 + decodeBCDPair(data[0])
	month := time.Month(decodeBCDPair(data[1]))
	day := decodeBCDPair(data[2])
	hour := decodeBCDPair(data[3])
	minute := decodeBCDPair(data[4])
	second := decodeBCDPair(data[5])

	// Timezone octet: bit 3 of low nibble (i.e. bit 3 of oct, mask 0x08) is sign (1 = negative)
	tzOct := data[6]
	neg := (tzOct & 0x08) != 0
	tzLo := int(tzOct & 0x07)
	tzHi := int((tzOct >> 4) & 0x0F)
	quarters := tzLo*10 + tzHi
	offsetSec := quarters * 15 * 60
	if neg {
		offsetSec = -offsetSec
	}
	if month < 1 || month > 12 || day < 1 || day > 31 || hour > 23 || minute > 59 || second > 59 {
		return time.Now().UTC()
	}
	loc := time.FixedZone("", offsetSec)
	return time.Date(year, month, day, hour, minute, second, 0, loc)
}

func decodeAddress(raw []byte, pos int) (addr string, nextPos int, err error) {
	if pos >= len(raw) {
		return "", pos, fmt.Errorf("truncated address length")
	}
	addrLen := int(raw[pos])
	pos++
	if addrLen == 0 {
		if pos < len(raw) {
			pos++ // skip TON/NPI if present
		}
		return "", pos, nil
	}
	if pos >= len(raw) {
		return "", pos, fmt.Errorf("truncated address TON/NPI")
	}
	tonNPI := raw[pos]
	pos++
	byteLen := (addrLen + 1) / 2
	if pos+byteLen > len(raw) {
		return "", pos, fmt.Errorf("truncated address bytes: need %d, have %d", byteLen, len(raw)-pos)
	}
	addrBytes := raw[pos : pos+byteLen]
	pos += byteLen

	ton := (tonNPI >> 4) & 0x07
	switch ton {
	case 5: // Alphanumeric (GSM 7-bit packed)
		septetCount := (addrLen * 4) / 7
		septets := UnpackGSM7(addrBytes, septetCount, 0)
		return DecodeGSM7Septets(septets), pos, nil
	case 1: // International
		digits := decodeSemiOctetBCD(addrBytes)
		if digits != "" {
			return "+" + digits, pos, nil
		}
		return "", pos, nil
	default:
		return decodeSemiOctetBCD(addrBytes), pos, nil
	}
}

func decodeSMSC(raw []byte) (smsc string, nextPos int, err error) {
	if len(raw) == 0 {
		return "", 0, fmt.Errorf("empty PDU")
	}
	smscLen := int(raw[0])
	if smscLen == 0 {
		return "", 1, nil
	}
	if 1+smscLen > len(raw) {
		return "", 0, fmt.Errorf("truncated SMSC field")
	}
	tonNPI := raw[1]
	digits := decodeSemiOctetBCD(raw[2 : 1+smscLen])
	if ((tonNPI>>4)&0x07) == 1 && digits != "" {
		digits = "+" + digits
	}
	return digits, 1 + smscLen, nil
}

func parseDCS(dcs byte) (coding string, classCode int) {
	classCode = -1
	// General Data Coding indication (bits 7..6 == 00)
	if (dcs & 0xC0) == 0x00 {
		if (dcs & 0x10) != 0 {
			classCode = int(dcs & 0x03)
		}
		switch (dcs >> 2) & 0x03 {
		case 0:
			return "Default_No_Compression", classCode
		case 1:
			return "8bit", classCode
		case 2:
			return "Unicode_No_Compression", classCode
		default:
			return "Default_No_Compression", classCode
		}
	}
	// Data coding / message class (bits 7..4 == 1111)
	if (dcs & 0xF0) == 0xF0 {
		classCode = int(dcs & 0x03)
		if (dcs & 0x04) != 0 {
			return "8bit", classCode
		}
		return "Default_No_Compression", classCode
	}
	// Message Waiting Indication Group (1110 = UCS2, 1100/1101 = GSM7)
	if (dcs & 0xF0) == 0xE0 {
		return "Unicode_No_Compression", classCode
	}
	return "Default_No_Compression", classCode
}

// DecodePDU decodes a hex-encoded 3GPP SMS-DELIVER or SMS-STATUS-REPORT PDU.
// It expects the leading SMSC length byte (standard output of AT+CMGL=4 and +CDS).
func DecodePDU(hexStr string) (*DecodedPDU, error) {
	clean := strings.TrimSpace(hexStr)
	raw, err := hex.DecodeString(clean)
	if err != nil {
		return nil, fmt.Errorf("invalid PDU hex: %w", err)
	}
	smsc, pos, err := decodeSMSC(raw)
	if err != nil {
		return nil, err
	}
	if pos >= len(raw) {
		return nil, fmt.Errorf("PDU missing first octet")
	}
	firstOctet := raw[pos]
	pos++
	mti := firstOctet & 0x03

	if mti == 0x02 {
		return decodeStatusReport(raw, pos, smsc)
	}
	return decodeDeliver(raw, pos, firstOctet, smsc)
}

func decodeDeliver(raw []byte, pos int, firstOctet byte, smsc string) (*DecodedPDU, error) {
	udhi := (firstOctet & 0x40) != 0

	sender, pos, err := decodeAddress(raw, pos)
	if err != nil {
		return nil, fmt.Errorf("decode sender: %w", err)
	}
	if pos+2+7+1 > len(raw) {
		return nil, fmt.Errorf("truncated SMS-DELIVER header")
	}
	// TP-PID
	pos++
	dcs := raw[pos]
	pos++
	scts := decodeSCTS(raw[pos : pos+7])
	pos += 7
	udl := int(raw[pos])
	pos++
	ud := raw[pos:]

	coding, classCode := parseDCS(dcs)

	var concat *ConcatUDH
	var text string

	switch coding {
	case "Unicode_No_Compression":
		payload := ud
		if udl < len(payload) {
			payload = payload[:udl]
		}
		if udhi {
			udhBytes, c := ParseUDH(payload)
			concat = c
			if udhBytes <= len(payload) {
				payload = payload[udhBytes:]
			}
		}
		text = DecodeUCS2(payload)

	case "8bit":
		payload := ud
		if udl < len(payload) {
			payload = payload[:udl]
		}
		if udhi {
			udhBytes, c := ParseUDH(payload)
			concat = c
			if udhBytes <= len(payload) {
				payload = payload[udhBytes:]
			}
		}
		text = string(payload)

	default: // Default_No_Compression (GSM 7-bit)
		if udhi {
			udhBytes, c := ParseUDH(ud)
			concat = c
			if udhBytes > 0 && udhBytes <= len(ud) {
				udhBits := udhBytes * 8
				fillBits := (7 - (udhBits % 7)) % 7
				udhSeptets := (udhBits + fillBits) / 7
				textSeptets := udl - udhSeptets
				if textSeptets < 0 {
					textSeptets = 0
				}
				septets := UnpackGSM7(ud[udhBytes:], textSeptets, fillBits)
				text = DecodeGSM7Septets(septets)
			}
		} else {
			septets := UnpackGSM7(ud, udl, 0)
			text = DecodeGSM7Septets(septets)
		}
	}

	if sender == "" {
		sender = "Unknown"
	}

	return &DecodedPDU{
		Type:      TypeDeliver,
		SMSC:      smsc,
		Sender:    sender,
		Text:      text,
		Timestamp: scts,
		Coding:    coding,
		Class:     classCode,
		UDH:       concat,
		TPMR:      -1,
	}, nil
}

func decodeStatusReport(raw []byte, pos int, smsc string) (*DecodedPDU, error) {
	if pos >= len(raw) {
		return nil, fmt.Errorf("truncated status report TP-MR")
	}
	tpmr := int(raw[pos])
	pos++

	recipient, pos, err := decodeAddress(raw, pos)
	if err != nil {
		return nil, fmt.Errorf("decode status report recipient: %w", err)
	}
	if pos+15 > len(raw) {
		return nil, fmt.Errorf("truncated status report timestamps/status")
	}
	scts := decodeSCTS(raw[pos : pos+7])
	pos += 7
	dt := decodeSCTS(raw[pos : pos+7])
	pos += 7
	statusCode := int(raw[pos])

	statusText := "Pending"
	switch {
	case statusCode >= 0 && statusCode <= 31:
		statusText = "Delivered"
	case statusCode >= 64:
		statusText = "Failed"
	}

	return &DecodedPDU{
		Type:           TypeStatusReport,
		SMSC:           smsc,
		Sender:         recipient,
		Timestamp:      scts,
		DischargeTime:  dt,
		TPMR:           tpmr,
		DeliveryStatus: statusCode,
		StatusText:     statusText,
		Coding:         "Default_No_Compression",
		Class:          -1,
	}, nil
}
