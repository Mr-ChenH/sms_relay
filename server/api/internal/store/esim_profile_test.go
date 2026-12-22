package store

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"sms-forwarding/server/api/internal/model"
)

func TestReplaceTerminalEsimProfilesMarksMissingAndKeepsSubscription(t *testing.T) {
	s := newEsimTaskTestStore(t)
	s.devices = []model.Device{{ID: "dev-1", DeviceID: "terminal-1", Name: "Terminal 1"}}

	profiles, err := s.ReplaceTerminalEsimProfiles(model.TerminalEsimProfilesRequest{DeviceID: "terminal-1", Profiles: []model.TerminalEsimProfileInput{{ICCID: "8901", State: "enabled"}}})
	if err != nil || len(profiles) != 1 {
		t.Fatalf("initial sync = %+v, %v", profiles, err)
	}
	s.esimSubscriptions = []model.EsimSubscription{{ID: "sub-1", ProfileID: profiles[0].ID, DeviceID: "dev-1", Enabled: true, Status: "scheduled"}}

	if _, err := s.ReplaceTerminalEsimProfiles(model.TerminalEsimProfilesRequest{DeviceID: "terminal-1"}); err != nil {
		t.Fatal(err)
	}
	if len(s.esimProfiles) != 1 || s.esimProfiles[0].Available || s.esimProfiles[0].State != "missing" || s.esimProfiles[0].MissingSince.IsZero() {
		t.Fatalf("profile should be retained as missing: %+v", s.esimProfiles)
	}
	if s.esimSubscriptions[0].Status != "profile_missing" {
		t.Fatalf("subscription should report missing profile: %+v", s.esimSubscriptions[0])
	}
}

func TestReplaceTerminalEsimProfilesMovesProfileAndSubscription(t *testing.T) {
	s := newEsimTaskTestStore(t)
	s.devices = []model.Device{
		{ID: "dev-1", DeviceID: "terminal-1", Name: "Terminal 1"},
		{ID: "dev-2", DeviceID: "terminal-2", Name: "Terminal 2"},
	}
	profiles, err := s.ReplaceTerminalEsimProfiles(model.TerminalEsimProfilesRequest{DeviceID: "terminal-1", Profiles: []model.TerminalEsimProfileInput{{ICCID: "8901", State: "disabled"}}})
	if err != nil {
		t.Fatal(err)
	}
	originalID := profiles[0].ID
	s.esimSubscriptions = []model.EsimSubscription{{ID: "sub-1", ProfileID: originalID, DeviceID: "dev-1", DeviceName: "Terminal 1", Enabled: true, Status: "scheduled"}}

	moved, err := s.ReplaceTerminalEsimProfiles(model.TerminalEsimProfilesRequest{DeviceID: "terminal-2", Profiles: []model.TerminalEsimProfileInput{{ICCID: "8901", State: "enabled"}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(s.esimProfiles) != 1 || moved[0].ID != originalID || moved[0].DeviceID != "dev-2" || !moved[0].Available {
		t.Fatalf("profile was not moved in place: %+v", s.esimProfiles)
	}
	if sub := s.esimSubscriptions[0]; sub.DeviceID != "dev-2" || sub.DeviceName != "Terminal 2" || sub.Status != "scheduled" {
		t.Fatalf("subscription did not follow profile: %+v", sub)
	}
}

func TestReplaceTerminalEsimProfilesUsesHeartbeatICCIDAsActiveState(t *testing.T) {
	s := newEsimTaskTestStore(t)
	s.devices = []model.Device{{ID: "dev-1", DeviceID: "terminal-1", Name: "Terminal 1", ICCID: "8931080000000000001F"}}

	profiles, err := s.ReplaceTerminalEsimProfiles(model.TerminalEsimProfilesRequest{DeviceID: "terminal-1", Profiles: []model.TerminalEsimProfileInput{
		{ICCID: "8931080000000000001", State: "disabled"},
		{ICCID: "89636600000000000002", State: "disabled"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if profiles[0].State != "enabled" || profiles[1].State != "disabled" {
		t.Fatalf("profile states = %q/%q, want enabled/disabled", profiles[0].State, profiles[1].State)
	}
}

func TestDueEsimSubscriptionsSkipsMissingProfile(t *testing.T) {
	s := newEsimTaskTestStore(t)
	s.esimSubscriptions = []model.EsimSubscription{{ID: "sub-1", Enabled: true, Status: "profile_missing", NextRunAt: time.Now().Add(-time.Hour), IntervalDays: 30}}
	if due := s.ClaimDueEsimSubscriptions(time.Now()); len(due) != 0 {
		t.Fatalf("missing profile subscription should not run: %+v", due)
	}
}

func TestUpdateEsimProfileMetadata(t *testing.T) {
	s := newEsimTaskTestStore(t)
	s.esimProfiles = []model.EsimProfile{{ID: "profile-1", ICCID: "8901", Available: true, LastSeenAt: time.Now()}}
	s.esimSubscriptions = []model.EsimSubscription{{ID: "sub-1", ProfileID: "profile-1"}}

	profile, err := s.UpdateEsimProfile("profile-1", model.UpdateEsimProfileRequest{Country: "中国", PhoneNumber: "+8613800138000"})
	if err != nil {
		t.Fatal(err)
	}
	if profile.Country != "中国" || profile.PhoneNumber != "+8613800138000" || s.esimSubscriptions[0].Country != "中国" {
		t.Fatalf("metadata not updated: %+v / %+v", profile, s.esimSubscriptions[0])
	}
}

func TestUpdateInactiveEsimProfileDoesNotCorruptActiveProfilePhone(t *testing.T) {
	s := newEsimTaskTestStore(t)
	s.devices = []model.Device{{
		ID:          "dev-1",
		DeviceID:    "terminal-1",
		Name:        "Terminal 1",
		ICCID:       "8901000000000000001F",
		PhoneNumber: "+447700900001",
	}}
	s.esimProfiles = []model.EsimProfile{
		{
			ID:                  "profile-active",
			DeviceID:            "dev-1",
			ICCID:               "8901000000000000001",
			State:               "enabled",
			Available:           true,
			DetectedPhoneNumber: "+447700900001",
			PhoneNumberSource:   "cnum",
		},
		{
			ID:        "profile-inactive",
			DeviceID:  "dev-1",
			ICCID:     "8901000000000000002",
			State:     "disabled",
			Available: true,
		},
	}

	// Updating the inactive profile must NOT overwrite the active profile's detected phone or device.PhoneNumber.
	updatedInactive, err := s.UpdateEsimProfile("profile-inactive", model.UpdateEsimProfileRequest{
		Country:     "NZ",
		PhoneNumber: "+64220000002",
	})
	if err != nil {
		t.Fatal(err)
	}
	if updatedInactive.PhoneNumber != "+64220000002" {
		t.Fatalf("inactive profile phone not saved: %+v", updatedInactive)
	}
	if s.devices[0].PhoneNumber != "+447700900001" {
		t.Fatalf("device active PhoneNumber was corrupted by inactive profile edit: %q", s.devices[0].PhoneNumber)
	}
	if s.esimProfiles[0].DetectedPhoneNumber != "+447700900001" || s.esimProfiles[0].PhoneNumberConflict != "" {
		t.Fatalf("active profile detected phone corrupted: %+v", s.esimProfiles[0])
	}

	// Updating the active profile SHOULD update device.PhoneNumber.
	if _, err := s.UpdateEsimProfile("profile-active", model.UpdateEsimProfileRequest{
		Country:     "UK",
		PhoneNumber: "+447700900099",
	}); err != nil {
		t.Fatal(err)
	}
	if s.devices[0].PhoneNumber != "+447700900099" {
		t.Fatalf("expected active profile edit to sync device.PhoneNumber, got %q", s.devices[0].PhoneNumber)
	}
}

func TestDeleteEsimProfileRejectsAvailableAndDeletesMissingWithSubscription(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "esim-delete.db")
	st, err := NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	stClosed := false
	defer func() {
		if !stClosed {
			_ = st.Close()
		}
	}()
	if _, err := st.RegisterTerminal(model.TerminalRegisterRequest{DeviceID: "terminal-1", Name: "Terminal 1"}); err != nil {
		t.Fatal(err)
	}
	svc, err := st.CreateAppriseService(model.CreateAppriseServiceRequest{
		Type: "hermes", Name: "Hermes", BaseURL: "http://hermes.local:8644", Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	tgt, err := st.CreateAppriseTarget(model.CreateAppriseTargetRequest{
		ServiceID: svc.ID, Name: "Target 1", Config: map[string]string{"route": "r1"}, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	profiles, err := st.ReplaceTerminalEsimProfiles(model.TerminalEsimProfilesRequest{
		DeviceID: "terminal-1",
		Profiles: []model.TerminalEsimProfileInput{{ICCID: "8901000000000000099", State: "enabled"}},
	})
	if err != nil || len(profiles) != 1 {
		t.Fatalf("ReplaceTerminalEsimProfiles failed: %+v %v", profiles, err)
	}
	profileID := profiles[0].ID

	if _, err := st.CreateEsimSubscription(model.CreateEsimSubscriptionRequest{
		ProfileID:      profileID,
		Enabled:        true,
		Type:           "recharge",
		IntervalDays:   30,
		StartAt:        time.Now(),
		RechargeAmount: "10 GBP",
		TargetIDs:      []string{tgt.ID},
	}); err != nil {
		t.Fatal(err)
	}

	// While profile is still present on card (available=true), ledger deletion must be rejected.
	if err := st.DeleteEsimProfile(profileID); !errors.Is(err, ErrValidation) {
		t.Fatalf("expected ErrValidation when deleting in-card profile, got %v", err)
	}

	// Sync empty profile list -> marks profile missing (available=false).
	if _, err := st.ReplaceTerminalEsimProfiles(model.TerminalEsimProfilesRequest{DeviceID: "terminal-1"}); err != nil {
		t.Fatal(err)
	}

	// Now deleting the missing profile must succeed and also remove its orphan subscription.
	if err := st.DeleteEsimProfile(profileID); err != nil {
		t.Fatalf("DeleteEsimProfile(missing) failed: %v", err)
	}
	if len(st.EsimProfiles()) != 0 {
		t.Fatalf("expected 0 profiles in memory after delete, got %+v", st.EsimProfiles())
	}
	if len(st.EsimSubscriptions()) != 0 {
		t.Fatalf("expected 0 orphan subscriptions in memory after delete, got %+v", st.EsimSubscriptions())
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	stClosed = true

	// Reopen SQLite to confirm persistence across restart.
	st2, err := NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	if len(st2.EsimProfiles()) != 0 || len(st2.EsimSubscriptions()) != 0 {
		t.Fatalf("expected deleted profile & subscription absent after restart, got profiles=%d subs=%d",
			len(st2.EsimProfiles()), len(st2.EsimSubscriptions()))
	}
}
