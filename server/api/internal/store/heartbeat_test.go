package store

import (
	"strings"
	"testing"
	"time"

	"sms-forwarding/server/api/internal/model"
)

func TestLogsByDeviceAcceptsStoreAndTerminalIDs(t *testing.T) {
	s := &Store{
		devices: []model.Device{{ID: "dev-1", DeviceID: "esp32-one"}, {ID: "dev-2", DeviceID: "esp32-two"}},
		logs:    []model.LogEntry{{ID: "log-1", DeviceID: "dev-1"}, {ID: "log-2", DeviceID: "dev-2"}},
	}

	if rows := s.LogsByDevice("dev-1"); len(rows) != 1 || rows[0].ID != "log-1" {
		t.Fatalf("store ID filter returned %+v", rows)
	}
	if rows := s.LogsByDevice("esp32-two"); len(rows) != 1 || rows[0].ID != "log-2" {
		t.Fatalf("terminal ID filter returned %+v", rows)
	}
	if rows := s.LogsByDevice(""); len(rows) != 2 {
		t.Fatalf("empty filter returned %d rows, want 2", len(rows))
	}
}

func TestClearLogsPersistsEmptyLogList(t *testing.T) {
	s := newEsimTaskTestStore(t)
	s.logs = []model.LogEntry{{ID: "log-1", Message: "test"}}

	s.ClearLogs()
	if logs := s.LogsByDevice(""); len(logs) != 0 {
		t.Fatalf("LogsByDevice() length = %d, want 0", len(logs))
	}
}

func TestDeviceStatusAllowsBriefHeartbeatGap(t *testing.T) {
	now := time.Now()
	device := model.Device{LastSeenAt: now.Add(-deviceOnlineTimeout + time.Second)}
	if status := deviceStatusAt(device, now); status != "online" {
		t.Fatalf("status = %q, want online within grace period", status)
	}
	device.LastSeenAt = now.Add(-deviceOnlineTimeout - time.Second)
	if status := deviceStatusAt(device, now); status != "offline" {
		t.Fatalf("status = %q, want offline after grace period", status)
	}
}

func TestDeviceStatusTransitionLogsOnce(t *testing.T) {
	s := newEsimTaskTestStore(t)
	now := time.Now()
	s.devices = []model.Device{{ID: "dev-1", DeviceID: "esp32-test", Name: "Terminal", Status: "online", SerialPort: "COM6", LastSeenAt: now.Add(-deviceOnlineTimeout - time.Second)}}

	if devices := s.Devices(); devices[0].Status != "offline" {
		t.Fatalf("device status = %q, want offline", devices[0].Status)
	}
	if len(s.logs) != 1 || s.logs[0].Level != "warn" || !strings.Contains(s.logs[0].Message, "terminal offline") {
		t.Fatalf("offline transition log = %+v", s.logs)
	}
	_ = s.Devices()
	if len(s.logs) != 1 {
		t.Fatalf("repeated status reads should not duplicate logs: %+v", s.logs)
	}

	if _, err := s.Heartbeat(model.TerminalHeartbeatRequest{DeviceID: "esp32-test", SerialPort: "COM6"}); err != nil {
		t.Fatal(err)
	}
	if len(s.logs) != 2 || s.logs[0].Level != "info" || !strings.Contains(s.logs[0].Message, "terminal online") {
		t.Fatalf("online transition log = %+v", s.logs)
	}
	if _, err := s.Heartbeat(model.TerminalHeartbeatRequest{DeviceID: "esp32-test"}); err != nil {
		t.Fatal(err)
	}
	if len(s.logs) != 2 {
		t.Fatalf("normal heartbeat should not duplicate online logs: %+v", s.logs)
	}
}

func TestHeartbeatReplacesProfileIdentityFields(t *testing.T) {
	s := &Store{devices: []model.Device{{
		ID: "dev-1", DeviceID: "esp32-test", ICCID: "old-iccid", Operator: "old-operator", PhoneNumber: "old-number",
	}}}

	device, err := s.Heartbeat(model.TerminalHeartbeatRequest{DeviceID: "esp32-test", ICCID: "new-iccid", CellularRSSI: -85, CellularCSQ: 14, EsimFirmwareVersion: "1.2.3", EsimSVN: "2.2.0", EsimProfileVersion: "2.3.1", EsimGlobalPlatformVersion: "2.3.0", EsimCategory: "medium", EsimSASAccreditationNumber: "SAS-TEST", EsimInstalledApplications: 6, EsimFreeNVMemory: 524288, EsimFreeVolatileMemory: 32768})
	if err != nil {
		t.Fatalf("Heartbeat() error = %v", err)
	}
	if device.ICCID != "new-iccid" || device.CellularRSSI != -85 || device.CellularCSQ != 14 {
		t.Fatalf("identity or signal was not stored: %+v", device)
	}
	if device.Operator != "" || device.PhoneNumber != "" {
		t.Fatalf("old identity was retained: operator=%q phone=%q", device.Operator, device.PhoneNumber)
	}
}

func TestHeartbeatClearsOldPhoneWhenNewProfileHasNoNumber(t *testing.T) {
	s := &Store{devices: []model.Device{{ID: "dev-1", DeviceID: "esp32-test", ICCID: "old-iccid", Operator: "old-operator", PhoneNumber: "old-number"}}}
	device, err := s.Heartbeat(model.TerminalHeartbeatRequest{DeviceID: "esp32-test", ICCID: "new-iccid"})
	if err != nil {
		t.Fatalf("Heartbeat() error = %v", err)
	}
	if device.Operator != "" || device.PhoneNumber != "" {
		t.Fatalf("new profile retained old identity: operator=%q phone=%q", device.Operator, device.PhoneNumber)
	}
}

func TestHeartbeatUsesCurrentProfilePhoneMetadata(t *testing.T) {
	s := &Store{
		devices: []model.Device{{ID: "dev-1", DeviceID: "esp32-test", ICCID: "old-iccid", PhoneNumber: "old-number"}},
		esimProfiles: []model.EsimProfile{
			{ID: "profile-empty", DeviceID: "dev-1", ICCID: "new-empty", PhoneNumber: "", Available: true},
			{ID: "profile-known", DeviceID: "dev-1", ICCID: "new-known", PhoneNumber: "+311234", Available: true},
		},
	}

	device, err := s.Heartbeat(model.TerminalHeartbeatRequest{DeviceID: "esp32-test", ICCID: "new-empty", PhoneNumber: "old-number"})
	if err != nil {
		t.Fatal(err)
	}
	if device.PhoneNumber != "" {
		t.Fatalf("empty profile phone retained modem value %q", device.PhoneNumber)
	}

	device, err = s.Heartbeat(model.TerminalHeartbeatRequest{DeviceID: "esp32-test", ICCID: "new-known", PhoneNumber: "stale-number"})
	if err != nil {
		t.Fatal(err)
	}
	if device.PhoneNumber != "+311234" {
		t.Fatalf("known profile phone = %q, want +311234", device.PhoneNumber)
	}
}

func TestHeartbeatStoresDetectedPhoneWithoutTrustingIt(t *testing.T) {
	s := &Store{
		devices: []model.Device{{ID: "dev-1", DeviceID: "esp32-test", ICCID: "profile-a"}},
		esimProfiles: []model.EsimProfile{
			{ID: "a", DeviceID: "dev-1", ICCID: "profile-a", Available: true},
			{ID: "b", DeviceID: "dev-1", ICCID: "profile-b", PhoneNumber: "+63991", Available: true},
		},
	}

	device, err := s.Heartbeat(model.TerminalHeartbeatRequest{DeviceID: "esp32-test", ICCID: "profile-a", DetectedPhoneNumber: "+63991"})
	if err != nil {
		t.Fatal(err)
	}
	if device.PhoneNumber != "" || s.esimProfiles[0].DetectedPhoneNumber != "" || s.esimProfiles[0].PhoneNumberSource != "stale_modem_cache" || s.esimProfiles[0].PhoneNumberConflict == "" {
		t.Fatalf("stale candidate was not rejected and cleared: device=%+v profile=%+v", device, s.esimProfiles[0])
	}

	s.esimProfiles[0].PhoneNumber = "+31123"
	device, err = s.Heartbeat(model.TerminalHeartbeatRequest{DeviceID: "esp32-test", ICCID: "profile-a", DetectedPhoneNumber: "+31123"})
	if err != nil {
		t.Fatal(err)
	}
	if device.PhoneNumber != "+31123" || s.esimProfiles[0].PhoneNumberSource != "verified" || s.esimProfiles[0].PhoneNumberConflict != "" {
		t.Fatalf("matching candidate was not verified: device=%+v profile=%+v", device, s.esimProfiles[0])
	}
}

func TestDetectedPhoneAutoPromotesAfterStableObservations(t *testing.T) {
	s := &Store{
		devices:      []model.Device{{ID: "dev-1", DeviceID: "esp32-test", ICCID: "profile-a"}},
		esimProfiles: []model.EsimProfile{{ID: "a", DeviceID: "dev-1", ICCID: "profile-a", Available: true}},
	}
	device := s.devices[0]
	start := time.Date(2026, time.August, 28, 12, 0, 0, 0, time.UTC)

	s.updateDetectedProfilePhoneAtLocked(device, "+19447927461388", start)
	s.updateDetectedProfilePhoneAtLocked(device, "+19447927461388", start.Add(15*time.Second))
	if profile := s.esimProfiles[0]; profile.PhoneNumber != "" || profile.DetectedPhoneCount != 2 {
		t.Fatalf("candidate promoted too early: %+v", profile)
	}
	s.updateDetectedProfilePhoneAtLocked(device, "+19447927461388", start.Add(31*time.Second))
	profile := s.esimProfiles[0]
	if profile.PhoneNumber != "+19447927461388" || profile.PhoneNumberSource != "cnum_stable" || profile.DetectedPhoneCount != 3 {
		t.Fatalf("stable candidate was not promoted: %+v", profile)
	}
}

func TestDetectedPhoneChangeRestartsStabilityWindow(t *testing.T) {
	s := &Store{
		devices:      []model.Device{{ID: "dev-1", DeviceID: "esp32-test", ICCID: "profile-a"}},
		esimProfiles: []model.EsimProfile{{ID: "a", DeviceID: "dev-1", ICCID: "profile-a", Available: true}},
	}
	device := s.devices[0]
	start := time.Date(2026, time.August, 28, 12, 0, 0, 0, time.UTC)
	s.updateDetectedProfilePhoneAtLocked(device, "+old", start)
	s.updateDetectedProfilePhoneAtLocked(device, "+new", start.Add(31*time.Second))
	profile := s.esimProfiles[0]
	if profile.PhoneNumber != "" || profile.DetectedPhoneNumber != "+new" || profile.DetectedPhoneCount != 1 || !profile.DetectedPhoneFirstSeenAt.Equal(start.Add(31*time.Second)) {
		t.Fatalf("changed candidate did not restart window: %+v", profile)
	}
}

func TestHeartbeatKeepsIdentityFieldsWhenNotYetReported(t *testing.T) {
	s := &Store{devices: []model.Device{{ID: "dev-1", DeviceID: "esp32-test", ICCID: "same-iccid", Operator: "known-operator", PhoneNumber: "known-number"}}}
	device, err := s.Heartbeat(model.TerminalHeartbeatRequest{DeviceID: "esp32-test", ICCID: "same-iccid"})
	if err != nil {
		t.Fatalf("Heartbeat() error = %v", err)
	}
	if device.Operator != "known-operator" || device.PhoneNumber != "known-number" {
		t.Fatalf("identity was not preserved: operator=%q phone=%q", device.Operator, device.PhoneNumber)
	}

	device, err = s.Heartbeat(model.TerminalHeartbeatRequest{DeviceID: "esp32-test", ICCID: "same-iccid", Operator: "new-operator", PhoneNumber: "new-number"})
	if err != nil {
		t.Fatalf("Heartbeat() error = %v", err)
	}
	if device.Operator != "new-operator" || device.PhoneNumber != "new-number" {
		t.Fatalf("identity was not updated: operator=%q phone=%q", device.Operator, device.PhoneNumber)
	}
}

func TestSwitchToInvalidEsimClearsPreviousPhoneAndRejectsStaleCache(t *testing.T) {
	s := newEsimTaskTestStore(t)
	s.devices = []model.Device{{
		ID:          "dev-1",
		DeviceID:    "esp32-test",
		ICCID:       "8901000000000000001",
		IMSI:        "204080590246885",
		Operator:    "OldCarrier",
		PhoneNumber: "+1931682018604",
	}}
	s.esimProfiles = []model.EsimProfile{
		{
			ID:                  "profile-valid",
			DeviceID:            "dev-1",
			ICCID:               "8901000000000000001",
			State:               "enabled",
			Available:           true,
			DetectedPhoneNumber: "+1931682018604",
			PhoneNumberSource:   "cnum_candidate",
		},
		{
			ID:        "profile-invalid",
			DeviceID:  "dev-1",
			ICCID:     "8901000000000000002",
			State:     "disabled",
			Available: true,
		},
	}

	// Step 1: eUICC ListProfiles now reports profile-invalid enabled and profile-valid disabled.
	_, err := s.ReplaceTerminalEsimProfiles(model.TerminalEsimProfilesRequest{
		DeviceID: "esp32-test",
		Profiles: []model.TerminalEsimProfileInput{
			{ICCID: "8901000000000000001", State: "disabled"},
			{ICCID: "8901000000000000002", State: "enabled"},
		},
	})
	if err != nil {
		t.Fatalf("ReplaceTerminalEsimProfiles() error = %v", err)
	}
	if s.devices[0].ICCID != "8901000000000000002" || s.devices[0].PhoneNumber != "" || s.devices[0].Operator != "" || s.devices[0].IMSI != "" {
		t.Fatalf("ReplaceTerminalEsimProfiles did not clear old device SIM identity: %+v", s.devices[0])
	}
	if s.esimProfiles[0].State != "disabled" || s.esimProfiles[1].State != "enabled" {
		t.Fatalf("profile states not preserved after switch: %+v", s.esimProfiles)
	}

	// Step 2: Modem heartbeat still carries stale CNUM from previous profile-valid (even though it was only DetectedPhoneNumber).
	dev, err := s.Heartbeat(model.TerminalHeartbeatRequest{
		DeviceID:            "esp32-test",
		ICCID:               "8901000000000000002",
		DetectedPhoneNumber: "+1931682018604",
	})
	if err != nil {
		t.Fatalf("Heartbeat() error = %v", err)
	}
	invalidProfile := s.esimProfiles[1]
	if dev.PhoneNumber != "" || invalidProfile.PhoneNumber != "" || invalidProfile.DetectedPhoneNumber != "" {
		t.Fatalf("invalid eSIM inherited previous profile phone: device=%+v profile=%+v", dev, invalidProfile)
	}
	if invalidProfile.PhoneNumberSource != "stale_modem_cache" || invalidProfile.PhoneNumberConflict == "" {
		t.Fatalf("expected stale_modem_cache conflict on invalid profile, got %+v", invalidProfile)
	}
}
