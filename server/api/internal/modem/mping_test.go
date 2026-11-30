package modem

import "testing"

func TestMPINGParserFormats(t *testing.T) {
	if !isMPINGEchoSuccess(`+MPING: 0,"1.1.1.1",1024,185,55`) {
		t.Fatal("expected ML307R echo reply to be recognized")
	}
	if isMPINGEchoSuccess(`+MPING: 1`) || isMPINGEchoSuccess(`+MPING: "statistics",10,0,160,190,175`) {
		t.Fatal("expected timeout code and statistics summary NOT to be counted as echo reply")
	}
	sent, rcvd, ok := parseMPINGStat(`+MPING: "statistics",10,2,160,195,178`)
	if !ok || sent != 10 || rcvd != 8 {
		t.Fatalf("ML307R statistics parse = (%d,%d,%v), want (10,8,true)", sent, rcvd, ok)
	}
	sent, rcvd, ok = parseMPINGStat(`+MPINGSTAT: 0,10,9,1,150,200,170`)
	if !ok || sent != 10 || rcvd != 9 {
		t.Fatalf("MPINGSTAT parse = (%d,%d,%v), want (10,9,true)", sent, rcvd, ok)
	}
	if apn := inferCarrierAPN("234109999999999", "O2 - UK"); apn != "giffgaff.com" {
		t.Fatalf("inferCarrierAPN(23410) = %q, want giffgaff.com", apn)
	}
}
