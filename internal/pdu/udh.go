package pdu

import (
	"encoding/hex"
	"slices"
	"strings"
	"unicode/utf16"
)

// ConcatUDH represents a parsed 8-bit or 16-bit concatenated SMS UDH header.
type ConcatUDH struct {
	Ref      int
	Total    int
	Part     int
	Is16Bit  bool
	RawBytes []byte
	RawHex   string
}

// BuildConcatUDH8 constructs an 8-bit CSMS UDH: 05 00 03 <ref> <total> <part>.
func BuildConcatUDH8(ref byte, total, part int) []byte {
	t := min(max(total, 0), 0xFF)
	p := min(max(part, 0), 0xFF)
	return []byte{0x05, 0x00, 0x03, ref, byte(t), byte(p)}
}

// ParseUDH inspects the start of TP-UD bytes (where byte 0 is UDHL) and extracts
// concatenated SMS metadata (IEI 0x00 8-bit or IEI 0x08 16-bit) along with total UDH length (UDHL + 1).
func ParseUDH(ud []byte) (udhTotalBytes int, concat *ConcatUDH) {
	if len(ud) < 2 {
		return 0, nil
	}
	udhl := int(ud[0])
	if udhl == 0 || 1+udhl > len(ud) {
		return 0, nil
	}
	udhTotalBytes = 1 + udhl
	raw := slices.Clone(ud[:udhTotalBytes])

	pos := 1
	for pos+2 <= udhTotalBytes {
		iei := ud[pos]
		ielen := int(ud[pos+1])
		pos += 2
		if pos+ielen > udhTotalBytes {
			break
		}
		ieData := ud[pos : pos+ielen]
		pos += ielen

		switch {
		case iei == 0x00 && ielen == 3:
			total := int(ieData[1])
			part := int(ieData[2])
			if total >= 1 && part >= 1 && part <= total {
				concat = &ConcatUDH{
					Ref:      int(ieData[0]),
					Total:    total,
					Part:     part,
					Is16Bit:  false,
					RawBytes: raw,
					RawHex:   strings.ToUpper(hex.EncodeToString(raw)),
				}
			}
		case iei == 0x08 && ielen == 4:
			ref := (int(ieData[0]) << 8) | int(ieData[1])
			total := int(ieData[2])
			part := int(ieData[3])
			if total >= 1 && part >= 1 && part <= total {
				concat = &ConcatUDH{
					Ref:      ref,
					Total:    total,
					Part:     part,
					Is16Bit:  true,
					RawBytes: raw,
					RawHex:   strings.ToUpper(hex.EncodeToString(raw)),
				}
			}
		}
	}
	return udhTotalBytes, concat
}

// SplitMessage splits text into SMS parts respecting GSM-7 (160/153 septets, never splitting ESC pairs)
// or UCS-2 (70/67 UTF-16 code units, never splitting surrogate pairs).
func SplitMessage(text string, forceUnicode bool) (parts []string, unicode bool) {
	if text == "" {
		return []string{""}, forceUnicode
	}
	useUnicode := forceUnicode || !IsGSM7(text)
	if !useUnicode {
		if GSM7SeptetLen(text) <= 160 {
			return []string{text}, false
		}
		var out []string
		var cur strings.Builder
		curLen := 0
		for _, r := range text {
			step := 1
			if _, isExt := gsm7ExtEncode[r]; isExt {
				step = 2
			}
			if curLen+step > 153 && curLen > 0 {
				out = append(out, cur.String())
				cur.Reset()
				curLen = 0
			}
			cur.WriteRune(r)
			curLen += step
		}
		if cur.Len() > 0 {
			out = append(out, cur.String())
		}
		return out, false
	}

	if UCS2CodeUnitLen(text) <= 70 {
		return []string{text}, true
	}
	var out []string
	var cur strings.Builder
	curUnits := 0
	for _, r := range text {
		uLen := len(utf16.Encode([]rune{r}))
		if curUnits+uLen > 67 && curUnits > 0 {
			out = append(out, cur.String())
			cur.Reset()
			curUnits = 0
		}
		cur.WriteRune(r)
		curUnits += uLen
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out, true
}
