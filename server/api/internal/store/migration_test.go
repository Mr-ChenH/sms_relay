package store

import (
	"database/sql"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"sms-forwarding/server/api/internal/model"
)

func TestMigrateLegacyAppStateToRelationalTables(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "legacy.db")
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.Exec(`CREATE TABLE app_state (id INTEGER PRIMARY KEY CHECK (id = 1), data TEXT NOT NULL, updated_at TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	legacy := snapshot{
		Devices: []model.Device{{
			ID: "dev-101", DeviceID: "c3-legacy-slot1", Name: "Legacy Slot 1",
			Status: "online", ICCID: "8986000000000000001", LastSeenAt: now,
		}},
		SMS: []model.SMSMessage{{
			ID: "sms-102", DeviceID: "dev-101", DeviceName: "Legacy Slot 1",
			Sender: "+8610086", Body: "您的验证码是 884812", Tag: "验证码",
			DeliveryStatus: "success", Timestamp: now,
		}},
		NextID: 150,
	}
	blob, _ := json.Marshal(legacy)
	if _, err := rawDB.Exec(`INSERT INTO app_state(id, data, updated_at) VALUES (1, ?, ?)`, string(blob), now.Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	_ = rawDB.Close()

	// First open triggers automatic migration from app_state -> relational tables + backup
	st, err := NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatalf("NewSQLiteStore migration failed: %v", err)
	}
	if got := st.Devices(); len(got) != 1 || got[0].DeviceID != "c3-legacy-slot1" {
		t.Fatalf("migrated devices mismatch: %+v", got)
	}
	if sms := st.SMS("", 1, 20); sms.Total != 1 || sms.Items[0].ID != "sms-102" {
		t.Fatalf("migrated SMS mismatch: %+v", sms)
	}

	// Update delivery status and verify persistence across close + reopen
	if _, ok := st.UpdateSMSDeliveryStatus("sms-102", "failed", "推送失败：连接被拒绝"); !ok {
		t.Fatal("expected UpdateSMSDeliveryStatus to find sms-102")
	}
	if dash := st.Dashboard(); dash.DeliveryFailures != 1 {
		t.Fatalf("expected DeliveryFailures=1, got %d", dash.DeliveryFailures)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	st2, err := NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatalf("reopen migrated SQLite store failed: %v", err)
	}
	defer st2.Close()

	var backupCount int
	if err := st2.db.QueryRow(`SELECT COUNT(1) FROM sqlite_master WHERE type='table' AND name='app_state_migrated_backup'`).Scan(&backupCount); err != nil || backupCount != 1 {
		t.Fatalf("expected app_state_migrated_backup table to exist, count=%d err=%v", backupCount, err)
	}
	if failed := st2.SMSFiltered("", "", "failed", 1, 20); failed.Total != 1 || failed.Items[0].DeliverySummary != "推送失败：连接被拒绝" {
		t.Fatalf("persisted failed SMS filter mismatch: %+v", failed)
	}

	// Verify ClearSIMIdentity clears ghost ICCID/Operator/PhoneNumber
	dev, err := st2.Heartbeat(model.TerminalHeartbeatRequest{
		DeviceID:         "c3-legacy-slot1",
		ClearSIMIdentity: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if dev.ICCID != "" || dev.Operator != "" || dev.PhoneNumber != "" {
		t.Fatalf("expected ClearSIMIdentity to clear SIM fields, got %+v", dev)
	}
}
