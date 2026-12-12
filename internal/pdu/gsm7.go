// Package pdu implements 3GPP TS 23.038 and TS 23.040 SMS PDU encoding and
// decoding, including GSM-7 (with 0x1B extension table and UDH fill-bit
// alignment), UCS-2 (UTF-16BE), concatenated UDH headers, SMS-SUBMIT,
// SMS-DELIVER, and SMS-STATUS-REPORT (+CDS).
package pdu

// 3GPP TS 23.038 GSM 7-bit default alphabet (basic table 0x00..0x7F).
var gsm7BasicTable = [128]rune{
	'@', '£', '$', '¥', 'è', 'é', 'ù', 'ì', 'ò', 'Ç', '\n', 'Ø', 'ø', '\r', 'Å', 'å',
	'Δ', '_', 'Φ', 'Γ', 'Λ', 'Ω', 'Π', 'Ψ', 'Σ', 'Θ', 'Ξ', '\x1b', 'Æ', 'æ', 'ß', 'É',
	' ', '!', '"', '#', '¤', '%', '&', '\'', '(', ')', '*', '+', ',', '-', '.', '/',
	'0', '1', '2', '3', '4', '5', '6', '7', '8', '9', ':', ';', '<', '=', '>', '?',
	'¡', 'A', 'B', 'C', 'D', 'E', 'F', 'G', 'H', 'I', 'J', 'K', 'L', 'M', 'N', 'O',
	'P', 'Q', 'R', 'S', 'T', 'U', 'V', 'W', 'X', 'Y', 'Z', 'Ä', 'Ö', 'Ñ', 'Ü', '§',
	'¿', 'a', 'b', 'c', 'd', 'e', 'f', 'g', 'h', 'i', 'j', 'k', 'l', 'm', 'n', 'o',
	'p', 'q', 'r', 's', 't', 'u', 'v', 'w', 'x', 'y', 'z', 'ä', 'ö', 'ñ', 'ü', 'à',
}

// 3GPP TS 23.038 GSM 7-bit extension table (preceded by 0x1B ESC).
var gsm7ExtDecode = map[byte]rune{
	0x0A: '\f',
	0x14: '^',
	0x28: '{',
	0x29: '}',
	0x2F: '\\',
	0x3C: '[',
	0x3D: '~',
	0x3E: ']',
	0x40: '|',
	0x65: '€',
}

var (
	gsm7BasicEncode = buildGSM7BasicEncode()
	gsm7ExtEncode   = buildGSM7ExtEncode()
)

func buildGSM7BasicEncode() map[rune]byte {
	m := make(map[rune]byte, len(gsm7BasicTable))
	for i, r := range gsm7BasicTable {
		if i == 0x1B {
			continue
		}
		m[r] = byte(i)
	}
	return m
}

func buildGSM7ExtEncode() map[rune]byte {
	m := make(map[rune]byte, len(gsm7ExtDecode))
	for code, r := range gsm7ExtDecode {
		m[r] = code
	}
	return m
}

// IsGSM7 returns true if every rune in text fits in the GSM 03.38 default or extension alphabet.
func IsGSM7(text string) bool {
	for _, r := range text {
		if _, ok := gsm7BasicEncode[r]; ok {
			continue
		}
		if _, ok := gsm7ExtEncode[r]; ok {
			continue
		}
		return false
	}
	return true
}

// GSM7SeptetLen returns the number of GSM-7 septets needed to encode text, or -1 if non-GSM-7.
func GSM7SeptetLen(text string) int {
	total := 0
	for _, r := range text {
		if _, ok := gsm7BasicEncode[r]; ok {
			total++
		} else if _, ok := gsm7ExtEncode[r]; ok {
			total += 2
		} else {
			return -1
		}
	}
	return total
}

// EncodeGSM7Septets converts a GSM-7 string into unpacked 7-bit septet values.
func EncodeGSM7Septets(text string) ([]byte, bool) {
	septets := make([]byte, 0, len(text))
	for _, r := range text {
		if b, ok := gsm7BasicEncode[r]; ok {
			septets = append(septets, b)
		} else if ext, ok := gsm7ExtEncode[r]; ok {
			septets = append(septets, 0x1B, ext)
		} else {
			return nil, false
		}
	}
	return septets, true
}

// DecodeGSM7Septets decodes unpacked 7-bit septets into a UTF-8 Go string.
func DecodeGSM7Septets(septets []byte) string {
	out := make([]rune, 0, len(septets))
	escaped := false
	for _, b := range septets {
		v := b & 0x7F
		if escaped {
			escaped = false
			if r, ok := gsm7ExtDecode[v]; ok {
				out = append(out, r)
			} else {
				out = append(out, ' ')
			}
			continue
		}
		if v == 0x1B {
			escaped = true
			continue
		}
		out = append(out, gsm7BasicTable[v])
	}
	return string(out)
}

// PackGSM7 packs 7-bit septets into octets with optional leading fillBits (0..6) for UDH alignment.
func PackGSM7(septets []byte, fillBits int) []byte {
	if len(septets) == 0 && fillBits == 0 {
		return nil
	}
	totalBits := fillBits + len(septets)*7
	totalBytes := (totalBits + 7) / 8
	out := make([]byte, totalBytes)

	bitPos := fillBits
	for _, s := range septets {
		val := uint16(s & 0x7F)
		byteIdx := bitPos / 8
		bitOff := bitPos % 8
		out[byteIdx] |= byte((val << bitOff) & 0xFF)
		if bitOff > 1 && byteIdx+1 < len(out) {
			out[byteIdx+1] |= byte((val >> (8 - bitOff)) & 0xFF)
		}
		bitPos += 7
	}

	// Per 3GPP TS 23.040 section 9.2.3.24: if the final octet has 7 trailing spare bits,
	// fill them with CR (0x0D) so decoders do not misread a trailing '@' (0x00).
	if len(septets) > 0 && (totalBits%8) == 1 {
		out[len(out)-1] |= 0x0D << 1
	}
	return out
}

// UnpackGSM7 unpacks septetCount 7-bit septets from packed octets, skipping leading skipBits (0..6).
func UnpackGSM7(packed []byte, septetCount int, skipBits int) []byte {
	if septetCount <= 0 || len(packed) == 0 {
		return nil
	}
	out := make([]byte, 0, septetCount)
	bitPos := skipBits
	maxBits := len(packed) * 8

	for range septetCount {
		if bitPos+7 > maxBits {
			break
		}
		byteIdx := bitPos / 8
		bitOff := bitPos % 8
		val := uint16(packed[byteIdx]) >> bitOff
		if bitOff > 1 && byteIdx+1 < len(packed) {
			val |= uint16(packed[byteIdx+1]) << (8 - bitOff)
		}
		out = append(out, byte(val&0x7F))
		bitPos += 7
	}
	return out
}
