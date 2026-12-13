package store

import (
	"testing"
	"time"

	"sms-forwarding/server/api/internal/model"
)

func TestInitialSubscriptionRunDoesNotBackfillPastStart(t *testing.T) {
	now := time.Date(2026, time.August, 21, 9, 30, 0, 0, time.UTC)
	past := time.Date(2026, time.August, 8, 9, 30, 0, 0, time.UTC)
	future := now.Add(48 * time.Hour)

	if got, want := initialSubscriptionRun(past, 180, now), past.Add(180*24*time.Hour); !got.Equal(want) {
		t.Fatalf("past start next run = %s, want %s", got, want)
	}
	if got := initialSubscriptionRun(future, 180, now); !got.Equal(future) {
		t.Fatalf("future start next run = %s, want %s", got, future)
	}
	if got, want := initialSubscriptionRun(now, 30, now), now.Add(30*24*time.Hour); !got.Equal(want) {
		t.Fatalf("current start next run = %s, want %s", got, want)
	}
}

func TestNextSubscriptionRun(t *testing.T) {
	start := time.Date(2026, time.August, 1, 9, 30, 0, 0, time.UTC)
	tests := []struct {
		name string
		now  time.Time
		want time.Time
	}{
		{name: "next interval", now: start, want: start.Add(30 * 24 * time.Hour)},
		{name: "skip expired intervals", now: start.Add(75 * 24 * time.Hour), want: start.Add(90 * 24 * time.Hour)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := nextSubscriptionRun(start, 30, tt.now)
			if !got.Equal(tt.want) {
				t.Fatalf("nextSubscriptionRun() = %s, want %s", got, tt.want)
			}
		})
	}
}

func TestCreateSubscriptionSchedulesPastStartInFuture(t *testing.T) {
	now := time.Now()
	s := &Store{
		devices:        []model.Device{{ID: "dev-1", Name: "terminal"}},
		esimProfiles:   []model.EsimProfile{{ID: "profile-1", DeviceID: "dev-1", ICCID: "8901", Available: true}},
		appriseTargets: []model.AppriseTarget{{ID: "target-1", Enabled: true}},
	}
	start := now.Add(-48 * time.Hour)
	sub, err := s.CreateEsimSubscription(model.CreateEsimSubscriptionRequest{
		ProfileID: "profile-1", Enabled: true, Type: "sms_keepalive", IntervalDays: 30,
		StartAt: start, KeepaliveNumber: "10086", KeepaliveMessage: "CXLL", TargetIDs: []string{"target-1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !sub.NextRunAt.After(now) || !sub.NextRunAt.Equal(start.Add(30*24*time.Hour)) {
		t.Fatalf("NextRunAt = %s, want %s", sub.NextRunAt, start.Add(30*24*time.Hour))
	}
}

func TestKeepaliveRunSwitchesSendsAndRestores(t *testing.T) {
	s := newKeepaliveTestStore("original")
	run, err := s.StartKeepaliveRun(keepaliveTestSubscription())
	if err != nil {
		t.Fatalf("StartKeepaliveRun() error = %v", err)
	}

	s.AdvanceKeepaliveRuns()
	run = s.keepaliveRuns[0]
	assertRunStage(t, s, run, "switching_to_target", "esim_enable_profile")
	completeCommandForTest(s, run.CommandID, "succeeded", "switched")
	s.devices[0].ICCID = "target"

	s.AdvanceKeepaliveRuns()
	s.AdvanceKeepaliveRuns()
	run = s.keepaliveRuns[0]
	assertRunStage(t, s, run, "sending_sms", "send_sms")
	completeCommandForTest(s, run.CommandID, "succeeded", "sms sent")

	s.AdvanceKeepaliveRuns()
	s.AdvanceKeepaliveRuns()
	run = s.keepaliveRuns[0]
	assertRunStage(t, s, run, "restoring_profile", "esim_enable_profile")
	completeCommandForTest(s, run.CommandID, "succeeded", "restored")
	s.devices[0].ICCID = "original"

	completed := s.AdvanceKeepaliveRuns()
	if len(completed) != 1 || completed[0].Stage != "completed" {
		t.Fatalf("completed runs = %#v", completed)
	}
	if len(s.commands) != 3 {
		t.Fatalf("commands = %d, want switch/send/restore", len(s.commands))
	}
}

func TestKeepaliveRunRestoresAfterSMSFailure(t *testing.T) {
	s := newKeepaliveTestStore("target")
	_, err := s.StartKeepaliveRun(keepaliveTestSubscription())
	if err != nil {
		t.Fatalf("StartKeepaliveRun() error = %v", err)
	}
	s.keepaliveRuns[0].OriginalICCID = "original"

	s.AdvanceKeepaliveRuns()
	run := s.keepaliveRuns[0]
	completeCommandForTest(s, run.CommandID, "succeeded", "switched")
	s.AdvanceKeepaliveRuns()
	s.AdvanceKeepaliveRuns()
	run = s.keepaliveRuns[0]
	completeCommandForTest(s, run.CommandID, "failed", "network rejected")

	s.AdvanceKeepaliveRuns()
	s.AdvanceKeepaliveRuns()
	run = s.keepaliveRuns[0]
	if run.Stage != "restoring_profile" || run.Error == "" {
		t.Fatalf("run after SMS failure = %#v", run)
	}
}

func TestDataKeepaliveRunSwitchesPingsAndRestores(t *testing.T) {
	s := newKeepaliveTestStore("original")
	sub := model.EsimSubscription{
		ID:               "sub-data-1",
		ProfileID:        "profile-1",
		DeviceID:         "dev-1",
		ICCID:            "target",
		Type:             "data_keepalive",
		KeepaliveNumber:  "1.1.1.1",
		KeepaliveMessage: "60KB",
		TargetIDs:        []string{"target-1"},
	}
	run, err := s.StartKeepaliveRun(sub)
	if err != nil {
		t.Fatalf("StartKeepaliveRun() error = %v", err)
	}
	if run.KeepaliveType != "data_keepalive" {
		t.Fatalf("KeepaliveType = %q, want data_keepalive", run.KeepaliveType)
	}

	s.AdvanceKeepaliveRuns()
	run = s.keepaliveRuns[0]
	assertRunStage(t, s, run, "switching_to_target", "esim_enable_profile")
	completeCommandForTest(s, run.CommandID, "succeeded", "switched")
	s.devices[0].ICCID = "target"

	s.AdvanceKeepaliveRuns()
	s.AdvanceKeepaliveRuns()
	run = s.keepaliveRuns[0]
	assertRunStage(t, s, run, "sending_sms", "data_keepalive")
	cmd, ok := s.findCommandLocked(run.CommandID)
	if !ok || cmd.Payload["host"] != "1.1.1.1" || cmd.Payload["mode"] != "60KB" {
		t.Fatalf("data_keepalive payload = %#v, want host=1.1.1.1 mode=60KB", cmd.Payload)
	}
	completeCommandForTest(s, run.CommandID, "succeeded", "蜂窝流量 Ping 成功 (target=1.1.1.1, ~61.6 KB)")

	s.AdvanceKeepaliveRuns()
	s.AdvanceKeepaliveRuns()
	run = s.keepaliveRuns[0]
	assertRunStage(t, s, run, "restoring_profile", "esim_enable_profile")
	completeCommandForTest(s, run.CommandID, "succeeded", "restored")
	s.devices[0].ICCID = "original"

	completed := s.AdvanceKeepaliveRuns()
	if len(completed) != 1 || completed[0].Stage != "completed" {
		t.Fatalf("completed runs = %#v", completed)
	}
}

// TestDataKeepaliveBlockedBeforeESIMSwitchWhenDataPingUnsupported reproduces Round-2 P2 #4:
// Modems with DataPing=false (e.g. CLM920) MUST reject data_keepalive at subscription create/update
// AND fail immediately before queueing any esim_enable_profile switch command.
func TestDataKeepaliveBlockedBeforeESIMSwitchWhenDataPingUnsupported(t *testing.T) {
	s := &Store{
		devices: []model.Device{{
			ID:            "dev-clm",
			Name:          "CLM920_NC3-011338",
			HardwareModel: "CLM920_NC3 · /dev/ttyUSB5 USB直连",
			ICCID:         "89440000000000000001",
			Capabilities: &model.ModemCapabilities{
				Driver:        "clm920",
				DataPing:      false,
				DataPingState: model.CapabilityUnsupported,
			},
		}},
		esimProfiles:   []model.EsimProfile{{ID: "profile-target", DeviceID: "dev-clm", ICCID: "89440000000000000002", Available: true}},
		appriseTargets: []model.AppriseTarget{{ID: "target-1", Enabled: true}},
	}

	// 1. Creating data_keepalive subscription must be rejected with ErrValidation
	if _, err := s.CreateEsimSubscription(model.CreateEsimSubscriptionRequest{
		ProfileID: "profile-target", Enabled: true, Type: "data_keepalive", IntervalDays: 165,
		StartAt: time.Now(), KeepaliveNumber: "1.1.1.1", KeepaliveMessage: "60KB", TargetIDs: []string{"target-1"},
	}); err == nil {
		t.Fatalf("expected CreateEsimSubscription(data_keepalive) to fail on unsupported modem")
	}

	// 2. Updating an existing sms_keepalive subscription to data_keepalive must also be rejected
	sub, err := s.CreateEsimSubscription(model.CreateEsimSubscriptionRequest{
		ProfileID: "profile-target", Enabled: true, Type: "sms_keepalive", IntervalDays: 90,
		StartAt: time.Now(), KeepaliveNumber: "+447700900123", KeepaliveMessage: "keepalive", TargetIDs: []string{"target-1"},
	})
	if err != nil {
		t.Fatalf("CreateEsimSubscription(sms_keepalive) unexpected error: %v", err)
	}
	if _, err := s.UpdateEsimSubscription(sub.ID, model.UpdateEsimSubscriptionRequest{
		Enabled: true, Type: "data_keepalive", IntervalDays: 165,
		StartAt: time.Now(), KeepaliveNumber: "1.1.1.1", KeepaliveMessage: "60KB", TargetIDs: []string{"target-1"},
	}); err == nil {
		t.Fatalf("expected UpdateEsimSubscription(data_keepalive) to fail on unsupported modem")
	}

	// 3. StartKeepaliveRun for a pre-existing data_keepalive subscription must fail BEFORE switching eSIM
	legacySub := model.EsimSubscription{
		ID: "sub-legacy-data", ProfileID: "profile-target", DeviceID: "dev-clm",
		ICCID: "89440000000000000002", Type: "data_keepalive",
		KeepaliveNumber: "1.1.1.1", KeepaliveMessage: "60KB", TargetIDs: []string{"target-1"},
	}
	run, err := s.StartKeepaliveRun(legacySub)
	if err != nil {
		t.Fatalf("StartKeepaliveRun unexpected error: %v", err)
	}
	if run.Stage != "failed" || run.Error == "" {
		t.Fatalf("expected StartKeepaliveRun to fail immediately on DataPing=false, got stage=%q err=%q", run.Stage, run.Error)
	}
	completed := s.AdvanceKeepaliveRuns()
	if len(completed) != 1 || completed[0].Stage != "failed" {
		t.Fatalf("expected failed run notification, got %+v", completed)
	}
	if len(s.commands) != 0 {
		t.Fatalf("expected ZERO commands (no esim_enable_profile) queued on DataPing=false, got %+v", s.commands)
	}

	// 4. Even if a pending data_keepalive run existed in DB before capability change, AdvanceKeepaliveRuns must fail pre-switch
	s.keepaliveRuns = append(s.keepaliveRuns, model.EsimKeepaliveRun{
		ID: "keepalive-preexisting", SubscriptionID: "sub-legacy-2", KeepaliveType: "data_keepalive",
		DeviceID: "dev-clm", TargetProfileID: "profile-target", TargetICCID: "89440000000000000002",
		OriginalICCID: "89440000000000000001", Stage: "pending", CreatedAt: time.Now(), UpdatedAt: time.Now(),
	})
	s.AdvanceKeepaliveRuns()
	lastRun := s.keepaliveRuns[len(s.keepaliveRuns)-1]
	if lastRun.Stage != "failed" || len(s.commands) != 0 {
		t.Fatalf("expected pending data_keepalive run to fail pre-switch with 0 commands, got stage=%q cmds=%d", lastRun.Stage, len(s.commands))
	}
}

// TestPauseLegacyDataKeepaliveOnUnsupportedModemAndStaleTargets reproduces Round-3 P2 #1:
// After swapping to a modem that does not support DataPing (or deleting old notification targets),
// the user MUST still be able to pause or delete the existing data_keepalive subscription,
// while re-enabling it on the unsupported modem remains blocked.
func TestPauseLegacyDataKeepaliveOnUnsupportedModemAndStaleTargets(t *testing.T) {
	s := &Store{
		devices: []model.Device{{
			ID:            "dev-clm",
			Name:          "CLM920_NC3-011338",
			Status:        "offline",
			HardwareModel: "CLM920_NC3 · /dev/ttyUSB5 USB直连",
			ICCID:         "89440000000000000001",
			Capabilities: &model.ModemCapabilities{
				Driver:        "clm920",
				DataPing:      false,
				DataPingState: model.CapabilityUnsupported,
			},
		}},
		esimProfiles:   []model.EsimProfile{{ID: "profile-target", DeviceID: "dev-clm", ICCID: "89440000000000000002", Available: true}},
		appriseTargets: []model.AppriseTarget{{ID: "target-unrelated", Enabled: true}},
		esimSubscriptions: []model.EsimSubscription{{
			ID:               "sub-legacy-1",
			ProfileID:        "profile-target",
			ProfileName:      "giffgaff",
			ICCID:            "89440000000000000002",
			DeviceID:         "dev-clm",
			Enabled:          true,
			Type:             "data_keepalive",
			IntervalDays:     165,
			StartAt:          time.Now(),
			KeepaliveNumber:  "1.1.1.1",
			KeepaliveMessage: "60KB",
			TargetIDs:        []string{"deleted-target-id"},
			Status:           "scheduled",
		}},
	}

	// Pausing must succeed without expanding targetIds to unrelated channels
	paused, err := s.UpdateEsimSubscription("sub-legacy-1", model.UpdateEsimSubscriptionRequest{
		Enabled:          false,
		Type:             "data_keepalive",
		IntervalDays:     165,
		StartAt:          time.Now(),
		KeepaliveNumber:  "1.1.1.1",
		KeepaliveMessage: "60KB",
		TargetIDs:        []string{},
	})
	if err != nil {
		t.Fatalf("pausing legacy data_keepalive subscription MUST succeed, got error: %v", err)
	}
	if paused.Enabled || paused.Status != "disabled" || len(paused.TargetIDs) != 0 {
		t.Fatalf("expected paused subscription with empty targetIds, got enabled=%v status=%q targets=%v", paused.Enabled, paused.Status, paused.TargetIDs)
	}

	// Re-enabling data_keepalive on the unsupported modem must still be rejected
	s.appriseTargets = []model.AppriseTarget{{ID: "target-valid", Enabled: true}}
	if _, err := s.UpdateEsimSubscription("sub-legacy-1", model.UpdateEsimSubscriptionRequest{
		Enabled:          true,
		Type:             "data_keepalive",
		IntervalDays:     165,
		StartAt:          time.Now(),
		KeepaliveNumber:  "1.1.1.1",
		KeepaliveMessage: "60KB",
		TargetIDs:        []string{"target-valid"},
	}); err == nil {
		t.Fatalf("re-enabling data_keepalive on unsupported modem MUST be rejected")
	}

	// Deleting legacy subscription must also succeed
	if err := s.DeleteEsimSubscription("sub-legacy-1"); err != nil {
		t.Fatalf("DeleteEsimSubscription failed: %v", err)
	}
}

func newKeepaliveTestStore(iccid string) *Store {
	return &Store{devices: []model.Device{{ID: "dev-1", Name: "terminal", ICCID: iccid}}}
}

func keepaliveTestSubscription() model.EsimSubscription {
	return model.EsimSubscription{ID: "sub-1", ProfileID: "profile-1", DeviceID: "dev-1", ICCID: "target", KeepaliveNumber: "10086", KeepaliveMessage: "CXLL", TargetIDs: []string{"target-1"}}
}

func completeCommandForTest(s *Store, id, status, result string) {
	for i := range s.commands {
		if s.commands[i].ID == id {
			s.commands[i].Status = status
			s.commands[i].Result = result
			return
		}
	}
}

func assertRunStage(t *testing.T, s *Store, run model.EsimKeepaliveRun, stage, commandType string) {
	t.Helper()
	if run.Stage != stage {
		t.Fatalf("stage = %s, want %s", run.Stage, stage)
	}
	if run.CommandID == "" {
		t.Fatal("command ID is empty")
	}
	command, ok := s.findCommandLocked(run.CommandID)
	if !ok || command.Type != commandType {
		t.Fatalf("command = %#v, want type %s", command, commandType)
	}
}
