package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"sms-forwarding/server/api/internal/model"
	"sms-forwarding/server/api/internal/notify"
	"sms-forwarding/server/api/internal/pdu"
	"sms-forwarding/server/api/internal/smsc"

	_ "modernc.org/sqlite"
)

const (
	deviceOnlineTimeout              = 90 * time.Second
	commandClaimTimeout              = 2 * time.Minute
	maxKeepaliveNotificationAttempts = 5
	maxKeepaliveNotificationAge      = 24 * time.Hour
)

type Store struct {
	mu                    sync.Mutex
	db                    *sql.DB
	dbPath                string
	devices               []model.Device
	sms                   []model.SMSMessage
	smsDeliveries         []model.SMSDeliveryTask
	appriseServices       []model.AppriseService
	appriseTargets        []model.AppriseTarget
	rules                 []model.RoutingRule
	esimProfiles          []model.EsimProfile
	esimTasks             []model.EsimTask
	esimSubscriptions     []model.EsimSubscription
	keepaliveRuns         []model.EsimKeepaliveRun
	vowifiConfigs         []model.VoWiFiConfig
	callRecords           []model.CallRecord
	logs                  []model.LogEntry
	audit                 []model.AuditLog
	commands              []model.DeviceCommand
	mcpSettings           model.MCPSettings
	callTranslation       model.CallTranslationConfig
	revokedAdminNonces    map[string]int64
	nextID                int
	smsEpoch              string
	smsVersion            uint64
	lastDeviceDBSync      map[string]time.Time
	dirtyDevices          map[string]struct{}
	onCommandCreated      func(model.DeviceCommand, model.Device)
	onSMSStored           func(model.SMSMessage)
	onEvent               func(eventType string, payload interface{})
	isVoWiFiLineOnline    func(deviceID, iccid string) bool
	isVoWiFiCardBorrowing func(deviceID string) bool
}

type snapshot struct {
	Devices           []model.Device           `json:"devices"`
	SMS               []model.SMSMessage       `json:"sms"`
	AppriseServices   []model.AppriseService   `json:"appriseServices"`
	AppriseTargets    []model.AppriseTarget    `json:"appriseTargets"`
	Rules             []model.RoutingRule      `json:"rules"`
	EsimProfiles      []model.EsimProfile      `json:"esimProfiles"`
	EsimTasks         []model.EsimTask         `json:"esimTasks"`
	EsimSubscriptions []model.EsimSubscription `json:"esimSubscriptions"`
	KeepaliveRuns     []model.EsimKeepaliveRun `json:"keepaliveRuns"`
	VoWiFiConfigs     []model.VoWiFiConfig     `json:"vowifiConfigs,omitempty"`
	CallRecords       []model.CallRecord       `json:"callRecords,omitempty"`
	Logs              []model.LogEntry         `json:"logs"`
	Audit             []model.AuditLog         `json:"audit"`
	Commands          []model.DeviceCommand    `json:"commands"`
	NextID            int                      `json:"nextId"`
}

func NewSQLiteStore(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	ctx := context.Background()
	if err := configureSQLitePragmas(ctx, db, path); err != nil {
		_ = db.Close()
		return nil, err
	}
	store := &Store{
		db:               db,
		dbPath:           path,
		nextID:           100,
		lastDeviceDBSync: make(map[string]time.Time),
		dirtyDevices:     make(map[string]struct{}),
	}
	if err := store.initRelationalSQLite(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return store, nil
}

func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	s.mu.Lock()
	s.flushDirtyDevicesLocked()
	s.dbSaveNextIDLocked()
	s.mu.Unlock()
	return s.db.Close()
}

func (s *Store) normalizeLoadedState() {
	s.normalizeStateInMemoryLocked(true)
}

func (s *Store) normalizeStateInMemoryLocked(persist bool) {
	for i := range s.appriseServices {
		s.appriseServices[i].Type = normalizeNotificationServiceType(s.appriseServices[i].Type)
		s.appriseServices[i].NotifyTimeoutSeconds = normalizeNotifyTimeout(s.appriseServices[i].NotifyTimeoutSeconds)
		s.appriseServices[i].Config = normalizeServiceConfig(
			s.appriseServices[i].Type,
			s.appriseServices[i].Config,
			s.appriseServices[i].HermesWebhookSecret,
			nil,
		)
		s.appriseServices[i].HermesWebhookSecret = s.appriseServices[i].Config["secret"]
	}
	for i := range s.appriseTargets {
		serviceType := notify.DefaultClient().DefaultProviderType()
		if svc, ok := s.findAppriseServiceLocked(s.appriseTargets[i].ServiceID); ok {
			serviceType = svc.Type
		}
		s.appriseTargets[i].Config = normalizeTargetConfig(
			serviceType,
			s.appriseTargets[i].Config,
			s.appriseTargets[i].ConfigKey,
			s.appriseTargets[i].Recipient,
			nil,
		)
		if route := s.appriseTargets[i].Config["route"]; route != "" && s.appriseTargets[i].ConfigKey == "" {
			s.appriseTargets[i].ConfigKey = route
		}
		if recipient := s.appriseTargets[i].Config["recipient"]; recipient != "" && s.appriseTargets[i].Recipient == "" {
			s.appriseTargets[i].Recipient = recipient
		}
	}
	nowBoot := time.Now()
	for i := range s.callRecords {
		st := s.callRecords[i].State
		if st == "dialing" || st == "ringing" || st == "early_media" || st == "answering" || st == "active" || st == "ending" {
			if s.callRecords[i].Direction == "incoming" && s.callRecords[i].AnsweredAt == nil && st != "active" {
				s.callRecords[i].State = "missed"
				if strings.TrimSpace(s.callRecords[i].Cause) == "" {
					s.callRecords[i].Cause = "超时未接听（服务端重启回收）"
				}
			} else {
				s.callRecords[i].State = "ended"
				if strings.TrimSpace(s.callRecords[i].Cause) == "" {
					s.callRecords[i].Cause = "服务端重启结束通话"
				}
			}
			s.callRecords[i].TranslateEnabled = false
			s.callRecords[i].EndedAt = &nowBoot
			if persist {
				s.dbUpsertCallRecordLocked(s.callRecords[i])
			}
		}
	}
	for i := range s.esimTasks {
		task := &s.esimTasks[i]
		now := time.Now()
		if task.CreatedAt.IsZero() {
			task.CreatedAt = now
		}
		if task.UpdatedAt.IsZero() {
			task.UpdatedAt = task.CreatedAt
		}
		if len(task.History) == 0 && task.Stage != "" {
			task.History = []model.EsimTaskEvent{{Status: task.Status, Stage: task.Stage, Progress: task.Progress, CreatedAt: task.UpdatedAt}}
		}
		if task.Status == "pending" || task.Status == "running" {
			task.Status = "failed"
			task.Stage = "服务端重启，LPA 下载会话无法恢复"
			task.Progress = 0
			task.UpdatedAt = now
			task.History = append(task.History, model.EsimTaskEvent{Status: task.Status, Stage: task.Stage, Progress: task.Progress, CreatedAt: now})
			if persist {
				s.dbUpsertEsimTaskLocked(*task)
			}
		}
	}
	if len(s.vowifiConfigs) > 0 {
		dedup := make([]model.VoWiFiConfig, 0, len(s.vowifiConfigs))
		idxByKey := make(map[string]int, len(s.vowifiConfigs))
		for _, cfg := range s.vowifiConfigs {
			if dev, ok := s.findDeviceLocked(cfg.DeviceID); ok {
				cfg.DeviceID = dev.ID
			}
			key := vowifiConfigDBKey(cfg)
			if existingIdx, exists := idxByKey[key]; exists {
				if cfg.UpdatedAt.After(dedup[existingIdx].UpdatedAt) || dedup[existingIdx].UpdatedAt.IsZero() {
					dedup[existingIdx] = cfg
				}
				continue
			}
			idxByKey[key] = len(dedup)
			dedup = append(dedup, cfg)
		}
		s.vowifiConfigs = dedup
	}
	if s.nextID < 100 {
		s.nextID = 100
	}
}

func (s *Store) SetCommandCreatedHook(hook func(model.DeviceCommand, model.Device)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onCommandCreated = hook
}

func (s *Store) SetSMSStoredHook(hook func(model.SMSMessage)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onSMSStored = hook
}

func (s *Store) SetEventHook(hook func(eventType string, payload interface{})) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onEvent = hook
}

func (s *Store) emitEventLocked(eventType string, payload interface{}) {
	if s.onEvent == nil {
		return
	}
	fn := s.onEvent
	go fn(eventType, payload)
}

// EmitTransientEvent broadcasts an in-memory WebSocket event (such as live streaming subtitle deltas)
// synchronously without touching SQLite or spawning out-of-order goroutines.
func (s *Store) EmitTransientEvent(eventType string, payload interface{}) {
	s.mu.Lock()
	fn := s.onEvent
	s.mu.Unlock()
	if fn != nil {
		fn(eventType, payload)
	}
}

func (s *Store) appendAuditLocked(entry model.AuditLog) {
	s.audit = append([]model.AuditLog{entry}, s.audit...)
	s.dbUpsertAuditLocked(entry)
	if len(s.audit) > maxRetainedAudit {
		for _, old := range s.audit[maxRetainedAudit:] {
			if s.db != nil {
				_, _ = s.db.Exec(`DELETE FROM audit_logs WHERE id = ?`, old.ID)
			}
		}
		s.audit = s.audit[:maxRetainedAudit]
	}
}

func (s *Store) appendLogLocked(entry model.LogEntry) {
	s.logs = append([]model.LogEntry{entry}, s.logs...)
	s.dbInsertLogLocked(entry)
	if len(s.logs) > maxRetainedLogs {
		for _, old := range s.logs[maxRetainedLogs:] {
			if s.db != nil {
				_, _ = s.db.Exec(`DELETE FROM device_logs WHERE id = ?`, old.ID)
			}
		}
		s.logs = s.logs[:maxRetainedLogs]
	}
	s.emitEventLocked("log.appended", entry)
}

func planAuditRetention(existing []model.AuditLog, added model.AuditLog) (kept []model.AuditLog, pruneIDs []string) {
	all := make([]model.AuditLog, 0, len(existing)+1)
	all = append(all, added)
	all = append(all, existing...)
	if len(all) <= maxRetainedAudit {
		return all, nil
	}
	pruneIDs = make([]string, 0, len(all)-maxRetainedAudit)
	for _, old := range all[maxRetainedAudit:] {
		pruneIDs = append(pruneIDs, old.ID)
	}
	return all[:maxRetainedAudit], pruneIDs
}

func planCommandRetention(existing []model.DeviceCommand, added model.DeviceCommand) (kept []model.DeviceCommand, pruneIDs []string) {
	totalAfter := len(existing) + 1
	if totalAfter <= maxRetainedCommands {
		kept = make([]model.DeviceCommand, 0, totalAfter)
		kept = append(kept, existing...)
		kept = append(kept, added)
		return kept, nil
	}
	drop := totalAfter - maxRetainedCommands
	kept = make([]model.DeviceCommand, 0, totalAfter)
	pruneIDs = make([]string, 0, drop)
	// Only prune pre-existing completed commands; never prune pending/claimed commands or the newly added command itself.
	for _, item := range existing {
		if len(pruneIDs) < drop && item.Status != "pending" && item.Status != "claimed" {
			pruneIDs = append(pruneIDs, item.ID)
			continue
		}
		kept = append(kept, item)
	}
	kept = append(kept, added)
	return kept, pruneIDs
}

func (s *Store) appendCommandLocked(cmd model.DeviceCommand) {
	kept, pruneIDs := planCommandRetention(s.commands, cmd)
	s.commands = kept
	s.dbUpsertCommandLocked(cmd)
	for _, oldID := range pruneIDs {
		if s.db != nil {
			_, _ = s.db.Exec(`DELETE FROM device_commands WHERE id = ?`, oldID)
		}
	}
	s.emitEventLocked("command.updated", cmd)
}

func (s *Store) Dashboard() model.Dashboard {
	return s.DashboardForDevice("")
}

func (s *Store) DashboardForDevice(scopeDeviceID string) model.Dashboard {
	s.mu.Lock()
	defer s.mu.Unlock()

	rawScope := strings.TrimSpace(scopeDeviceID)
	if strings.EqualFold(rawScope, "all") {
		rawScope = ""
	}
	resolvedScopeID := ""
	scopeUnknown := false
	if rawScope != "" {
		if dev, ok := s.findDeviceLocked(rawScope); ok {
			resolvedScopeID = dev.ID
		} else {
			scopeUnknown = true
		}
	}
	matchesScope := func(deviceID string) bool {
		if scopeUnknown {
			return false
		}
		return resolvedScopeID == "" || deviceID == resolvedScopeID
	}

	now := time.Now()
	s.refreshDeviceStatusesLocked(now)
	online := 0
	todaySMS := 0
	deliveryFailures := 0
	globalDeliveryFailures := 0
	runningEsimTasks := 0
	today := now.Format("2006-01-02")
	for _, d := range s.devices {
		if deviceStatusAt(d, now) == "online" {
			online++
		}
	}
	recentSMS := make([]model.SMSMessage, 0, 8)
	for _, item := range s.sms {
		isFailure := item.DeliveryStatus == "failed" || item.DeliveryStatus == "retrying"
		if isFailure {
			globalDeliveryFailures++
		}
		if !matchesScope(item.DeviceID) {
			continue
		}
		if len(recentSMS) < 8 {
			recentSMS = append(recentSMS, item)
		}
		if item.Timestamp.In(time.Local).Format("2006-01-02") == today {
			todaySMS++
		}
		if isFailure {
			deliveryFailures++
		}
	}
	for _, task := range s.esimTasks {
		if !matchesScope(task.DeviceID) {
			continue
		}
		if task.Status == "running" || task.Status == "pending" {
			runningEsimTasks++
		}
	}
	s.populateSMSRecipientsLocked(recentSMS)

	alerts := make([]model.Alert, 0, 6)
	for _, d := range s.devices {
		if !matchesScope(d.ID) {
			continue
		}
		if deviceStatusAt(d, now) == "offline" {
			seen := "从未上线"
			alertTime := ""
			if !d.LastSeenAt.IsZero() {
				seen = "最后在线 " + d.LastSeenAt.In(time.Local).Format("01-02 15:04")
				alertTime = d.LastSeenAt.In(time.Local).Format(time.RFC3339)
			}
			alerts = append(alerts, model.Alert{
				Title:   fmt.Sprintf("终端离线 · %s", d.Name),
				Message: fmt.Sprintf("%s（%s），若为旧版遗留记录可在终端页移除。", d.DeviceID, seen),
				Time:    alertTime,
			})
		}
	}
	for _, cmd := range s.commands {
		if !matchesScope(cmd.DeviceID) {
			continue
		}
		if (cmd.Status == "failed" || cmd.Status == "submitted_unconfirmed") && len(alerts) < 6 {
			devName := cmd.DeviceID
			if dev, ok := s.findDeviceLocked(cmd.DeviceID); ok {
				devName = dev.Name
			}
			alertTime := ""
			if !cmd.CreatedAt.IsZero() {
				alertTime = cmd.CreatedAt.In(time.Local).Format(time.RFC3339)
			}
			alerts = append(alerts, model.Alert{
				Title:   fmt.Sprintf("命令失败 · %s (%s)", cmd.Type, devName),
				Message: firstNonEmpty(strings.TrimSpace(cmd.Result), "执行失败"),
				Time:    alertTime,
			})
		}
	}
	for _, p := range s.esimProfiles {
		if !matchesScope(p.DeviceID) {
			continue
		}
		if p.PhoneNumberConflict != "" && len(alerts) < 6 {
			alertTime := ""
			if !p.LastSeenAt.IsZero() {
				alertTime = p.LastSeenAt.In(time.Local).Format(time.RFC3339)
			}
			alerts = append(alerts, model.Alert{
				Title:   fmt.Sprintf("号码冲突 · %s", firstNonEmpty(p.Nickname, p.ProfileName, p.Provider, p.ICCID)),
				Message: "检测到 CNUM 号码变更：" + p.PhoneNumberConflict,
				Time:    alertTime,
			})
		}
	}

	scopedSubs := make([]model.EsimSubscription, 0, len(s.esimSubscriptions))
	for _, sub := range s.esimSubscriptions {
		if matchesScope(sub.DeviceID) {
			scopedSubs = append(scopedSubs, sub)
		}
	}

	serverTime, tzName, utcOffset := model.CurrentClockInfo(now)
	return model.Dashboard{
		ServerTime:             serverTime,
		Timezone:               tzName,
		UTCOffset:              utcOffset,
		OnlineDevices:          online,
		TotalDevices:           len(s.devices),
		TodaySMS:               todaySMS,
		DeliveryFailures:       deliveryFailures,
		GlobalDeliveryFailures: globalDeliveryFailures,
		RunningEsimTasks:       runningEsimTasks,
		RecentSMS:              recentSMS,
		Alerts:                 alerts,
		EsimSubscriptions:      scopedSubs,
	}
}

func (s *Store) Devices() []model.Device {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	_ = s.refreshDeviceStatusesLocked(now)
	out := append([]model.Device{}, s.devices...)
	sort.SliceStable(out, func(i, j int) bool {
		iOnline := out[i].Status == "online"
		jOnline := out[j].Status == "online"
		if iOnline != jOnline {
			return iOnline
		}
		if out[i].BridgeID != out[j].BridgeID {
			return out[i].BridgeID < out[j].BridgeID
		}
		if out[i].SerialPort != out[j].SerialPort {
			return out[i].SerialPort < out[j].SerialPort
		}
		if out[i].Slot != out[j].Slot {
			return out[i].Slot < out[j].Slot
		}
		if out[i].DeviceID != out[j].DeviceID {
			return out[i].DeviceID < out[j].DeviceID
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func (s *Store) DeleteDevice(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now()
	s.refreshDeviceStatusesLocked(now)
	targetIdx := -1
	for i := range s.devices {
		if s.devices[i].ID == id || s.devices[i].DeviceID == id {
			targetIdx = i
			break
		}
	}
	if targetIdx < 0 {
		return wrapStoreErr(ErrNotFound, "device not found")
	}
	dev := s.devices[targetIdx]
	if dev.Status == "online" {
		return wrapStoreErr(ErrConflict, "在线终端不可删除，请先拔除对应 USB 桥接器")
	}

	s.devices = append(s.devices[:targetIdx], s.devices[targetIdx+1:]...)

	s.esimProfiles = slices.DeleteFunc(s.esimProfiles, func(p model.EsimProfile) bool { return p.DeviceID == dev.ID })
	s.esimSubscriptions = slices.DeleteFunc(s.esimSubscriptions, func(sub model.EsimSubscription) bool { return sub.DeviceID == dev.ID })
	s.vowifiConfigs = slices.DeleteFunc(s.vowifiConfigs, func(c model.VoWiFiConfig) bool { return c.DeviceID == dev.ID })
	s.commands = slices.DeleteFunc(s.commands, func(c model.DeviceCommand) bool { return c.DeviceID == dev.ID })
	s.esimTasks = slices.DeleteFunc(s.esimTasks, func(t model.EsimTask) bool { return t.DeviceID == dev.ID })
	s.keepaliveRuns = slices.DeleteFunc(s.keepaliveRuns, func(r model.EsimKeepaliveRun) bool { return r.DeviceID == dev.ID })
	s.logs = slices.DeleteFunc(s.logs, func(l model.LogEntry) bool { return l.DeviceID == dev.ID })

	if s.dirtyDevices != nil {
		delete(s.dirtyDevices, dev.ID)
	}
	s.dbDeleteDeviceCascadeLocked(dev.ID)

	s.appendAuditLocked(model.AuditLog{
		ID:               s.nextIDStringLocked("audit"),
		Actor:            "admin",
		DeviceName:       dev.Name,
		Action:           "delete_device",
		ParameterSummary: dev.DeviceID,
		Result:           "success",
		CreatedAt:        now,
	})
	s.dbSaveNextIDLocked()
	s.emitEventLocked("device.deleted", map[string]string{"id": dev.ID, "deviceId": dev.DeviceID})
	return nil
}

func (s *Store) FindDevice(id string) (model.Device, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.findDeviceLocked(id)
}

func (s *Store) SMS(query string, page, pageSize int) model.SMSList {
	return s.SMSFiltered(query, "", "", page, pageSize)
}

func (s *Store) SMSFiltered(query, deviceID, category string, page, pageSize int) model.SMSList {
	return s.SMSFilteredWithSender(query, deviceID, category, "", page, pageSize)
}

func newSMSEpoch() string {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err == nil {
		return hex.EncodeToString(raw[:])
	}
	return fmt.Sprintf("%x", time.Now().UnixNano())
}

func (s *Store) smsVersionTokenLocked() string {
	if s.smsEpoch == "" {
		s.smsEpoch = newSMSEpoch()
	}
	return fmt.Sprintf("%s-%d", s.smsEpoch, s.smsVersion)
}

func (s *Store) SMSFilteredWithSender(query, deviceID, category, sender string, page, pageSize int) model.SMSList {
	return s.SMSFilteredWithSenderAndICCID(query, deviceID, "", category, sender, page, pageSize)
}

func (s *Store) SMSFilteredWithSenderAndICCID(query, deviceID, iccid, category, sender string, page, pageSize int) model.SMSList {
	s.mu.Lock()
	defer s.mu.Unlock()

	items := append([]model.SMSMessage{}, s.sms...)
	s.populateSMSRecipientsLocked(items)

	q := strings.ToLower(strings.TrimSpace(query))
	devFilter := strings.TrimSpace(deviceID)
	if strings.EqualFold(devFilter, "all") {
		devFilter = ""
	} else if devFilter != "" {
		if dev, ok := s.findDeviceLocked(devFilter); ok {
			devFilter = dev.ID
		}
	}
	rawICCID := strings.TrimSpace(iccid)
	matchEmptyICCID := rawICCID == "__none__"
	iccidFilter := ""
	if !matchEmptyICCID && rawICCID != "" && !strings.EqualFold(rawICCID, "all") {
		iccidFilter = normalizeICCID(rawICCID)
	}
	catFilter := strings.TrimSpace(category)
	senderFilter := strings.TrimSpace(sender)
	if q != "" || devFilter != "" || matchEmptyICCID || iccidFilter != "" || catFilter != "" || senderFilter != "" {
		filtered := make([]model.SMSMessage, 0, len(items))
		for _, item := range items {
			if devFilter != "" && item.DeviceID != devFilter {
				continue
			}
			if matchEmptyICCID && normalizeICCID(item.ICCID) != "" {
				continue
			}
			if iccidFilter != "" && normalizeICCID(item.ICCID) != iccidFilter {
				continue
			}
			if senderFilter != "" && !strings.EqualFold(strings.TrimSpace(item.Sender), senderFilter) {
				continue
			}
			switch catFilter {
			case "verification":
				if item.Tag != "验证码" {
					continue
				}
			case "failed":
				if item.DeliveryStatus != "failed" && item.DeliveryStatus != "retrying" {
					continue
				}
			case "other":
				if item.Tag == "验证码" {
					continue
				}
			}
			if q != "" {
				if !strings.Contains(strings.ToLower(item.Body), q) &&
					!strings.Contains(strings.ToLower(item.Sender), q) &&
					!strings.Contains(strings.ToLower(item.Recipient), q) &&
					!strings.Contains(strings.ToLower(item.DeviceName), q) &&
					!strings.Contains(strings.ToLower(item.ID), q) {
					continue
				}
			}
			filtered = append(filtered, item)
		}
		items = filtered
	}
	if page < 1 {
		page = 1
	}
	if pageSize < 1 || pageSize > 200 {
		pageSize = 50
	}
	if len(items) > 0 {
		totalPages := (len(items) + pageSize - 1) / pageSize
		if page > totalPages {
			page = totalPages
		}
	} else {
		page = 1
	}
	start := (page - 1) * pageSize
	end := start + pageSize
	if start > len(items) {
		start = len(items)
	}
	if end > len(items) {
		end = len(items)
	}
	earliest := time.Now()
	if len(s.sms) > 0 {
		earliest = s.sms[len(s.sms)-1].Timestamp
	}
	return model.SMSList{Items: items[start:end], Total: len(items), Page: page, PageSize: pageSize, TotalAll: len(s.sms), Version: s.smsVersionTokenLocked(), EarliestAt: earliest}
}

func (s *Store) DeleteSMS(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	targetID := strings.TrimSpace(id)
	for i, item := range s.sms {
		if item.ID == targetID {
			s.sms = append(s.sms[:i], s.sms[i+1:]...)
			s.smsVersion++
			s.removeSMSDeliveriesLocked(item.ID)
			s.dbDeleteSMSLocked(item.ID)
			s.appendAuditLocked(model.AuditLog{
				ID:               s.nextIDStringLocked("audit"),
				Actor:            "admin",
				DeviceName:       item.DeviceName,
				Action:           "delete_sms",
				ParameterSummary: fmt.Sprintf("%s / from %s", item.ID, item.Sender),
				Result:           "success",
				CreatedAt:        time.Now(),
			})
			s.dbSaveNextIDLocked()
			s.emitEventLocked("sms.deleted", map[string]string{"id": item.ID})
			return nil
		}
	}
	return wrapStoreErr(ErrNotFound, "sms not found")
}

func (s *Store) UpdateSMSDeliveryStatus(id, status, summary string) (model.SMSMessage, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	targetID := strings.TrimSpace(id)
	for i := range s.sms {
		if s.sms[i].ID == targetID {
			updated := s.sms[i]
			updated.DeliveryStatus = status
			updated.DeliverySummary = summary
			if err := s.dbUpsertSMSLocked(updated); err != nil {
				return model.SMSMessage{}, false
			}
			s.sms[i] = updated
			s.smsVersion++
			s.emitEventLocked("sms.updated", updated)
			return updated, true
		}
	}
	return model.SMSMessage{}, false
}

func (s *Store) trustedProfilePhoneByICCIDLocked(deviceID, iccid string) string {
	norm := normalizeICCID(iccid)
	if norm == "" {
		return ""
	}
	for _, p := range s.esimProfiles {
		if (deviceID == "" || p.DeviceID == deviceID) && normalizeICCID(p.ICCID) == norm {
			if manual := strings.TrimSpace(p.PhoneNumber); manual != "" {
				return manual
			}
			if p.PhoneNumberConflict == "" && p.PhoneNumberSource != "stale_modem_cache" {
				if det := strings.TrimSpace(p.DetectedPhoneNumber); det != "" {
					return det
				}
			}
		}
	}
	return ""
}

func (s *Store) deviceHasEsimProfilesLocked(deviceID string) bool {
	for _, p := range s.esimProfiles {
		if p.DeviceID == deviceID {
			return true
		}
	}
	return false
}

func (s *Store) populateSMSRecipientsLocked(items []model.SMSMessage) {
	for i := range items {
		if items[i].Recipient != "" {
			continue
		}
		msgICCID := normalizeICCID(items[i].ICCID)
		if msgICCID != "" {
			if byProfile := s.trustedProfilePhoneByICCIDLocked(items[i].DeviceID, msgICCID); byProfile != "" {
				items[i].Recipient = byProfile
				continue
			}
			if device, ok := s.findDeviceLocked(items[i].DeviceID); ok && normalizeICCID(device.ICCID) == msgICCID {
				items[i].Recipient = device.PhoneNumber
			}
			continue
		}
		// Legacy SMS without recorded ICCID: only backfill from device.PhoneNumber on non-eSIM single-card slots
		// so switching eSIM profiles never retroactively stamps a new profile's number onto older messages.
		if device, ok := s.findDeviceLocked(items[i].DeviceID); ok && !s.deviceHasEsimProfilesLocked(device.ID) {
			items[i].Recipient = device.PhoneNumber
		}
	}
}

func (s *Store) AppriseServices() []model.AppriseService {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]model.AppriseService{}, s.appriseServices...)
}

func (s *Store) CreateAppriseService(req model.CreateAppriseServiceRequest) (model.AppriseService, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	name := strings.TrimSpace(req.Name)
	baseURL := normalizeBaseURL(req.BaseURL)
	if name == "" {
		return model.AppriseService{}, wrapStoreErr(ErrValidation, "name is required")
	}
	if baseURL == "" {
		return model.AppriseService{}, wrapStoreErr(ErrValidation, "baseUrl is required")
	}
	serviceType := normalizeNotificationServiceType(req.Type)
	provider, ok := notify.DefaultClient().Provider(serviceType)
	if !ok {
		return model.AppriseService{}, wrapStoreErr(ErrValidation, fmt.Sprintf("unsupported notification provider: %s", serviceType))
	}
	cfg := normalizeServiceConfig(serviceType, req.Config, req.HermesWebhookSecret, nil)
	if err := provider.ValidateService(baseURL, cfg); err != nil {
		return model.AppriseService{}, wrapStoreErr(ErrValidation, err.Error())
	}
	service := model.AppriseService{
		ID:                   s.nextIDStringLocked("apprise-service"),
		Type:                 serviceType,
		Name:                 name,
		BaseURL:              baseURL,
		NotifyTimeoutSeconds: normalizeNotifyTimeout(req.NotifyTimeoutSeconds),
		Enabled:              req.Enabled,
		Config:               cfg,
		HermesWebhookSecret:  cfg["secret"],
		LastStatus:           "not_tested",
		LastMessage:          "配置已保存，尚未测试连接",
		UpdatedAt:            time.Now(),
	}
	s.appriseServices = append(s.appriseServices, service)
	s.dbUpsertAppriseServiceLocked(service)
	s.appendAuditLocked(model.AuditLog{ID: s.nextIDStringLocked("audit"), Actor: "admin", DeviceName: "-", Action: "create_apprise_service", ParameterSummary: service.Name + " / " + service.BaseURL, Result: "success", CreatedAt: time.Now()})
	s.dbSaveNextIDLocked()
	return service, nil
}

func (s *Store) UpdateAppriseService(id string, req model.UpdateAppriseServiceRequest) (model.AppriseService, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	name := strings.TrimSpace(req.Name)
	baseURL := normalizeBaseURL(req.BaseURL)
	if name == "" {
		return model.AppriseService{}, wrapStoreErr(ErrValidation, "name is required")
	}
	if baseURL == "" {
		return model.AppriseService{}, wrapStoreErr(ErrValidation, "baseUrl is required")
	}
	serviceType := normalizeNotificationServiceType(req.Type)
	provider, ok := notify.DefaultClient().Provider(serviceType)
	if !ok {
		return model.AppriseService{}, wrapStoreErr(ErrValidation, fmt.Sprintf("unsupported notification provider: %s", serviceType))
	}
	for i := range s.appriseServices {
		if s.appriseServices[i].ID == id {
			cfg := normalizeServiceConfig(serviceType, req.Config, req.HermesWebhookSecret, s.appriseServices[i].Config)
			if err := provider.ValidateService(baseURL, cfg); err != nil {
				return model.AppriseService{}, wrapStoreErr(ErrValidation, err.Error())
			}
			s.appriseServices[i].Type = serviceType
			s.appriseServices[i].Name = name
			s.appriseServices[i].BaseURL = baseURL
			s.appriseServices[i].NotifyTimeoutSeconds = normalizeNotifyTimeout(req.NotifyTimeoutSeconds)
			s.appriseServices[i].Enabled = req.Enabled
			s.appriseServices[i].Config = cfg
			s.appriseServices[i].HermesWebhookSecret = cfg["secret"]
			s.appriseServices[i].LastStatus = "not_tested"
			s.appriseServices[i].LastMessage = "配置已保存，尚未测试连接"
			s.appriseServices[i].UpdatedAt = time.Now()
			s.dbUpsertAppriseServiceLocked(s.appriseServices[i])
			for j := range s.appriseTargets {
				if s.appriseTargets[j].ServiceID == id {
					s.appriseTargets[j].ServiceName = name
					s.dbUpsertAppriseTargetLocked(s.appriseTargets[j])
				}
			}
			s.appendAuditLocked(model.AuditLog{ID: s.nextIDStringLocked("audit"), Actor: "admin", DeviceName: "-", Action: "update_apprise_service", ParameterSummary: name + " / " + baseURL, Result: "success", CreatedAt: time.Now()})
			s.dbSaveNextIDLocked()
			return s.appriseServices[i], nil
		}
	}
	return model.AppriseService{}, wrapStoreErr(ErrNotFound, "apprise service not found")
}

func (s *Store) DeleteAppriseService(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, target := range s.appriseTargets {
		if target.ServiceID == id {
			return wrapStoreErr(ErrConflict, "apprise service is used by targets")
		}
	}
	for i, service := range s.appriseServices {
		if service.ID == id {
			s.appriseServices = append(s.appriseServices[:i], s.appriseServices[i+1:]...)
			s.dbDeleteAppriseServiceLocked(id)
			s.appendAuditLocked(model.AuditLog{ID: s.nextIDStringLocked("audit"), Actor: "admin", DeviceName: "-", Action: "delete_apprise_service", ParameterSummary: service.Name, Result: "success", CreatedAt: time.Now()})
			s.dbSaveNextIDLocked()
			return nil
		}
	}
	return wrapStoreErr(ErrNotFound, "apprise service not found")
}

func (s *Store) FindAppriseService(id string) (model.AppriseService, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.findAppriseServiceLocked(id)
}

func (s *Store) UpdateAppriseServiceStatus(id, status, message string) (model.AppriseService, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.appriseServices {
		if s.appriseServices[i].ID == id {
			s.appriseServices[i].LastStatus = status
			s.appriseServices[i].LastMessage = message
			s.appriseServices[i].UpdatedAt = time.Now()
			s.dbUpsertAppriseServiceLocked(s.appriseServices[i])
			return s.appriseServices[i], true
		}
	}
	return model.AppriseService{}, false
}

func (s *Store) AppriseTargets() []model.AppriseTarget {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]model.AppriseTarget{}, s.appriseTargets...)
}

func (s *Store) CreateAppriseTarget(req model.CreateAppriseTargetRequest) (model.AppriseTarget, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	name := strings.TrimSpace(req.Name)
	if name == "" {
		return model.AppriseTarget{}, wrapStoreErr(ErrValidation, "name is required")
	}

	serviceID := strings.TrimSpace(req.ServiceID)
	if serviceID == "" && len(s.appriseServices) > 0 {
		serviceID = s.appriseServices[0].ID
	}
	service, ok := s.findAppriseServiceLocked(serviceID)
	if !ok {
		return model.AppriseTarget{}, wrapStoreErr(ErrValidation, "notification service is required")
	}
	provider, ok := notify.DefaultClient().Provider(service.Type)
	if !ok {
		return model.AppriseTarget{}, wrapStoreErr(ErrValidation, fmt.Sprintf("unsupported notification provider: %s", service.Type))
	}
	cfg := normalizeTargetConfig(service.Type, req.Config, req.ConfigKey, req.Recipient, nil)
	if err := provider.ValidateTarget(cfg); err != nil {
		return model.AppriseTarget{}, wrapStoreErr(ErrValidation, err.Error())
	}
	tags := normalizeTags(req.Tags)
	target := model.AppriseTarget{
		ID:            s.nextIDStringLocked("apprise"),
		ServiceID:     service.ID,
		ServiceName:   service.Name,
		Name:          name,
		Config:        cfg,
		ConfigKey:     firstNonEmpty(cfg["route"], strings.TrimSpace(req.ConfigKey)),
		Recipient:     firstNonEmpty(cfg["recipient"], strings.TrimSpace(req.Recipient)),
		Tags:          tags,
		Enabled:       req.Enabled,
		TitleTemplate: firstNonEmpty(req.TitleTemplate, "短信来自 {{sender}}"),
		BodyTemplate:  firstNonEmpty(req.BodyTemplate, "{{body}}\n\n终端: {{device}}\n时间: {{timestamp}}"),
		LastStatus:    "not_tested",
		Description:   provider.FormatTargetSummary(service.Name, cfg),
	}
	s.appriseTargets = append(s.appriseTargets, target)
	s.dbUpsertAppriseTargetLocked(target)
	s.appendAuditLocked(model.AuditLog{ID: s.nextIDStringLocked("audit"), Actor: "admin", DeviceName: "-", Action: "create_apprise_target", ParameterSummary: target.Name, Result: "success", CreatedAt: time.Now()})
	s.dbSaveNextIDLocked()
	return target, nil
}

func (s *Store) UpdateAppriseTarget(targetID string, req model.CreateAppriseTargetRequest) (model.AppriseTarget, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	name := strings.TrimSpace(req.Name)
	if name == "" {
		return model.AppriseTarget{}, wrapStoreErr(ErrValidation, "name is required")
	}
	service, ok := s.findAppriseServiceLocked(strings.TrimSpace(req.ServiceID))
	if !ok {
		return model.AppriseTarget{}, wrapStoreErr(ErrValidation, "notification service is required")
	}
	provider, ok := notify.DefaultClient().Provider(service.Type)
	if !ok {
		return model.AppriseTarget{}, wrapStoreErr(ErrValidation, fmt.Sprintf("unsupported notification provider: %s", service.Type))
	}
	for i := range s.appriseTargets {
		if s.appriseTargets[i].ID == targetID {
			cfg := normalizeTargetConfig(service.Type, req.Config, req.ConfigKey, req.Recipient, s.appriseTargets[i].Config)
			if err := provider.ValidateTarget(cfg); err != nil {
				return model.AppriseTarget{}, wrapStoreErr(ErrValidation, err.Error())
			}
			tags := normalizeTags(req.Tags)
			s.appriseTargets[i].ServiceID = service.ID
			s.appriseTargets[i].ServiceName = service.Name
			s.appriseTargets[i].Name = name
			s.appriseTargets[i].Config = cfg
			s.appriseTargets[i].ConfigKey = firstNonEmpty(cfg["route"], strings.TrimSpace(req.ConfigKey))
			s.appriseTargets[i].Recipient = firstNonEmpty(cfg["recipient"], strings.TrimSpace(req.Recipient))
			s.appriseTargets[i].Tags = tags
			s.appriseTargets[i].Enabled = req.Enabled
			s.appriseTargets[i].TitleTemplate = firstNonEmpty(req.TitleTemplate, "短信来自 {{sender}}")
			s.appriseTargets[i].BodyTemplate = firstNonEmpty(req.BodyTemplate, "{{body}}\n\n终端: {{device}}\n时间: {{timestamp}}")
			s.appriseTargets[i].Description = provider.FormatTargetSummary(service.Name, cfg)
			s.dbUpsertAppriseTargetLocked(s.appriseTargets[i])
			s.appendAuditLocked(model.AuditLog{ID: s.nextIDStringLocked("audit"), Actor: "admin", DeviceName: "-", Action: "update_apprise_target", ParameterSummary: name, Result: "success", CreatedAt: time.Now()})
			s.dbSaveNextIDLocked()
			return s.appriseTargets[i], nil
		}
	}
	return model.AppriseTarget{}, wrapStoreErr(ErrNotFound, "apprise target not found")
}

func (s *Store) DeleteAppriseTarget(targetID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, target := range s.appriseTargets {
		if target.ID == targetID {
			s.appriseTargets = append(s.appriseTargets[:i], s.appriseTargets[i+1:]...)
			s.dbDeleteAppriseTargetLocked(targetID)
			// Cascade-prune deleted target ID from routing rules and eSIM subscriptions so they remain editable.
			for j := range s.rules {
				if filtered, removed := removeStringItem(s.rules[j].TargetIDs, targetID); removed {
					s.rules[j].TargetIDs = filtered
					s.dbUpsertRuleLocked(s.rules[j])
				}
			}
			for j := range s.esimSubscriptions {
				if filtered, removed := removeStringItem(s.esimSubscriptions[j].TargetIDs, targetID); removed {
					s.esimSubscriptions[j].TargetIDs = filtered
					s.dbUpsertSubscriptionLocked(s.esimSubscriptions[j])
				}
			}
			s.appendAuditLocked(model.AuditLog{ID: s.nextIDStringLocked("audit"), Actor: "admin", DeviceName: "-", Action: "delete_apprise_target", ParameterSummary: target.Name, Result: "success", CreatedAt: time.Now()})
			s.dbSaveNextIDLocked()
			return nil
		}
	}
	return wrapStoreErr(ErrNotFound, "apprise target not found")
}

func removeStringItem(items []string, target string) ([]string, bool) {
	removed := false
	out := make([]string, 0, len(items))
	for _, item := range items {
		if item == target {
			removed = true
			continue
		}
		out = append(out, item)
	}
	return out, removed
}

func (s *Store) UpdateAppriseTargetStatus(targetID, status, description string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.appriseTargets {
		if s.appriseTargets[i].ID == targetID {
			s.appriseTargets[i].LastStatus = status
			s.appriseTargets[i].Description = description
			s.dbUpsertAppriseTargetLocked(s.appriseTargets[i])
			return
		}
	}
}

func (s *Store) FindAppriseTarget(targetID string) (model.AppriseTarget, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, target := range s.appriseTargets {
		if target.ID == targetID {
			return target, true
		}
	}
	return model.AppriseTarget{}, false
}

func RenderAppriseMessage(target model.AppriseTarget, sms model.SMSMessage) (title, body, tag string) {
	titleTemplate := firstNonEmpty(target.TitleTemplate, "短信来自 {{sender}}")
	bodyTemplate := firstNonEmpty(target.BodyTemplate, "{{body}}")
	replacements := map[string]string{
		"{{sender}}":    sms.Sender,
		"{{body}}":      sms.Body,
		"{{device}}":    sms.DeviceName,
		"{{timestamp}}": formatLocalTimestamp(sms.Timestamp),
		"{{tag}}":       sms.Tag,
	}
	for placeholder, value := range replacements {
		titleTemplate = strings.ReplaceAll(titleTemplate, placeholder, value)
		bodyTemplate = strings.ReplaceAll(bodyTemplate, placeholder, value)
	}
	return titleTemplate, bodyTemplate, strings.Join(target.Tags, ",")
}

func formatLocalTimestamp(timestamp time.Time) string {
	if timestamp.IsZero() {
		return ""
	}
	return timestamp.In(time.Local).Format("2006-01-02 15:04:05 MST")
}

func (s *Store) Rules() []model.RoutingRule {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]model.RoutingRule{}, s.rules...)
}

func (s *Store) CreateRoutingRule(req model.CreateRoutingRuleRequest) (model.RoutingRule, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	name := strings.TrimSpace(req.Name)
	if name == "" {
		return model.RoutingRule{}, wrapStoreErr(ErrValidation, "name is required")
	}
	rule, err := s.routingRuleFromRequestLocked("", name, req)
	if err != nil {
		return model.RoutingRule{}, wrapStoreErr(ErrValidation, err.Error())
	}
	rule.ID = s.nextIDStringLocked("rule")
	s.rules = append(s.rules, rule)
	s.dbUpsertRuleLocked(rule)
	s.appendAuditLocked(model.AuditLog{ID: s.nextIDStringLocked("audit"), Actor: "admin", DeviceName: "-", Action: "create_routing_rule", ParameterSummary: rule.Name, Result: "success", CreatedAt: time.Now()})
	s.dbSaveNextIDLocked()
	return rule, nil
}

func (s *Store) UpdateRoutingRule(id string, req model.UpdateRoutingRuleRequest) (model.RoutingRule, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	name := strings.TrimSpace(req.Name)
	if name == "" {
		return model.RoutingRule{}, wrapStoreErr(ErrValidation, "name is required")
	}
	for i := range s.rules {
		if s.rules[i].ID == id {
			rule, err := s.routingRuleFromRequestLocked(id, name, req)
			if err != nil {
				return model.RoutingRule{}, wrapStoreErr(ErrValidation, err.Error())
			}
			s.rules[i] = rule
			s.dbUpsertRuleLocked(rule)
			s.appendAuditLocked(model.AuditLog{ID: s.nextIDStringLocked("audit"), Actor: "admin", DeviceName: "-", Action: "update_routing_rule", ParameterSummary: name, Result: "success", CreatedAt: time.Now()})
			s.dbSaveNextIDLocked()
			return s.rules[i], nil
		}
	}
	return model.RoutingRule{}, wrapStoreErr(ErrNotFound, "routing rule not found")
}

func (s *Store) routingRuleFromRequestLocked(id, name string, req model.CreateRoutingRuleRequest) (model.RoutingRule, error) {
	targetIDs := cleanStrings(req.TargetIDs)
	if len(targetIDs) == 0 {
		return model.RoutingRule{}, errors.New("at least one target is required")
	}
	for _, targetID := range targetIDs {
		found := false
		for _, target := range s.appriseTargets {
			if target.ID == targetID {
				found = true
				break
			}
		}
		if !found {
			return model.RoutingRule{}, fmt.Errorf("target not found: %s", targetID)
		}
	}
	return model.RoutingRule{
		ID: id, Name: name, SenderContains: strings.TrimSpace(req.SenderContains),
		BodyKeywords: cleanStrings(req.BodyKeywords), DeviceIDs: cleanStrings(req.DeviceIDs),
		Tags: cleanStrings(req.Tags), TargetIDs: targetIDs, Enabled: req.Enabled,
	}, nil
}

func cleanStrings(values []string) []string {
	result := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	return result
}

func (s *Store) RoutedAppriseTargets(sms model.SMSMessage) []model.AppriseTarget {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.routedAppriseTargetsLocked(sms)
}

func (s *Store) routedAppriseTargetsLocked(sms model.SMSMessage) []model.AppriseTarget {
	enabledTargets := make(map[string]model.AppriseTarget)
	for _, target := range s.appriseTargets {
		if target.Enabled {
			enabledTargets[target.ID] = target
		}
	}
	hasEnabledRule := false
	selected := make(map[string]struct{})
	for _, rule := range s.rules {
		if !rule.Enabled || len(rule.TargetIDs) == 0 {
			continue
		}
		hasEnabledRule = true
		if routingRuleMatches(rule, sms) {
			for _, targetID := range rule.TargetIDs {
				selected[targetID] = struct{}{}
			}
		}
	}

	result := make([]model.AppriseTarget, 0, len(enabledTargets))
	for _, target := range s.appriseTargets {
		if _, enabled := enabledTargets[target.ID]; !enabled {
			continue
		}
		if !hasEnabledRule {
			result = append(result, target)
			continue
		}
		if _, matched := selected[target.ID]; matched {
			result = append(result, target)
		}
	}
	return result
}

func routingRuleMatches(rule model.RoutingRule, sms model.SMSMessage) bool {
	if sender := strings.ToLower(strings.TrimSpace(rule.SenderContains)); sender != "" && !strings.Contains(strings.ToLower(sms.Sender), sender) {
		return false
	}
	if len(rule.BodyKeywords) > 0 {
		body := strings.ToLower(sms.Body)
		matched := false
		for _, keyword := range rule.BodyKeywords {
			if strings.Contains(body, strings.ToLower(keyword)) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	if len(rule.DeviceIDs) > 0 && !slices.Contains(rule.DeviceIDs, sms.DeviceID) {
		return false
	}
	if len(rule.Tags) > 0 && !containsFold(rule.Tags, sms.Tag) {
		return false
	}
	return true
}

func containsFold(values []string, wanted string) bool {
	for _, value := range values {
		if strings.EqualFold(value, wanted) {
			return true
		}
	}
	return false
}

func (s *Store) DeleteRoutingRule(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, rule := range s.rules {
		if rule.ID == id {
			s.rules = append(s.rules[:i], s.rules[i+1:]...)
			s.dbDeleteRuleLocked(id)
			s.appendAuditLocked(model.AuditLog{ID: s.nextIDStringLocked("audit"), Actor: "admin", DeviceName: "-", Action: "delete_routing_rule", ParameterSummary: rule.Name, Result: "success", CreatedAt: time.Now()})
			s.dbSaveNextIDLocked()
			return nil
		}
	}
	return wrapStoreErr(ErrNotFound, "routing rule not found")
}

func (s *Store) EsimProfiles() []model.EsimProfile {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]model.EsimProfile{}, s.esimProfiles...)
}

func (s *Store) UpdateEsimProfile(id string, req model.UpdateEsimProfileRequest) (model.EsimProfile, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	cleanedSMSC := ""
	if strings.TrimSpace(req.SMSC) != "" {
		var err error
		cleanedSMSC, err = smsc.CleanPhone(req.SMSC)
		if err != nil {
			return model.EsimProfile{}, wrapStoreErr(ErrValidation, fmt.Sprintf("invalid SMSC number: %v", err))
		}
	}

	for i := range s.esimProfiles {
		if s.esimProfiles[i].ID != id {
			continue
		}
		profile := &s.esimProfiles[i]
		profile.Country = strings.TrimSpace(req.Country)
		profile.PhoneNumber = strings.TrimSpace(req.PhoneNumber)
		profile.SMSC = cleanedSMSC
		if req.CellularAnchor != nil {
			profile.CellularAnchor = *req.CellularAnchor
			if *req.CellularAnchor {
				for k := range s.esimProfiles {
					if k != i && s.esimProfiles[k].DeviceID == profile.DeviceID && s.esimProfiles[k].CellularAnchor {
						s.esimProfiles[k].CellularAnchor = false
						s.dbUpsertEsimProfileLocked(s.esimProfiles[k])
					}
				}
			}
		}
		if profile.PhoneNumber != "" {
			profile.PhoneNumberSource = "manual"
			profile.PhoneNumberConflict = ""
		} else if profile.PhoneNumberSource == "manual" {
			profile.PhoneNumberSource = ""
		}
		if device, found := s.findDeviceLocked(profile.DeviceID); found {
			// Only update the live device record when editing the currently active SIM/eSIM profile on that slot;
			// editing an inactive profile must never touch or corrupt the active profile's detected phone or device fields.
			if normalizeICCID(profile.ICCID) != "" && normalizeICCID(profile.ICCID) == normalizeICCID(device.ICCID) {
				devChanged := s.applyProfilePhoneNumberLocked(&device)
				if cleanedSMSC != "" && device.SMSC != cleanedSMSC {
					device.SMSC = cleanedSMSC
					devChanged = true
				}
				if devChanged {
					s.upsertDeviceLocked(device)
					s.dbUpsertDeviceLocked(device)
					s.emitEventLocked("device.updated", device)
				}
			}
		}
		s.dbUpsertEsimProfileLocked(*profile)
		s.emitEventLocked("esim.profiles_updated", map[string]string{"deviceId": profile.DeviceID, "profileId": profile.ID})
		for j := range s.esimSubscriptions {
			if s.esimSubscriptions[j].ProfileID == profile.ID {
				s.esimSubscriptions[j].Country = profile.Country
				s.esimSubscriptions[j].UpdatedAt = time.Now()
				s.dbUpsertSubscriptionLocked(s.esimSubscriptions[j])
			}
		}
		s.appendAuditLocked(model.AuditLog{ID: s.nextIDStringLocked("audit"), Actor: "admin", DeviceName: profile.DeviceID, Action: "update_esim_profile", ParameterSummary: profile.ICCID, Result: "success", CreatedAt: time.Now()})
		s.dbSaveNextIDLocked()
		s.emitEventLocked("esim.profiles_updated", *profile)
		return *profile, nil
	}
	return model.EsimProfile{}, wrapStoreErr(ErrNotFound, "esim profile not found")
}

func (s *Store) ActiveProfileSMSC(deviceID, iccid string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	device, ok := s.findDeviceLocked(deviceID)
	if !ok {
		return ""
	}
	if strings.TrimSpace(iccid) != "" {
		device.ICCID = iccid
	}
	return s.activeProfileSMSCLocked(device)
}

func (s *Store) DeleteEsimProfile(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	targetID := strings.TrimSpace(id)
	targetIdx := -1
	for i := range s.esimProfiles {
		if s.esimProfiles[i].ID == targetID {
			targetIdx = i
			break
		}
	}
	if targetIdx < 0 {
		return wrapStoreErr(ErrNotFound, "esim profile not found")
	}
	profile := s.esimProfiles[targetIdx]
	if profile.Available {
		return wrapStoreErr(ErrValidation, "该 eSIM 仍在卡内，请先在「eSIM 工作台」删除卡内 Profile 后再移除台账记录")
	}

	deviceName := profile.DeviceID
	if dev, ok := s.findDeviceLocked(profile.DeviceID); ok {
		deviceName = dev.Name
	}

	var removedSubIDs []string
	keptSubs := make([]model.EsimSubscription, 0, len(s.esimSubscriptions))
	for _, sub := range s.esimSubscriptions {
		if sub.ProfileID == profile.ID {
			removedSubIDs = append(removedSubIDs, sub.ID)
			continue
		}
		keptSubs = append(keptSubs, sub)
	}

	now := time.Now()
	candidateNextID := s.nextID + 1
	audit := model.AuditLog{
		ID:               fmt.Sprintf("audit-%d", candidateNextID),
		Actor:            "admin",
		DeviceName:       deviceName,
		Action:           "delete_esim_profile_record",
		ParameterSummary: firstNonEmpty(profile.ICCID, profile.ID),
		Result:           "success",
		CreatedAt:        now,
	}
	keptAudit, pruneAuditIDs := planAuditRetention(s.audit, audit)
	if err := s.dbDeleteEsimProfileWithAuditLocked(profile.ID, removedSubIDs, audit, candidateNextID, pruneAuditIDs); err != nil {
		return fmt.Errorf("delete esim profile failed: %w", err)
	}

	s.nextID = candidateNextID
	s.esimProfiles = append(s.esimProfiles[:targetIdx], s.esimProfiles[targetIdx+1:]...)
	if profNorm := normalizeICCID(profile.ICCID); profNorm != "" {
		s.vowifiConfigs = slices.DeleteFunc(s.vowifiConfigs, func(c model.VoWiFiConfig) bool {
			if c.DeviceID == profile.DeviceID && normalizeICCID(c.ICCID) == profNorm {
				s.dbDeleteVoWiFiConfigKeyLocked(vowifiConfigDBKey(c))
				return true
			}
			return false
		})
	}
	s.esimSubscriptions = keptSubs
	s.audit = keptAudit
	s.emitEventLocked("esim.profiles_updated", map[string]string{"deviceId": profile.DeviceID, "deletedId": profile.ID})
	s.emitEventLocked("audit.created", audit)
	return nil
}

func (s *Store) activeProfileSMSCLocked(device model.Device) string {
	targetICCID := normalizeICCID(device.ICCID)
	if targetICCID == "" {
		return ""
	}
	for _, profile := range s.esimProfiles {
		if profile.DeviceID == device.ID && profile.Available && normalizeICCID(profile.ICCID) == targetICCID {
			return strings.TrimSpace(profile.SMSC)
		}
	}
	return ""
}

func (s *Store) ReplaceTerminalEsimProfiles(req model.TerminalEsimProfilesRequest) ([]model.EsimProfile, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	device, ok := s.findDeviceLocked(req.DeviceID)
	if !ok {
		return nil, wrapStoreErr(ErrNotFound, "device not found")
	}
	now := time.Now()
	seen := make(map[string]bool)
	profiles := make([]model.EsimProfile, 0, len(req.Profiles))
	for _, item := range req.Profiles {
		iccid := strings.TrimSpace(item.ICCID)
		aid := strings.TrimSpace(item.AID)
		if iccid == "" && aid == "" {
			continue
		}
		index := -1
		for i := range s.esimProfiles {
			if (iccid != "" && s.esimProfiles[i].ICCID == iccid) || (iccid == "" && aid != "" && s.esimProfiles[i].AID == aid) {
				index = i
				break
			}
		}
		if index < 0 {
			idPart := firstNonEmpty(iccid, aid)
			s.esimProfiles = append(s.esimProfiles, model.EsimProfile{ID: "profile-" + sanitizeIDPart(idPart)})
			index = len(s.esimProfiles) - 1
		}
		profile := &s.esimProfiles[index]
		profile.DeviceID = device.ID
		profile.ICCID = iccid
		profile.AID = aid
		profile.Nickname = strings.TrimSpace(item.Nickname)
		profile.Provider = strings.TrimSpace(item.Provider)
		profile.ProfileName = strings.TrimSpace(item.ProfileName)
		profile.State = normalizeProfileState(item.State)
		profile.Available = true
		profile.MissingSince = time.Time{}
		profile.LastSeenAt = now
		seen[profile.ID] = true
		profiles = append(profiles, *profile)
	}
	for i := range s.esimProfiles {
		profile := &s.esimProfiles[i]
		if profile.DeviceID != device.ID || seen[profile.ID] {
			continue
		}
		profile.Available = false
		profile.State = "missing"
		if profile.MissingSince.IsZero() {
			profile.MissingSince = now
		}
	}
	enabledICCID := ""
	for _, item := range req.Profiles {
		if normalizeProfileState(item.State) == "enabled" && strings.TrimSpace(item.ICCID) != "" {
			enabledICCID = strings.TrimSpace(item.ICCID)
			break
		}
	}
	deviceUpdated := false
	if enabledICCID != "" {
		if normalizeICCID(enabledICCID) != normalizeICCID(device.ICCID) {
			// Authoritative eUICC ListProfiles reports a newly enabled profile; immediately invalidate old SIM identity.
			device.ICCID = enabledICCID
			device.IMSI = ""
			device.SMSC = ""
			device.Operator = ""
			device.PhoneNumber = ""
			deviceUpdated = true
		}
	} else {
		// The modem can briefly report every profile as disabled after a switch.
		// Heartbeat ICCID represents the active SIM identity and is authoritative in that transient state.
		s.updateEnabledProfileLocked(device)
	}
	if s.applyProfilePhoneNumberLocked(&device) {
		deviceUpdated = true
	}
	if deviceUpdated {
		s.upsertDeviceLocked(device)
		s.dbUpsertDeviceLocked(device)
		s.emitEventLocked("device.updated", device)
	}
	profiles = profiles[:0]
	for _, profile := range s.esimProfiles {
		if profile.DeviceID == device.ID {
			s.dbUpsertEsimProfileLocked(profile)
		}
		if profile.DeviceID == device.ID && seen[profile.ID] {
			profiles = append(profiles, profile)
		}
	}
	for i := range s.esimSubscriptions {
		sub := &s.esimSubscriptions[i]
		profile, found := s.findEsimProfileLocked(sub.ProfileID)
		if !found {
			continue
		}
		if sub.DeviceID != profile.DeviceID {
			oldDevice := sub.DeviceID
			sub.DeviceID = profile.DeviceID
			if owner, found := s.findDeviceLocked(profile.DeviceID); found {
				sub.DeviceName = owner.Name
			}
			s.appendLogLocked(model.LogEntry{ID: s.nextIDStringLocked("log"), DeviceID: profile.DeviceID, DeviceName: sub.DeviceName, Level: "info", Message: fmt.Sprintf("eSIM profile moved from %s to %s", oldDevice, profile.DeviceID), CreatedAt: now})
		}
		if !profile.Available {
			sub.Status = "profile_missing"
		} else if sub.Enabled && sub.Status == "profile_missing" {
			sub.Status = "scheduled"
		}
		sub.Country = profile.Country
		sub.UpdatedAt = now
		s.dbUpsertSubscriptionLocked(*sub)
	}
	s.appendLogLocked(model.LogEntry{ID: s.nextIDStringLocked("log"), DeviceID: device.ID, DeviceName: device.Name, Level: "info", Message: fmt.Sprintf("eSIM profiles uploaded count=%d", len(profiles)), CreatedAt: now})
	s.dbSaveNextIDLocked()
	s.emitEventLocked("esim.profiles_updated", map[string]string{"deviceId": device.ID})
	return append([]model.EsimProfile{}, profiles...), nil
}

func (s *Store) EsimTasks() []model.EsimTask {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]model.EsimTask{}, s.esimTasks...)
}

func (s *Store) HasActiveEsimTask(deviceID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	targetID := strings.TrimSpace(deviceID)
	if dev, ok := s.findDeviceLocked(targetID); ok {
		targetID = dev.ID
	}
	now := time.Now()
	for _, task := range s.esimTasks {
		if task.DeviceID != targetID {
			continue
		}
		if task.Status != "pending" && task.Status != "running" {
			continue
		}
		ref := task.UpdatedAt
		if ref.IsZero() {
			ref = task.CreatedAt
		}
		if !ref.IsZero() && now.Sub(ref) > 12*time.Minute {
			continue
		}
		return true
	}
	return false
}

func (s *Store) CreateEsimTask(req model.CreateEsimTaskRequest) (model.EsimTask, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	device, ok := s.findDeviceLocked(req.DeviceID)
	if !ok {
		return model.EsimTask{}, wrapStoreErr(ErrNotFound, "device not found")
	}
	if deviceStatusAt(device, time.Now()) != "online" {
		return model.EsimTask{}, wrapStoreErr(ErrConflict, "terminal is offline")
	}
	if s.isVoWiFiCardBorrowing != nil && s.isVoWiFiCardBorrowing(device.ID) {
		return model.EsimTask{}, wrapStoreErr(ErrConflict, "该插槽正在临时借用 eUICC 芯片进行 Wi-Fi Calling 鉴权，请等待约 20 秒鉴权归位后再启动下载")
	}
	activationCode := strings.TrimSpace(req.ActivationCode)
	if !strings.HasPrefix(strings.ToUpper(activationCode), "LPA:1$") {
		return model.EsimTask{}, wrapStoreErr(ErrValidation, "activationCode must use the LPA:1$ format")
	}
	for _, existing := range s.esimTasks {
		if existing.DeviceID == device.ID && (existing.Status == "pending" || existing.Status == "running") {
			return model.EsimTask{}, wrapStoreErr(ErrConflict, "another eSIM download is already running on this terminal")
		}
	}
	auditID := s.nextIDStringLocked("audit")
	now := time.Now()
	initialStage := "等待 LPA 启动"
	task := model.EsimTask{
		ID: s.nextIDStringLocked("esim-task"), DeviceID: device.ID, AuditID: auditID, Type: "download_profile",
		Status: "pending", Stage: initialStage, Progress: 0, CreatedAt: now, UpdatedAt: now,
		History: []model.EsimTaskEvent{{Status: "pending", Stage: initialStage, Progress: 0, CreatedAt: now}},
	}
	s.esimTasks = append([]model.EsimTask{task}, s.esimTasks...)
	s.dbUpsertEsimTaskLocked(task)
	if len(s.esimTasks) > maxRetainedEsimTasks {
		for _, old := range s.esimTasks[maxRetainedEsimTasks:] {
			if s.db != nil {
				_, _ = s.db.Exec(`DELETE FROM esim_tasks WHERE id = ?`, old.ID)
			}
		}
		s.esimTasks = s.esimTasks[:maxRetainedEsimTasks]
	}
	s.appendAuditLocked(model.AuditLog{
		ID: auditID, Actor: "admin", DeviceName: device.Name,
		Action: "esim_download_profile", ParameterSummary: maskActivationCode(activationCode),
		Result: "pending", CreatedAt: now,
	})
	s.dbSaveNextIDLocked()
	s.emitEventLocked("esim.task_updated", task)
	return task, nil
}

func (s *Store) UpdateEsimTask(id, status, stage string, progress int) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if progress < 0 {
		progress = 0
	}
	if progress > 100 {
		progress = 100
	}
	for i := range s.esimTasks {
		if s.esimTasks[i].ID != id {
			continue
		}
		task := &s.esimTasks[i]
		task.Status = status
		task.Stage = stage
		task.Progress = progress
		now := time.Now()
		task.UpdatedAt = now
		if len(task.History) == 0 || task.History[len(task.History)-1].Status != status || task.History[len(task.History)-1].Stage != stage || task.History[len(task.History)-1].Progress != progress {
			task.History = append(task.History, model.EsimTaskEvent{Status: status, Stage: stage, Progress: progress, CreatedAt: now})
		}
		s.dbUpsertEsimTaskLocked(*task)
		for j := range s.audit {
			if s.audit[j].ID == s.esimTasks[i].AuditID {
				s.audit[j].Result = status
				s.dbUpsertAuditLocked(s.audit[j])
				break
			}
		}
		s.emitEventLocked("esim.task_updated", *task)
		return nil
	}
	return wrapStoreErr(ErrNotFound, "eSIM task not found")
}

func (s *Store) EsimSubscriptions() []model.EsimSubscription {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]model.EsimSubscription{}, s.esimSubscriptions...)
}

func (s *Store) CreateEsimSubscription(req model.CreateEsimSubscriptionRequest) (model.EsimSubscription, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	profile, ok := s.findEsimProfileLocked(req.ProfileID)
	if !ok {
		return model.EsimSubscription{}, wrapStoreErr(ErrNotFound, "esim profile not found")
	}
	for _, sub := range s.esimSubscriptions {
		if sub.ProfileID == profile.ID {
			return model.EsimSubscription{}, wrapStoreErr(ErrConflict, "subscription already exists for profile")
		}
	}
	device, _ := s.findDeviceLocked(profile.DeviceID)
	now := time.Now()
	subType := normalizeSubscriptionType(req.Type)
	if req.Enabled && subType == "data_keepalive" && !deviceSupportsDataPing(device) {
		return model.EsimSubscription{}, wrapStoreErr(ErrValidation, "当前终端模组不支持蜂窝流量 Ping 保活（未适配 AT Ping 指令），请改用「自动短信保活」或「充值提醒」")
	}
	intervalDays := clampPositive(req.IntervalDays, 30)
	startAt := req.StartAt
	if startAt.IsZero() {
		startAt = now
	}
	targetIDs, err := s.validateSubscriptionTargetsLocked(req.TargetIDs)
	if err != nil {
		return model.EsimSubscription{}, wrapStoreErr(ErrValidation, err.Error())
	}
	sub := model.EsimSubscription{
		ID:               s.nextIDStringLocked("sub"),
		ProfileID:        profile.ID,
		ProfileName:      firstNonEmpty(profile.Nickname, profile.ProfileName),
		ICCID:            profile.ICCID,
		DeviceID:         profile.DeviceID,
		DeviceName:       firstNonEmpty(device.Name, profile.DeviceID),
		Country:          profile.Country,
		Enabled:          req.Enabled,
		Type:             subType,
		IntervalDays:     intervalDays,
		StartAt:          startAt,
		RechargeAmount:   strings.TrimSpace(req.RechargeAmount),
		KeepaliveNumber:  strings.TrimSpace(req.KeepaliveNumber),
		KeepaliveMessage: firstNonEmpty(req.KeepaliveMessage, "keepalive"),
		TargetIDs:        targetIDs,
		NextRunAt:        initialSubscriptionRun(startAt, intervalDays, now),
		Status:           profileSubscriptionStatus(profile, req.Enabled),
		Note:             strings.TrimSpace(req.Note),
		UpdatedAt:        now,
	}
	s.esimSubscriptions = append(s.esimSubscriptions, sub)
	s.dbUpsertSubscriptionLocked(sub)
	s.appendAuditLocked(model.AuditLog{ID: s.nextIDStringLocked("audit"), Actor: "admin", DeviceName: sub.DeviceName, Action: "create_esim_subscription", ParameterSummary: sub.ProfileName, Result: "success", CreatedAt: now})
	s.dbSaveNextIDLocked()
	return sub, nil
}

func (s *Store) UpdateEsimSubscription(id string, req model.UpdateEsimSubscriptionRequest) (model.EsimSubscription, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for i := range s.esimSubscriptions {
		if s.esimSubscriptions[i].ID == id {
			sub := &s.esimSubscriptions[i]
			var targetIDs []string
			if req.Enabled {
				var err error
				targetIDs, err = s.validateSubscriptionTargetsLocked(req.TargetIDs)
				if err != nil {
					return model.EsimSubscription{}, wrapStoreErr(ErrValidation, err.Error())
				}
			} else {
				// Pausing/disabling a legacy subscription must never be blocked by deleted targets or changed hardware.
				targetIDs = s.filterExistingTargetIDsLocked(req.TargetIDs)
				if len(targetIDs) == 0 {
					targetIDs = s.filterExistingTargetIDsLocked(sub.TargetIDs)
				}
			}
			now := time.Now()
			nextType := normalizeSubscriptionType(req.Type)
			if req.Enabled && nextType == "data_keepalive" {
				if device, found := s.findDeviceLocked(sub.DeviceID); found && !deviceSupportsDataPing(device) {
					return model.EsimSubscription{}, wrapStoreErr(ErrValidation, "当前终端模组不支持蜂窝流量 Ping 保活（未适配 AT Ping 指令），请改用「自动短信保活」或「充值提醒」")
				}
			}
			sub.Enabled = req.Enabled
			sub.Type = nextType
			sub.IntervalDays = clampPositive(req.IntervalDays, 30)
			sub.StartAt = req.StartAt
			if sub.StartAt.IsZero() {
				sub.StartAt = now
			}
			sub.RechargeAmount = strings.TrimSpace(req.RechargeAmount)
			sub.KeepaliveNumber = strings.TrimSpace(req.KeepaliveNumber)
			sub.KeepaliveMessage = firstNonEmpty(req.KeepaliveMessage, "keepalive")
			sub.TargetIDs = targetIDs
			sub.NextRunAt = initialSubscriptionRun(sub.StartAt, sub.IntervalDays, now)
			sub.Status = "scheduled"
			if !sub.Enabled {
				sub.Status = "disabled"
			} else if profile, found := s.findEsimProfileLocked(sub.ProfileID); found && !profile.Available {
				sub.Status = "profile_missing"
			}
			sub.Note = strings.TrimSpace(req.Note)
			sub.UpdatedAt = now
			s.dbUpsertSubscriptionLocked(*sub)
			s.appendAuditLocked(model.AuditLog{ID: s.nextIDStringLocked("audit"), Actor: "admin", DeviceName: sub.DeviceName, Action: "update_esim_subscription", ParameterSummary: sub.ProfileName, Result: "success", CreatedAt: now})
			s.dbSaveNextIDLocked()
			return *sub, nil
		}
	}
	return model.EsimSubscription{}, wrapStoreErr(ErrNotFound, "subscription not found")
}

func (s *Store) DeleteEsimSubscription(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	for i, sub := range s.esimSubscriptions {
		if sub.ID != id {
			continue
		}
		s.esimSubscriptions = append(s.esimSubscriptions[:i], s.esimSubscriptions[i+1:]...)
		s.dbDeleteSubscriptionLocked(id)
		s.appendAuditLocked(model.AuditLog{ID: s.nextIDStringLocked("audit"), Actor: "admin", DeviceName: sub.DeviceName, Action: "delete_esim_subscription", ParameterSummary: sub.ProfileName, Result: "success", CreatedAt: time.Now()})
		s.dbSaveNextIDLocked()
		return nil
	}
	return wrapStoreErr(ErrNotFound, "subscription not found")
}

func (s *Store) SubscriptionAppriseTargets(targetIDs []string) []model.AppriseTarget {
	s.mu.Lock()
	defer s.mu.Unlock()

	selected := make(map[string]struct{}, len(targetIDs))
	for _, id := range targetIDs {
		selected[id] = struct{}{}
	}
	targets := make([]model.AppriseTarget, 0, len(s.appriseTargets))
	for _, target := range s.appriseTargets {
		if !target.Enabled {
			continue
		}
		if len(selected) == 0 {
			targets = append(targets, target)
			continue
		}
		if _, ok := selected[target.ID]; ok {
			targets = append(targets, target)
		}
	}
	return targets
}

func (s *Store) filterExistingTargetIDsLocked(values []string) []string {
	cleaned := cleanStrings(values)
	if len(cleaned) == 0 {
		return nil
	}
	existing := make(map[string]struct{}, len(s.appriseTargets))
	for _, target := range s.appriseTargets {
		existing[target.ID] = struct{}{}
	}
	out := make([]string, 0, len(cleaned))
	for _, id := range cleaned {
		if _, ok := existing[id]; ok {
			out = append(out, id)
		}
	}
	return out
}

func (s *Store) validateSubscriptionTargetsLocked(values []string) ([]string, error) {
	targetIDs := cleanStrings(values)
	if len(targetIDs) == 0 {
		return nil, errors.New("at least one notification target is required")
	}
	for _, targetID := range targetIDs {
		found := false
		for _, target := range s.appriseTargets {
			if target.ID == targetID {
				found = true
				break
			}
		}
		if !found {
			return nil, fmt.Errorf("notification target not found: %s", targetID)
		}
	}
	return targetIDs, nil
}

func deviceSupportsDataPing(device model.Device) bool {
	if device.Capabilities != nil {
		if device.Capabilities.DataPingState == model.CapabilityUnsupported {
			return false
		}
		if device.Capabilities.DataPingState == model.CapabilitySupported {
			return true
		}
		return device.Capabilities.DataPing
	}
	upper := strings.ToUpper(strings.TrimSpace(device.HardwareModel))
	if upper == "" {
		return true
	}
	if strings.Contains(upper, "ML307") || strings.Contains(upper, "ML302") || strings.Contains(upper, "ML305") || strings.Contains(upper, "CMIOT") {
		return true
	}
	return false
}

func (s *Store) StartKeepaliveRun(sub model.EsimSubscription) (model.EsimKeepaliveRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, run := range s.keepaliveRuns {
		if run.SubscriptionID == sub.ID && run.Stage != "completed" && run.Stage != "failed" {
			return run, nil
		}
	}
	device, ok := s.findDeviceLocked(sub.DeviceID)
	if !ok {
		return model.EsimKeepaliveRun{}, wrapStoreErr(ErrNotFound, "device not found")
	}
	if strings.TrimSpace(sub.ICCID) == "" {
		return model.EsimKeepaliveRun{}, wrapStoreErr(ErrValidation, "target profile ICCID is required")
	}
	now := time.Now()
	keepaliveType := sub.Type
	if keepaliveType != "data_keepalive" {
		keepaliveType = "sms_keepalive"
	}
	run := model.EsimKeepaliveRun{
		ID: s.nextIDStringLocked("keepalive"), SubscriptionID: sub.ID, KeepaliveType: keepaliveType, DeviceID: sub.DeviceID,
		TargetProfileID: sub.ProfileID, TargetICCID: sub.ICCID, OriginalICCID: strings.TrimSpace(device.ICCID),
		Phone: sub.KeepaliveNumber, Message: sub.KeepaliveMessage, TargetIDs: append([]string{}, sub.TargetIDs...),
		Stage: "pending", CreatedAt: now, UpdatedAt: now,
	}
	if run.OriginalICCID == "" {
		run.Stage = "failed"
		run.Error = "无法识别当前活跃 Profile，已拒绝自动切换"
	} else if keepaliveType == "data_keepalive" && !deviceSupportsDataPing(device) {
		run.Stage = "failed"
		run.Error = "当前终端模组不支持蜂窝流量 Ping 保活，已在切卡前终止任务以避免不必要断网"
	}
	s.keepaliveRuns = append(s.keepaliveRuns, run)
	s.dbUpsertKeepaliveRunLocked(run)
	if len(s.keepaliveRuns) > maxRetainedKeepaliveRuns {
		drop := len(s.keepaliveRuns) - maxRetainedKeepaliveRuns
		evictBy := func(requireNotified bool) {
			if drop <= 0 {
				return
			}
			kept := make([]model.EsimKeepaliveRun, 0, len(s.keepaliveRuns))
			for _, item := range s.keepaliveRuns {
				isTerminal := item.Stage == "completed" || item.Stage == "failed"
				if drop > 0 && isTerminal && (!requireNotified || item.NotificationSent) {
					if s.db != nil {
						_, _ = s.db.Exec(`DELETE FROM keepalive_runs WHERE id = ?`, item.ID)
					}
					drop--
					continue
				}
				kept = append(kept, item)
			}
			s.keepaliveRuns = kept
		}
		evictBy(true)
		evictBy(false)
	}
	s.dbSaveNextIDLocked()
	return run, nil
}

func (s *Store) HasActiveKeepaliveRun(deviceID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	targetID := strings.TrimSpace(deviceID)
	if dev, ok := s.findDeviceLocked(targetID); ok {
		targetID = dev.ID
	}
	now := time.Now()
	for _, run := range s.keepaliveRuns {
		if run.DeviceID != targetID {
			continue
		}
		if run.Stage == "completed" || run.Stage == "failed" {
			continue
		}
		if !run.CreatedAt.IsZero() && now.Sub(run.CreatedAt) > keepaliveOverallTimeout {
			continue
		}
		return true
	}
	return false
}

func (s *Store) AdvanceKeepaliveRuns() []model.EsimKeepaliveRun {
	s.mu.Lock()
	defer s.mu.Unlock()

	completed := make([]model.EsimKeepaliveRun, 0)
	idChanged := false
	now := time.Now()
	for i := range s.keepaliveRuns {
		run := &s.keepaliveRuns[i]
		if run.Stage == "completed" || run.Stage == "failed" {
			if !run.NotificationSent {
				expired := !run.UpdatedAt.IsZero() && now.Sub(run.UpdatedAt) > maxKeepaliveNotificationAge
				if run.NotificationAttempts >= maxKeepaliveNotificationAttempts || expired {
					run.NotificationSent = true
					s.dbUpsertKeepaliveRunLocked(*run)
					continue
				}
				completed = append(completed, *run)
			}
			continue
		}
		device, ok := s.findDeviceLocked(run.DeviceID)
		if !ok {
			run.Stage, run.Error = "failed", "终端不存在"
			run.UpdatedAt = now
			s.dbUpsertKeepaliveRunLocked(*run)
			completed = append(completed, *run)
			continue
		}
		// Guard against wedged runs when a modem disconnects mid-switch
		if !run.CreatedAt.IsZero() && now.Sub(run.CreatedAt) > keepaliveOverallTimeout {
			run.Stage = "failed"
			if run.Error == "" {
				run.Error = "保活任务执行超时"
			}
			run.UpdatedAt = now
			s.dbUpsertKeepaliveRunLocked(*run)
			completed = append(completed, *run)
			continue
		}

		prevStage := run.Stage
		prevCmd := run.CommandID
		prevErr := run.Error
		switch run.Stage {
		case "pending":
			if run.KeepaliveType == "data_keepalive" && !deviceSupportsDataPing(device) {
				run.Stage = "failed"
				run.Error = "当前终端模组不支持蜂窝流量 Ping 保活，已在切卡前终止任务以避免不必要断网"
			} else if normalizeICCID(run.OriginalICCID) == normalizeICCID(run.TargetICCID) {
				run.Stage = "ready_to_send"
			} else if run.KeepaliveType == "sms_keepalive" && s.isVoWiFiLineOnline != nil && s.isVoWiFiLineOnline(device.ID, run.TargetICCID) {
				// Target standby profile already has a live Resident VoWiFi IMS tunnel: send keepalive SMS directly over IMS without physical card switching!
				run.VoWiFiShortcut = true
				run.Stage = "ready_to_send"
			} else if s.isVoWiFiCardBorrowing != nil && s.isVoWiFiCardBorrowing(device.ID) {
				// Slot is temporarily borrowing eUICC for VoWiFi EAP-AKA; wait until anchor card is restored before switching!
				continue
			} else {
				cmd := s.createKeepaliveCommandLocked(device, "esim_enable_profile", map[string]interface{}{"iccid": run.TargetICCID, "keepaliveRunId": run.ID})
				run.CommandID, run.Stage = cmd.ID, "switching_to_target"
				idChanged = true
			}
		case "switching_to_target":
			cmd, found := s.findCommandLocked(run.CommandID)
			if found && commandFailed(cmd.Status) {
				run.Error = "切换到保活 Profile 失败：" + cmd.Result
				if device.ICCID != "" && normalizeICCID(device.ICCID) != normalizeICCID(run.OriginalICCID) {
					run.CommandID, run.Stage = "", "ready_to_restore"
				} else {
					run.Stage = "failed"
				}
			} else if normalizeICCID(device.ICCID) == normalizeICCID(run.TargetICCID) && found && commandSucceeded(cmd.Status) {
				run.CommandID, run.Stage = "", "ready_to_send"
			}
		case "ready_to_send":
			var cmd model.DeviceCommand
			if run.KeepaliveType == "data_keepalive" {
				if !deviceSupportsDataPing(device) {
					run.Error = "当前终端模组不支持蜂窝流量 Ping 保活，已中止发包"
					if device.ICCID != "" && normalizeICCID(device.ICCID) != normalizeICCID(run.OriginalICCID) {
						run.CommandID, run.Stage = "", "ready_to_restore"
					} else {
						run.Stage = "failed"
					}
					break
				}
				payload := map[string]interface{}{
					"host":           firstNonEmpty(run.Phone, "1.1.1.1"),
					"mode":           firstNonEmpty(run.Message, "60KB"),
					"keepaliveRunId": run.ID,
				}
				cmd = s.createKeepaliveCommandLocked(device, "data_keepalive", payload)
			} else {
				payload := map[string]interface{}{
					"phone":          run.Phone,
					"body":           run.Message,
					"iccid":          run.TargetICCID,
					"keepaliveRunId": run.ID,
				}
				if profile, found := s.findEsimProfileLocked(run.TargetProfileID); found && strings.TrimSpace(profile.SMSC) != "" {
					payload["smsc"] = strings.TrimSpace(profile.SMSC)
				}
				cmd = s.createKeepaliveCommandLocked(device, "send_sms", payload)
			}
			run.CommandID, run.Stage = cmd.ID, "sending_sms"
			idChanged = true
		case "sending_sms":
			cmd, found := s.findCommandLocked(run.CommandID)
			if !found || (!commandSucceeded(cmd.Status) && !commandFailed(cmd.Status)) {
				break
			}
			run.SMSResult = cmd.Result
			if commandFailed(cmd.Status) {
				if run.KeepaliveType == "data_keepalive" {
					run.Error = "蜂窝流量 Ping 保活失败：" + cmd.Result
				} else if cmd.Status == "submitted_unconfirmed" {
					run.Error = "保活短信已提交但未收到运营商确认（请勿立即重发）：" + cmd.Result
				} else {
					run.Error = "保活短信发送失败：" + cmd.Result
				}
			}
			if !run.VoWiFiShortcut && device.ICCID != "" && normalizeICCID(device.ICCID) != normalizeICCID(run.OriginalICCID) {
				run.CommandID, run.Stage = "", "ready_to_restore"
			} else if run.Error == "" {
				run.Stage = "completed"
			} else {
				run.Stage = "failed"
			}
		case "ready_to_restore":
			cmd := s.createKeepaliveCommandLocked(device, "esim_enable_profile", map[string]interface{}{"iccid": run.OriginalICCID, "keepaliveRunId": run.ID})
			run.CommandID, run.Stage = cmd.ID, "restoring_profile"
			idChanged = true
		case "restoring_profile":
			cmd, found := s.findCommandLocked(run.CommandID)
			if found && commandFailed(cmd.Status) {
				run.Stage = "failed"
				prefix := ""
				if run.Error != "" {
					prefix = run.Error + "；"
				}
				run.Error = prefix + "切回原 Profile 失败：" + cmd.Result
			} else if normalizeICCID(device.ICCID) == normalizeICCID(run.OriginalICCID) && found && commandSucceeded(cmd.Status) {
				if run.Error == "" {
					run.Stage = "completed"
				} else {
					run.Stage = "failed"
				}
			}
		}
		if run.Stage != prevStage || run.CommandID != prevCmd || run.Error != prevErr {
			run.UpdatedAt = now
			s.dbUpsertKeepaliveRunLocked(*run)
		}
		if run.Stage == "completed" || run.Stage == "failed" {
			completed = append(completed, *run)
		}
	}
	if idChanged {
		s.dbSaveNextIDLocked()
	}
	return completed
}

func (s *Store) MarkKeepaliveRunNotified(id string) {
	s.RecordKeepaliveNotificationAttempt(id, true)
}

func (s *Store) RecordKeepaliveNotificationAttempt(id string, sent bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.keepaliveRuns {
		if s.keepaliveRuns[i].ID == id {
			s.keepaliveRuns[i].NotificationAttempts++
			if sent || s.keepaliveRuns[i].NotificationAttempts >= maxKeepaliveNotificationAttempts {
				s.keepaliveRuns[i].NotificationSent = true
			}
			s.dbUpsertKeepaliveRunLocked(s.keepaliveRuns[i])
			return
		}
	}
}

func (s *Store) createKeepaliveCommandLocked(device model.Device, commandType string, payload map[string]interface{}) model.DeviceCommand {
	cmd := model.DeviceCommand{ID: s.nextIDStringLocked("cmd"), DeviceID: device.ID, Type: commandType, Payload: payload, Status: "pending", CreatedAt: time.Now()}
	s.appendCommandLocked(cmd)
	s.appendAuditLocked(model.AuditLog{ID: s.nextIDStringLocked("audit"), CommandID: cmd.ID, Actor: "subscription", DeviceName: device.Name, Action: commandType, ParameterSummary: summarizePayload(payload), Result: "pending", CreatedAt: time.Now()})
	s.notifyCommandCreatedLocked(cmd, device)
	return cmd
}

func (s *Store) findCommandLocked(id string) (model.DeviceCommand, bool) {
	for _, cmd := range s.commands {
		if cmd.ID == id {
			return cmd, true
		}
	}
	return model.DeviceCommand{}, false
}

func commandSucceeded(status string) bool {
	return status == "succeeded" || status == "success"
}

func commandFailed(status string) bool {
	return status == "failed" || status == "error" || status == "submitted_unconfirmed"
}

func (s *Store) ClaimDueEsimSubscriptions(now time.Time) []model.EsimSubscription {
	s.mu.Lock()
	defer s.mu.Unlock()

	var due []model.EsimSubscription
	for i := range s.esimSubscriptions {
		sub := &s.esimSubscriptions[i]
		if sub.StartAt.IsZero() {
			sub.StartAt = sub.NextRunAt
		}
		if !sub.Enabled || sub.Status == "profile_missing" || sub.NextRunAt.IsZero() || sub.NextRunAt.After(now) {
			continue
		}
		if sub.Type == "sms_keepalive" || sub.Type == "data_keepalive" {
			canZeroSwitchVoWiFi := sub.Type == "sms_keepalive" && s.isVoWiFiLineOnline != nil && s.isVoWiFiLineOnline(sub.DeviceID, sub.ICCID)
			if !canZeroSwitchVoWiFi && s.isVoWiFiCardBorrowing != nil && s.isVoWiFiCardBorrowing(sub.DeviceID) {
				// Defer claiming until the ~25s VoWiFi card borrow restores the true cellular anchor ICCID,
				// preventing StartKeepaliveRun from snapshotting a temporarily borrowed VoWiFi ICCID as OriginalICCID!
				continue
			}
		}
		due = append(due, *sub)
		sub.LastRunAt = now
		sub.NextRunAt = nextSubscriptionRun(sub.NextRunAt, sub.IntervalDays, now)
		sub.Status = "notifying"
		sub.UpdatedAt = now
		s.dbUpsertSubscriptionLocked(*sub)
	}
	return due
}

func (s *Store) CompleteEsimSubscriptionReminder(id string, sent bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.esimSubscriptions {
		if s.esimSubscriptions[i].ID != id {
			continue
		}
		if sent {
			s.esimSubscriptions[i].Status = "scheduled"
		} else {
			s.esimSubscriptions[i].Status = "notify_failed"
		}
		s.esimSubscriptions[i].UpdatedAt = time.Now()
		s.dbUpsertSubscriptionLocked(s.esimSubscriptions[i])
		return
	}
}

func initialSubscriptionRun(start time.Time, intervalDays int, now time.Time) time.Time {
	if start.After(now) {
		return start
	}
	return nextSubscriptionRun(start, intervalDays, now)
}

func nextSubscriptionRun(current time.Time, intervalDays int, now time.Time) time.Time {
	days := clampPositive(intervalDays, 30)
	next := current.In(time.Local).AddDate(0, 0, days)
	for !next.After(now) {
		next = next.AddDate(0, 0, days)
	}
	return next
}

func (s *Store) LogsByDevice(deviceID string) []model.LogEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	deviceID = strings.TrimSpace(deviceID)
	if deviceID == "" {
		return append([]model.LogEntry{}, s.logs...)
	}
	resolvedID := deviceID
	if device, ok := s.findDeviceLocked(deviceID); ok {
		resolvedID = device.ID
	}
	rows := make([]model.LogEntry, 0)
	for _, row := range s.logs {
		if row.DeviceID == resolvedID {
			rows = append(rows, row)
		}
	}
	return rows
}

func (s *Store) ClearLogs() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.logs = nil
	if s.db != nil {
		_, _ = s.db.Exec(`DELETE FROM device_logs`)
	}
	s.emitEventLocked("log.cleared", nil)
}

func (s *Store) Audit() []model.AuditLog {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Older persisted audit rows predate CommandID. Resolve those rows against
	// the corresponding command so completed work no longer appears pending.
	rows := append([]model.AuditLog{}, s.audit...)
	for i := range rows {
		if rows[i].Result != "pending" && rows[i].Result != "claimed" {
			continue
		}
		if command, ok := s.auditCommandLocked(rows[i]); ok {
			rows[i].CommandID = command.ID
			rows[i].Result = command.Status
		}
	}
	return rows
}

func (s *Store) auditCommandLocked(audit model.AuditLog) (model.DeviceCommand, bool) {
	if audit.CommandID != "" {
		return s.findCommandLocked(audit.CommandID)
	}
	for _, command := range s.commands {
		device, ok := s.findDeviceLocked(command.DeviceID)
		if !ok || device.Name != audit.DeviceName || command.Type != audit.Action {
			continue
		}
		if command.CreatedAt.Sub(audit.CreatedAt) < -time.Second || command.CreatedAt.Sub(audit.CreatedAt) > time.Second {
			continue
		}
		return command, true
	}
	return model.DeviceCommand{}, false
}

func (s *Store) updateCommandAuditLocked(commandID, status string) {
	for i := range s.audit {
		if s.audit[i].CommandID == commandID {
			s.audit[i].Result = status
			s.dbUpsertAuditLocked(s.audit[i])
			return
		}
	}
	command, ok := s.findCommandLocked(commandID)
	if !ok {
		return
	}
	for i := range s.audit {
		if s.audit[i].CommandID != "" || s.audit[i].Action != command.Type || (s.audit[i].Result != "pending" && s.audit[i].Result != "claimed") {
			continue
		}
		device, found := s.findDeviceLocked(command.DeviceID)
		if !found || s.audit[i].DeviceName != device.Name {
			continue
		}
		if command.CreatedAt.Sub(s.audit[i].CreatedAt) < -time.Second || command.CreatedAt.Sub(s.audit[i].CreatedAt) > time.Second {
			continue
		}
		s.audit[i].CommandID = commandID
		s.audit[i].Result = status
		s.dbUpsertAuditLocked(s.audit[i])
		return
	}
}

func (s *Store) Commands() []model.DeviceCommand {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.commands) == 0 {
		return []model.DeviceCommand{}
	}
	// Return newest-first so REST responses align with WebSocket command.updated prepending.
	out := make([]model.DeviceCommand, len(s.commands))
	for i, cmd := range s.commands {
		out[len(s.commands)-1-i] = cmd
	}
	return out
}

func (s *Store) CreateDeviceCommand(req model.CreateDeviceCommandRequest) (model.DeviceCommand, error) {
	return s.createDeviceCommand(req, "")
}

func (s *Store) CreateDeviceCommandFromSource(req model.CreateDeviceCommandRequest, sourceEventID string) (model.DeviceCommand, error) {
	return s.createDeviceCommand(req, strings.TrimSpace(sourceEventID))
}

func (s *Store) createDeviceCommand(req model.CreateDeviceCommandRequest, sourceEventID string) (model.DeviceCommand, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if sourceEventID != "" {
		for _, command := range s.commands {
			if command.SourceEventID == sourceEventID {
				return command, nil
			}
		}
	}
	device, ok := s.findDeviceLocked(req.DeviceID)
	if !ok {
		return model.DeviceCommand{}, wrapStoreErr(ErrNotFound, "device not found")
	}
	cmdType := strings.TrimSpace(req.Type)
	if cmdType == "" {
		return model.DeviceCommand{}, wrapStoreErr(ErrValidation, "type is required")
	}
	payload := req.Payload
	if payload == nil {
		payload = map[string]interface{}{}
	}
	cmd := model.DeviceCommand{ID: s.nextIDStringLocked("cmd"), SourceEventID: sourceEventID, DeviceID: device.ID, Type: cmdType, Payload: payload, Status: "pending", CreatedAt: time.Now()}
	s.appendCommandLocked(cmd)
	actor := "admin"
	if sourceEventID != "" {
		actor = "openilink"
	}
	s.appendAuditLocked(model.AuditLog{ID: s.nextIDStringLocked("audit"), CommandID: cmd.ID, Actor: actor, DeviceName: device.Name, Action: cmdType, ParameterSummary: summarizePayload(payload), Result: "pending", CreatedAt: time.Now()})
	s.dbSaveNextIDLocked()
	s.notifyCommandCreatedLocked(cmd, device)
	return cmd, nil
}

// RecordBridgePowerCommand atomically persists a completed/failed bridge slot power command,
// its audit entry, and next_id in a single SQLite transaction BEFORE mutating in-memory state.
// If persistence fails, memory is left untouched and an error is returned so callers never expose
// an unpersisted command ID.
func (s *Store) RecordBridgePowerCommand(deviceOrTerminalID, cmdType string, payload map[string]interface{}, status, result string) (model.DeviceCommand, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if payload == nil {
		payload = map[string]interface{}{}
	}
	targetID := strings.TrimSpace(deviceOrTerminalID)
	deviceName := targetID
	if dev, ok := s.findDeviceLocked(targetID); ok {
		targetID = dev.ID
		deviceName = dev.Name
	}
	now := time.Now()
	cmdNextID := s.nextID + 1
	auditNextID := cmdNextID + 1
	cmd := model.DeviceCommand{
		ID:          fmt.Sprintf("cmd-%d", cmdNextID),
		DeviceID:    targetID,
		Type:        strings.TrimSpace(cmdType),
		Payload:     payload,
		Status:      firstNonEmpty(strings.TrimSpace(status), "succeeded"),
		Result:      result,
		CreatedAt:   now,
		ClaimedAt:   &now,
		CompletedAt: &now,
	}
	audit := model.AuditLog{
		ID:               fmt.Sprintf("audit-%d", auditNextID),
		CommandID:        cmd.ID,
		Actor:            "admin",
		DeviceName:       deviceName,
		Action:           cmd.Type,
		ParameterSummary: summarizePayload(payload),
		Result:           cmd.Status,
		CreatedAt:        now,
	}
	keptCommands, pruneCmdIDs := planCommandRetention(s.commands, cmd)
	keptAudit, pruneAuditIDs := planAuditRetention(s.audit, audit)
	if err := s.dbInsertCommandWithAuditLocked(cmd, audit, auditNextID, pruneCmdIDs, pruneAuditIDs); err != nil {
		return model.DeviceCommand{}, fmt.Errorf("persist bridge power command failed: %w", err)
	}

	s.nextID = auditNextID
	s.commands = keptCommands
	s.audit = keptAudit
	s.emitEventLocked("command.updated", cmd)
	s.emitEventLocked("audit.created", audit)
	return cmd, nil
}

func (s *Store) CreateSendSMSTask(req model.SendSMSRequest) (model.CommandResult, error) {
	return s.createSendSMSTask(req, "")
}

func (s *Store) CreateSendSMSTaskFromSource(req model.SendSMSRequest, sourceEventID string) (model.CommandResult, error) {
	return s.createSendSMSTask(req, strings.TrimSpace(sourceEventID))
}

func (s *Store) createSendSMSTask(req model.SendSMSRequest, sourceEventID string) (model.CommandResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if sourceEventID != "" {
		for _, command := range s.commands {
			if command.SourceEventID == sourceEventID {
				return model.CommandResult{CommandID: command.ID, Status: command.Status, Message: "发送短信任务已存在"}, nil
			}
		}
	}
	device, ok := s.findDeviceLocked(req.DeviceID)
	if !ok {
		return model.CommandResult{}, wrapStoreErr(ErrNotFound, "device not found")
	}
	if strings.TrimSpace(req.Phone) == "" || strings.TrimSpace(req.Body) == "" {
		return model.CommandResult{}, wrapStoreErr(ErrValidation, "phone and body are required")
	}
	payload := map[string]interface{}{"phone": req.Phone, "body": req.Body}
	targetICCID := strings.TrimSpace(req.ICCID)
	if targetICCID != "" {
		payload["iccid"] = targetICCID
		devCopy := device
		devCopy.ICCID = targetICCID
		if profileSMSC := s.activeProfileSMSCLocked(devCopy); profileSMSC != "" {
			payload["smsc"] = profileSMSC
		}
	} else if profileSMSC := s.activeProfileSMSCLocked(device); profileSMSC != "" {
		payload["smsc"] = profileSMSC
	}
	cmd := model.DeviceCommand{
		ID:            s.nextIDStringLocked("cmd"),
		SourceEventID: sourceEventID,
		DeviceID:      device.ID,
		Type:          "send_sms",
		Payload:       payload,
		Status:        "pending",
		CreatedAt:     time.Now(),
	}
	s.appendCommandLocked(cmd)
	actor := "admin"
	if sourceEventID != "" {
		actor = "openilink"
	}
	s.appendAuditLocked(model.AuditLog{ID: s.nextIDStringLocked("audit"), CommandID: cmd.ID, Actor: actor, DeviceName: device.Name, Action: "send_sms", ParameterSummary: maskPhone(req.Phone), Result: "pending", CreatedAt: time.Now()})
	s.dbSaveNextIDLocked()
	s.notifyCommandCreatedLocked(cmd, device)
	return model.CommandResult{CommandID: cmd.ID, Status: cmd.Status, Message: "发送短信任务已创建，等待终端领取"}, nil
}

func (s *Store) UpdateDevice(id string, req model.UpdateDeviceRequest) (model.Device, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	name := strings.TrimSpace(req.Name)
	if name == "" {
		return model.Device{}, wrapStoreErr(ErrValidation, "name is required")
	}
	for i := range s.devices {
		if s.devices[i].ID != id && s.devices[i].DeviceID != id {
			continue
		}
		oldName := s.devices[i].Name
		s.devices[i].Name = name
		s.dbUpsertDeviceLocked(s.devices[i])
		for j := range s.sms {
			if s.sms[j].DeviceID == s.devices[i].ID {
				s.sms[j].DeviceName = name
				s.dbUpsertSMSLocked(s.sms[j])
			}
		}
		for j := range s.logs {
			if s.logs[j].DeviceID == s.devices[i].ID {
				s.logs[j].DeviceName = name
				s.dbInsertLogLocked(s.logs[j])
			}
		}
		for j := range s.esimSubscriptions {
			if s.esimSubscriptions[j].DeviceID == s.devices[i].ID {
				s.esimSubscriptions[j].DeviceName = name
				s.esimSubscriptions[j].UpdatedAt = time.Now()
				s.dbUpsertSubscriptionLocked(s.esimSubscriptions[j])
			}
		}
		for j := range s.audit {
			if s.audit[j].DeviceName == oldName {
				s.audit[j].DeviceName = name
				s.dbUpsertAuditLocked(s.audit[j])
			}
		}
		s.appendAuditLocked(model.AuditLog{ID: s.nextIDStringLocked("audit"), Actor: "admin", DeviceName: name, Action: "update_device_name", ParameterSummary: oldName + " -> " + name, Result: "success", CreatedAt: time.Now()})
		s.dbSaveNextIDLocked()
		s.emitEventLocked("device.updated", s.devices[i])
		return s.devices[i], nil
	}
	return model.Device{}, wrapStoreErr(ErrNotFound, "device not found")
}

func (s *Store) RegisterTerminal(req model.TerminalRegisterRequest) (model.Device, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if strings.TrimSpace(req.DeviceID) == "" {
		return model.Device{}, wrapStoreErr(ErrValidation, "deviceId is required")
	}
	now := time.Now()
	if device, ok := s.findDeviceLocked(req.DeviceID); ok {
		wasOffline := device.Status != "online" || deviceStatusAt(device, now) == "offline"
		device.Status = "online"
		device.AdminDisabled = false
		device.LastSeenAt = now
		device.FirmwareVersion = firstNonEmpty(req.FirmwareVersion, device.FirmwareVersion)
		device.HardwareModel = firstNonEmpty(req.HardwareModel, device.HardwareModel)
		device.SerialPort = firstNonEmpty(strings.TrimSpace(req.SerialPort), device.SerialPort)
		device.BridgeID = firstNonEmpty(strings.TrimSpace(req.BridgeID), device.BridgeID)
		if req.Slot > 0 {
			device.Slot = req.Slot
		}
		if req.Capabilities != nil {
			capCopy := *req.Capabilities
			device.Capabilities = &capCopy
		}
		if device.Name == "" || device.Name == device.DeviceID {
			device.Name = firstNonEmpty(req.Name, device.DeviceID)
		}
		s.upsertDeviceLocked(device)
		s.dbUpsertDeviceLocked(device)
		if wasOffline {
			s.appendDeviceStatusLogLocked(device, "online", now)
		}
		s.retryStaleCommandsLocked(device, now)
		s.notifyPendingCommandsLocked(device)
		s.dbSaveNextIDLocked()
		s.emitEventLocked("device.updated", device)
		return device, nil
	}
	name := firstNonEmpty(req.Name, req.DeviceID)
	var caps *model.ModemCapabilities
	if req.Capabilities != nil {
		capCopy := *req.Capabilities
		caps = &capCopy
	}
	device := model.Device{
		ID: s.nextIDStringLocked("dev"), DeviceID: req.DeviceID, Name: name, Status: "online",
		FirmwareVersion: req.FirmwareVersion, HardwareModel: req.HardwareModel,
		SerialPort: strings.TrimSpace(req.SerialPort), BridgeID: strings.TrimSpace(req.BridgeID), Slot: req.Slot,
		Capabilities: caps,
		LastSeenAt:   now,
	}
	s.devices = append(s.devices, device)
	s.dbUpsertDeviceLocked(device)
	s.dbSaveNextIDLocked()
	s.notifyPendingCommandsLocked(device)
	s.emitEventLocked("device.updated", device)
	return device, nil
}

func (s *Store) Heartbeat(req model.TerminalHeartbeatRequest) (model.Device, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now()
	prev, ok := s.findDeviceLocked(req.DeviceID)
	wasOffline := !ok || prev.Status != "online" || deviceStatusAt(prev, now) == "offline"
	device := prev
	if !ok {
		device = model.Device{ID: s.nextIDStringLocked("dev"), DeviceID: req.DeviceID, Name: req.DeviceID}
	}
	device.Status = "online"
	device.LastSeenAt = now
	device.FirmwareVersion = firstNonEmpty(req.FirmwareVersion, device.FirmwareVersion)
	device.HardwareModel = firstNonEmpty(req.HardwareModel, device.HardwareModel)
	device.SerialPort = firstNonEmpty(strings.TrimSpace(req.SerialPort), device.SerialPort)
	device.BridgeID = firstNonEmpty(strings.TrimSpace(req.BridgeID), device.BridgeID)
	if req.Slot > 0 {
		device.Slot = req.Slot
	}
	if req.Capabilities != nil {
		capCopy := *req.Capabilities
		device.Capabilities = &capCopy
	}
	device.IMEI = firstNonEmpty(strings.TrimSpace(req.IMEI), device.IMEI)
	if req.ClearSIMIdentity {
		device.ICCID = ""
		device.IMSI = ""
		device.SMSC = ""
		device.Operator = ""
		device.PhoneNumber = ""
	} else {
		newICCID := strings.TrimSpace(req.ICCID)
		if newICCID != "" && normalizeICCID(newICCID) != normalizeICCID(device.ICCID) {
			// A new profile invalidates the old operator and phone number.
			device.ICCID = newICCID
			device.IMSI = strings.TrimSpace(req.IMSI)
			device.SMSC = strings.TrimSpace(req.SMSC)
			device.Operator = strings.TrimSpace(req.Operator)
			device.PhoneNumber = strings.TrimSpace(req.PhoneNumber)
		} else {
			device.ICCID = firstNonEmpty(newICCID, device.ICCID)
			device.IMSI = firstNonEmpty(strings.TrimSpace(req.IMSI), device.IMSI)
			device.SMSC = firstNonEmpty(strings.TrimSpace(req.SMSC), device.SMSC)
			device.Operator = firstNonEmpty(strings.TrimSpace(req.Operator), device.Operator)
			device.PhoneNumber = firstNonEmpty(strings.TrimSpace(req.PhoneNumber), device.PhoneNumber)
		}
	}
	if req.Capabilities != nil && req.Capabilities.ESIMState == model.CapabilityUnsupported && strings.TrimSpace(req.EID) == "" {
		device.EID = ""
		device.EsimProfileVersion = ""
		device.EsimSVN = ""
		device.EsimFirmwareVersion = ""
		device.EsimGlobalPlatformVersion = ""
		device.EsimCategory = ""
		device.EsimSASAccreditationNumber = ""
		device.EsimInstalledApplications = 0
		device.EsimFreeNVMemory = 0
		device.EsimFreeVolatileMemory = 0
	} else {
		device.EID = firstNonEmpty(req.EID, device.EID)
		device.EsimProfileVersion = firstNonEmpty(req.EsimProfileVersion, device.EsimProfileVersion)
		device.EsimSVN = firstNonEmpty(req.EsimSVN, device.EsimSVN)
		device.EsimFirmwareVersion = firstNonEmpty(req.EsimFirmwareVersion, device.EsimFirmwareVersion)
		device.EsimGlobalPlatformVersion = firstNonEmpty(req.EsimGlobalPlatformVersion, device.EsimGlobalPlatformVersion)
		device.EsimCategory = firstNonEmpty(req.EsimCategory, device.EsimCategory)
		device.EsimSASAccreditationNumber = firstNonEmpty(req.EsimSASAccreditationNumber, device.EsimSASAccreditationNumber)
		if req.EsimInstalledApplications > 0 {
			device.EsimInstalledApplications = req.EsimInstalledApplications
		}
		if req.EsimFreeNVMemory > 0 {
			device.EsimFreeNVMemory = req.EsimFreeNVMemory
		}
		if req.EsimFreeVolatileMemory > 0 {
			device.EsimFreeVolatileMemory = req.EsimFreeVolatileMemory
		}
	}
	device.CellularRSSI = req.CellularRSSI
	device.CellularCSQ = req.CellularCSQ
	device.FreeHeapKB = req.FreeHeapKB
	device.Uptime = firstNonEmpty(req.Uptime, device.Uptime)

	profilePhoneChanged := s.updateDetectedProfilePhoneLocked(device, req.DetectedPhoneNumber)
	s.applyProfilePhoneNumberLocked(&device)
	s.upsertDeviceLocked(device)
	if wasOffline {
		s.appendDeviceStatusLogLocked(device, "online", now)
	}
	profileStateChanged := s.updateEnabledProfileLocked(device)
	if req.ClearSIMIdentity {
		for idx := range s.esimProfiles {
			p := &s.esimProfiles[idx]
			if p.DeviceID == device.ID && p.Available && p.State == "enabled" {
				p.State = "disabled"
				profileStateChanged = true
			}
		}
	}
	if profilePhoneChanged || profileStateChanged {
		for _, p := range s.esimProfiles {
			if p.DeviceID == device.ID {
				s.dbUpsertEsimProfileLocked(p)
			}
		}
		s.emitEventLocked("esim.profiles_updated", map[string]string{"deviceId": device.ID})
	}
	reconciled := s.reconcileProfileCommandsLocked(device, now)
	retried := s.retryStaleCommandsLocked(device, now)
	s.notifyPendingCommandsLocked(device)

	durableChanged := !ok || wasOffline || profilePhoneChanged || profileStateChanged || reconciled || retried ||
		prev.ICCID != device.ICCID || prev.IMSI != device.IMSI || prev.SMSC != device.SMSC ||
		prev.Operator != device.Operator || prev.PhoneNumber != device.PhoneNumber ||
		prev.IMEI != device.IMEI || prev.EID != device.EID || prev.SerialPort != device.SerialPort ||
		prev.FirmwareVersion != device.FirmwareVersion || prev.HardwareModel != device.HardwareModel

	lastSync := time.Time{}
	if s.lastDeviceDBSync != nil {
		lastSync = s.lastDeviceDBSync[device.ID]
	}
	if durableChanged || lastSync.IsZero() || now.Sub(lastSync) >= heartbeatDBSyncInterval {
		s.dbUpsertDeviceLocked(device)
		if !ok || wasOffline {
			s.dbSaveNextIDLocked()
		}
	} else if s.db != nil {
		if s.dirtyDevices == nil {
			s.dirtyDevices = make(map[string]struct{})
		}
		s.dirtyDevices[device.ID] = struct{}{}
	}
	s.emitEventLocked("device.updated", device)
	return device, nil
}

func (s *Store) MarkTerminalOffline(deviceID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	device, ok := s.findDeviceLocked(deviceID)
	if !ok {
		return wrapStoreErr(ErrNotFound, "device not found")
	}
	if device.Status != "offline" {
		device.Status = "offline"
		s.upsertDeviceLocked(device)
		s.dbUpsertDeviceLocked(device)
		s.appendDeviceStatusLogLocked(device, "offline", time.Now())
		s.dbSaveNextIDLocked()
		s.emitEventLocked("device.updated", device)
	}
	return nil
}

func (s *Store) SetTerminalAdminDisabled(deviceID string, disabled bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	device, ok := s.findDeviceLocked(deviceID)
	if !ok {
		if !disabled {
			return nil
		}
		device = model.Device{
			ID:            s.nextIDStringLocked("dev"),
			DeviceID:      deviceID,
			Name:          deviceID,
			Status:        "offline",
			AdminDisabled: true,
			LastSeenAt:    time.Now(),
		}
		s.devices = append(s.devices, device)
		s.dbUpsertDeviceLocked(device)
		s.dbSaveNextIDLocked()
		s.emitEventLocked("device.updated", device)
		return nil
	}

	changed := device.AdminDisabled != disabled
	device.AdminDisabled = disabled
	if disabled && device.Status != "offline" {
		device.Status = "offline"
		changed = true
		s.appendDeviceStatusLogLocked(device, "offline", time.Now())
	}
	if changed {
		s.upsertDeviceLocked(device)
		s.dbUpsertDeviceLocked(device)
		s.dbSaveNextIDLocked()
		s.emitEventLocked("device.updated", device)
	}
	return nil
}

func (s *Store) IsTerminalAdminDisabled(deviceID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	device, ok := s.findDeviceLocked(deviceID)
	return ok && device.AdminDisabled
}

func (s *Store) StoreTerminalSMS(req model.TerminalSMSRequest) (model.SMSMessage, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	device, ok := s.findDeviceLocked(req.DeviceID)
	if !ok {
		return model.SMSMessage{}, false, wrapStoreErr(ErrNotFound, "device not found")
	}
	for _, item := range s.sms {
		if item.DeviceID == device.ID && item.TerminalMessageID == req.TerminalMessageID && req.TerminalMessageID != "" {
			return item, false, nil
		}
	}
	now := time.Now()
	timestamp, _ := pdu.NormalizeSCTSTimestamp(req.Timestamp, now, time.Local)
	iccid := firstNonEmpty(strings.TrimSpace(req.ICCID), strings.TrimSpace(device.ICCID))
	normICCID := normalizeICCID(iccid)
	trustedProfilePhone := s.trustedProfilePhoneByICCIDLocked(device.ID, iccid)
	fallbackDevicePhone := ""
	if normICCID == "" && !s.deviceHasEsimProfilesLocked(device.ID) {
		fallbackDevicePhone = strings.TrimSpace(device.PhoneNumber)
	} else if normICCID != "" && normalizeICCID(device.ICCID) == normICCID {
		fallbackDevicePhone = strings.TrimSpace(device.PhoneNumber)
	}
	rawRecipient := strings.TrimSpace(req.Recipient)
	var recipient string
	if req.ConcatInfo == "VoWiFi" && trustedProfilePhone != "" && !strings.HasPrefix(rawRecipient, "+") {
		// Prefer explicit/trusted eSIM profile phone number over bare-digit SIP To-URI tokens (e.g. 3GPP temporary IMSI IMPU).
		recipient = trustedProfilePhone
	} else {
		recipient = firstNonEmpty(rawRecipient, trustedProfilePhone, fallbackDevicePhone)
	}
	candidateNextID := s.nextID + 1
	message := model.SMSMessage{
		ID:                fmt.Sprintf("sms-%d", candidateNextID),
		TerminalMessageID: req.TerminalMessageID,
		DeviceID:          device.ID,
		DeviceName:        device.Name,
		ICCID:             iccid,
		Sender:            req.Sender,
		Recipient:         recipient,
		Body:              req.Body,
		Timestamp:         timestamp,
		Tag:               classifySMS(req.Sender, req.Body),
		DeliveryStatus:    "success",
		DeliverySummary:   "已入库",
		ConcatInfo:        firstNonEmpty(req.ConcatInfo, "1/1"),
	}
	var deliveries []model.SMSDeliveryTask
	matchedTargets := s.routedAppriseTargetsLocked(message)
	if len(matchedTargets) > 0 {
		message.DeliveryStatus = "retrying"
		message.DeliverySummary = "正在转发通知..."
		deliveries = make([]model.SMSDeliveryTask, 0, len(matchedTargets))
		for _, tgt := range matchedTargets {
			deliveries = append(deliveries, model.SMSDeliveryTask{
				SMSID:     message.ID,
				TargetID:  tgt.ID,
				Status:    "pending",
				Attempts:  0,
				UpdatedAt: now,
			})
		}
	}

	// Persist SMS + durable per-target delivery queue atomically BEFORE mutating memory or returning success,
	// so disk-full / SQLite write failures never cause the modem to delete the original SMS via AT+CMGD.
	if err := s.dbInsertSMSWithDeliveriesLocked(message, deliveries, candidateNextID); err != nil {
		return model.SMSMessage{}, false, fmt.Errorf("persist sms failed: %w", err)
	}

	s.nextID = candidateNextID
	s.sms = append([]model.SMSMessage{message}, s.sms...)
	s.smsVersion++
	if len(deliveries) > 0 {
		s.smsDeliveries = append(s.smsDeliveries, deliveries...)
	}
	if len(s.sms) > maxRetainedSMS {
		for _, old := range s.sms[maxRetainedSMS:] {
			s.removeSMSDeliveriesLocked(old.ID)
			s.dbDeleteSMSLocked(old.ID)
		}
		s.sms = s.sms[:maxRetainedSMS]
	}
	s.appendLogLocked(model.LogEntry{ID: s.nextIDStringLocked("log"), DeviceID: device.ID, DeviceName: device.Name, Level: "info", Message: fmt.Sprintf("SMS uploaded sender=%s len=%d", req.Sender, len([]rune(req.Body))), CreatedAt: time.Now()})
	s.dbSaveNextIDLocked()
	s.emitEventLocked("sms.created", message)
	s.notifySMSStoredLocked(message)
	return message, true, nil
}

func (s *Store) removeSMSDeliveriesLocked(smsID string) {
	if len(s.smsDeliveries) == 0 {
		return
	}
	kept := s.smsDeliveries[:0]
	for _, task := range s.smsDeliveries {
		if task.SMSID != smsID {
			kept = append(kept, task)
		}
	}
	s.smsDeliveries = kept
}

func (s *Store) SMSDeliveryTasks(smsID string) []model.SMSDeliveryTask {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []model.SMSDeliveryTask
	for _, task := range s.smsDeliveries {
		if task.SMSID == smsID {
			out = append(out, task)
		}
	}
	return out
}

func (s *Store) RecordSMSDeliveryResult(smsID, targetID, status, errMsg string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for i := range s.smsDeliveries {
		if s.smsDeliveries[i].SMSID == smsID && s.smsDeliveries[i].TargetID == targetID {
			updated := s.smsDeliveries[i]
			updated.Status = status
			updated.Attempts++
			updated.LastError = errMsg
			updated.UpdatedAt = now
			if err := s.dbUpsertSMSDeliveryLocked(updated); err != nil {
				return err
			}
			s.smsDeliveries[i] = updated
			return nil
		}
	}
	task := model.SMSDeliveryTask{
		SMSID:     smsID,
		TargetID:  targetID,
		Status:    status,
		Attempts:  1,
		LastError: errMsg,
		UpdatedAt: now,
	}
	if err := s.dbUpsertSMSDeliveryLocked(task); err != nil {
		return err
	}
	s.smsDeliveries = append(s.smsDeliveries, task)
	return nil
}

func (s *Store) PendingDeliverySMS() []model.SMSMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	pendingIDs := make(map[string]struct{})
	for _, task := range s.smsDeliveries {
		if task.Status == "pending" {
			pendingIDs[task.SMSID] = struct{}{}
		}
	}
	var out []model.SMSMessage
	for _, msg := range s.sms {
		if _, ok := pendingIDs[msg.ID]; ok {
			out = append(out, msg)
			continue
		}
		// Include both legacy retrying records and retrying records whose delivery tasks all completed
		// before the aggregate sms_messages.delivery_status update committed, so startup reconciles
		// the final summary without re-sending any already-finished target.
		if msg.DeliveryStatus == "retrying" {
			out = append(out, msg)
		}
	}
	return out
}

func (s *Store) StoreTerminalLogs(req model.TerminalLogRequest) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	device, ok := s.findDeviceLocked(req.DeviceID)
	if !ok {
		return wrapStoreErr(ErrNotFound, "device not found")
	}
	for _, item := range req.Logs {
		level := firstNonEmpty(item.Level, "info")
		s.appendLogLocked(model.LogEntry{ID: s.nextIDStringLocked("log"), DeviceID: device.ID, DeviceName: device.Name, Level: level, Message: item.Message, CreatedAt: time.Now()})
	}
	if len(req.Logs) > 0 {
		s.dbSaveNextIDLocked()
	}
	return nil
}

func (s *Store) UpdateCommandStatus(commandID string, req model.TerminalCommandResultRequest) (model.DeviceCommand, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	device, ok := s.findDeviceLocked(req.DeviceID)
	if !ok {
		return model.DeviceCommand{}, wrapStoreErr(ErrNotFound, "device not found")
	}
	now := time.Now()
	for i := range s.commands {
		if s.commands[i].ID == commandID && s.commands[i].DeviceID == device.ID {
			s.commands[i].Status = firstNonEmpty(req.Status, "claimed")
			if s.commands[i].Status == "claimed" && s.commands[i].ClaimedAt == nil {
				s.commands[i].ClaimedAt = &now
			}
			s.dbUpsertCommandLocked(s.commands[i])
			s.updateCommandAuditLocked(commandID, s.commands[i].Status)
			s.emitEventLocked("command.updated", s.commands[i])
			return s.commands[i], nil
		}
	}
	return model.DeviceCommand{}, wrapStoreErr(ErrNotFound, "command not found")
}

func (s *Store) CompleteCommand(commandID string, req model.TerminalCommandResultRequest) (model.DeviceCommand, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	device, ok := s.findDeviceLocked(req.DeviceID)
	if !ok {
		return model.DeviceCommand{}, wrapStoreErr(ErrNotFound, "device not found")
	}
	now := time.Now()
	for i := range s.commands {
		if s.commands[i].ID == commandID && s.commands[i].DeviceID == device.ID {
			s.commands[i].Status = firstNonEmpty(req.Status, "succeeded")
			s.commands[i].Result = req.Result
			s.commands[i].CompletedAt = &now
			s.dbUpsertCommandLocked(s.commands[i])
			s.updateCommandAuditLocked(commandID, s.commands[i].Status)
			s.emitEventLocked("command.updated", s.commands[i])
			return s.commands[i], nil
		}
	}
	return model.DeviceCommand{}, wrapStoreErr(ErrNotFound, "command not found")
}

func (s *Store) notifyCommandCreatedLocked(command model.DeviceCommand, device model.Device) {
	if s.onCommandCreated == nil {
		return
	}
	hook := s.onCommandCreated
	go hook(command, device)
}

func (s *Store) updateDetectedProfilePhoneLocked(device model.Device, detected string) bool {
	return s.updateDetectedProfilePhoneAtLocked(device, detected, time.Now())
}

func (s *Store) updateDetectedProfilePhoneAtLocked(device model.Device, detected string, now time.Time) bool {
	detected = strings.TrimSpace(detected)
	currentICCID := normalizeICCID(device.ICCID)
	if currentICCID == "" {
		return false
	}
	now = now.Round(0)
	for i := range s.esimProfiles {
		profile := &s.esimProfiles[i]
		if profile.DeviceID != device.ID || !profile.Available || normalizeICCID(profile.ICCID) != currentICCID {
			continue
		}

		conflict := ""
		if detected != "" {
			for _, other := range s.esimProfiles {
				if other.ID == profile.ID {
					continue
				}
				otherPhone := strings.TrimSpace(other.PhoneNumber)
				otherDetected := ""
				if other.PhoneNumberConflict == "" && other.PhoneNumberSource != "stale_modem_cache" {
					otherDetected = strings.TrimSpace(other.DetectedPhoneNumber)
				}
				if (otherPhone != "" && detected == otherPhone) || (otherDetected != "" && detected == otherDetected) {
					conflict = "candidate belongs to profile " + other.ICCID
					break
				}
			}
		}

		if detected == "" || conflict != "" {
			// Never persist a conflicting stale modem-cache number onto the new profile's DetectedPhoneNumber.
			nextDetected := ""
			changed := profile.DetectedPhoneNumber != nextDetected || profile.DetectedPhoneCount != 0 || profile.PhoneNumberConflict != conflict
			profile.DetectedPhoneNumber = nextDetected
			profile.DetectedPhoneCount = 0
			profile.DetectedPhoneFirstSeenAt = time.Time{}
			profile.DetectedPhoneLastSeenAt = now
			profile.PhoneNumberConflict = conflict
			if conflict != "" {
				if profile.PhoneNumberSource != "manual" {
					changed = changed || profile.PhoneNumberSource != "stale_modem_cache"
					profile.PhoneNumberSource = "stale_modem_cache"
				}
			} else if profile.PhoneNumber == "" {
				changed = changed || profile.PhoneNumberSource != ""
				profile.PhoneNumberSource = ""
			}
			return changed
		}

		if profile.PhoneNumber != "" {
			changed := profile.DetectedPhoneNumber != detected || profile.PhoneNumberConflict != "" || (detected == strings.TrimSpace(profile.PhoneNumber) && profile.PhoneNumberSource != "verified")
			profile.DetectedPhoneNumber = detected
			profile.DetectedPhoneLastSeenAt = now
			profile.PhoneNumberConflict = ""
			if detected == strings.TrimSpace(profile.PhoneNumber) && profile.PhoneNumberSource != "manual" {
				profile.PhoneNumberSource = "verified"
			}
			return changed
		}

		if profile.DetectedPhoneNumber != detected {
			profile.DetectedPhoneNumber = detected
			profile.DetectedPhoneCount = 1
			profile.DetectedPhoneFirstSeenAt = now
			profile.DetectedPhoneLastSeenAt = now
			profile.PhoneNumberSource = "cnum_candidate"
			profile.PhoneNumberConflict = ""
			return true
		}

		profile.DetectedPhoneCount++
		profile.DetectedPhoneLastSeenAt = now
		if profile.DetectedPhoneCount >= 3 && !profile.DetectedPhoneFirstSeenAt.IsZero() && now.Sub(profile.DetectedPhoneFirstSeenAt) >= 30*time.Second {
			profile.PhoneNumber = detected
			profile.PhoneNumberSource = "cnum_stable"
			profile.PhoneNumberConflict = ""
		}
		return true
	}
	return false
}

func (s *Store) applyProfilePhoneNumberLocked(device *model.Device) bool {
	if device == nil || normalizeICCID(device.ICCID) == "" {
		return false
	}
	for _, profile := range s.esimProfiles {
		if profile.DeviceID != device.ID || !profile.Available || normalizeICCID(profile.ICCID) != normalizeICCID(device.ICCID) {
			continue
		}
		phone := strings.TrimSpace(profile.PhoneNumber)
		if device.PhoneNumber == phone {
			return false
		}
		device.PhoneNumber = phone
		return true
	}
	return false
}

func (s *Store) updateEnabledProfileLocked(device model.Device) bool {
	currentICCID := normalizeICCID(device.ICCID)
	if currentICCID == "" {
		return false
	}
	changed := false
	for i := range s.esimProfiles {
		profile := &s.esimProfiles[i]
		if profile.DeviceID != device.ID || !profile.Available {
			continue
		}
		state := "disabled"
		if normalizeICCID(profile.ICCID) == currentICCID {
			state = "enabled"
		}
		if profile.State != state {
			profile.State = state
			changed = true
		}
	}
	return changed
}

func (s *Store) reconcileProfileCommandsLocked(device model.Device, now time.Time) bool {
	if device.ICCID == "" {
		return false
	}
	changed := false
	for i := range s.commands {
		cmd := &s.commands[i]
		if cmd.DeviceID != device.ID || cmd.Type != "esim_enable_profile" || (cmd.Status != "pending" && cmd.Status != "claimed") {
			continue
		}
		target, _ := cmd.Payload["iccid"].(string)
		if normalizeICCID(target) == normalizeICCID(device.ICCID) {
			cmd.Status = "succeeded"
			cmd.Result = "profile enabled and verified by heartbeat"
			cmd.CompletedAt = &now
			s.dbUpsertCommandLocked(*cmd)
			s.updateCommandAuditLocked(cmd.ID, cmd.Status)
			s.emitEventLocked("command.updated", *cmd)
			changed = true
		}
	}
	return changed
}

func (s *Store) notifyPendingCommandsLocked(device model.Device) {
	for _, command := range s.commands {
		if command.DeviceID == device.ID && command.Status == "pending" {
			s.notifyCommandCreatedLocked(command, device)
		}
	}
}

func (s *Store) retryStaleCommandsLocked(device model.Device, now time.Time) bool {
	changed := false
	for i := range s.commands {
		cmd := &s.commands[i]
		if cmd.DeviceID != device.ID || cmd.Status != "claimed" || cmd.ClaimedAt == nil {
			continue
		}
		if now.Sub(*cmd.ClaimedAt) > commandClaimTimeout {
			cmd.Status = "pending"
			cmd.ClaimedAt = nil
			cmd.Result = ""
			s.dbUpsertCommandLocked(*cmd)
			changed = true
		}
	}
	return changed
}

func (s *Store) notifySMSStoredLocked(message model.SMSMessage) {
	if s.onSMSStored == nil {
		return
	}
	hook := s.onSMSStored
	go hook(message)
}

func (s *Store) refreshDeviceStatusesLocked(now time.Time) bool {
	changed := false
	for i := range s.devices {
		current := deviceStatusAt(s.devices[i], now)
		if s.devices[i].Status != current {
			s.devices[i].Status = current
			s.dbUpsertDeviceLocked(s.devices[i])
			s.appendDeviceStatusLogLocked(s.devices[i], current, now)
			s.emitEventLocked("device.updated", s.devices[i])
			changed = true
		}
	}
	if changed {
		s.dbSaveNextIDLocked()
	}
	return changed
}

func (s *Store) appendDeviceStatusLogLocked(device model.Device, status string, now time.Time) {
	message := "terminal online"
	level := "info"
	if status == "offline" {
		message = "terminal offline"
		level = "warn"
		if !device.LastSeenAt.IsZero() {
			message += fmt.Sprintf("; last heartbeat %s ago", now.Sub(device.LastSeenAt).Round(time.Second))
		}
	}
	if device.SerialPort != "" {
		message += "; port=" + device.SerialPort
	}
	s.appendLogLocked(model.LogEntry{ID: s.nextIDStringLocked("log"), DeviceID: device.ID, DeviceName: firstNonEmpty(device.Name, device.DeviceID), Level: level, Message: message, CreatedAt: now})
}

func deviceStatusAt(device model.Device, now time.Time) string {
	if device.Status == "offline" || device.AdminDisabled || device.LastSeenAt.IsZero() || now.Sub(device.LastSeenAt) > deviceOnlineTimeout {
		return "offline"
	}
	return "online"
}

func (s *Store) findDeviceLocked(id string) (model.Device, bool) {
	for _, device := range s.devices {
		if device.ID == id || device.DeviceID == id {
			return device, true
		}
	}
	return model.Device{}, false
}

func (s *Store) upsertDeviceLocked(device model.Device) {
	for i := range s.devices {
		if s.devices[i].ID == device.ID || s.devices[i].DeviceID == device.DeviceID {
			s.devices[i] = device
			return
		}
	}
	s.devices = append(s.devices, device)
}

func (s *Store) findEsimProfileLocked(id string) (model.EsimProfile, bool) {
	for _, profile := range s.esimProfiles {
		if profile.ID == id || profile.ICCID == id {
			return profile, true
		}
	}
	return model.EsimProfile{}, false
}

func (s *Store) findAppriseServiceLocked(id string) (model.AppriseService, bool) {
	for _, service := range s.appriseServices {
		if service.ID == id {
			return service, true
		}
	}
	return model.AppriseService{}, false
}

func (s *Store) nextIDStringLocked(prefix string) string {
	s.nextID++
	return fmt.Sprintf("%s-%d", prefix, s.nextID)
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func clampPositive(value, fallback int) int {
	if value <= 0 {
		return fallback
	}
	return value
}

func normalizeSubscriptionType(value string) string {
	switch strings.TrimSpace(value) {
	case "sms_keepalive":
		return "sms_keepalive"
	case "data_keepalive":
		return "data_keepalive"
	default:
		return "recharge"
	}
}

func normalizeNotificationServiceType(value string) string {
	trimmed := strings.ToLower(strings.TrimSpace(value))
	if trimmed == "" {
		return notify.DefaultClient().DefaultProviderType()
	}
	return trimmed
}

func normalizeServiceConfig(serviceType string, incoming map[string]string, legacySecret string, existing map[string]string) map[string]string {
	out := make(map[string]string)
	for k, v := range incoming {
		key := strings.TrimSpace(k)
		if key == "" {
			continue
		}
		if val := strings.TrimSpace(v); val != "" {
			out[key] = val
		}
	}
	if s := strings.TrimSpace(legacySecret); s != "" && out["secret"] == "" {
		out["secret"] = s
	}
	if provider, ok := notify.DefaultClient().Provider(serviceType); ok {
		for _, field := range provider.Spec().ServiceFields {
			if strings.EqualFold(field.Type, "password") {
				if val := out[field.Key]; val == "" || strings.Contains(val, "***") {
					if prev := strings.TrimSpace(existing[field.Key]); prev != "" {
						out[field.Key] = prev
					}
				}
			} else if out[field.Key] == "" && field.Default != "" {
				out[field.Key] = field.Default
			}
		}
	}
	return out
}

func normalizeTargetConfig(serviceType string, incoming map[string]string, legacyKey, legacyRecipient string, existing map[string]string) map[string]string {
	out := make(map[string]string)
	for k, v := range incoming {
		key := strings.TrimSpace(k)
		if key == "" {
			continue
		}
		if val := strings.TrimSpace(v); val != "" {
			out[key] = val
		}
	}
	if key := strings.TrimSpace(legacyKey); key != "" && out["route"] == "" {
		out["route"] = strings.Trim(key, "/")
	}
	if rec := strings.TrimSpace(legacyRecipient); rec != "" && out["recipient"] == "" {
		out["recipient"] = rec
	}
	if provider, ok := notify.DefaultClient().Provider(serviceType); ok {
		for _, field := range provider.Spec().TargetFields {
			if strings.EqualFold(field.Type, "password") {
				if val := out[field.Key]; val == "" || strings.Contains(val, "***") {
					if prev := strings.TrimSpace(existing[field.Key]); prev != "" {
						out[field.Key] = prev
					}
				}
			} else if out[field.Key] == "" && field.Default != "" {
				out[field.Key] = field.Default
			}
		}
	}
	return out
}

func normalizeNotifyTimeout(seconds int) int {
	if seconds == 0 {
		return 15
	}
	if seconds < 3 {
		return 3
	}
	if seconds > 120 {
		return 120
	}
	return seconds
}

func normalizeBaseURL(baseURL string) string {
	return strings.TrimRight(strings.TrimSpace(baseURL), "/")
}

func normalizeTags(tags []string) []string {
	out := make([]string, 0, len(tags))
	seen := map[string]bool{}
	for _, tag := range tags {
		for _, part := range strings.Split(tag, ",") {
			part = strings.TrimSpace(part)
			if part == "" || seen[part] {
				continue
			}
			seen[part] = true
			out = append(out, part)
		}
	}
	return out
}

func classifySMS(sender, body string) string {
	lower := strings.ToLower(body)
	if strings.Contains(body, "验证码") || strings.Contains(lower, "code") {
		return "验证码"
	}
	if sender == "10086" || sender == "10010" || sender == "10000" {
		return "运营商"
	}
	return "未分类"
}

func sanitizeIDPart(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	var b strings.Builder
	for _, r := range value {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "unknown"
	}
	return b.String()
}

func profileSubscriptionStatus(profile model.EsimProfile, enabled bool) string {
	if !enabled {
		return "disabled"
	}
	if !profile.Available {
		return "profile_missing"
	}
	return "scheduled"
}

func normalizeICCID(value string) string {
	return strings.ToUpper(strings.TrimRight(strings.TrimSpace(value), "Ff"))
}

func normalizeProfileState(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "enabled", "enable", "active", "1":
		return "enabled"
	case "disabled", "disable", "inactive", "0":
		return "disabled"
	default:
		return "unknown"
	}
}

func maskActivationCode(code string) string {
	if len(code) <= 16 {
		return "LPA:***"
	}
	return code[:12] + "***" + code[len(code)-4:]
}

func summarizePayload(payload map[string]interface{}) string {
	if len(payload) == 0 {
		return ""
	}
	keys := make([]string, 0, len(payload))
	for k := range payload {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		lower := strings.ToLower(key)
		if strings.Contains(lower, "secret") ||
			strings.Contains(lower, "token") ||
			strings.Contains(lower, "password") ||
			strings.Contains(lower, "confirmation") ||
			strings.Contains(lower, "activation") ||
			lower == "configkey" {
			parts = append(parts, key+"=***")
			continue
		}
		if lower == "phone" {
			if ph, ok := payload[key].(string); ok {
				parts = append(parts, key+"="+maskPhone(ph))
				continue
			}
		}
		if lower == "body" {
			if b, ok := payload[key].(string); ok {
				parts = append(parts, fmt.Sprintf("bodyLen=%d", len([]rune(b))))
				continue
			}
		}
		parts = append(parts, fmt.Sprintf("%s=%v", key, payload[key]))
	}
	return strings.Join(parts, ", ")
}

func maskPhone(phone string) string {
	if len(phone) <= 6 {
		return "***"
	}
	return phone[:3] + "****" + phone[len(phone)-3:]
}

func (s *Store) SetVoWiFiLineOnlineChecker(fn func(deviceID, iccid string) bool) {
	s.mu.Lock()
	s.isVoWiFiLineOnline = fn
	s.mu.Unlock()
}

func (s *Store) SetVoWiFiCardBorrowChecker(fn func(deviceID string) bool) {
	s.mu.Lock()
	s.isVoWiFiCardBorrowing = fn
	s.mu.Unlock()
}

func (s *Store) VoWiFiConfigs() []model.VoWiFiConfig {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]model.VoWiFiConfig{}, s.vowifiConfigs...)
}

func (s *Store) FindVoWiFiConfig(deviceID string) (model.VoWiFiConfig, bool) {
	return s.FindVoWiFiLineConfig(deviceID, "")
}

func (s *Store) FindVoWiFiLineConfig(deviceID, iccid string) (model.VoWiFiConfig, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	dev, ok := s.findDeviceLocked(deviceID)
	targetID := strings.TrimSpace(deviceID)
	devNormICCID := ""
	if ok {
		targetID = dev.ID
		devNormICCID = normalizeICCID(dev.ICCID)
	}
	wantNorm := normalizeICCID(iccid)
	if wantNorm == "" {
		wantNorm = devNormICCID
	}
	if wantNorm != "" {
		for _, cfg := range s.vowifiConfigs {
			if (cfg.DeviceID == targetID || cfg.DeviceID == deviceID) && normalizeICCID(cfg.ICCID) == wantNorm {
				return cfg, true
			}
		}
		// Backward-compatible fallback: legacy device-level config (ICCID == "") applies to the slot's active SIM
		// when no profile-specific row has been created yet.
		if devNormICCID != "" && wantNorm == devNormICCID {
			for _, cfg := range s.vowifiConfigs {
				if (cfg.DeviceID == targetID || cfg.DeviceID == deviceID) && normalizeICCID(cfg.ICCID) == "" {
					return cfg, true
				}
			}
		}
		return model.VoWiFiConfig{DeviceID: targetID, ICCID: strings.TrimSpace(iccid)}, false
	}
	for _, cfg := range s.vowifiConfigs {
		if (cfg.DeviceID == targetID || cfg.DeviceID == deviceID) && normalizeICCID(cfg.ICCID) == "" {
			return cfg, true
		}
	}
	for _, cfg := range s.vowifiConfigs {
		if cfg.DeviceID == targetID || cfg.DeviceID == deviceID {
			return cfg, true
		}
	}
	return model.VoWiFiConfig{DeviceID: targetID}, false
}

func (s *Store) UpsertVoWiFiConfig(req model.VoWiFiConfig) (model.VoWiFiConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	dev, ok := s.findDeviceLocked(req.DeviceID)
	if !ok {
		return model.VoWiFiConfig{}, wrapStoreErr(ErrNotFound, "device not found")
	}
	req.DeviceID = dev.ID
	req.ICCID = strings.TrimSpace(req.ICCID)
	if req.ICCID == "" && strings.TrimSpace(dev.ICCID) != "" {
		req.ICCID = strings.TrimSpace(dev.ICCID)
	}
	wantNorm := normalizeICCID(req.ICCID)
	req.IMEI = strings.TrimSpace(req.IMEI)
	req.EPDG = strings.TrimSpace(req.EPDG)
	req.ProxyURL = strings.TrimSpace(req.ProxyURL)
	if req.IKEPort != 500 && req.IKEPort != 4500 {
		req.IKEPort = 0
	}
	req.Transport = strings.ToLower(strings.TrimSpace(req.Transport))
	req.HomeDomain = strings.TrimSpace(req.HomeDomain)
	req.PrivateIdentity = strings.TrimSpace(req.PrivateIdentity)
	req.PublicIdentity = strings.TrimSpace(req.PublicIdentity)
	req.UserAgent = strings.TrimSpace(req.UserAgent)
	req.GeolocationCountry = strings.ToUpper(strings.TrimSpace(req.GeolocationCountry))
	req.UpdatedAt = time.Now()

	foundIdx := -1
	legacyIdx := -1
	for i := range s.vowifiConfigs {
		if s.vowifiConfigs[i].DeviceID != dev.ID {
			continue
		}
		curNorm := normalizeICCID(s.vowifiConfigs[i].ICCID)
		if curNorm == wantNorm {
			foundIdx = i
			continue
		}
		if curNorm == "" {
			legacyIdx = i
		}
	}
	var oldDBKeyToClean string
	if foundIdx < 0 && wantNorm != "" && legacyIdx >= 0 &&
		(normalizeICCID(dev.ICCID) == "" || normalizeICCID(dev.ICCID) == wantNorm) {
		// Migrate legacy single-device config row cleanly into the card's ICCID-keyed row.
		oldDBKeyToClean = vowifiConfigDBKey(s.vowifiConfigs[legacyIdx])
		foundIdx = legacyIdx
	}
	if foundIdx >= 0 {
		req.ProxyURL = preserveMaskedProxyPassword(req.ProxyURL, s.vowifiConfigs[foundIdx].ProxyURL)
	}
	req.HasProxyPassword = false
	if foundIdx >= 0 {
		s.vowifiConfigs[foundIdx] = req
	} else {
		s.vowifiConfigs = append(s.vowifiConfigs, req)
	}
	if oldDBKeyToClean != "" && oldDBKeyToClean != vowifiConfigDBKey(req) {
		s.dbDeleteVoWiFiConfigKeyLocked(oldDBKeyToClean)
	}
	// If an explicit ICCID row was updated/created and an orphan legacy ICCID=="" row still lingers on this device
	// (either matching dev.ICCID or on a multi-profile eSIM device), clean up the orphan row so it never causes a 12s auto-connect loop.
	if wantNorm != "" {
		for i := len(s.vowifiConfigs) - 1; i >= 0; i-- {
			if s.vowifiConfigs[i].DeviceID != dev.ID || normalizeICCID(s.vowifiConfigs[i].ICCID) != "" {
				continue
			}
			if normalizeICCID(dev.ICCID) == "" || normalizeICCID(dev.ICCID) == wantNorm || s.deviceHasEsimProfilesLocked(dev.ID) {
				s.dbDeleteVoWiFiConfigKeyLocked(vowifiConfigDBKey(s.vowifiConfigs[i]))
				s.vowifiConfigs = append(s.vowifiConfigs[:i], s.vowifiConfigs[i+1:]...)
			}
		}
	}
	s.dbUpsertVoWiFiConfigLocked(req)
	iccidLabel := "slot"
	if len(wantNorm) > 6 {
		iccidLabel = "..." + wantNorm[len(wantNorm)-6:]
	} else if wantNorm != "" {
		iccidLabel = wantNorm
	}
	s.appendAuditLocked(model.AuditLog{
		ID:               s.nextIDStringLocked("audit"),
		Actor:            "admin",
		DeviceName:       dev.Name,
		Action:           "update_vowifi_config",
		ParameterSummary: fmt.Sprintf("card=%s enabled=%t resident=%t epdg=%s", iccidLabel, req.Enabled, req.Resident, firstNonEmpty(req.EPDG, "auto")),
		Result:           "success",
		CreatedAt:        req.UpdatedAt,
	})
	s.dbSaveNextIDLocked()
	return req, nil
}

func preserveMaskedProxyPassword(incoming, existing string) string {
	incURL, err := url.Parse(strings.TrimSpace(incoming))
	if err != nil || incURL.User == nil {
		return incoming
	}
	pass, hasPass := incURL.User.Password()
	if !hasPass || pass != "***" {
		return incoming
	}
	extURL, extErr := url.Parse(strings.TrimSpace(existing))
	if extErr != nil || extURL.User == nil {
		return incoming
	}
	extPass, extHasPass := extURL.User.Password()
	if !extHasPass {
		return incoming
	}
	if strings.EqualFold(incURL.Scheme, extURL.Scheme) &&
		strings.EqualFold(incURL.Host, extURL.Host) &&
		incURL.User.Username() == extURL.User.Username() {
		incURL.User = url.UserPassword(incURL.User.Username(), extPass)
		return incURL.String()
	}
	return incoming
}

func (s *Store) UpdateDeviceVoWiFiRuntime(deviceID, status, summary string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	dev, ok := s.findDeviceLocked(deviceID)
	if !ok {
		return
	}
	if dev.VoWiFiStatus == status && dev.VoWiFiSummary == summary {
		return
	}
	dev.VoWiFiStatus = status
	dev.VoWiFiSummary = summary
	s.upsertDeviceLocked(dev)
	if s.db != nil {
		if s.dirtyDevices == nil {
			s.dirtyDevices = make(map[string]struct{})
		}
		s.dirtyDevices[dev.ID] = struct{}{}
	}
	s.emitEventLocked("device.updated", dev)
}

func cloneCallRecord(rec model.CallRecord) model.CallRecord {
	if len(rec.Transcript) > 0 {
		cp := make([]model.CallTranscriptSegment, len(rec.Transcript))
		copy(cp, rec.Transcript)
		rec.Transcript = cp
	}
	return rec
}

func (s *Store) CallRecords(deviceID string) []model.CallRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	filter := strings.TrimSpace(deviceID)
	if filter == "" || filter == "all" {
		out := make([]model.CallRecord, len(s.callRecords))
		for i, item := range s.callRecords {
			out[i] = cloneCallRecord(item)
		}
		return out
	}
	var matchDevID string
	if dev, ok := s.findDeviceLocked(filter); ok {
		matchDevID = dev.ID
	}
	out := make([]model.CallRecord, 0, len(s.callRecords))
	for _, item := range s.callRecords {
		if item.DeviceID == filter || (matchDevID != "" && item.DeviceID == matchDevID) {
			out = append(out, cloneCallRecord(item))
		}
	}
	return out
}

func (s *Store) NextCallID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := s.nextIDStringLocked("call")
	s.dbSaveNextIDLocked()
	return id
}

func (s *Store) SaveCallRecord(rec model.CallRecord) model.CallRecord {
	s.mu.Lock()
	defer s.mu.Unlock()

	if dev, ok := s.findDeviceLocked(rec.DeviceID); ok {
		rec.DeviceID = dev.ID
		if rec.DeviceName == "" {
			rec.DeviceName = dev.Name
		}
	}
	if rec.ID == "" {
		rec.ID = s.nextIDStringLocked("call")
		s.dbSaveNextIDLocked()
	}
	for i := range s.callRecords {
		if s.callRecords[i].ID == rec.ID {
			if len(s.callRecords[i].Transcript) > 0 {
				rec.Transcript = s.callRecords[i].Transcript
			} else if len(rec.Transcript) > 0 {
				rec = cloneCallRecord(rec)
			}
			s.callRecords[i] = rec
			out := cloneCallRecord(rec)
			s.dbUpsertCallRecordLocked(out)
			s.emitEventLocked("call.updated", out)
			return out
		}
	}
	rec = cloneCallRecord(rec)
	s.callRecords = append([]model.CallRecord{rec}, s.callRecords...)
	out := cloneCallRecord(rec)
	s.dbUpsertCallRecordLocked(out)
	if len(s.callRecords) > maxRetainedCallRecords {
		for _, old := range s.callRecords[maxRetainedCallRecords:] {
			s.dbDeleteCallRecordLocked(old.ID)
		}
		s.callRecords = s.callRecords[:maxRetainedCallRecords]
	}
	s.emitEventLocked("call.updated", out)
	return out
}

func (s *Store) AppendCallTranscript(callID string, seg model.CallTranscriptSegment) (model.CallRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	target := strings.TrimSpace(callID)
	for i := range s.callRecords {
		if s.callRecords[i].ID == target {
			if seg.ID == "" {
				seg.ID = s.nextIDStringLocked("tr")
				s.dbSaveNextIDLocked()
			}
			if seg.Timestamp.IsZero() {
				seg.Timestamp = time.Now()
			}
			seg.Partial = false
			existing := s.callRecords[i].Transcript
			replaced := false
			nextTranscript := make([]model.CallTranscriptSegment, len(existing))
			copy(nextTranscript, existing)
			for j := range nextTranscript {
				if nextTranscript[j].ID == seg.ID {
					nextTranscript[j] = seg
					replaced = true
					break
				}
			}
			if !replaced {
				insertAt := len(nextTranscript)
				for insertAt > 0 && nextTranscript[insertAt-1].Timestamp.After(seg.Timestamp) {
					insertAt--
				}
				nextTranscript = append(nextTranscript, model.CallTranscriptSegment{})
				copy(nextTranscript[insertAt+1:], nextTranscript[insertAt:])
				nextTranscript[insertAt] = seg
			}
			if len(nextTranscript) > 300 {
				nextTranscript = append([]model.CallTranscriptSegment(nil), nextTranscript[len(nextTranscript)-300:]...)
			}
			s.callRecords[i].Transcript = nextTranscript
			if seg.Error == "" {
				s.callRecords[i].TranslateError = ""
			} else {
				s.callRecords[i].TranslateError = seg.Error
			}
			out := cloneCallRecord(s.callRecords[i])
			s.dbUpsertCallRecordLocked(out)
			s.emitEventLocked("call.updated", out)
			return out, true
		}
	}
	return model.CallRecord{}, false
}

func (s *Store) DeleteCallRecord(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	target := strings.TrimSpace(id)
	for i, item := range s.callRecords {
		if item.ID == target {
			s.callRecords = append(s.callRecords[:i], s.callRecords[i+1:]...)
			s.dbDeleteCallRecordLocked(item.ID)
			s.emitEventLocked("call.deleted", map[string]string{"id": item.ID})
			return nil
		}
	}
	return wrapStoreErr(ErrNotFound, "call record not found")
}

func (s *Store) RevokeAdminSessionNonce(nonce string, expUnix int64) {
	nonce = strings.TrimSpace(nonce)
	if nonce == "" {
		return
	}
	nowUnix := time.Now().Unix()
	if expUnix <= nowUnix {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.revokedAdminNonces == nil {
		s.revokedAdminNonces = make(map[string]int64)
	}
	for k, exp := range s.revokedAdminNonces {
		if exp <= nowUnix {
			delete(s.revokedAdminNonces, k)
		}
	}
	if _, exists := s.revokedAdminNonces[nonce]; !exists && len(s.revokedAdminNonces) >= 1024 {
		var oldestKey string
		var oldestExp int64
		for k, exp := range s.revokedAdminNonces {
			if oldestKey == "" || exp < oldestExp {
				oldestKey = k
				oldestExp = exp
			}
		}
		if oldestKey != "" {
			delete(s.revokedAdminNonces, oldestKey)
		}
	}
	s.revokedAdminNonces[nonce] = expUnix
	s.dbSaveRevokedAdminNoncesLocked()
}

func (s *Store) IsAdminSessionNonceRevoked(nonce string, nowUnix int64) bool {
	nonce = strings.TrimSpace(nonce)
	if nonce == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.revokedAdminNonces) == 0 {
		return false
	}
	exp, ok := s.revokedAdminNonces[nonce]
	if !ok {
		return false
	}
	if exp <= nowUnix {
		delete(s.revokedAdminNonces, nonce)
		s.dbSaveRevokedAdminNoncesLocked()
		return false
	}
	return true
}
