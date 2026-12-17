package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"sms-forwarding/server/api/internal/model"
)

const (
	BackupFormatName    = "sms-hub-backup"
	BackupFormatVersion = 1
)

type BackupSummary struct {
	SchemaVersion     int       `json:"schemaVersion"`
	DBSizeBytes       int64     `json:"dbSizeBytes"`
	Devices           int       `json:"devices"`
	SMS               int       `json:"sms"`
	NotifyServices    int       `json:"notifyServices"`
	NotifyTargets     int       `json:"notifyTargets"`
	RoutingRules      int       `json:"routingRules"`
	EsimProfiles      int       `json:"esimProfiles"`
	EsimTasks         int       `json:"esimTasks"`
	EsimSubscriptions int       `json:"esimSubscriptions"`
	KeepaliveRuns     int       `json:"keepaliveRuns"`
	VoWiFiConfigs     int       `json:"vowifiConfigs"`
	CallRecords       int       `json:"callRecords"`
	Logs              int       `json:"logs"`
	Audit             int       `json:"audit"`
	Commands          int       `json:"commands"`
	MCPEnabled        bool      `json:"mcpEnabled"`
	MCPAllowWrite     bool      `json:"mcpAllowWrite"`
	GeneratedAt       time.Time `json:"generatedAt"`
}

type BackupData struct {
	Devices           []model.Device              `json:"devices"`
	SMS               []model.SMSMessage          `json:"sms"`
	AppriseServices   []model.AppriseService      `json:"appriseServices"`
	AppriseTargets    []model.AppriseTarget       `json:"appriseTargets"`
	Rules             []model.RoutingRule         `json:"rules"`
	EsimProfiles      []model.EsimProfile         `json:"esimProfiles"`
	EsimTasks         []model.EsimTask            `json:"esimTasks"`
	EsimSubscriptions []model.EsimSubscription    `json:"esimSubscriptions"`
	KeepaliveRuns     []model.EsimKeepaliveRun    `json:"keepaliveRuns"`
	VoWiFiConfigs     []model.VoWiFiConfig        `json:"vowifiConfigs"`
	CallRecords       []model.CallRecord          `json:"callRecords"`
	Logs              []model.LogEntry            `json:"logs"`
	Audit             []model.AuditLog            `json:"audit"`
	Commands          []model.DeviceCommand       `json:"commands"`
	MCPSettings       model.MCPSettings           `json:"mcpSettings"`
	CallTranslation   model.CallTranslationConfig `json:"callTranslation,omitempty"`
	NextID            int                         `json:"nextId"`
}

type BackupBundle struct {
	Format        string        `json:"format"`
	Version       int           `json:"version"`
	SchemaVersion int           `json:"schemaVersion"`
	ExportedAt    time.Time     `json:"exportedAt"`
	IncludesLogs  bool          `json:"includesLogs"`
	Summary       BackupSummary `json:"summary"`
	Data          BackupData    `json:"data"`
}

func (s *Store) dbSizeBytesLocked() int64 {
	if s.dbPath == "" {
		return 0
	}
	var total int64
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if info, err := os.Stat(s.dbPath + suffix); err == nil {
			total += info.Size()
		}
	}
	return total
}

func (s *Store) backupSummaryLocked() BackupSummary {
	return BackupSummary{
		SchemaVersion:     currentSchemaVersion,
		DBSizeBytes:       s.dbSizeBytesLocked(),
		Devices:           len(s.devices),
		SMS:               len(s.sms),
		NotifyServices:    len(s.appriseServices),
		NotifyTargets:     len(s.appriseTargets),
		RoutingRules:      len(s.rules),
		EsimProfiles:      len(s.esimProfiles),
		EsimTasks:         len(s.esimTasks),
		EsimSubscriptions: len(s.esimSubscriptions),
		KeepaliveRuns:     len(s.keepaliveRuns),
		VoWiFiConfigs:     len(s.vowifiConfigs),
		CallRecords:       len(s.callRecords),
		Logs:              len(s.logs),
		Audit:             len(s.audit),
		Commands:          len(s.commands),
		MCPEnabled:        s.mcpSettings.Enabled,
		MCPAllowWrite:     s.mcpSettings.AllowWrite,
		GeneratedAt:       time.Now(),
	}
}

func (s *Store) BackupSummary() BackupSummary {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.backupSummaryLocked()
}

func (s *Store) ExportBackup(includeLogs bool) BackupBundle {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now()
	data := BackupData{
		Devices:           cloneSlice(s.devices),
		SMS:               cloneSlice(s.sms),
		AppriseServices:   cloneServices(s.appriseServices),
		AppriseTargets:    cloneTargets(s.appriseTargets),
		Rules:             cloneSlice(s.rules),
		EsimProfiles:      cloneSlice(s.esimProfiles),
		EsimTasks:         cloneSlice(s.esimTasks),
		EsimSubscriptions: cloneSlice(s.esimSubscriptions),
		KeepaliveRuns:     cloneSlice(s.keepaliveRuns),
		VoWiFiConfigs:     cloneSlice(s.vowifiConfigs),
		CallRecords:       cloneSlice(s.callRecords),
		MCPSettings:       s.mcpSettings,
		CallTranslation:   s.callTranslation,
		NextID:            s.nextID,
	}
	if includeLogs {
		data.Logs = cloneSlice(s.logs)
		data.Audit = cloneSlice(s.audit)
		data.Commands = cloneSlice(s.commands)
	} else {
		data.Logs = []model.LogEntry{}
		data.Audit = []model.AuditLog{}
		data.Commands = []model.DeviceCommand{}
	}

	summary := s.backupSummaryLocked()
	if !includeLogs {
		summary.Logs = 0
		summary.Audit = 0
		summary.Commands = 0
	}

	s.appendAuditLocked(model.AuditLog{
		ID:               s.nextIDStringLocked("audit"),
		Actor:            "admin",
		DeviceName:       "-",
		Action:           "export_backup",
		ParameterSummary: fmt.Sprintf("includeLogs=%t, sms=%d, devices=%d, profiles=%d", includeLogs, len(data.SMS), len(data.Devices), len(data.EsimProfiles)),
		Result:           "success",
		CreatedAt:        now,
	})
	s.dbSaveNextIDLocked()

	return BackupBundle{
		Format:        BackupFormatName,
		Version:       BackupFormatVersion,
		SchemaVersion: currentSchemaVersion,
		ExportedAt:    now,
		IncludesLogs:  includeLogs,
		Summary:       summary,
		Data:          data,
	}
}

// SnapshotSQLiteFile writes a clean, WAL-free single-file SQLite snapshot to destPath using VACUUM INTO.
func (s *Store) SnapshotSQLiteFile(ctx context.Context, destPath string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.db == nil {
		return wrapStoreErr(ErrValidation, "SQLite database is not initialized")
	}
	s.flushDirtyDevicesLocked()
	if err := os.MkdirAll(filepath.Dir(destPath), 0700); err != nil {
		return err
	}
	_ = os.Remove(destPath)

	escaped := strings.ReplaceAll(destPath, "'", "''")
	if _, err := s.db.ExecContext(ctx, fmt.Sprintf("VACUUM INTO '%s'", escaped)); err != nil {
		return fmt.Errorf("vacuum snapshot failed: %w", err)
	}
	s.appendAuditLocked(model.AuditLog{
		ID:               s.nextIDStringLocked("audit"),
		Actor:            "admin",
		DeviceName:       "-",
		Action:           "export_sqlite_snapshot",
		ParameterSummary: filepath.Base(destPath),
		Result:           "success",
		CreatedAt:        time.Now(),
	})
	s.dbSaveNextIDLocked()
	return nil
}

// ImportBackup validates and atomically restores a JSON backup bundle into SQLite and live memory.
// mode may be "full" (default, replaces all tables) or "config_only" (keeps existing SMS/logs/audit/commands/calls).
func (s *Store) ImportBackup(bundle BackupBundle, mode string) (BackupSummary, error) {
	if strings.TrimSpace(bundle.Format) != BackupFormatName {
		return BackupSummary{}, wrapStoreErr(ErrValidation, "无效的备份文件格式（缺少 sms-hub-backup 标识）")
	}
	if bundle.Version < 1 || bundle.Version > BackupFormatVersion {
		return BackupSummary{}, wrapStoreErr(ErrValidation, fmt.Sprintf("不支持的备份文件版本: v%d", bundle.Version))
	}
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode == "" {
		mode = "full"
	}
	if mode != "full" && mode != "config_only" {
		return BackupSummary{}, wrapStoreErr(ErrValidation, "导入模式仅支持 full 或 config_only")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	prevDevices := s.devices
	prevSMS := s.sms
	prevSMSDeliveries := s.smsDeliveries
	prevServices := s.appriseServices
	prevTargets := s.appriseTargets
	prevRules := s.rules
	prevProfiles := s.esimProfiles
	prevTasks := s.esimTasks
	prevSubs := s.esimSubscriptions
	prevRuns := s.keepaliveRuns
	prevVoWiFi := s.vowifiConfigs
	prevCalls := s.callRecords
	prevLogs := s.logs
	prevAudit := s.audit
	prevCommands := s.commands
	prevMCP := s.mcpSettings
	prevCallTranslation := s.callTranslation
	prevNextID := s.nextID

	restoredDevices := cloneSlice(bundle.Data.Devices)
	seenDeviceIDs := make(map[string]struct{}, len(restoredDevices))
	for i := range restoredDevices {
		devKey := strings.TrimSpace(restoredDevices[i].DeviceID)
		if devKey == "" {
			return BackupSummary{}, wrapStoreErr(ErrValidation, "备份文件包含空 deviceId 的终端记录")
		}
		if _, dup := seenDeviceIDs[devKey]; dup {
			return BackupSummary{}, wrapStoreErr(ErrValidation, fmt.Sprintf("备份文件包含重复的终端 deviceId: %s", devKey))
		}
		seenDeviceIDs[devKey] = struct{}{}
		// Reset runtime online state on restored devices so the target host only marks real attached slots online.
		if restoredDevices[i].Status == "online" {
			restoredDevices[i].Status = "offline"
		}
	}

	s.devices = restoredDevices
	s.appriseServices = cloneServices(bundle.Data.AppriseServices)
	s.appriseTargets = cloneTargets(bundle.Data.AppriseTargets)
	s.rules = cloneSlice(bundle.Data.Rules)
	s.esimProfiles = cloneSlice(bundle.Data.EsimProfiles)
	s.esimSubscriptions = cloneSlice(bundle.Data.EsimSubscriptions)
	s.vowifiConfigs = cloneSlice(bundle.Data.VoWiFiConfigs)
	s.mcpSettings = bundle.Data.MCPSettings
	if bundle.Data.CallTranslation.Provider != "" || !bundle.Data.CallTranslation.UpdatedAt.IsZero() {
		s.callTranslation = bundle.Data.CallTranslation
	}

	if mode == "full" {
		s.sms = cloneSlice(bundle.Data.SMS)
		s.smsVersion++
		s.smsDeliveries = nil
		s.esimTasks = cloneSlice(bundle.Data.EsimTasks)
		s.keepaliveRuns = cloneSlice(bundle.Data.KeepaliveRuns)
		s.callRecords = cloneSlice(bundle.Data.CallRecords)
		s.logs = cloneSlice(bundle.Data.Logs)
		s.audit = cloneSlice(bundle.Data.Audit)
		s.commands = cloneSlice(bundle.Data.Commands)
	}

	s.normalizeStateInMemoryLocked(false)
	maxID := maxInt(prevNextID, bundle.Data.NextID)
	maxID = maxInt(maxID, s.highestNumericIDLocked())
	if maxID < 100 {
		maxID = 100
	}
	s.nextID = maxID + 1

	if err := s.replaceAllSQLiteTablesLocked(); err != nil {
		// Roll back memory state if SQLite transaction fails
		s.devices = prevDevices
		s.sms = prevSMS
		s.smsDeliveries = prevSMSDeliveries
		s.appriseServices = prevServices
		s.appriseTargets = prevTargets
		s.rules = prevRules
		s.esimProfiles = prevProfiles
		s.esimTasks = prevTasks
		s.esimSubscriptions = prevSubs
		s.keepaliveRuns = prevRuns
		s.vowifiConfigs = prevVoWiFi
		s.callRecords = prevCalls
		s.logs = prevLogs
		s.audit = prevAudit
		s.commands = prevCommands
		s.mcpSettings = prevMCP
		s.callTranslation = prevCallTranslation
		s.nextID = prevNextID
		return BackupSummary{}, fmt.Errorf("写入数据库失败: %w", err)
	}

	s.lastDeviceDBSync = make(map[string]time.Time)
	s.dirtyDevices = make(map[string]struct{})
	s.appendAuditLocked(model.AuditLog{
		ID:               s.nextIDStringLocked("audit"),
		Actor:            "admin",
		DeviceName:       "-",
		Action:           "import_backup",
		ParameterSummary: fmt.Sprintf("mode=%s, sms=%d, devices=%d, profiles=%d, services=%d", mode, len(s.sms), len(s.devices), len(s.esimProfiles), len(s.appriseServices)),
		Result:           "success",
		CreatedAt:        time.Now(),
	})
	s.dbSaveNextIDLocked()

	summary := s.backupSummaryLocked()
	s.emitEventLocked("backup.restored", summary)
	return summary, nil
}

func (s *Store) replaceAllSQLiteTablesLocked() error {
	if s.db == nil {
		return nil
	}
	ctx := context.Background()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	tables := []string{
		"devices",
		"sms_deliveries",
		"sms_messages",
		"apprise_services",
		"apprise_targets",
		"routing_rules",
		"esim_profiles",
		"esim_tasks",
		"esim_subscriptions",
		"keepalive_runs",
		"vowifi_configs",
		"call_records",
		"device_logs",
		"audit_logs",
		"device_commands",
	}
	for _, tbl := range tables {
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+tbl); err != nil {
			return err
		}
	}
	if err := s.bulkInsertCurrentStateTx(ctx, tx); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO store_meta(key, int_value, text_value) VALUES ('schema_version', ?, '') ON CONFLICT(key) DO UPDATE SET int_value = excluded.int_value`, currentSchemaVersion); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO store_meta(key, int_value, text_value) VALUES ('next_id', ?, '') ON CONFLICT(key) DO UPDATE SET int_value = excluded.int_value`, s.nextID); err != nil {
		return err
	}
	mcpRaw, err := json.Marshal(s.mcpSettings)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO store_meta(key, int_value, text_value) VALUES (?, 0, ?) ON CONFLICT(key) DO UPDATE SET text_value = excluded.text_value`, mcpSettingsMetaKey, string(mcpRaw)); err != nil {
		return err
	}
	trRaw, err := json.Marshal(s.callTranslation)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO store_meta(key, int_value, text_value) VALUES (?, 0, ?) ON CONFLICT(key) DO UPDATE SET text_value = excluded.text_value`, callTranslationMetaKey, string(trRaw)); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) highestNumericIDLocked() int {
	best := 0
	scan := func(id string) {
		idx := strings.LastIndexByte(id, '-')
		if idx < 0 || idx+1 >= len(id) {
			return
		}
		if n, err := strconv.Atoi(id[idx+1:]); err == nil && n > best {
			best = n
		}
	}
	for _, x := range s.devices {
		scan(x.ID)
	}
	for _, x := range s.sms {
		scan(x.ID)
	}
	for _, x := range s.appriseServices {
		scan(x.ID)
	}
	for _, x := range s.appriseTargets {
		scan(x.ID)
	}
	for _, x := range s.rules {
		scan(x.ID)
	}
	for _, x := range s.esimTasks {
		scan(x.ID)
	}
	for _, x := range s.esimSubscriptions {
		scan(x.ID)
	}
	for _, x := range s.keepaliveRuns {
		scan(x.ID)
	}
	for _, x := range s.callRecords {
		scan(x.ID)
	}
	for _, x := range s.logs {
		scan(x.ID)
	}
	for _, x := range s.audit {
		scan(x.ID)
	}
	for _, x := range s.commands {
		scan(x.ID)
	}
	return best
}

func cloneSlice[T any](items []T) []T {
	if len(items) == 0 {
		return []T{}
	}
	out := make([]T, len(items))
	copy(out, items)
	return out
}

func cloneMap(src map[string]string) map[string]string {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[string]string, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func cloneServices(items []model.AppriseService) []model.AppriseService {
	out := cloneSlice(items)
	for i := range out {
		out[i].Config = cloneMap(out[i].Config)
		out[i].HasSecrets = nil
	}
	return out
}

func cloneTargets(items []model.AppriseTarget) []model.AppriseTarget {
	out := cloneSlice(items)
	for i := range out {
		out[i].Config = cloneMap(out[i].Config)
		out[i].HasSecrets = nil
		out[i].Tags = cloneSlice(out[i].Tags)
	}
	return out
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// ValidateBackupJSON checks raw JSON bytes and decodes a BackupBundle cleanly.
func ValidateBackupJSON(raw []byte) (BackupBundle, error) {
	if len(raw) == 0 {
		return BackupBundle{}, errors.New("备份文件为空")
	}
	var bundle BackupBundle
	if err := json.Unmarshal(raw, &bundle); err != nil {
		return BackupBundle{}, fmt.Errorf("JSON 解析失败: %w", err)
	}
	if strings.TrimSpace(bundle.Format) != BackupFormatName {
		return BackupBundle{}, errors.New("不是有效的 SMS Hub 备份文件")
	}
	if bundle.Version < 1 || bundle.Version > BackupFormatVersion {
		return BackupBundle{}, fmt.Errorf("不支持的备份版本: v%d", bundle.Version)
	}
	return bundle, nil
}
