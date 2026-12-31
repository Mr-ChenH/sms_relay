package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"sms-forwarding/server/api/internal/model"
)

const (
	currentSchemaVersion = 2

	maxRetainedSMS           = 10000
	maxRetainedLogs          = 3000
	maxRetainedAudit         = 3000
	maxRetainedCommands      = 1500
	maxRetainedEsimTasks     = 300
	maxRetainedKeepaliveRuns = 300
	maxRetainedCallRecords   = 300

	heartbeatDBSyncInterval = 2 * time.Minute
	keepaliveOverallTimeout = 10 * time.Minute
)

var (
	ErrNotFound   = errors.New("not found")
	ErrValidation = errors.New("validation error")
	ErrConflict   = errors.New("conflict")
)

func wrapStoreErr(sentinel error, msg string) error {
	return fmt.Errorf("%w: %s", sentinel, msg)
}

const normalizedSchemaSQL = `
CREATE TABLE IF NOT EXISTS store_meta (
	key TEXT PRIMARY KEY,
	int_value INTEGER NOT NULL DEFAULT 0,
	text_value TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS devices (
	id TEXT PRIMARY KEY,
	device_id TEXT NOT NULL UNIQUE,
	status TEXT NOT NULL,
	updated_unix INTEGER NOT NULL,
	payload TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS sms_messages (
	id TEXT PRIMARY KEY,
	device_id TEXT NOT NULL,
	terminal_message_id TEXT NOT NULL,
	sender TEXT NOT NULL,
	recipient TEXT NOT NULL,
	body TEXT NOT NULL,
	tag TEXT NOT NULL,
	delivery_status TEXT NOT NULL,
	ts_unix INTEGER NOT NULL,
	payload TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_sms_ts ON sms_messages(ts_unix DESC);
CREATE INDEX IF NOT EXISTS idx_sms_dev_ts ON sms_messages(device_id, ts_unix DESC);
CREATE INDEX IF NOT EXISTS idx_sms_dedup ON sms_messages(device_id, terminal_message_id);

CREATE TABLE IF NOT EXISTS sms_deliveries (
	sms_id TEXT NOT NULL,
	target_id TEXT NOT NULL,
	status TEXT NOT NULL,
	attempts INTEGER NOT NULL DEFAULT 0,
	last_error TEXT NOT NULL DEFAULT '',
	updated_unix INTEGER NOT NULL,
	PRIMARY KEY (sms_id, target_id)
);
CREATE INDEX IF NOT EXISTS idx_sms_deliveries_status ON sms_deliveries(status, updated_unix);

CREATE TABLE IF NOT EXISTS apprise_services (
	id TEXT PRIMARY KEY,
	updated_unix INTEGER NOT NULL,
	payload TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS apprise_targets (
	id TEXT PRIMARY KEY,
	service_id TEXT NOT NULL,
	payload TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS routing_rules (
	id TEXT PRIMARY KEY,
	payload TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS esim_profiles (
	id TEXT PRIMARY KEY,
	device_id TEXT NOT NULL,
	iccid TEXT NOT NULL,
	payload TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_esim_profiles_dev ON esim_profiles(device_id);

CREATE TABLE IF NOT EXISTS esim_tasks (
	id TEXT PRIMARY KEY,
	device_id TEXT NOT NULL,
	created_unix INTEGER NOT NULL,
	payload TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_esim_tasks_created ON esim_tasks(created_unix DESC);

CREATE TABLE IF NOT EXISTS esim_subscriptions (
	id TEXT PRIMARY KEY,
	device_id TEXT NOT NULL,
	profile_id TEXT NOT NULL,
	payload TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS keepalive_runs (
	id TEXT PRIMARY KEY,
	subscription_id TEXT NOT NULL,
	device_id TEXT NOT NULL,
	created_unix INTEGER NOT NULL,
	payload TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS vowifi_configs (
	device_id TEXT PRIMARY KEY,
	payload TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS call_records (
	id TEXT PRIMARY KEY,
	device_id TEXT NOT NULL,
	started_unix INTEGER NOT NULL,
	payload TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_calls_started ON call_records(started_unix DESC);

CREATE TABLE IF NOT EXISTS device_logs (
	id TEXT PRIMARY KEY,
	device_id TEXT NOT NULL,
	level TEXT NOT NULL,
	created_unix INTEGER NOT NULL,
	payload TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_logs_created ON device_logs(created_unix DESC);
CREATE INDEX IF NOT EXISTS idx_logs_dev_created ON device_logs(device_id, created_unix DESC);

CREATE TABLE IF NOT EXISTS audit_logs (
	id TEXT PRIMARY KEY,
	created_unix INTEGER NOT NULL,
	payload TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_audit_created ON audit_logs(created_unix DESC);

CREATE TABLE IF NOT EXISTS device_commands (
	id TEXT PRIMARY KEY,
	device_id TEXT NOT NULL,
	status TEXT NOT NULL,
	created_unix INTEGER NOT NULL,
	payload TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_cmds_dev_created ON device_commands(device_id, created_unix DESC);
`

func configureSQLitePragmas(ctx context.Context, db *sql.DB, path string) error {
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	pragmas := []string{
		`PRAGMA busy_timeout = 5000`,
		`PRAGMA journal_mode = WAL`,
		`PRAGMA synchronous = NORMAL`,
		`PRAGMA temp_store = MEMORY`,
	}
	for _, p := range pragmas {
		if _, err := db.ExecContext(ctx, p); err != nil {
			return err
		}
	}
	_ = os.Chmod(path, 0600)
	_ = os.Chmod(filepath.Dir(path), 0700)
	return nil
}

func (s *Store) initRelationalSQLite(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, normalizedSchemaSQL); err != nil {
		return err
	}

	var version int
	err := s.db.QueryRowContext(ctx, `SELECT int_value FROM store_meta WHERE key = 'schema_version'`).Scan(&version)
	if errors.Is(err, sql.ErrNoRows) {
		return s.migrateOrBootstrapLocked(ctx)
	}
	if err != nil {
		return err
	}

	if err := s.loadFromRelationalTables(ctx); err != nil {
		return err
	}
	s.normalizeLoadedState()
	return nil
}

func (s *Store) migrateOrBootstrapLocked(ctx context.Context) error {
	var legacyExists int
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM sqlite_master WHERE type='table' AND name='app_state'`).Scan(&legacyExists)
	if legacyExists > 0 {
		var raw string
		err := s.db.QueryRowContext(ctx, `SELECT data FROM app_state WHERE id = 1`).Scan(&raw)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil && raw != "" {
			var state snapshot
			if err := json.Unmarshal([]byte(raw), &state); err != nil {
				return fmt.Errorf("decode legacy app_state: %w", err)
			}
			s.applySnapshotStruct(state)
			s.normalizeLoadedState()
		}
	}
	if s.nextID < 100 {
		s.nextID = 100
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if err := s.bulkInsertCurrentStateTx(ctx, tx); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO store_meta(key, int_value, text_value) VALUES ('schema_version', ?, '') ON CONFLICT(key) DO UPDATE SET int_value = excluded.int_value`, currentSchemaVersion); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO store_meta(key, int_value, text_value) VALUES ('next_id', ?, '') ON CONFLICT(key) DO UPDATE SET int_value = excluded.int_value`, s.nextID); err != nil {
		return err
	}
	if legacyExists > 0 {
		_, _ = tx.ExecContext(ctx, `DROP TABLE IF EXISTS app_state_migrated_backup`)
		if _, err := tx.ExecContext(ctx, `ALTER TABLE app_state RENAME TO app_state_migrated_backup`); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) applySnapshotStruct(state snapshot) {
	s.devices = state.Devices
	s.sms = state.SMS
	s.appriseServices = state.AppriseServices
	s.appriseTargets = state.AppriseTargets
	s.rules = state.Rules
	s.esimProfiles = state.EsimProfiles
	s.esimTasks = state.EsimTasks
	s.esimSubscriptions = state.EsimSubscriptions
	s.keepaliveRuns = state.KeepaliveRuns
	s.vowifiConfigs = state.VoWiFiConfigs
	s.callRecords = state.CallRecords
	s.logs = state.Logs
	s.audit = state.Audit
	s.commands = state.Commands
	s.nextID = state.NextID
}

func (s *Store) bulkInsertCurrentStateTx(ctx context.Context, tx *sql.Tx) error {
	for _, item := range s.devices {
		raw, _ := json.Marshal(item)
		if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO devices(id, device_id, status, updated_unix, payload) VALUES (?, ?, ?, ?, ?)`, item.ID, item.DeviceID, item.Status, item.LastSeenAt.UnixNano(), string(raw)); err != nil {
			return err
		}
	}
	for _, item := range s.sms {
		raw, _ := json.Marshal(item)
		if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO sms_messages(id, device_id, terminal_message_id, sender, recipient, body, tag, delivery_status, ts_unix, payload) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			item.ID, item.DeviceID, item.TerminalMessageID, item.Sender, item.Recipient, item.Body, item.Tag, item.DeliveryStatus, item.Timestamp.UnixNano(), string(raw)); err != nil {
			return err
		}
	}
	for _, task := range s.smsDeliveries {
		if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO sms_deliveries(sms_id, target_id, status, attempts, last_error, updated_unix) VALUES (?, ?, ?, ?, ?, ?)`,
			task.SMSID, task.TargetID, task.Status, task.Attempts, task.LastError, task.UpdatedAt.UnixNano()); err != nil {
			return err
		}
	}
	for _, item := range s.appriseServices {
		raw, _ := json.Marshal(item)
		if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO apprise_services(id, updated_unix, payload) VALUES (?, ?, ?)`, item.ID, item.UpdatedAt.UnixNano(), string(raw)); err != nil {
			return err
		}
	}
	for _, item := range s.appriseTargets {
		raw, _ := json.Marshal(item)
		if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO apprise_targets(id, service_id, payload) VALUES (?, ?, ?)`, item.ID, item.ServiceID, string(raw)); err != nil {
			return err
		}
	}
	for _, item := range s.rules {
		raw, _ := json.Marshal(item)
		if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO routing_rules(id, payload) VALUES (?, ?)`, item.ID, string(raw)); err != nil {
			return err
		}
	}
	for _, item := range s.esimProfiles {
		raw, _ := json.Marshal(item)
		if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO esim_profiles(id, device_id, iccid, payload) VALUES (?, ?, ?, ?)`, item.ID, item.DeviceID, item.ICCID, string(raw)); err != nil {
			return err
		}
	}
	for _, item := range s.esimTasks {
		raw, _ := json.Marshal(item)
		if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO esim_tasks(id, device_id, created_unix, payload) VALUES (?, ?, ?, ?)`, item.ID, item.DeviceID, item.CreatedAt.UnixNano(), string(raw)); err != nil {
			return err
		}
	}
	for _, item := range s.esimSubscriptions {
		raw, _ := json.Marshal(item)
		if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO esim_subscriptions(id, device_id, profile_id, payload) VALUES (?, ?, ?, ?)`, item.ID, item.DeviceID, item.ProfileID, string(raw)); err != nil {
			return err
		}
	}
	for _, item := range s.keepaliveRuns {
		raw, _ := json.Marshal(item)
		if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO keepalive_runs(id, subscription_id, device_id, created_unix, payload) VALUES (?, ?, ?, ?, ?)`, item.ID, item.SubscriptionID, item.DeviceID, item.CreatedAt.UnixNano(), string(raw)); err != nil {
			return err
		}
	}
	for _, item := range s.vowifiConfigs {
		raw, _ := json.Marshal(item)
		if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO vowifi_configs(device_id, payload) VALUES (?, ?)`, vowifiConfigDBKey(item), string(raw)); err != nil {
			return err
		}
	}
	for _, item := range s.callRecords {
		raw, _ := json.Marshal(item)
		if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO call_records(id, device_id, started_unix, payload) VALUES (?, ?, ?, ?)`, item.ID, item.DeviceID, item.StartedAt.UnixNano(), string(raw)); err != nil {
			return err
		}
	}
	for _, item := range s.logs {
		raw, _ := json.Marshal(item)
		if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO device_logs(id, device_id, level, created_unix, payload) VALUES (?, ?, ?, ?, ?)`, item.ID, item.DeviceID, item.Level, item.CreatedAt.UnixNano(), string(raw)); err != nil {
			return err
		}
	}
	for _, item := range s.audit {
		raw, _ := json.Marshal(item)
		if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO audit_logs(id, created_unix, payload) VALUES (?, ?, ?)`, item.ID, item.CreatedAt.UnixNano(), string(raw)); err != nil {
			return err
		}
	}
	for _, item := range s.commands {
		raw, _ := json.Marshal(item)
		if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO device_commands(id, device_id, status, created_unix, payload) VALUES (?, ?, ?, ?, ?)`, item.ID, item.DeviceID, item.Status, item.CreatedAt.UnixNano(), string(raw)); err != nil {
			return err
		}
	}
	return nil
}

func scanPayloads[T any](ctx context.Context, db *sql.DB, query string) ([]T, error) {
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []T
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var item T
		if err := json.Unmarshal([]byte(raw), &item); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (s *Store) loadFromRelationalTables(ctx context.Context) error {
	_ = s.db.QueryRowContext(ctx, `SELECT int_value FROM store_meta WHERE key = 'next_id'`).Scan(&s.nextID)
	var mcpRaw string
	if err := s.db.QueryRowContext(ctx, `SELECT text_value FROM store_meta WHERE key = ?`, mcpSettingsMetaKey).Scan(&mcpRaw); err == nil && mcpRaw != "" {
		_ = json.Unmarshal([]byte(mcpRaw), &s.mcpSettings)
	}
	var trRaw string
	if err := s.db.QueryRowContext(ctx, `SELECT text_value FROM store_meta WHERE key = ?`, callTranslationMetaKey).Scan(&trRaw); err == nil && trRaw != "" {
		_ = json.Unmarshal([]byte(trRaw), &s.callTranslation)
	}
	var revokedRaw string
	if err := s.db.QueryRowContext(ctx, `SELECT text_value FROM store_meta WHERE key = 'revoked_admin_sessions'`).Scan(&revokedRaw); err == nil && revokedRaw != "" {
		var loaded map[string]int64
		if json.Unmarshal([]byte(revokedRaw), &loaded) == nil {
			nowUnix := time.Now().Unix()
			s.revokedAdminNonces = make(map[string]int64, len(loaded))
			for nonce, exp := range loaded {
				if nonce != "" && exp > nowUnix {
					s.revokedAdminNonces[nonce] = exp
				}
			}
		}
	}
	var err error
	if s.devices, err = scanPayloads[model.Device](ctx, s.db, `SELECT payload FROM devices ORDER BY id ASC`); err != nil {
		return err
	}
	if s.sms, err = scanPayloads[model.SMSMessage](ctx, s.db, `SELECT payload FROM sms_messages ORDER BY ts_unix DESC, id DESC`); err != nil {
		return err
	}
	if s.smsDeliveries, err = s.loadSMSDeliveries(ctx); err != nil {
		return err
	}
	if s.appriseServices, err = scanPayloads[model.AppriseService](ctx, s.db, `SELECT payload FROM apprise_services ORDER BY id ASC`); err != nil {
		return err
	}
	if s.appriseTargets, err = scanPayloads[model.AppriseTarget](ctx, s.db, `SELECT payload FROM apprise_targets ORDER BY id ASC`); err != nil {
		return err
	}
	if s.rules, err = scanPayloads[model.RoutingRule](ctx, s.db, `SELECT payload FROM routing_rules ORDER BY id ASC`); err != nil {
		return err
	}
	if s.esimProfiles, err = scanPayloads[model.EsimProfile](ctx, s.db, `SELECT payload FROM esim_profiles ORDER BY id ASC`); err != nil {
		return err
	}
	if s.esimTasks, err = scanPayloads[model.EsimTask](ctx, s.db, `SELECT payload FROM esim_tasks ORDER BY created_unix DESC, id DESC`); err != nil {
		return err
	}
	if s.esimSubscriptions, err = scanPayloads[model.EsimSubscription](ctx, s.db, `SELECT payload FROM esim_subscriptions ORDER BY id ASC`); err != nil {
		return err
	}
	if s.keepaliveRuns, err = scanPayloads[model.EsimKeepaliveRun](ctx, s.db, `SELECT payload FROM keepalive_runs ORDER BY created_unix ASC, id ASC`); err != nil {
		return err
	}
	if s.vowifiConfigs, err = scanPayloads[model.VoWiFiConfig](ctx, s.db, `SELECT payload FROM vowifi_configs ORDER BY device_id ASC`); err != nil {
		return err
	}
	if s.callRecords, err = scanPayloads[model.CallRecord](ctx, s.db, `SELECT payload FROM call_records ORDER BY started_unix DESC, id DESC`); err != nil {
		return err
	}
	if s.logs, err = scanPayloads[model.LogEntry](ctx, s.db, `SELECT payload FROM device_logs ORDER BY created_unix DESC, id DESC`); err != nil {
		return err
	}
	if s.audit, err = scanPayloads[model.AuditLog](ctx, s.db, `SELECT payload FROM audit_logs ORDER BY created_unix DESC, id DESC`); err != nil {
		return err
	}
	if s.commands, err = scanPayloads[model.DeviceCommand](ctx, s.db, `SELECT payload FROM device_commands ORDER BY created_unix ASC, id ASC`); err != nil {
		return err
	}
	return nil
}

// Targeted per-entity SQLite helpers (no-op when s.db == nil in in-memory unit tests).

func (s *Store) dbSaveNextIDLocked() {
	if s.db == nil {
		return
	}
	_, _ = s.db.Exec(`INSERT INTO store_meta(key, int_value, text_value) VALUES ('next_id', ?, '') ON CONFLICT(key) DO UPDATE SET int_value = excluded.int_value`, s.nextID)
}

func (s *Store) dbSaveRevokedAdminNoncesLocked() {
	if s.db == nil {
		return
	}
	raw, err := json.Marshal(s.revokedAdminNonces)
	if err != nil {
		return
	}
	_, _ = s.db.Exec(`INSERT INTO store_meta(key, int_value, text_value) VALUES ('revoked_admin_sessions', 0, ?) ON CONFLICT(key) DO UPDATE SET text_value = excluded.text_value`, string(raw))
}

func (s *Store) dbUpsertDeviceLocked(item model.Device) {
	if s.db == nil {
		return
	}
	raw, err := json.Marshal(item)
	if err != nil {
		return
	}
	_, _ = s.db.Exec(`INSERT INTO devices(id, device_id, status, updated_unix, payload) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET device_id=excluded.device_id, status=excluded.status, updated_unix=excluded.updated_unix, payload=excluded.payload`,
		item.ID, item.DeviceID, item.Status, item.LastSeenAt.UnixNano(), string(raw))
	if s.lastDeviceDBSync == nil {
		s.lastDeviceDBSync = make(map[string]time.Time)
	}
	s.lastDeviceDBSync[item.ID] = time.Now()
	if s.dirtyDevices != nil {
		delete(s.dirtyDevices, item.ID)
	}
}

func (s *Store) dbDeleteDeviceCascadeLocked(devID string) {
	if s.db == nil {
		return
	}
	_, _ = s.db.Exec(`DELETE FROM devices WHERE id = ?`, devID)
	_, _ = s.db.Exec(`DELETE FROM esim_profiles WHERE device_id = ?`, devID)
	_, _ = s.db.Exec(`DELETE FROM esim_subscriptions WHERE device_id = ?`, devID)
	_, _ = s.db.Exec(`DELETE FROM vowifi_configs WHERE device_id = ? OR device_id LIKE ?`, devID, devID+"::%")
	_, _ = s.db.Exec(`DELETE FROM device_commands WHERE device_id = ?`, devID)
	_, _ = s.db.Exec(`DELETE FROM esim_tasks WHERE device_id = ?`, devID)
	_, _ = s.db.Exec(`DELETE FROM keepalive_runs WHERE device_id = ?`, devID)
	_, _ = s.db.Exec(`DELETE FROM device_logs WHERE device_id = ?`, devID)
}

func (s *Store) loadSMSDeliveries(ctx context.Context) ([]model.SMSDeliveryTask, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT sms_id, target_id, status, attempts, last_error, updated_unix FROM sms_deliveries ORDER BY updated_unix ASC, sms_id ASC, target_id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.SMSDeliveryTask
	for rows.Next() {
		var item model.SMSDeliveryTask
		var updatedUnix int64
		if err := rows.Scan(&item.SMSID, &item.TargetID, &item.Status, &item.Attempts, &item.LastError, &updatedUnix); err != nil {
			return nil, err
		}
		if updatedUnix > 0 {
			item.UpdatedAt = time.Unix(0, updatedUnix)
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (s *Store) dbInsertSMSWithDeliveriesLocked(item model.SMSMessage, deliveries []model.SMSDeliveryTask, nextID int) error {
	if s.db == nil {
		return nil
	}
	raw, err := json.Marshal(item)
	if err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec(`INSERT INTO sms_messages(id, device_id, terminal_message_id, sender, recipient, body, tag, delivery_status, ts_unix, payload)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		item.ID, item.DeviceID, item.TerminalMessageID, item.Sender, item.Recipient, item.Body, item.Tag, item.DeliveryStatus, item.Timestamp.UnixNano(), string(raw)); err != nil {
		return err
	}
	for _, task := range deliveries {
		if _, err := tx.Exec(`INSERT OR REPLACE INTO sms_deliveries(sms_id, target_id, status, attempts, last_error, updated_unix)
			VALUES (?, ?, ?, ?, ?, ?)`,
			task.SMSID, task.TargetID, task.Status, task.Attempts, task.LastError, task.UpdatedAt.UnixNano()); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`INSERT INTO store_meta(key, int_value, text_value) VALUES ('next_id', ?, '') ON CONFLICT(key) DO UPDATE SET int_value = excluded.int_value`, nextID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) dbUpsertSMSDeliveryLocked(task model.SMSDeliveryTask) error {
	if s.db == nil {
		return nil
	}
	_, err := s.db.Exec(`INSERT INTO sms_deliveries(sms_id, target_id, status, attempts, last_error, updated_unix)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(sms_id, target_id) DO UPDATE SET status=excluded.status, attempts=excluded.attempts, last_error=excluded.last_error, updated_unix=excluded.updated_unix`,
		task.SMSID, task.TargetID, task.Status, task.Attempts, task.LastError, task.UpdatedAt.UnixNano())
	return err
}

func (s *Store) dbUpsertSMSLocked(item model.SMSMessage) error {
	if s.db == nil {
		return nil
	}
	raw, err := json.Marshal(item)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT INTO sms_messages(id, device_id, terminal_message_id, sender, recipient, body, tag, delivery_status, ts_unix, payload)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET recipient=excluded.recipient, delivery_status=excluded.delivery_status, payload=excluded.payload`,
		item.ID, item.DeviceID, item.TerminalMessageID, item.Sender, item.Recipient, item.Body, item.Tag, item.DeliveryStatus, item.Timestamp.UnixNano(), string(raw))
	return err
}

func (s *Store) dbDeleteSMSLocked(id string) {
	if s.db == nil {
		return
	}
	_, _ = s.db.Exec(`DELETE FROM sms_deliveries WHERE sms_id = ?`, id)
	_, _ = s.db.Exec(`DELETE FROM sms_messages WHERE id = ?`, id)
}

func (s *Store) dbUpsertAppriseServiceLocked(item model.AppriseService) {
	if s.db == nil {
		return
	}
	raw, err := json.Marshal(item)
	if err != nil {
		return
	}
	_, _ = s.db.Exec(`INSERT INTO apprise_services(id, updated_unix, payload) VALUES (?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET updated_unix=excluded.updated_unix, payload=excluded.payload`,
		item.ID, item.UpdatedAt.UnixNano(), string(raw))
}

func (s *Store) dbDeleteAppriseServiceLocked(id string) {
	if s.db == nil {
		return
	}
	_, _ = s.db.Exec(`DELETE FROM apprise_services WHERE id = ?`, id)
}

func (s *Store) dbUpsertAppriseTargetLocked(item model.AppriseTarget) {
	if s.db == nil {
		return
	}
	raw, err := json.Marshal(item)
	if err != nil {
		return
	}
	_, _ = s.db.Exec(`INSERT INTO apprise_targets(id, service_id, payload) VALUES (?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET service_id=excluded.service_id, payload=excluded.payload`,
		item.ID, item.ServiceID, string(raw))
}

func (s *Store) dbDeleteAppriseTargetLocked(id string) {
	if s.db == nil {
		return
	}
	_, _ = s.db.Exec(`DELETE FROM apprise_targets WHERE id = ?`, id)
}

func (s *Store) dbUpsertRuleLocked(item model.RoutingRule) {
	if s.db == nil {
		return
	}
	raw, err := json.Marshal(item)
	if err != nil {
		return
	}
	_, _ = s.db.Exec(`INSERT INTO routing_rules(id, payload) VALUES (?, ?)
		ON CONFLICT(id) DO UPDATE SET payload=excluded.payload`, item.ID, string(raw))
}

func (s *Store) dbDeleteRuleLocked(id string) {
	if s.db == nil {
		return
	}
	_, _ = s.db.Exec(`DELETE FROM routing_rules WHERE id = ?`, id)
}

func (s *Store) dbUpsertEsimProfileLocked(item model.EsimProfile) {
	if s.db == nil {
		return
	}
	raw, err := json.Marshal(item)
	if err != nil {
		return
	}
	_, _ = s.db.Exec(`INSERT INTO esim_profiles(id, device_id, iccid, payload) VALUES (?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET device_id=excluded.device_id, iccid=excluded.iccid, payload=excluded.payload`,
		item.ID, item.DeviceID, item.ICCID, string(raw))
}

func (s *Store) dbDeleteEsimProfileWithAuditLocked(profileID string, subIDs []string, audit model.AuditLog, nextID int, pruneAuditIDs []string) error {
	if s.db == nil {
		return nil
	}
	auditRaw, err := json.Marshal(audit)
	if err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec(`DELETE FROM esim_profiles WHERE id = ?`, profileID); err != nil {
		return err
	}
	for _, subID := range subIDs {
		if _, err := tx.Exec(`DELETE FROM esim_subscriptions WHERE id = ?`, subID); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`INSERT INTO audit_logs(id, created_unix, payload) VALUES (?, ?, ?)`,
		audit.ID, audit.CreatedAt.UnixNano(), string(auditRaw)); err != nil {
		return err
	}
	for _, oldID := range pruneAuditIDs {
		if _, err := tx.Exec(`DELETE FROM audit_logs WHERE id = ?`, oldID); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`INSERT INTO store_meta(key, int_value, text_value) VALUES ('next_id', ?, '') ON CONFLICT(key) DO UPDATE SET int_value = excluded.int_value`, nextID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) dbUpsertEsimTaskLocked(item model.EsimTask) {
	if s.db == nil {
		return
	}
	raw, err := json.Marshal(item)
	if err != nil {
		return
	}
	_, _ = s.db.Exec(`INSERT INTO esim_tasks(id, device_id, created_unix, payload) VALUES (?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET payload=excluded.payload`,
		item.ID, item.DeviceID, item.CreatedAt.UnixNano(), string(raw))
}

func (s *Store) dbUpsertSubscriptionLocked(item model.EsimSubscription) {
	if s.db == nil {
		return
	}
	raw, err := json.Marshal(item)
	if err != nil {
		return
	}
	_, _ = s.db.Exec(`INSERT INTO esim_subscriptions(id, device_id, profile_id, payload) VALUES (?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET device_id=excluded.device_id, profile_id=excluded.profile_id, payload=excluded.payload`,
		item.ID, item.DeviceID, item.ProfileID, string(raw))
}

func (s *Store) dbDeleteSubscriptionLocked(id string) {
	if s.db == nil {
		return
	}
	_, _ = s.db.Exec(`DELETE FROM esim_subscriptions WHERE id = ?`, id)
}

func (s *Store) dbUpsertKeepaliveRunLocked(item model.EsimKeepaliveRun) {
	if s.db == nil {
		return
	}
	raw, err := json.Marshal(item)
	if err != nil {
		return
	}
	_, _ = s.db.Exec(`INSERT INTO keepalive_runs(id, subscription_id, device_id, created_unix, payload) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET payload=excluded.payload`,
		item.ID, item.SubscriptionID, item.DeviceID, item.CreatedAt.UnixNano(), string(raw))
}

func vowifiConfigDBKey(item model.VoWiFiConfig) string {
	norm := normalizeICCID(item.ICCID)
	if norm == "" {
		return item.DeviceID
	}
	return item.DeviceID + "::" + norm
}

func (s *Store) dbUpsertVoWiFiConfigLocked(item model.VoWiFiConfig) {
	if s.db == nil {
		return
	}
	raw, err := json.Marshal(item)
	if err != nil {
		return
	}
	_, _ = s.db.Exec(`INSERT INTO vowifi_configs(device_id, payload) VALUES (?, ?)
		ON CONFLICT(device_id) DO UPDATE SET payload=excluded.payload`,
		vowifiConfigDBKey(item), string(raw))
}

func (s *Store) dbDeleteVoWiFiConfigKeyLocked(key string) {
	if s.db == nil || key == "" {
		return
	}
	_, _ = s.db.Exec(`DELETE FROM vowifi_configs WHERE device_id = ?`, key)
}

func (s *Store) dbUpsertCallRecordLocked(item model.CallRecord) {
	if s.db == nil {
		return
	}
	raw, err := json.Marshal(item)
	if err != nil {
		return
	}
	_, _ = s.db.Exec(`INSERT INTO call_records(id, device_id, started_unix, payload) VALUES (?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET payload=excluded.payload`,
		item.ID, item.DeviceID, item.StartedAt.UnixNano(), string(raw))
}

func (s *Store) dbDeleteCallRecordLocked(id string) {
	if s.db == nil {
		return
	}
	_, _ = s.db.Exec(`DELETE FROM call_records WHERE id = ?`, id)
}

func (s *Store) dbInsertLogLocked(item model.LogEntry) {
	if s.db == nil {
		return
	}
	raw, err := json.Marshal(item)
	if err != nil {
		return
	}
	_, _ = s.db.Exec(`INSERT OR REPLACE INTO device_logs(id, device_id, level, created_unix, payload) VALUES (?, ?, ?, ?, ?)`,
		item.ID, item.DeviceID, item.Level, item.CreatedAt.UnixNano(), string(raw))
}

func (s *Store) dbUpsertAuditLocked(item model.AuditLog) {
	if s.db == nil {
		return
	}
	raw, err := json.Marshal(item)
	if err != nil {
		return
	}
	_, _ = s.db.Exec(`INSERT INTO audit_logs(id, created_unix, payload) VALUES (?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET payload=excluded.payload`,
		item.ID, item.CreatedAt.UnixNano(), string(raw))
}

func (s *Store) dbUpsertCommandLocked(item model.DeviceCommand) {
	if s.db == nil {
		return
	}
	raw, err := json.Marshal(item)
	if err != nil {
		return
	}
	_, _ = s.db.Exec(`INSERT INTO device_commands(id, device_id, status, created_unix, payload) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET status=excluded.status, payload=excluded.payload`,
		item.ID, item.DeviceID, item.Status, item.CreatedAt.UnixNano(), string(raw))
}

func (s *Store) dbInsertCommandWithAuditLocked(cmd model.DeviceCommand, audit model.AuditLog, nextID int, pruneCmdIDs, pruneAuditIDs []string) error {
	if s.db == nil {
		return nil
	}
	cmdRaw, err := json.Marshal(cmd)
	if err != nil {
		return err
	}
	auditRaw, err := json.Marshal(audit)
	if err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec(`INSERT INTO device_commands(id, device_id, status, created_unix, payload) VALUES (?, ?, ?, ?, ?)`,
		cmd.ID, cmd.DeviceID, cmd.Status, cmd.CreatedAt.UnixNano(), string(cmdRaw)); err != nil {
		return err
	}
	for _, oldID := range pruneCmdIDs {
		if _, err := tx.Exec(`DELETE FROM device_commands WHERE id = ?`, oldID); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`INSERT INTO audit_logs(id, created_unix, payload) VALUES (?, ?, ?)`,
		audit.ID, audit.CreatedAt.UnixNano(), string(auditRaw)); err != nil {
		return err
	}
	for _, oldID := range pruneAuditIDs {
		if _, err := tx.Exec(`DELETE FROM audit_logs WHERE id = ?`, oldID); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`INSERT INTO store_meta(key, int_value, text_value) VALUES ('next_id', ?, '') ON CONFLICT(key) DO UPDATE SET int_value = excluded.int_value`, nextID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) flushDirtyDevicesLocked() {
	if s.db == nil || len(s.dirtyDevices) == 0 {
		return
	}
	for devID := range s.dirtyDevices {
		if dev, ok := s.findDeviceLocked(devID); ok {
			s.dbUpsertDeviceLocked(dev)
		}
	}
	clear(s.dirtyDevices)
}
