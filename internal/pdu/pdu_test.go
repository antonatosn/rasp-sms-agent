package pdu

import (
	"encoding/hex"
	"strings"
	"testing"
	"time"
)

func TestGSM7RoundTripAndExtendedChars(t *testing.T) {
	msg := "Hello @£$€^{}[~]|\\ World! 12345"
	if !IsGSM7(msg) {
		t.Fatalf("expected GSM7=true for %q", msg)
	}
	septets, ok := EncodeGSM7Septets(msg)
	if !ok {
		t.Fatal("EncodeGSM7Septets failed")
	}
	if len(septets) != GSM7SeptetLen(msg) {
		t.Fatalf("septet len mismatch: %d vs %d", len(septets), GSM7SeptetLen(msg))
	}
	for _, fill := range []int{0, 1, 2, 3, 4, 5, 6} {
		packed := PackGSM7(septets, fill)
		unpacked := UnpackGSM7(packed, len(septets), fill)
		got := DecodeGSM7Septets(unpacked)
		if got != msg {
			t.Fatalf("fill=%d round-trip mismatch: got %q want %q", fill, got, msg)
		}
	}
}

func TestIsGSM7DetectsUnicode(t *testing.T) {
	if IsGSM7("Καλημέρα") {
		t.Fatal("lowercase Greek should not be GSM-7")
	}
	if IsGSM7("Hello 🚀") {
		t.Fatal("emoji should not be GSM-7")
	}
	if !IsGSM7("ΔΦΓΛΩΠΨΣΘΞ") {
		t.Fatal("GSM-7 Greek capitals should be GSM-7")
	}
}

func TestSplitMessageGSM7AndUCS2(t *testing.T) {
	// 160 GSM-7 chars -> 1 part
	s160 := strings.Repeat("A", 160)
	parts, uni := SplitMessage(s160, false)
	if uni || len(parts) != 1 || parts[0] != s160 {
		t.Fatalf("expected 1 GSM-7 part, got %d (uni=%v)", len(parts), uni)
	}

	// 161 GSM-7 chars -> 2 parts (153 + 8)
	s161 := strings.Repeat("A", 161)
	parts, uni = SplitMessage(s161, false)
	if uni || len(parts) != 2 || len(parts[0]) != 153 || len(parts[1]) != 8 {
		t.Fatalf("unexpected GSM-7 split: %v", parts)
	}

	// Extended char at multipart boundary 153 must not split escape sequence (>160 septets total)
	sExt := strings.Repeat("A", 152) + "€" + strings.Repeat("B", 10)
	parts, uni = SplitMessage(sExt, false)
	if uni || len(parts) != 2 || parts[0] != strings.Repeat("A", 152) || parts[1] != "€"+strings.Repeat("B", 10) {
		t.Fatalf("extended boundary split failed: %q", parts)
	}

	// 71 Greek chars -> 2 UCS-2 parts (67 + 4)
	g71 := strings.Repeat("α", 71)
	parts, uni = SplitMessage(g71, false)
	if !uni || len(parts) != 2 || len([]rune(parts[0])) != 67 || len([]rune(parts[1])) != 4 {
		t.Fatalf("unexpected UCS-2 split: len=%d", len(parts))
	}
}

func TestEncodeSubmitAndDecodeDeliverRoundTrip(t *testing.T) {
	// Helper that turns an SMS-SUBMIT TPDU into an SMS-DELIVER PDU for decode verification
	submitToDeliver := func(submitHex string, senderAddrHex string) string {
		raw, err := hex.DecodeString(submitHex)
		if err != nil {
			t.Fatal(err)
		}
		// raw[0] is SMSC len (0x00), raw[1] is submit first octet, raw[2] is TP-MR
		first := raw[1]
		udhi := first & 0x40
		deliverFirst := byte(0x04) | udhi // MTI=00, MMS=1, UDHI preserved

		// Skip TP-DA in submit
		daLen := int(raw[3])
		daBytes := (daLen + 1) / 2
		pos := 3 + 2 + daBytes // after DA
		pid := raw[pos]
		dcs := raw[pos+1]
		// skip TP-VP (1 byte because VPF=10)
		udlAndUD := raw[pos+3:]

		senderBytes, _ := hex.DecodeString(senderAddrHex)
		scts := []byte{0x62, 0x21, 0x21, 0x01, 0x55, 0x00, 0x80} // 2026-12-12 10:55:00 +02:00

		var out []byte
		out = append(out, 0x07, 0x91, 0x03, 0x79, 0x01, 0x00, 0x00, 0xF0) // SMSC +30971000000
		out = append(out, deliverFirst)
		out = append(out, senderBytes...)
		out = append(out, pid, dcs)
		out = append(out, scts...)
		out = append(out, udlAndUD...)
		return strings.ToUpper(hex.EncodeToString(out))
	}

	// 1. Single-part GSM-7 with extended euro sign
	parts, err := EncodeSubmitPDUs("+306912345678", "Balance: 12.50€!", false, true, 1)
	if err != nil {
		t.Fatalf("EncodeSubmitPDUs failed: %v", err)
	}
	if len(parts) != 1 || parts[0].Coding != "Default_No_Compression" {
		t.Fatalf("unexpected parts: %+v", parts)
	}
	// Check TP-SRR bit is set (first octet = 0x31)
	if !strings.HasPrefix(parts[0].PDUHex, "0031") {
		t.Fatalf("expected TP-SRR 0x31 prefix, got %s", parts[0].PDUHex[:8])
	}
	// Sender +306912345678 -> 0C 91 03 96 21 43 65 87
	delivHex := submitToDeliver(parts[0].PDUHex, "0C91039621436587")
	dec, err := DecodePDU(delivHex)
	if err != nil {
		t.Fatalf("DecodePDU failed: %v", err)
	}
	if dec.Type != TypeDeliver || dec.Sender != "+306912345678" || dec.Text != "Balance: 12.50€!" {
		t.Fatalf("decoded mismatch: %+v", dec)
	}
	if dec.SMSC != "+30971000000" {
		t.Fatalf("unexpected SMSC: %q", dec.SMSC)
	}
	if dec.Timestamp.Year() != 2026 || dec.Timestamp.Month() != time.December || dec.Timestamp.Day() != 12 {
		t.Fatalf("unexpected timestamp: %v", dec.Timestamp)
	}

	// 2. Multipart GSM-7 (tests UDH fillBits alignment!)
	longGSM := strings.Repeat("Hello GSM7 multipart! ", 10) // 220 chars -> 2 parts
	mpParts, err := EncodeSubmitPDUs("1252", longGSM, false, true, 0x42)
	if err != nil {
		t.Fatalf("multipart GSM7 encode failed: %v", err)
	}
	if len(mpParts) != 2 {
		t.Fatalf("expected 2 parts, got %d", len(mpParts))
	}
	var reassembled strings.Builder
	for i, p := range mpParts {
		if !strings.HasPrefix(p.PDUHex, "0071") {
			t.Fatalf("expected TP-UDHI+TP-SRR 0x71 prefix, got %s", p.PDUHex[:8])
		}
		d, err := DecodePDU(submitToDeliver(p.PDUHex, "04812125"))
		if err != nil {
			t.Fatalf("decode part %d failed: %v", i+1, err)
		}
		if d.UDH == nil || d.UDH.Ref != 0x42 || d.UDH.Total != 2 || d.UDH.Part != i+1 {
			t.Fatalf("bad UDH on part %d: %+v", i+1, d.UDH)
		}
		reassembled.WriteString(d.Text)
	}
	if reassembled.String() != longGSM {
		t.Fatalf("multipart GSM7 round-trip mismatch:\ngot:  %q\nwant: %q", reassembled.String(), longGSM)
	}

	// 3. Multipart UCS-2 (Greek + Emoji)
	longUCS2 := "Καλημέρα από το Go Agent 🚀 — " + strings.Repeat("δοκιμή μηνύματος ", 6)
	uParts, err := EncodeSubmitPDUs("+306900000000", longUCS2, false, true, 0x7A)
	if err != nil {
		t.Fatalf("multipart UCS2 encode failed: %v", err)
	}
	if len(uParts) < 2 || uParts[0].Coding != "Unicode_No_Compression" {
		t.Fatalf("expected >=2 UCS2 parts, got %d (%s)", len(uParts), uParts[0].Coding)
	}
	reassembled.Reset()
	for i, p := range uParts {
		d, err := DecodePDU(submitToDeliver(p.PDUHex, "0C91039600000000"))
		if err != nil {
			t.Fatalf("decode ucs2 part %d failed: %v", i+1, err)
		}
		if d.UDH == nil || d.UDH.Ref != 0x7A || d.UDH.Part != i+1 {
			t.Fatalf("bad UCS2 UDH: %+v", d.UDH)
		}
		reassembled.WriteString(d.Text)
	}
	if reassembled.String() != longUCS2 {
		t.Fatalf("multipart UCS2 round-trip mismatch:\ngot:  %q\nwant: %q", reassembled.String(), longUCS2)
	}
}

func TestDecodeAlphanumericSenderAndStatusReport(t *testing.T) {
	// Standard 3GPP SMS-DELIVER with alphanumeric sender "Cosmote" (7 septets -> 14 semi-octets = 0x0D? 7*7=49 bits -> 7 bytes -> 13/14 nibbles)
	septets, _ := EncodeGSM7Septets("Cosmote")
	packedSender := PackGSM7(septets, 0)
	// addrLen in semi-octets = ceil(7*7 / 4) = 13 (0x0D)
	msgSeptets, _ := EncodeGSM7Septets("Your OTP is 123456")
	msgPacked := PackGSM7(msgSeptets, 0)

	var pduBytes []byte
	pduBytes = append(pduBytes, 0x00, 0x04)
	pduBytes = append(pduBytes, 0x0D, 0xD0) // Alphanumeric TON=5
	pduBytes = append(pduBytes, packedSender...)
	pduBytes = append(pduBytes, 0x00, 0x00)                               // PID, DCS=GSM7
	pduBytes = append(pduBytes, 0x62, 0x21, 0x21, 0x11, 0x00, 0x00, 0x80) // SCTS
	pduBytes = append(pduBytes, byte(len(msgSeptets)))
	pduBytes = append(pduBytes, msgPacked...)

	dec, err := DecodePDU(hex.EncodeToString(pduBytes))
	if err != nil {
		t.Fatalf("decode alphanumeric deliver failed: %v", err)
	}
	if dec.Sender != "Cosmote" || dec.Text != "Your OTP is 123456" {
		t.Fatalf("unexpected decoded alphanumeric SMS: %+v", dec)
	}

	// Build SMS-STATUS-REPORT (+CDS) PDU: MTI=0x02, TP-MR=42, Recipient=+306912345678, Status=0x00 (Delivered)
	var cds []byte
	cds = append(cds, 0x00, 0x06) // SMSC=0, FirstOctet=0x06 (MTI=2)
	cds = append(cds, 42)         // TP-MR = 42
	cds = append(cds, 0x0C, 0x91, 0x03, 0x96, 0x21, 0x43, 0x65, 0x87)
	cds = append(cds, 0x62, 0x21, 0x21, 0x11, 0x00, 0x00, 0x80) // SCTS
	cds = append(cds, 0x62, 0x21, 0x21, 0x11, 0x00, 0x50, 0x80) // DT
	cds = append(cds, 0x00)                                     // TP-ST = 0 (Delivered)

	rep, err := DecodePDU(hex.EncodeToString(cds))
	if err != nil {
		t.Fatalf("decode status report failed: %v", err)
	}
	if rep.Type != TypeStatusReport || rep.TPMR != 42 || rep.Sender != "+306912345678" || rep.StatusText != "Delivered" || rep.DeliveryStatus != 0 {
		t.Fatalf("unexpected status report: %+v", rep)
	}

	// Failed status report (TP-ST = 0x44 = 68)
	cds[len(cds)-1] = 0x44
	repFail, err := DecodePDU(hex.EncodeToString(cds))
	if err != nil || repFail.StatusText != "Failed" || repFail.DeliveryStatus != 68 {
		t.Fatalf("unexpected failed report: %+v err=%v", repFail, err)
	}
}

func BenchmarkEncodeSubmitPDUs(b *testing.B) {
	msg := strings.Repeat("Hello GSM-7 multipart benchmark € ", 8)
	for b.Loop() {
		if _, err := EncodeSubmitPDUs("+306912345678", msg, false, true, 0x2A); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDecodePDU(b *testing.B) {
	cds := "00062A0C91039621436587622121110000806221211100508000"
	for b.Loop() {
		if _, err := DecodePDU(cds); err != nil {
			b.Fatal(err)
		}
	}
}

func FuzzDecodePDU(f *testing.F) {
	f.Add("00062A0C91039621436587622121110000806221211100508000")
	f.Add("00040C9103962143658700006221210155008005E8329BFD06")
	f.Add("")
	f.Add("FFFF")
	f.Fuzz(func(_ *testing.T, rawHex string) {
		_, _ = DecodePDU(rawHex)
	})
}

func TestPDUEdgeCasesAndErrorPaths(t *testing.T) {
	// parseDCS classes and encodings.
	for _, tc := range []struct {
		dcs        byte
		wantCoding string
		wantClass  int
	}{
		{0x00, "Default_No_Compression", -1},
		{0x04, "8bit", -1},
		{0x08, "Unicode_No_Compression", -1},
		{0x10, "Default_No_Compression", 0}, // Flash class 0
		{0x11, "Default_No_Compression", 1},
		{0x18, "Unicode_No_Compression", 0},
		{0xF4, "8bit", 0},
		{0xF1, "Default_No_Compression", 1},
	} {
		coding, classCode := parseDCS(tc.dcs)
		if coding != tc.wantCoding || classCode != tc.wantClass {
			t.Fatalf("parseDCS(0x%02X) = (%q, %d), want (%q, %d)", tc.dcs, coding, classCode, tc.wantCoding, tc.wantClass)
		}
	}

	// 16-bit concat UDH (IEI 0x08).
	udh16 := []byte{0x06, 0x08, 0x04, 0x12, 0x34, 0x03, 0x02}
	nBytes, concat := ParseUDH(udh16)
	if nBytes != 7 || concat == nil || !concat.Is16Bit || concat.Ref != 0x1234 || concat.Total != 3 || concat.Part != 2 {
		t.Fatalf("unexpected 16-bit UDH parse: bytes=%d concat=%+v", nBytes, concat)
	}
	if nBytes, concat := ParseUDH([]byte{0x00}); nBytes != 0 || concat != nil {
		t.Fatalf("expected empty UDH parse, got %d %+v", nBytes, concat)
	}

	// Destination encoding edge cases (*, #, empty, invalid char, too long).
	if _, err := EncodeSubmitPDUs("*133#", "Balance", false, false, 1); err != nil {
		t.Fatalf("EncodeSubmitPDUs(*133#) failed: %v", err)
	}
	if _, err := EncodeSubmitPDUs("", "hi", false, false, 1); err == nil {
		t.Fatal("expected error for empty destination")
	}
	if _, err := EncodeSubmitPDUs("+30abc", "hi", false, false, 1); err == nil {
		t.Fatal("expected error for non-digit destination")
	}
	if _, err := EncodeSubmitPDUs("+123456789012345678901", "hi", false, false, 1); err == nil {
		t.Fatal("expected error for >20 digit destination")
	}
	if _, err := EncodeSubmitPDUs("+306912345678", strings.Repeat("A", 153*256), false, false, 1); err == nil {
		t.Fatal("expected error for >255 SMS parts")
	}

	// GSM-7 / UCS-2 edge cases.
	if PackGSM7(nil, 0) != nil || UnpackGSM7(nil, 0, 0) != nil {
		t.Fatal("expected nil for empty PackGSM7/UnpackGSM7")
	}
	// 7 septets -> 49 bits -> totalBits%8 == 1 triggers trailing CR (0x0D) spare fill-bit rule.
	septets, ok := EncodeGSM7Septets("1234567")
	if !ok {
		t.Fatal("EncodeGSM7Septets failed")
	}
	packed := PackGSM7(septets, 0)
	if got := DecodeGSM7Septets(UnpackGSM7(packed, 7, 0)); got != "1234567" {
		t.Fatalf("7-septet CR-pad roundtrip got %q", got)
	}
	if got := DecodeUCS2([]byte{0x00}); got != "" {
		t.Fatalf("expected empty DecodeUCS2 on 1-byte odd input, got %q", got)
	}

	// DecodePDU error cases.
	for _, bad := range []string{"", "ZZ", "00", "0003"} {
		if _, err := DecodePDU(bad); err == nil {
			t.Fatalf("expected DecodePDU(%q) to fail", bad)
		}
	}
	if _, err := checkedByte(300, "test"); err == nil {
		t.Fatal("expected checkedByte(300) error")
	}
}
