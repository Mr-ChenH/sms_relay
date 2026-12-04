package smsc

import "testing"

func TestCleanPhone(t *testing.T) {
	got, err := CleanPhone(" +1 (202) 555-0100 ")
	if err != nil || got != "+12025550100" {
		t.Fatalf("unexpected cleaned phone: %q, err=%v", got, err)
	}
	got, err = CleanPhone("10086")
	if err != nil || got != "10086" {
		t.Fatalf("unexpected short code: %q, err=%v", got, err)
	}
	if _, err := CleanPhone(""); err == nil {
		t.Fatal("expected empty phone to fail")
	}
	if _, err := CleanPhone("+12abc"); err == nil {
		t.Fatal("expected non-numeric phone to fail")
	}
}

func TestResolvePriority(t *testing.T) {
	// 1. Profile override wins over modem CSCA and IMSI
	addr, src := Resolve("+19998887777", "+13123149810", "310260123456789")
	if addr != "+19998887777" || src != "profile" {
		t.Fatalf("expected profile SMSC, got %q (%s)", addr, src)
	}

	// 2. Modem CSCA wins when profile override is empty
	addr, src = Resolve("", "+13123149810", "310260123456789")
	if addr != "+13123149810" || src != "modem_csca" {
		t.Fatalf("expected modem_csca, got %q (%s)", addr, src)
	}

	// 3. Empty modem CSCA (like +CSCA: "",128) falls back to IMSI dictionary
	addr, src = Resolve("", "", "310260987654321")
	if addr != "+12063130004" || src != "imsi_dict" {
		t.Fatalf("expected T-Mobile SMSC from IMSI, got %q (%s)", addr, src)
	}

	// 4. Unknown IMSI and empty CSCA returns empty
	addr, src = Resolve("", "", "999990000000000")
	if addr != "" || src != "" {
		t.Fatalf("expected empty fallback, got %q (%s)", addr, src)
	}

	// 5. UK 23410 giffgaff & Tesco Mobile MVNO resolution + O2 Contract alternate
	addr, src = ResolveWithProvider("", "", "giffgaff", "234101234567890")
	if addr != "+447802002606" || src != "provider_dict" {
		t.Fatalf("expected giffgaff SMSC +447802002606, got %q (%s)", addr, src)
	}
	addr, src = ResolveWithProvider("", "", "Tesco Mobile", "234101234567890")
	if addr != "+447802092035" || src != "provider_dict" {
		t.Fatalf("expected Tesco SMSC +447802092035, got %q (%s)", addr, src)
	}
	alts := AlternateSMSCs("234101234567890", "+447802002606")
	if len(alts) != 1 || alts[0] != "+447802000332" {
		t.Fatalf("expected O2 Contract alternate +447802000332, got %v", alts)
	}
}
