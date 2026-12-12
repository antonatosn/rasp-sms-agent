package pdu

import (
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

var (
	// ErrEmptyDestination is returned when encoding an SMS with an empty recipient.
	ErrEmptyDestination = errors.New("empty destination number")
	// ErrNonGSM7Text is returned if GSM-7 encoding encounters an unsupported rune.
	ErrNonGSM7Text = errors.New("non-GSM7 text in GSM7 encoder")
)

// EncodedPart represents one ready-to-transmit SMS-SUBMIT PDU segment.
type EncodedPart struct {
	SeqPos  int
	Total   int
	PDUHex  string
	TPDULen int // Octet length passed to AT+CMGS=<TPDULen> (excludes SMSC byte 0x00)
	UDHHex  string
	Text    string
	Coding  string // "Default_No_Compression" or "Unicode_No_Compression"
}

// encodeAddress encodes a destination phone number into 3GPP TS 23.040 TP-DA bytes:
// [digitCount, TON/NPI, semi-octet BCD digits...].
func encodeAddress(number string) ([]byte, error) {
	cleaned := strings.TrimSpace(number)
	tonNPI := byte(0x81) // Unknown/national + ISDN/telephone
	if rest, hasPlus := strings.CutPrefix(cleaned, "+"); hasPlus {
		tonNPI = 0x91 // International + ISDN/telephone
		cleaned = rest
	}
	if cleaned == "" {
		return nil, ErrEmptyDestination
	}
	digits := make([]byte, 0, len(cleaned))
	for i := range len(cleaned) {
		switch c := cleaned[i]; {
		case c >= '0' && c <= '9':
			digits = append(digits, c-'0')
		case c == '*':
			digits = append(digits, 0x0A)
		case c == '#':
			digits = append(digits, 0x0B)
		default:
			return nil, fmt.Errorf("invalid destination digit %q in %q", c, number)
		}
	}

	if len(digits) > 20 {
		return nil, fmt.Errorf("destination number too long (%d digits, max 20)", len(digits))
	}
	digitCount, err := checkedByte(len(digits), "destination digit count")
	if err != nil {
		return nil, err
	}

	out := make([]byte, 0, 2+(len(digits)+1)/2)
	out = append(out, digitCount, tonNPI)
	for i := 0; i < len(digits); i += 2 {
		lo := digits[i] & 0x0F
		hi := byte(0x0F)
		if i+1 < len(digits) {
			hi = digits[i+1] & 0x0F
		}
		out = append(out, (hi<<4)|lo)
	}
	return out, nil
}

// EncodeSubmitPDUs encodes an outbound SMS into 1..N SMS-SUBMIT PDU parts.
// When requestDeliveryReport is true, TP-SRR (bit 5) is set so the carrier returns a +CDS status report.
func EncodeSubmitPDUs(
	destination string,
	text string,
	forceUnicode bool,
	requestDeliveryReport bool,
	refByte byte,
) ([]EncodedPart, error) {
	addrBytes, err := encodeAddress(destination)
	if err != nil {
		return nil, err
	}

	parts, useUnicode := SplitMessage(text, forceUnicode)
	total := len(parts)
	if total > 0xFF {
		return nil, fmt.Errorf("message requires %d SMS parts (max 255)", total)
	}
	coding := "Default_No_Compression"
	dcs := byte(0x00) // GSM 7-bit default alphabet
	if useUnicode {
		coding = "Unicode_No_Compression"
		dcs = 0x08 // UCS-2 16-bit
	}

	result := make([]EncodedPart, 0, total)
	for idx, partText := range parts {
		seqPos := idx + 1

		// First octet:
		// Bit 1-0: TP-MTI = 01 (SMS-SUBMIT)
		// Bit 4-3: TP-VPF = 10 (Relative validity period, 1 byte) -> 0x11
		// Bit 5:   TP-SRR = 1 if delivery report requested        -> +0x20 (0x31)
		// Bit 6:   TP-UDHI = 1 if UDH present (multipart)         -> +0x40 (0x71 / 0x51)
		firstOctet := byte(0x11)
		if requestDeliveryReport {
			firstOctet |= 0x20
		}

		var udh []byte
		udhHex := ""
		if total > 1 {
			firstOctet |= 0x40
			udh = BuildConcatUDH8(refByte, total, seqPos)
			udhHex = strings.ToUpper(hex.EncodeToString(udh))
		}

		var udl byte
		var udPayload []byte

		if useUnicode {
			ucs2Bytes := EncodeUCS2(partText)
			udPayload = append(udPayload, udh...)
			udPayload = append(udPayload, ucs2Bytes...)
			udl, err = checkedByte(len(udPayload), "UCS-2 UDL")
			if err != nil {
				return nil, err
			}
		} else {
			septets, ok := EncodeGSM7Septets(partText)
			if !ok {
				return nil, ErrNonGSM7Text
			}
			if len(udh) > 0 {
				udhBits := len(udh) * 8
				fillBits := (7 - (udhBits % 7)) % 7
				udhSeptets := (udhBits + fillBits) / 7
				udl, err = checkedByte(udhSeptets+len(septets), "GSM-7 UDL")
				if err != nil {
					return nil, err
				}
				packed := PackGSM7(septets, fillBits)
				udPayload = append(udPayload, udh...)
				udPayload = append(udPayload, packed...)
			} else {
				udl, err = checkedByte(len(septets), "GSM-7 UDL")
				if err != nil {
					return nil, err
				}
				udPayload = PackGSM7(septets, 0)
			}
		}

		// TPDU: [FirstOctet, TP-MR(0x00), TP-DA..., TP-PID(0x00), TP-DCS, TP-VP(0xAD=4 days), TP-UDL, TP-UD...]
		tpdu := make([]byte, 0, 6+len(addrBytes)+len(udPayload))
		tpdu = append(tpdu, firstOctet, 0x00)
		tpdu = append(tpdu, addrBytes...)
		tpdu = append(tpdu, 0x00, dcs, 0xAD, udl)
		tpdu = append(tpdu, udPayload...)

		// Prepend SMSC length 0x00 (use SIM default SMSC)
		fullPDU := make([]byte, 1+len(tpdu))
		fullPDU[0] = 0x00
		copy(fullPDU[1:], tpdu)

		result = append(result, EncodedPart{
			SeqPos:  seqPos,
			Total:   total,
			PDUHex:  strings.ToUpper(hex.EncodeToString(fullPDU)),
			TPDULen: len(tpdu),
			UDHHex:  udhHex,
			Text:    partText,
			Coding:  coding,
		})
	}

	return result, nil
}

func checkedByte(n int, field string) (byte, error) {
	if n < 0 || n > 0xFF {
		return 0, fmt.Errorf("%s out of byte range: %d", field, n)
	}
	return byte(n), nil
}
