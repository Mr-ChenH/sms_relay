package pdu

import (
	"encoding/hex"
	"strings"
	"testing"
)

func TestEncodeSubmitUCS2WithExplicitSMSC(t *testing.T) {
	segments, err := EncodeSubmit("+18289199111", "保号短信", "+12063130004", 1)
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
