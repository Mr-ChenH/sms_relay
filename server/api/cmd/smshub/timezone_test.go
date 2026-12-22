package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestConfigureTimezoneDefaultsToAsiaShanghai(t *testing.T) {
	original := time.Local
	t.Cleanup(func() { time.Local = original })
	t.Setenv("TZ", "")
	t.Setenv("SMS_HUB_TIMEZONE", "")

	name, err := configureTimezone()
	if err != nil {
		t.Fatal(err)
	}
	if name != "Asia/Shanghai" {
		t.Fatalf("timezone name = %q", name)
	}
	if gotTZ := os.Getenv("TZ"); gotTZ != "Asia/Shanghai" {
		t.Fatalf("expected TZ env synced to Asia/Shanghai, got %q", gotTZ)
	}
	_, offset := time.Now().In(time.Local).Zone()
	if offset != 8*60*60 {
		t.Fatalf("timezone offset = %d, want +08:00", offset)
	}
}

func TestConfigureTimezoneUsesTZEnvironmentAndZoneinfoPath(t *testing.T) {
	original := time.Local
	t.Cleanup(func() { time.Local = original })
	t.Setenv("TZ", ":/usr/share/zoneinfo/Asia/Tokyo")
	t.Setenv("SMS_HUB_TIMEZONE", "")

	name, err := configureTimezone()
	if err != nil {
		t.Fatal(err)
	}
	if name != "Asia/Tokyo" {
		t.Fatalf("timezone name = %q, want Asia/Tokyo", name)
	}
	_, offset := time.Date(2026, time.August, 12, 12, 0, 0, 0, time.Local).Zone()
	if offset != 9*60*60 {
		t.Fatalf("timezone offset = %d, want +09:00", offset)
	}
}

func TestConfigureTimezoneUsesExplicitHubTimezone(t *testing.T) {
	original := time.Local
	t.Cleanup(func() { time.Local = original })
	t.Setenv("TZ", "UTC")
	t.Setenv("SMS_HUB_TIMEZONE", "Asia/Tokyo")

	name, err := configureTimezone()
	if err != nil {
		t.Fatal(err)
	}
	if name != "Asia/Tokyo" {
		t.Fatalf("timezone name = %q", name)
	}
	if gotTZ := os.Getenv("TZ"); gotTZ != "Asia/Tokyo" {
		t.Fatalf("expected TZ env synced to Asia/Tokyo, got %q", gotTZ)
	}
}

func TestConfigureSystemLocaltimeIgnoresMismatchedEtcTimezone(t *testing.T) {
	original := time.Local
	t.Cleanup(func() { time.Local = original })
	t.Setenv("TZ", "Asia/Shanghai")
	t.Setenv("SMS_HUB_TIMEZONE", "")

	dir := t.TempDir()
	zoneRoot := filepath.Join(dir, "zoneinfo")
	if err := os.MkdirAll(filepath.Join(zoneRoot, "Asia"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(zoneRoot, "Pacific"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Build two distinct minimal valid TZif v1 blobs (UTC+08 vs UTC+12)
	tzifWithOffset := func(offsetSec int32, abbr string) []byte {
		buf := make([]byte, 44+6+len(abbr)+1)
		copy(buf[0:4], "TZif")
		// tzh_typecnt = 1 (bytes 32..35), tzh_charcnt = len(abbr)+1 (bytes 36..39)
		buf[35] = 1
		buf[39] = byte(len(abbr) + 1)
		u := uint32(offsetSec)
		buf[44] = byte(u >> 24)
		buf[45] = byte(u >> 16)
		buf[46] = byte(u >> 8)
		buf[47] = byte(u)
		buf[48] = 0
		buf[49] = 0
		copy(buf[50:], abbr)
		return buf
	}
	shanghaiBytes := tzifWithOffset(8*3600, "CST")
	aucklandBytes := tzifWithOffset(12*3600, "NZST")

	if err := os.WriteFile(filepath.Join(zoneRoot, "Asia", "Shanghai"), shanghaiBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(zoneRoot, "Pacific", "Auckland"), aucklandBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	// Simulate Docker bind-mounted regular file /etc/localtime (Auckland) while baked /etc/timezone says Asia/Shanghai!
	localtimeFile := filepath.Join(dir, "localtime")
	etcTZ := filepath.Join(dir, "timezone")
	if err := os.WriteFile(localtimeFile, aucklandBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(etcTZ, []byte("Asia/Shanghai\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	name, err := configureSystemLocaltime(localtimeFile, etcTZ, zoneRoot)
	if err != nil {
		t.Fatal(err)
	}
	if name != "Pacific/Auckland" {
		t.Fatalf("configureSystemLocaltime() = %q, want Pacific/Auckland (baked /etc/timezone must not override bind-mounted /etc/localtime)", name)
	}
	if gotTZ := os.Getenv("TZ"); gotTZ != "Pacific/Auckland" {
		t.Fatalf("expected TZ synced to Pacific/Auckland, got %q", gotTZ)
	}
	if got := extractZoneinfoNameFromPath("/usr/share/zoneinfo/posix/Asia/Shanghai"); got != "Asia/Shanghai" {
		t.Fatalf("extractZoneinfoNameFromPath() = %q, want Asia/Shanghai", got)
	}
}

func TestConfigureTimezoneRejectsInvalidTZ(t *testing.T) {
	original := time.Local
	t.Cleanup(func() { time.Local = original })
	t.Setenv("TZ", "Not/A-Timezone")
	t.Setenv("SMS_HUB_TIMEZONE", "")
	if _, err := configureTimezone(); err == nil {
		t.Fatal("expected invalid TZ to fail")
	}
}
