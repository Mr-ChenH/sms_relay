package pdu

import (
	"encoding/hex"
	"strings"
	"testing"
	"time"
)

func TestEncodeSubmitUCS2WithExplicitSMSC(t *testing.T) {
	segments, err := EncodeSubmit("+12025550100", "保号短信", "+12063130004", 1)
	if err != nil {
		t.Fatalf("EncodeSubmit failed: %v", err)
	}
	if len(segments) != 1 {
		t.Fatalf("expected 1 segment, got %d", len(segments))
	}
	seg := segments[0]
	// SCA "+12063130004" -> 07 91 2160130300F4 (8 bytes = 16 hex chars)
	if !strings.HasPrefix(seg.PDUHex, "07912160130300F4") {
		t.Fatalf("unexpected SCA prefix in PDU: %s", seg.PDUHex)
	}
	raw, err := hex.DecodeString(seg.PDUHex)
	if err != nil {
		t.Fatalf("PDU is not valid hex: %v", err)
	}
	if seg.TPDULength != len(raw)-8 {
		t.Fatalf("expected TPDULength=%d, got %d", len(raw)-8, seg.TPDULength)
	}
}

func TestEncodeAndDecodeMultipartUCS2(t *testing.T) {
	longText := strings.Repeat("这是一条测试长短信内容，验证多段自动拆分与重组！", 5) // 120 runes > 70 limit
	segments, err := EncodeSubmit("+8613800138000", longText, "+8613800210500", 0x42)
	if err != nil {
		t.Fatalf("EncodeSubmit multipart UCS2 failed: %v", err)
	}
	if len(segments) != 2 {
		t.Fatalf("expected 2 UCS2 segments, got %d", len(segments))
	}

	// Convert each SMS-SUBMIT segment into a synthetic SMS-DELIVER PDU to round-trip test DecodeDeliver
	var rebuilt strings.Builder
	for i, seg := range segments {
		deliverHex := submitToDeliverForTest(t, seg.PDUHex, "+8613800138000")
		msg, err := DecodeDeliver(deliverHex)
		if err != nil {
			t.Fatalf("DecodeDeliver part %d failed: %v", i+1, err)
		}
		if msg.Concat.Ref != 0x42 || msg.Concat.Total != 2 || msg.Concat.Part != i+1 {
			t.Fatalf("unexpected concat info: %+v", msg.Concat)
		}
		rebuilt.WriteString(msg.Body)
	}
	if rebuilt.String() != longText {
		t.Fatalf("round-trip mismatch:\ngot:  %q\nwant: %q", rebuilt.String(), longText)
	}
}

func TestEncodeAndDecodeMultipartGSM7WithExtensions(t *testing.T) {
	longText := strings.Repeat("Hello [SMS-Hub] ~ {test} €100! ", 8) // > 160 septets with 0x1B extensions
	segments, err := EncodeSubmit("+447700900123", longText, "", 0x07)
	if err != nil {
		t.Fatalf("EncodeSubmit multipart GSM7 failed: %v", err)
	}
	if len(segments) < 2 {
		t.Fatalf("expected >=2 GSM7 segments, got %d", len(segments))
	}
	if !strings.HasPrefix(segments[0].PDUHex, "00") {
		t.Fatalf("expected empty SCA 00 prefix, got %s", segments[0].PDUHex)
	}

	var rebuilt strings.Builder
	for i, seg := range segments {
		deliverHex := submitToDeliverForTest(t, seg.PDUHex, "+447700900123")
		msg, err := DecodeDeliver(deliverHex)
		if err != nil {
			t.Fatalf("DecodeDeliver GSM7 part %d failed: %v", i+1, err)
		}
		if msg.Concat.Ref != 0x07 || msg.Concat.Part != i+1 {
			t.Fatalf("unexpected GSM7 concat: %+v", msg.Concat)
		}
		rebuilt.WriteString(msg.Body)
	}
	if rebuilt.String() != longText {
		t.Fatalf("GSM7 round-trip mismatch:\ngot:  %q\nwant: %q", rebuilt.String(), longText)
	}
}

func TestDecodeDeliverAlphanumericSender(t *testing.T) {
	// SCA=00, FirstOctet=04 (SMS-DELIVER), OA="DITO" (4 GSM7 chars -> 28 bits = 7 nibbles, TOA=D0),
	// PID=00, DCS=00, SCTS=26/11/27 12:00:00 +08 (62 11 72 21 00 00 23), UDL=02, UD="OK" (4F 37 -> CFF5? pack7Bit("OK"))
	oaPacked := pack7Bit([]byte{'D', 'I', 'T', 'O'}, 0)
	udPacked := pack7Bit([]byte{'O', 'K'}, 0)
	raw := []byte{0x00, 0x04, 0x07, 0xD0}
	raw = append(raw, oaPacked...)
	raw = append(raw, 0x00, 0x00, 0x62, 0x11, 0x72, 0x21, 0x00, 0x00, 0x23, 0x02)
	raw = append(raw, udPacked...)

	msg, err := DecodeDeliver(strings.ToUpper(hex.EncodeToString(raw)))
	if err != nil {
		t.Fatalf("DecodeDeliver alphanumeric failed: %v", err)
	}
	if msg.Sender != "DITO" || msg.Body != "OK" {
		t.Fatalf("unexpected alphanumeric decode: sender=%q body=%q", msg.Sender, msg.Body)
	}
}

func TestDecodeDeliverDCS48FlashUCS2AndSplitEscape(t *testing.T) {
	// DCS=0x48 (uncompressed + Message Class 0 + UCS2), UD="验证码123"
	oa := encodeDestinationAddress("+8610086")
	ucs2Bytes := []byte{0x9A, 0x8C, 0x8B, 0xC1, 0x78, 0x01, 0x00, '1', 0x00, '2', 0x00, '3'}
	raw := []byte{0x00, 0x04}
	raw = append(raw, oa...)
	raw = append(raw, 0x00, 0x48, 0x62, 0x11, 0x72, 0x21, 0x00, 0x00, 0x23, byte(len(ucs2Bytes)))
	raw = append(raw, ucs2Bytes...)

	msg, err := DecodeDeliver(strings.ToUpper(hex.EncodeToString(raw)))
	if err != nil {
		t.Fatalf("DecodeDeliver DCS=0x48 failed: %v", err)
	}
	if msg.Body != "验证码123" {
		t.Fatalf("expected UCS2 body %q, got %q", "验证码123", msg.Body)
	}

	// Verify StitchMultipartBodies repairs 0x1B + 0x65 ('€') split across segments
	p1 := DeliveredSMS{Body: "Price ", TrailingGSM7Escape: true}
	p2 := DeliveredSMS{Body: "e50", HasLeadingGSM7Byte: true, LeadingGSM7Septet: 0x65}
	if got := StitchMultipartBodies([]DeliveredSMS{p1, p2}); got != "Price €50" {
		t.Fatalf("expected repaired GSM7 extension %q, got %q", "Price €50", got)
	}
}

func submitToDeliverForTest(t *testing.T, submitHex string, sender string) string {
	t.Helper()
	raw, err := hex.DecodeString(submitHex)
	if err != nil {
		t.Fatal(err)
	}
	scaLen := int(raw[0])
	sca := raw[:1+scaLen]
	tpdu := raw[1+scaLen:]
	hasUDH := (tpdu[0] & 0x40) != 0
	daDigits := int(tpdu[2])
	daBytesLen := 2 + (daDigits+1)/2
	pid := tpdu[2+daBytesLen]
	dcs := tpdu[2+daBytesLen+1]
	// skip VP byte at 2+daBytesLen+2
	udlAndUD := tpdu[2+daBytesLen+3:]

	firstDeliver := byte(0x04)
	if hasUDH {
		firstDeliver |= 0x40
	}
	oa := encodeDestinationAddress(sender)
	scts := []byte{0x62, 0x11, 0x72, 0x61, 0x00, 0x00, 0x23}

	out := make([]byte, 0, len(raw)+8)
	out = append(out, sca...)
	out = append(out, firstDeliver)
	out = append(out, oa...)
	out = append(out, pid, dcs)
	out = append(out, scts...)
	out = append(out, udlAndUD...)
	return strings.ToUpper(hex.EncodeToString(out))
}

func TestDecodeSCTSOffsetsAndValidation(t *testing.T) {
	// 2026-12-04 09:59:54 +08:00 (0x23)
	gotCST := decodeSCTS([]byte{0x62, 0x21, 0x40, 0x90, 0x95, 0x45, 0x23})
	wantCST := time.Date(2026, 12, 4, 9, 59, 54, 0, time.FixedZone("SCTS", 8*3600))
	if !gotCST.Equal(wantCST) {
		t.Fatalf("CST SCTS = %s, want %s", gotCST.Format(time.RFC3339), wantCST.Format(time.RFC3339))
	}

	// 2026-12-04 03:59:54 +02:00 (0x80 = 8 quarters, valid EET/CEST)
	gotEET := decodeSCTS([]byte{0x62, 0x21, 0x40, 0x30, 0x95, 0x45, 0x80})
	wantEET := time.Date(2026, 12, 4, 3, 59, 54, 0, time.FixedZone("SCTS", 2*3600))
	if !gotEET.Equal(wantEET) {
		t.Fatalf("+02:00 SCTS = %s, want %s", gotEET.Format(time.RFC3339), wantEET.Format(time.RFC3339))
	}

	// 2026-12-03 17:59:54 -08:00 (0x2B = -32 quarters, PST)
	gotPST := decodeSCTS([]byte{0x62, 0x21, 0x30, 0x71, 0x95, 0x45, 0x2B})
	wantPST := time.Date(2026, 12, 3, 17, 59, 54, 0, time.FixedZone("SCTS", -8*3600))
	if !gotPST.Equal(wantPST) {
		t.Fatalf("PST SCTS = %s, want %s", gotPST.Format(time.RFC3339), wantPST.Format(time.RFC3339))
	}

	// Invalid BCD / hour / rollover date must return zero time
	if ts := decodeSCTS([]byte{0x62, 0x21, 0x40, 0x52, 0x00, 0x00, 0x23}); !ts.IsZero() { // hour=25
		t.Fatalf("expected invalid hour to return zero, got %s", ts)
	}
	if ts := decodeSCTS([]byte{0x62, 0x20, 0x13, 0x21, 0x00, 0x00, 0x23}); !ts.IsZero() { // Feb 31
		t.Fatalf("expected Feb 31 to return zero, got %s", ts)
	}
	if ts := decodeSCTS([]byte{0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF}); !ts.IsZero() {
		t.Fatalf("expected 0xFF SCTS to return zero, got %s", ts)
	}
}

func TestNormalizeSCTSTimestamp(t *testing.T) {
	shanghai := time.FixedZone("CST", 8*3600)
	receivedAt := time.Date(2026, 12, 4, 10, 1, 4, 0, shanghai) // 2026-12-04 02:01:04Z

	tests := []struct {
		name         string
		raw          time.Time
		want         time.Time
		wantAdjusted bool
	}{
		{
			name:         "local wall-clock stamped with +00:00 (DITO/roaming +8h bug)",
			raw:          time.Date(2026, 12, 4, 9, 59, 54, 0, time.FixedZone("SCTS", 0)),
			want:         time.Date(2026, 12, 4, 9, 59, 54, 0, shanghai),
			wantAdjusted: true,
		},
		{
			name:         "queued SMS with local wall-clock stamped with +00:00",
			raw:          time.Date(2026, 12, 4, 7, 0, 0, 0, time.FixedZone("SCTS", 0)),
			want:         time.Date(2026, 12, 4, 7, 0, 0, 0, shanghai),
			wantAdjusted: true,
		},
		{
			name:         "UTC wall-clock stamped with -08:00 (+8h future)",
			raw:          time.Date(2026, 12, 4, 1, 59, 54, 0, time.FixedZone("SCTS", -8*3600)),
			want:         time.Date(2026, 12, 4, 9, 59, 54, 0, shanghai),
			wantAdjusted: true,
		},
		{
			name:         "spec-compliant UK GMT SMS preserved and converted to local",
			raw:          time.Date(2026, 12, 4, 1, 59, 54, 0, time.FixedZone("SCTS", 0)),
			want:         time.Date(2026, 12, 4, 9, 59, 54, 0, shanghai),
			wantAdjusted: false,
		},
		{
			name:         "spec-compliant delayed SMS (6h old) preserved",
			raw:          time.Date(2026, 12, 4, 4, 0, 0, 0, shanghai),
			want:         time.Date(2026, 12, 4, 4, 0, 0, 0, shanghai),
			wantAdjusted: false,
		},
		{
			name:         "nonsensical far-future SMSC clock falls back to receivedAt",
			raw:          time.Date(2038, 1, 1, 0, 0, 0, 0, time.UTC),
			want:         receivedAt,
			wantAdjusted: true,
		},
		{
			name:         "zero timestamp falls back to receivedAt",
			raw:          time.Time{},
			want:         receivedAt,
			wantAdjusted: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, adjusted := NormalizeSCTSTimestamp(tc.raw, receivedAt, shanghai)
			if adjusted != tc.wantAdjusted {
				t.Fatalf("adjusted = %v, want %v (got=%s)", adjusted, tc.wantAdjusted, got.Format(time.RFC3339))
			}
			if !got.Equal(tc.want) {
				t.Fatalf("got = %s, want %s", got.Format(time.RFC3339), tc.want.Format(time.RFC3339))
			}
			_, gotOffset := got.Zone()
			if gotOffset != 8*3600 {
				t.Fatalf("expected normalized output in CST (+08:00), got offset=%d", gotOffset)
			}
		})
	}
}

func TestDecodeDeliverRejectsStatusReportMTI2(t *testing.T) {
	// SCA=00, FirstOctet=0x06 (MTI=2 = SMS-STATUS-REPORT)
	raw := []byte{0x00, 0x06, 0x01, 0x04, 0x91, 0x10, 0x00, 0x00, 0x62, 0x11, 0x72, 0x21, 0x00, 0x00, 0x23, 0x00}
	if _, err := DecodeDeliver(strings.ToUpper(hex.EncodeToString(raw))); err == nil {
		t.Fatal("expected DecodeDeliver to reject SMS-STATUS-REPORT (MTI=2)")
	}
}

func TestPack7BitAdds3GPPCRPaddingWhen7SpareBits(t *testing.T) {
	// 7 septets ("1234567"): 49 bits -> 7 bytes with 7 spare bits in the final octet.
	// Per 3GPP TS 23.038 §6.1.2.1.1, the 7 spare bits MUST be 0x0D (CR), not 0x00 ('@').
	packed := pack7Bit([]byte{'1', '2', '3', '4', '5', '6', '7'}, 0)
	if len(packed) != 7 {
		t.Fatalf("packed len = %d, want 7", len(packed))
	}
	if got := packed[6] >> 1; got != 0x0D {
		t.Fatalf("trailing 7 spare bits = 0x%02X, want 0x0D (CR padding)", got)
	}
	unpacked := unpack7Bit(packed, 7, 0)
	if string(unpacked) != "1234567" {
		t.Fatalf("round-trip unpacked = %q, want %q", string(unpacked), "1234567")
	}
}
