package pdu

import (
	"encoding/binary"
	"unicode/utf16"
)

// EncodeUCS2 encodes a UTF-8 Go string into big-endian UTF-16 (UCS-2) bytes.
func EncodeUCS2(text string) []byte {
	units := utf16.Encode([]rune(text))
	out := make([]byte, len(units)*2)
	for i, u := range units {
		binary.BigEndian.PutUint16(out[i*2:], u)
	}
	return out
}

// DecodeUCS2 decodes big-endian UTF-16 (UCS-2) bytes into a UTF-8 Go string.
func DecodeUCS2(data []byte) string {
	n := len(data) / 2
	if n == 0 {
		return ""
	}
	units := make([]uint16, n)
	for i := 0; i < n; i++ {
		units[i] = binary.BigEndian.Uint16(data[i*2:])
	}
	return string(utf16.Decode(units))
}

// UCS2CodeUnitLen returns the number of UTF-16 code units needed for text.
func UCS2CodeUnitLen(text string) int {
	return len(utf16.Encode([]rune(text)))
}
