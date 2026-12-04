package store

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"sms-forwarding/server/api/internal/model"
)

func TestDeleteAppriseTargetCascadesToRulesAndSubscriptions(t *testing.T) {
	st, err := NewSQLiteStore(filepath.Join(t.TempDir(), "cascade.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	dev, err := st.RegisterTerminal(model.TerminalRegisterRequest{DeviceID: "slot-1", Name: "Slot 1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.ReplaceTerminalEsimProfiles(model.TerminalEsimProfilesRequest{
		DeviceID: "slot-1",
		Profiles: []model.TerminalEsimProfileInput{
			{ICCID: "8944000000000000001", ProfileName: "UK SIM", State: "enabled"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	profileID := st.EsimProfiles()[0].ID

	svc, err := st.CreateAppriseService(model.CreateAppriseServiceRequest{
		Type: "hermes", Name: "Hermes", BaseURL: "http://hermes.local:8644", Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	tgt1, err := st.CreateAppriseTarget(model.CreateAppriseTargetRequest{
		ServiceID: svc.ID, Name: "Target 1", Config: map[string]string{"route": "r1"}, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	tgt2, err := st.CreateAppriseTarget(model.CreateAppriseTargetRequest{
		ServiceID: svc.ID, Name: "Target 2", Config: map[string]string{"route": "r2"}, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	rule, err := st.CreateRoutingRule(model.CreateRoutingRuleRequest{
		Name: "Rule 1", Enabled: true, TargetIDs: []string{tgt1.ID, tgt2.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	sub, err := st.CreateEsimSubscription(model.CreateEsimSubscriptionRequest{
		ProfileID: profileID, Enabled: true, Type: "recharge", IntervalDays: 30,
		StartAt: time.Now(), RechargeAmount: "10 GBP", TargetIDs: []string{tgt1.ID, tgt2.ID},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Deleting tgt1 must prune tgt1 from rule and subscription so subsequent edits succeed
	if err := st.DeleteAppriseTarget(tgt1.ID); err != nil {
		t.Fatal(err)
	}
	updatedRule, err := st.UpdateRoutingRule(rule.ID, model.UpdateRoutingRuleRequest{
		Name: "Rule 1 Renamed", Enabled: true, TargetIDs: st.Rules()[0].TargetIDs,
	})
	if err != nil || len(updatedRule.TargetIDs) != 1 || updatedRule.TargetIDs[0] != tgt2.ID {
		t.Fatalf("UpdateRoutingRule after target delete failed: rule=%+v err=%v", updatedRule, err)
	}
	updatedSub, err := st.UpdateEsimSubscription(sub.ID, model.UpdateEsimSubscriptionRequest{
		Enabled: false, Type: "recharge", IntervalDays: 30,
		StartAt: time.Now(), RechargeAmount: "10 GBP", TargetIDs: st.EsimSubscriptions()[0].TargetIDs,
	})
	if err != nil || len(updatedSub.TargetIDs) != 1 || updatedSub.TargetIDs[0] != tgt2.ID || dev.ID == "" {
		t.Fatalf("UpdateEsimSubscription after target delete failed: sub=%+v err=%v", updatedSub, err)
	}
}

func TestSMSFilteredClampsOutOfRangePage(t *testing.T) {
	s := &Store{
		devices: []model.Device{{ID: "dev-1", DeviceID: "slot-1", Name: "Slot 1"}},
	}
	for i := 0; i < 10; i++ {
		_, _, _ = s.StoreTerminalSMS(model.TerminalSMSRequest{
			DeviceID: "slot-1", TerminalMessageID: fmt.Sprintf("m-%d", i),
			Sender: "10086", Body: fmt.Sprintf("msg %d", i), Timestamp: time.Now(),
		})
	}
	// Requesting page 2 when only 10 items exist with pageSize=10 must clamp back to page 1
	res := s.SMSFiltered("", "", "", 2, 10)
	if res.Page != 1 || len(res.Items) != 10 {
		t.Fatalf("expected clamped page=1 with 10 items, got page=%d len=%d", res.Page, len(res.Items))
	}
}

func TestImportBackupRejectsDuplicateDeviceIDWithoutMutatingSQLite(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "atomic.db")
	st, err := NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	bundle := BackupBundle{
		Format:  BackupFormatName,
		Version: BackupFormatVersion,
		Data: BackupData{
			Devices: []model.Device{
				{ID: "dev-1", DeviceID: "dup-slot", Name: "A"},
				{ID: "dev-2", DeviceID: "dup-slot", Name: "B"},
			},
			CallRecords: []model.CallRecord{
				{ID: "call-1", DeviceID: "dev-1", State: "active", StartedAt: time.Now()},
			},
		},
	}
	if _, err := st.ImportBackup(bundle, "full"); err == nil {
		t.Fatal("expected ImportBackup to reject duplicate deviceId")
	}
	// Reopen from disk to prove zero premature SQLite writes leaked
	reopened, err := NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if len(reopened.CallRecords("")) != 0 || len(reopened.Devices()) != 0 {
		t.Fatalf("failed ImportBackup leaked rows into SQLite: calls=%d devices=%d",
			len(reopened.CallRecords("")), len(reopened.Devices()))
	}
}

func TestKeepaliveNotificationRetryCapAndCommandsDescOrder(t *testing.T) {
	s := &Store{
		keepaliveRuns: []model.EsimKeepaliveRun{
			{ID: "run-1", Stage: "failed", Error: "err", UpdatedAt: time.Now()},
		},
	}
	for i := 0; i < maxKeepaliveNotificationAttempts; i++ {
		pending := s.AdvanceKeepaliveRuns()
		if len(pending) != 1 {
			t.Fatalf("attempt %d: expected 1 pending run, got %d", i+1, len(pending))
		}
		s.RecordKeepaliveNotificationAttempt("run-1", false)
	}
	if pending := s.AdvanceKeepaliveRuns(); len(pending) != 0 {
		t.Fatalf("expected 0 pending runs after hitting retry cap, got %d", len(pending))
	}

	s.commands = []model.DeviceCommand{
		{ID: "cmd-1", CreatedAt: time.Now().Add(-2 * time.Minute)},
		{ID: "cmd-2", CreatedAt: time.Now().Add(-1 * time.Minute)},
	}
	cmds := s.Commands()
	if len(cmds) != 2 || cmds[0].ID != "cmd-2" || cmds[1].ID != "cmd-1" {
		t.Fatalf("expected newest-first Commands(), got %+v", cmds)
	}
}

func TestStoreTerminalSMSReturnsErrorAndDoesNotMutateMemoryOnSQLiteFailure(t *testing.T) {
	st, err := NewSQLiteStore(filepath.Join(t.TempDir(), "diskfull.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if _, err := st.RegisterTerminal(model.TerminalRegisterRequest{DeviceID: "slot-1", Name: "Slot 1"}); err != nil {
		t.Fatal(err)
	}
	// Force sms_messages INSERT to fail (simulating disk-full / read-only / corrupted SQLite)
	if _, err := st.db.Exec(`CREATE TRIGGER fail_sms_insert BEFORE INSERT ON sms_messages BEGIN SELECT RAISE(ABORT, 'disk full'); END;`); err != nil {
		t.Fatal(err)
	}

	hookCalled := false
	st.SetSMSStoredHook(func(model.SMSMessage) { hookCalled = true })
	_, inserted, err := st.StoreTerminalSMS(model.TerminalSMSRequest{
		DeviceID: "slot-1", TerminalMessageID: "fail-1", Sender: "10086", Body: "important OTP", Timestamp: time.Now(),
	})
	if err == nil || inserted {
		t.Fatalf("expected SQLite write failure to propagate, got inserted=%v err=%v", inserted, err)
	}
	if hookCalled {
		t.Fatal("onSMSStored hook must not fire when SQLite insert failed")
	}
	if got := st.SMS("", 1, 50).Total; got != 0 {
		t.Fatalf("expected 0 SMS in memory after SQLite insert failure, got %d", got)
	}
}

func TestSMSFilteredWithSenderReturnsFullConversation(t *testing.T) {
	s := &Store{
		devices: []model.Device{{ID: "dev-1", DeviceID: "slot-1", Name: "Slot 1"}},
	}
	for i := 0; i < 15; i++ {
		sender := "OtherSender"
		if i%3 == 0 {
			sender = "10086"
		}
		_, _, _ = s.StoreTerminalSMS(model.TerminalSMSRequest{
			DeviceID: "slot-1", TerminalMessageID: fmt.Sprintf("conv-%d", i),
			Sender: sender, Body: fmt.Sprintf("msg %d", i), Timestamp: time.Now(),
		})
	}
	conv := s.SMSFilteredWithSender("", "dev-1", "", "10086", 1, 200)
	if conv.Total != 5 || len(conv.Items) != 5 {
		t.Fatalf("expected 5 full-conversation items for 10086, got total=%d len=%d", conv.Total, len(conv.Items))
	}
}

func TestRecordSMSDeliveryResultDoesNotMutateMemoryOnSQLiteFailure(t *testing.T) {
	st, err := NewSQLiteStore(filepath.Join(t.TempDir(), "delivery-fail.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if _, err := st.RegisterTerminal(model.TerminalRegisterRequest{DeviceID: "slot-1", Name: "Slot 1"}); err != nil {
		t.Fatal(err)
	}
	svc, err := st.CreateAppriseService(model.CreateAppriseServiceRequest{
		Type: "hermes", Name: "Svc", BaseURL: "http://hermes.local:8644", Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	tgt, err := st.CreateAppriseTarget(model.CreateAppriseTargetRequest{
		ServiceID: svc.ID, Name: "Tgt", Config: map[string]string{"route": "r1"}, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	st.SetSMSStoredHook(func(model.SMSMessage) {})
	msg, inserted, err := st.StoreTerminalSMS(model.TerminalSMSRequest{
		DeviceID: "slot-1", TerminalMessageID: "delivery-fail-1", Sender: "10086", Body: "OTP 112233", Timestamp: time.Now(),
	})
	if err != nil || !inserted {
		t.Fatalf("StoreTerminalSMS failed: inserted=%v err=%v", inserted, err)
	}

	if _, err := st.db.Exec(`CREATE TRIGGER fail_delivery_update BEFORE UPDATE ON sms_deliveries BEGIN SELECT RAISE(ABORT, 'disk full'); END;`); err != nil {
		t.Fatal(err)
	}

	if err := st.RecordSMSDeliveryResult(msg.ID, tgt.ID, "success", ""); err == nil {
		t.Fatal("expected SQLite write failure from RecordSMSDeliveryResult")
	}
	tasks := st.SMSDeliveryTasks(msg.ID)
	if len(tasks) != 1 || tasks[0].Status != "pending" {
		t.Fatalf("in-memory delivery task must stay pending when SQLite update fails, got %+v", tasks)
	}
}

func TestStoreTerminalSMSCreatesPendingDeliveryTasksBeforeHookRegistered(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "prehook.db")
	st, err := NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if _, err := st.RegisterTerminal(model.TerminalRegisterRequest{DeviceID: "slot-1", Name: "Slot 1"}); err != nil {
		t.Fatal(err)
	}
	svc, err := st.CreateAppriseService(model.CreateAppriseServiceRequest{
		Type: "hermes", Name: "Svc", BaseURL: "http://hermes.local:8644", Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	tgt, err := st.CreateAppriseTarget(model.CreateAppriseTargetRequest{
		ServiceID: svc.ID, Name: "Tgt", Config: map[string]string{"route": "r1"}, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Do NOT call st.SetSMSStoredHook: delivery task creation must depend only on persisted config
	msg, inserted, err := st.StoreTerminalSMS(model.TerminalSMSRequest{
		DeviceID: "slot-1", TerminalMessageID: "prehook-1", Sender: "10086", Body: "Early boot OTP", Timestamp: time.Now(),
	})
	if err != nil || !inserted {
		t.Fatalf("StoreTerminalSMS failed: inserted=%v err=%v", inserted, err)
	}
	if msg.DeliveryStatus != "retrying" {
		t.Fatalf("expected deliveryStatus=retrying when matching targets exist, got %q", msg.DeliveryStatus)
	}
	tasks := st.SMSDeliveryTasks(msg.ID)
	if len(tasks) != 1 || tasks[0].TargetID != tgt.ID || tasks[0].Status != "pending" {
		t.Fatalf("expected 1 pending delivery task for %s, got %+v", tgt.ID, tasks)
	}
	pending := st.PendingDeliverySMS()
	if len(pending) != 1 || pending[0].ID != msg.ID {
		t.Fatalf("expected PendingDeliverySMS to include %s, got %+v", msg.ID, pending)
	}
}

func TestSMSListVersionChangesAcrossMutationsAndRestarts(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "sms-version-restart.db")
	st1, err := NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st1.RegisterTerminal(model.TerminalRegisterRequest{DeviceID: "slot-1", Name: "Slot 1"}); err != nil {
		t.Fatal(err)
	}
	v0 := st1.SMSFilteredWithSender("", "dev-1", "", "10086", 1, 200).Version
	msg, _, err := st1.StoreTerminalSMS(model.TerminalSMSRequest{
		DeviceID: "slot-1", TerminalMessageID: "ver-1", Sender: "10086", Body: "hello", Timestamp: time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	v1 := st1.SMSFilteredWithSender("", "", "", "10086", 1, 200).Version
	if v1 == v0 || v1 == "" {
		t.Fatalf("expected SMS version to change after insert: v0=%q v1=%q", v0, v1)
	}
	if _, ok := st1.UpdateSMSDeliveryStatus(msg.ID, "success", "done"); !ok {
		t.Fatal("UpdateSMSDeliveryStatus failed")
	}
	v2 := st1.SMSFilteredWithSender("", "", "", "10086", 1, 200).Version
	if v2 == v1 {
		t.Fatalf("expected SMS version to change after status update: v1=%q v2=%q", v1, v2)
	}
	if err := st1.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopen database (simulating service restart) and delete the SMS so revision count is 1 again:
	// version token MUST still differ from pre-restart v1 because each instance has a distinct epoch ID.
	st2, err := NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()

	if err := st2.DeleteSMS(msg.ID); err != nil {
		t.Fatal(err)
	}
	afterRestartDelete := st2.SMSFilteredWithSender("", "", "", "10086", 1, 200)
	if afterRestartDelete.Total != 0 {
		t.Fatalf("expected 0 SMS after delete, got %d", afterRestartDelete.Total)
	}
	if afterRestartDelete.Version == v1 || afterRestartDelete.Version == v2 || afterRestartDelete.Version == "" {
		t.Fatalf("expected unique version token across restart, got %q (pre-restart v1=%q v2=%q)", afterRestartDelete.Version, v1, v2)
	}
}

func TestRecordBridgePowerCommandDoesNotMutateMemoryOnSQLiteFailure(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "cmd-fail.db")
	st, err := NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if _, err := st.db.Exec(`CREATE TRIGGER fail_cmd_insert BEFORE INSERT ON device_commands BEGIN SELECT RAISE(ABORT, 'disk full'); END;`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RecordBridgePowerCommand("c3-newboard-slot1", "modem_poweron", nil, "succeeded", "powered on"); err == nil {
		t.Fatal("expected SQLite write failure from RecordBridgePowerCommand")
	}
	if cmds := st.Commands(); len(cmds) != 0 {
		t.Fatalf("in-memory commands must stay empty when SQLite insert fails, got %+v", cmds)
	}
	if audits := st.Audit(); len(audits) != 0 {
		t.Fatalf("in-memory audit logs must stay empty when SQLite insert fails, got %+v", audits)
	}
}

func TestRecordBridgePowerCommandRetainsPendingAndPrunesCompletedInSQLiteTx(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "cmd-retention.db")
	st, err := NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}

	baseTime := time.Now().Add(-time.Hour)
	// Seed 1500 commands: earliest is pending, next 1499 are succeeded
	tx, err := st.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	st.commands = make([]model.DeviceCommand, 0, maxRetainedCommands)
	for i := 0; i < maxRetainedCommands; i++ {
		status := "succeeded"
		if i == 0 {
			status = "pending"
		}
		c := model.DeviceCommand{
			ID:        fmt.Sprintf("seed-cmd-%04d", i),
			DeviceID:  "dev-1",
			Type:      "send_sms",
			Status:    status,
			CreatedAt: baseTime.Add(time.Duration(i) * time.Second),
		}
		st.commands = append(st.commands, c)
		raw := fmt.Sprintf(`{"id":"%s","deviceId":"dev-1","type":"send_sms","status":"%s","createdAt":"%s"}`,
			c.ID, c.Status, c.CreatedAt.UTC().Format(time.RFC3339Nano))
		if _, err := tx.Exec(`INSERT INTO device_commands(id, device_id, status, created_unix, payload) VALUES (?, ?, ?, ?, ?)`,
			c.ID, c.DeviceID, c.Status, c.CreatedAt.UnixNano(), raw); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	recorded, err := st.RecordBridgePowerCommand("c3-newboard-slot1", "modem_poweron", nil, "succeeded", "powered on")
	if err != nil {
		t.Fatalf("RecordBridgePowerCommand failed: %v", err)
	}

	// Verify in-memory list retains seed-cmd-0000 (pending), prunes seed-cmd-0001 (oldest completed), and has 1500 entries
	memCmds := st.Commands()
	if len(memCmds) != maxRetainedCommands {
		t.Fatalf("expected %d commands in memory, got %d", maxRetainedCommands, len(memCmds))
	}
	hasPending := false
	hasPruned := false
	hasRecorded := false
	for _, c := range memCmds {
		switch c.ID {
		case "seed-cmd-0000":
			hasPending = true
		case "seed-cmd-0001":
			hasPruned = true
		case recorded.ID:
			hasRecorded = true
		}
	}
	if !hasPending || hasPruned || !hasRecorded {
		t.Fatalf("unexpected memory retention: hasPending=%v hasPruned=%v hasRecorded=%v", hasPending, hasPruned, hasRecorded)
	}

	// Reopen SQLite and verify exact same 1500 rows persisted (seed-cmd-0000 kept, seed-cmd-0001 pruned in same TX!)
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st2, err := NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()

	reloaded := st2.Commands()
	if len(reloaded) != maxRetainedCommands {
		t.Fatalf("expected %d commands in SQLite after restart, got %d", maxRetainedCommands, len(reloaded))
	}
	hasPending = false
	hasPruned = false
	hasRecorded = false
	for _, c := range reloaded {
		switch c.ID {
		case "seed-cmd-0000":
			hasPending = true
		case "seed-cmd-0001":
			hasPruned = true
		case recorded.ID:
			hasRecorded = true
		}
	}
	if !hasPending || hasPruned || !hasRecorded {
		t.Fatalf("unexpected SQLite retention after restart: hasPending=%v hasPruned=%v hasRecorded=%v", hasPending, hasPruned, hasRecorded)
	}
}

func TestRecordBridgePowerCommandNeverPrunesSelfWhenAllExistingUnfinished(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "cmd-all-unfinished.db")
	st, err := NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}

	baseTime := time.Now().Add(-time.Hour)
	tx, err := st.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	st.commands = make([]model.DeviceCommand, 0, maxRetainedCommands)
	for i := 0; i < maxRetainedCommands; i++ {
		status := "pending"
		if i >= maxRetainedCommands/2 {
			status = "claimed"
		}
		c := model.DeviceCommand{
			ID:        fmt.Sprintf("active-cmd-%04d", i),
			DeviceID:  "dev-1",
			Type:      "send_sms",
			Status:    status,
			CreatedAt: baseTime.Add(time.Duration(i) * time.Second),
		}
		st.commands = append(st.commands, c)
		raw := fmt.Sprintf(`{"id":"%s","deviceId":"dev-1","type":"send_sms","status":"%s","createdAt":"%s"}`,
			c.ID, c.Status, c.CreatedAt.UTC().Format(time.RFC3339Nano))
		if _, err := tx.Exec(`INSERT INTO device_commands(id, device_id, status, created_unix, payload) VALUES (?, ?, ?, ?, ?)`,
			c.ID, c.DeviceID, c.Status, c.CreatedAt.UnixNano(), raw); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	recorded, err := st.RecordBridgePowerCommand("c3-newboard-slot1", "modem_poweron", nil, "succeeded", "powered on")
	if err != nil {
		t.Fatalf("RecordBridgePowerCommand failed: %v", err)
	}

	memCmds := st.Commands()
	if len(memCmds) != maxRetainedCommands+1 {
		t.Fatalf("expected %d commands in memory (all unfinished kept + newly recorded), got %d", maxRetainedCommands+1, len(memCmds))
	}
	foundInMem := false
	for _, c := range memCmds {
		if c.ID == recorded.ID {
			foundInMem = true
			break
		}
	}
	if !foundInMem {
		t.Fatalf("newly recorded command %q was pruned from memory", recorded.ID)
	}

	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st2, err := NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()

	reloaded := st2.Commands()
	if len(reloaded) != maxRetainedCommands+1 {
		t.Fatalf("expected %d commands in SQLite after restart, got %d", maxRetainedCommands+1, len(reloaded))
	}
	foundInDB := false
	for _, c := range reloaded {
		if c.ID == recorded.ID {
			foundInDB = true
			break
		}
	}
	if !foundInDB {
		t.Fatalf("newly recorded command %q missing from SQLite after restart", recorded.ID)
	}
}
