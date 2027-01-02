package vowifi

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	ims "github.com/damonto/ims-go"
	imssip "github.com/damonto/ims-go/ims/sip"
	imssms "github.com/damonto/ims-go/ims/sms"
	imsvoice "github.com/damonto/ims-go/ims/voice"
	swutunnel "github.com/damonto/ims-go/swu/tunnel"
	"github.com/damonto/ims-go/wfcsetup"

	"sms-forwarding/server/api/internal/model"
	"sms-forwarding/server/api/internal/modem"
)

type StoreBackend interface {
	Devices() []model.Device
	FindDevice(id string) (model.Device, bool)
	VoWiFiConfigs() []model.VoWiFiConfig
	FindVoWiFiConfig(deviceID string) (model.VoWiFiConfig, bool)
	UpsertVoWiFiConfig(req model.VoWiFiConfig) (model.VoWiFiConfig, error)
	UpdateDeviceVoWiFiRuntime(deviceID, status, summary string)
	CallRecords(deviceID string) []model.CallRecord
	NextCallID() string
	SaveCallRecord(rec model.CallRecord) model.CallRecord
	AppendCallTranscript(callID string, seg model.CallTranscriptSegment) (model.CallRecord, bool)
	DeleteCallRecord(id string) error
	CallTranslationConfig() model.CallTranslationConfig
	EmitTransientEvent(eventType string, payload interface{})
	HasActiveKeepaliveRun(deviceID string) bool
	StoreTerminalSMS(req model.TerminalSMSRequest) (model.SMSMessage, bool, error)
	StoreTerminalLogs(req model.TerminalLogRequest) error
}

type ModemProvider interface {
	FindSession(deviceOrRecordID string) *modem.SlotSession
	SetCellularCallHandler(fn func(modem.CellularCallEvent))
	SetIMSSMSSender(fn func(ctx context.Context, deviceID, phone, body string, preferIMS bool) (string, bool, error))
	SetProfileSwitchedHandler(fn func(deviceID, iccid string))
}

type extendedModemProvider interface {
	SetIMSSMSLineSender(fn func(ctx context.Context, deviceID, targetICCID, phone, body string, preferIMS bool) (string, bool, error))
	SetIMSSMSAvailabilityChecker(fn func(deviceID, targetICCID string) bool)
	SetProfileSwitchedExHandler(fn func(deviceID, iccid string, manual bool))
}

type multiLineStoreBackend interface {
	FindVoWiFiLineConfig(deviceID, iccid string) (model.VoWiFiConfig, bool)
	EsimProfiles() []model.EsimProfile
}

type vowifiOnlineHookStore interface {
	SetVoWiFiLineOnlineChecker(fn func(deviceID, iccid string) bool)
}

type vowifiBorrowHookStore interface {
	SetVoWiFiCardBorrowChecker(fn func(deviceID string) bool)
}

type esimTaskCheckStore interface {
	HasActiveEsimTask(deviceID string) bool
}

type deviceRunner struct {
	regAtomic      atomic.Bool
	authNormAtomic atomic.Value // string

	mu            sync.Mutex
	connectMu     sync.Mutex
	lineKey       string
	deviceRecID   string
	terminalID    string
	authICCID     string
	cfg           model.VoWiFiConfig
	state         model.VoWiFiStateSnapshot
	client        *ims.Client
	simReader     *leasedUSIMReader
	ussdSession   *ims.USSDSession
	cancelFn      context.CancelFunc
	attemptCancel context.CancelFunc
	connectEpoch  uint64
	connectedOnce bool
	running       bool
	simActive     bool // test/custom-hook registration flag when client is nil
	failCount     int
	nextRetryAt   time.Time
}

func (r *deviceRunner) syncAtomicsLocked() {
	norm := normalizeVoWiFiICCID(firstNonEmpty(r.authICCID, r.state.ICCID, r.cfg.ICCID))
	r.authNormAtomic.Store(norm)
	r.regAtomic.Store(r.state.Active && (r.client != nil || r.simActive))
}

func (r *deviceRunner) atomicAuthNorm() string {
	if v := r.authNormAtomic.Load(); v != nil {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

func (r *deviceRunner) beginConnectAttempt(parent context.Context) (uint64, context.Context) {
	if parent == nil {
		parent = context.Background()
	}
	attemptCtx, attemptCancel := context.WithCancel(parent)
	r.mu.Lock()
	if r.attemptCancel != nil {
		r.attemptCancel()
	}
	r.connectEpoch++
	epoch := r.connectEpoch
	r.attemptCancel = attemptCancel
	r.mu.Unlock()
	return epoch, attemptCtx
}

func (r *deviceRunner) isAttemptCurrent(epoch uint64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.connectEpoch == epoch
}

type activeCall struct {
	// Immutable identity fields populated before publication into m.activeCalls (lock-free read).
	callID       string
	deviceRecID  string
	channel      string
	direction    string
	terminalID   string
	runner       *deviceRunner
	runnerClient *ims.Client

	// persistMu serializes Store.SaveCallRecord writes for this call outside ac.mu and m.mu,
	// breaking the m.mu -> ac.mu -> Store.mu -> m.mu lock cycle.
	persistMu sync.Mutex

	mu              sync.Mutex
	record          model.CallRecord
	imsCall         *imsvoice.Call
	imsCallID       string
	dialCancel      context.CancelFunc
	audio           *CallAudioBridge
	translator      *callTranslatorSession
	liveSegments    map[string]model.CallTranscriptSegment
	translateOptOut bool
	createdAt       time.Time
	lastRingAt      time.Time
	lastCLCCCheckAt time.Time
	finished        bool
}

type dynamicCallEndpoint struct {
	ac *activeCall
}

func (d dynamicCallEndpoint) Media() imsvoice.NegotiatedMedia {
	d.ac.mu.Lock()
	c := d.ac.imsCall
	st := d.ac.record.State
	d.ac.mu.Unlock()
	if c == nil || (st != "early_media" && st != "active") {
		return imsvoice.NegotiatedMedia{}
	}
	return c.Media()
}

func (d dynamicCallEndpoint) ReadRTP(ctx context.Context) ([]byte, error) {
	d.ac.mu.Lock()
	c := d.ac.imsCall
	st := d.ac.record.State
	d.ac.mu.Unlock()
	if c == nil || (st != "early_media" && st != "active") {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(25 * time.Millisecond):
			return nil, errors.New("media not open yet")
		}
	}
	pkt, _, err := c.ReadRTP(ctx)
	return pkt, err
}

func (d dynamicCallEndpoint) WriteRTP(ctx context.Context, data []byte) error {
	d.ac.mu.Lock()
	c := d.ac.imsCall
	st := d.ac.record.State
	d.ac.mu.Unlock()
	if c == nil || (st != "early_media" && st != "active") {
		return errors.New("media not open yet")
	}
	return c.WriteRTP(ctx, data)
}

// Manager coordinates multi-profile resident VoWiFi (IMS over IKEv2/IPSec), time-shared eUICC
// card authentication scheduling, Dual-Channel Voice Calls, browser PCM16 audio bridges,
// IMS SMS routing, and interactive USSD sessions.
type Manager struct {
	store  StoreBackend
	modems ModemProvider
	root   context.Context

	mu                   sync.RWMutex
	runners              map[string]*deviceRunner      // keyed by lineRunnerKey(Device.ID, ICCID)
	schedulers           map[string]*slotAuthScheduler // keyed by Device.ID
	activeCalls          map[string]*activeCall        // keyed by CallRecord.ID ("call-101")
	lastBusyCellularRing map[string]time.Time          // keyed by Device.ID, debounces missed-call rows on busy ring
	onStateChanged       func(model.VoWiFiStateSnapshot)
	anchorRestoreDelay   time.Duration

	// Optional hooks for deterministic multi-profile unit testing without live carrier ePDG / hardware UART
	switchProfileHook      func(ctx context.Context, devRecID, targetICCID string) error
	slotICCIDHook          func(devRecID string) string
	simTxFactory           simTransmitterFactory
	connectClientHook      func(ctx context.Context, r *deviceRunner, dev model.Device, simReader *leasedUSIMReader) error
	sendIMSSMSHook         func(ctx context.Context, r *deviceRunner, phone, body string) (string, error)
	cellularCallCheckHook  func(devRecID string) (hasCall bool, supported bool)
	cellularCallsCLCCHook  func(devRecID string) (calls []modem.CLCCCall, supported bool)
	cellularRingSilenceDur time.Duration
	incomingRingMaxDur     time.Duration
	outgoingRingMaxDur     time.Duration
	callWatchdogInterval   time.Duration
}

func (m *Manager) baseContext() context.Context {
	if m.root != nil {
		return m.root
	}
	return context.Background()
}

func lineRunnerKey(devRecID, iccid string) string {
	norm := normalizeVoWiFiICCID(iccid)
	if norm == "" {
		return devRecID
	}
	return devRecID + "::" + norm
}

func (m *Manager) SetStateChangeHandler(fn func(model.VoWiFiStateSnapshot)) {
	m.mu.Lock()
	m.onStateChanged = fn
	m.mu.Unlock()
}

func (m *Manager) emitState(snap model.VoWiFiStateSnapshot) {
	m.mu.RLock()
	fn := m.onStateChanged
	m.mu.RUnlock()
	if fn != nil {
		fn(snap)
	}
}

func NewManager(store StoreBackend, modems ModemProvider) *Manager {
	log.Printf("vowifi engine initialized (pure-Go IKEv2/IPSec + SIP/RTP AMR-WB/AMR/PCMU + Multi-Profile Resident Scheduler)")
	m := &Manager{
		store:                store,
		modems:               modems,
		root:                 context.Background(),
		runners:              make(map[string]*deviceRunner),
		schedulers:           make(map[string]*slotAuthScheduler),
		activeCalls:          make(map[string]*activeCall),
		lastBusyCellularRing: make(map[string]time.Time),
	}
	if hookStore, ok := store.(vowifiOnlineHookStore); ok {
		hookStore.SetVoWiFiLineOnlineChecker(m.IsLineRegistered)
	}
	if borrowStore, ok := store.(vowifiBorrowHookStore); ok {
		borrowStore.SetVoWiFiCardBorrowChecker(m.IsCardBorrowing)
	}
	if modems != nil {
		modems.SetCellularCallHandler(m.handleCellularCallEvent)
		modems.SetIMSSMSSender(m.sendSMSViaIMS)
		modems.SetProfileSwitchedHandler(func(deviceID, iccid string) {
			m.handleProfileSwitchedEx(deviceID, iccid, true)
		})
		if ext, ok := modems.(extendedModemProvider); ok {
			ext.SetIMSSMSLineSender(m.sendSMSViaIMSLine)
			ext.SetIMSSMSAvailabilityChecker(m.IsLineRegistered)
			ext.SetProfileSwitchedExHandler(m.handleProfileSwitchedEx)
		}
		if borrowAware, ok := modems.(interface{ SetCardBorrowChecker(func(string) bool) }); ok {
			borrowAware.SetCardBorrowChecker(m.IsCardBorrowing)
		}
	}
	return m
}

func (m *Manager) Start(ctx context.Context) {
	m.root = ctx
	go func() {
		watchdogDur := m.callWatchdogTickInterval()
		callTicker := time.NewTicker(watchdogDur)
		defer callTicker.Stop()
		m.sweepActiveCalls(time.Now())
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-callTicker.C:
				m.sweepActiveCalls(now)
			}
		}
	}()
	go func() {
		// Brief delay on boot to allow USB bridges to finish initial slot probing
		select {
		case <-time.After(2 * time.Second):
		case <-ctx.Done():
			return
		}
		m.reconcileEnabledConfigs()

		ticker := time.NewTicker(12 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				m.stopAll()
				return
			case <-ticker.C:
				m.reconcileEnabledConfigs()
			}
		}
	}()
}

func normalizeVoWiFiICCID(raw string) string {
	return strings.ToLower(strings.TrimRight(strings.TrimSpace(raw), "Ff"))
}

func (m *Manager) findLineConfig(deviceID, iccid string) (model.VoWiFiConfig, bool) {
	if ml, ok := m.store.(multiLineStoreBackend); ok {
		return ml.FindVoWiFiLineConfig(deviceID, iccid)
	}
	cfg, ok := m.store.FindVoWiFiConfig(deviceID)
	if ok && normalizeVoWiFiICCID(iccid) != "" && normalizeVoWiFiICCID(cfg.ICCID) != "" &&
		normalizeVoWiFiICCID(cfg.ICCID) != normalizeVoWiFiICCID(iccid) {
		return model.VoWiFiConfig{DeviceID: deviceID, ICCID: iccid}, false
	}
	return cfg, ok
}

func (m *Manager) deviceEsimProfiles(devRecID string) []model.EsimProfile {
	ml, ok := m.store.(multiLineStoreBackend)
	if !ok {
		return nil
	}
	var out []model.EsimProfile
	for _, p := range ml.EsimProfiles() {
		if p.DeviceID == devRecID {
			out = append(out, p)
		}
	}
	return out
}

func (m *Manager) findProfileMeta(devRecID, iccid string) (model.EsimProfile, bool) {
	norm := normalizeVoWiFiICCID(iccid)
	if norm == "" {
		return model.EsimProfile{}, false
	}
	for _, p := range m.deviceEsimProfiles(devRecID) {
		if normalizeVoWiFiICCID(p.ICCID) == norm {
			return p, true
		}
	}
	return model.EsimProfile{}, false
}

func (m *Manager) isAvailableProfile(devRecID, iccid string) bool {
	p, ok := m.findProfileMeta(devRecID, iccid)
	return ok && p.Available
}

func (m *Manager) isProfileExplicitlyMissing(devRecID, iccid string) bool {
	p, ok := m.findProfileMeta(devRecID, iccid)
	return ok && !p.Available
}

func (m *Manager) profileDisplayLabel(devRecID, iccid string) string {
	if p, ok := m.findProfileMeta(devRecID, iccid); ok {
		title := firstNonEmpty(p.Nickname, p.ProfileName, p.Provider)
		phone := strings.TrimSpace(p.PhoneNumber)
		if phone == "" && p.PhoneNumberConflict == "" && p.PhoneNumberSource != "stale_modem_cache" {
			phone = strings.TrimSpace(p.DetectedPhoneNumber)
		}
		if title != "" && phone != "" {
			return fmt.Sprintf("%s (%s)", title, phone)
		}
		if title != "" {
			return title
		}
		if phone != "" {
			return phone
		}
	}
	if dev, ok := m.store.FindDevice(devRecID); ok && normalizeVoWiFiICCID(dev.ICCID) == normalizeVoWiFiICCID(iccid) {
		if dev.Operator != "" && dev.PhoneNumber != "" {
			return fmt.Sprintf("%s (%s)", dev.Operator, dev.PhoneNumber)
		}
		return firstNonEmpty(dev.PhoneNumber, dev.Operator)
	}
	norm := normalizeVoWiFiICCID(iccid)
	if len(norm) > 6 {
		return "ICCID …" + norm[len(norm)-6:]
	}
	return norm
}

func (m *Manager) getSlotScheduler(devRecID string) *slotAuthScheduler {
	m.mu.Lock()
	defer m.mu.Unlock()
	sched, ok := m.schedulers[devRecID]
	if !ok {
		sched = newSlotAuthScheduler(m, devRecID)
		m.schedulers[devRecID] = sched
	}
	return sched
}

// IsCardBorrowing reports lock-freely whether the given slot is actively borrowing, switching,
// or queued to switch its physical eUICC card for VoWiFi authentication.
func (m *Manager) IsCardBorrowing(deviceID string) bool {
	target := strings.TrimSpace(deviceID)
	if target == "" {
		return false
	}
	m.mu.RLock()
	sched := m.schedulers[target]
	if sched == nil {
		for _, r := range m.runners {
			if r.terminalID == target {
				sched = m.schedulers[r.deviceRecID]
				break
			}
		}
	}
	m.mu.RUnlock()
	return sched != nil && sched.IsBusy()
}

func (m *Manager) ClearManualAnchorOverride(deviceID string) {
	dev, ok := m.store.FindDevice(deviceID)
	target := strings.TrimSpace(deviceID)
	if ok {
		target = dev.ID
	}
	m.mu.RLock()
	sched := m.schedulers[target]
	m.mu.RUnlock()
	if sched != nil {
		sched.ClearManualAnchorOverride()
	}
}

func (m *Manager) OnBackupRestored() {
	m.mu.RLock()
	preCalls := make([]*activeCall, 0, len(m.activeCalls))
	for _, ac := range m.activeCalls {
		preCalls = append(preCalls, ac)
	}
	m.mu.RUnlock()
	for _, ac := range preCalls {
		m.finishActiveCall(ac, "ended", "备份恢复重置通话")
	}
	m.sweepActiveCalls(time.Now())
	go m.reconcileEnabledConfigs()
}

func (m *Manager) acquireCardAuthLease(ctx context.Context, devRecID, targetICCID string, manual bool) (*cardAuthLease, error) {
	return m.getSlotScheduler(devRecID).Acquire(ctx, targetICCID, manual)
}

func (m *Manager) hasCustomCardBackend() bool {
	return m.switchProfileHook != nil || m.connectClientHook != nil
}

func (m *Manager) findActiveSlotSession(devRecID string) *modem.SlotSession {
	if m.modems == nil {
		return nil
	}
	sess := m.modems.FindSession(devRecID)
	if sess == nil || !sess.IsActive() {
		return nil
	}
	return sess
}

func (m *Manager) currentSlotICCID(devRecID string) string {
	if m.slotICCIDHook != nil {
		if v := strings.TrimSpace(m.slotICCIDHook(devRecID)); v != "" {
			return v
		}
	}
	if sess := m.findActiveSlotSession(devRecID); sess != nil {
		if v := strings.TrimSpace(sess.ICCID()); v != "" {
			return v
		}
	}
	if dev, ok := m.store.FindDevice(devRecID); ok {
		return strings.TrimSpace(dev.ICCID)
	}
	return ""
}

func (m *Manager) slotCardBusyReason(devRecID string) string {
	if m.store.HasActiveKeepaliveRun(devRecID) {
		return "保活切卡任务执行中"
	}
	if taskStore, ok := m.store.(esimTaskCheckStore); ok && taskStore.HasActiveEsimTask(devRecID) {
		return "eSIM LPA 下载任务执行中"
	}
	if ac := m.findActiveCallForDevice(devRecID); ac != nil {
		if ac.channel == "cellular" {
			return "当前插槽有进行中的蜂窝通话"
		}
	}
	if sess := m.findActiveSlotSession(devRecID); sess != nil && sess.IsAPDUExclusive() {
		return "eSIM LPA 下载任务占用中"
	}
	return ""
}

func (m *Manager) acquireAndEnsureSlotForAuth(ctx context.Context, devRecID, targetICCID string, needSwitch bool) (*modem.SlotSession, bool, error) {
	wantNorm := normalizeVoWiFiICCID(targetICCID)
	if wantNorm == "" {
		return nil, false, errors.New("目标 SIM / eSIM ICCID 为空")
	}
	if p, hasMeta := m.findProfileMeta(devRecID, targetICCID); hasMeta && !p.Available {
		return nil, false, errors.New("目标 eSIM Profile 不在当前卡内，无法自动切换鉴权")
	}
	if m.switchProfileHook != nil {
		if needSwitch {
			m.markLineSwitchingCard(devRecID, targetICCID)
			if err := m.switchProfileHook(ctx, devRecID, targetICCID); err != nil {
				return nil, false, err
			}
		}
		return m.findActiveSlotSession(devRecID), false, nil
	}
	sess := m.findActiveSlotSession(devRecID)
	if sess == nil || !sess.IsActive() {
		return nil, false, errors.New("目标模组插槽当前离线，无法切换到待鉴权的 eSIM Profile")
	}
	if needSwitch {
		m.markLineSwitchingCard(devRecID, targetICCID)
		if dev, ok := m.store.FindDevice(devRecID); ok {
			m.logDevice(dev.DeviceID, "info", fmt.Sprintf("VoWiFi 借卡调度：正在临时切换 eSIM 至 %s 完成 AKA 鉴权...", m.profileDisplayLabel(dev.ID, targetICCID)))
		}
	}
	if err := sess.AcquireAndEnsureProfileForAuth(ctx, targetICCID); err != nil {
		return nil, false, err
	}
	return sess, true, nil
}

func (m *Manager) switchSlotToAnchorProfile(ctx context.Context, devRecID, anchorICCID string) error {
	if m.switchProfileHook != nil {
		return m.switchProfileHook(ctx, devRecID, anchorICCID)
	}
	sess := m.findActiveSlotSession(devRecID)
	if sess == nil {
		return errors.New("slot offline")
	}
	return sess.SwitchProfileForAuth(ctx, anchorICCID)
}

func (m *Manager) desiredCellularAnchorICCID(devRecID, preBorrowICCID, manualOverrideICCID string, switchedAway bool) string {
	profiles := m.deviceEsimProfiles(devRecID)
	isAvail := func(iccid string) bool {
		if normalizeVoWiFiICCID(iccid) == "" {
			return false
		}
		if len(profiles) == 0 {
			// Fresh/unsynced eSIM profile ledger: still allow restoring the known physical card from before the borrow.
			return true
		}
		return m.isAvailableProfile(devRecID, iccid)
	}
	// If the user manually switched the physical eUICC to a specific card (even if that card also has VoWiFi!),
	// respect that manual choice across routine background borrows until changed or anchor re-pinned.
	if isAvail(manualOverrideICCID) {
		return manualOverrideICCID
	}
	for _, p := range profiles {
		if p.Available && p.CellularAnchor && normalizeVoWiFiICCID(p.ICCID) != "" {
			return p.ICCID
		}
	}
	if switchedAway && isAvail(preBorrowICCID) {
		return preBorrowICCID
	}
	return ""
}

func (m *Manager) markLineAuthQueued(devRecID, targetICCID string, queued bool) {
	r := m.findLineRunner(devRecID, targetICCID)
	if r == nil {
		return
	}
	r.mu.Lock()
	if r.state.AuthQueued == queued {
		r.mu.Unlock()
		return
	}
	r.state.AuthQueued = queued
	if queued && !r.state.Active {
		r.state.Status = "authenticating"
	}
	r.state.UpdatedAt = time.Now()
	snap := m.snapshotBaseLocked(r)
	r.mu.Unlock()
	snap = m.enrichSnapshot(devRecID, snap)
	m.syncDeviceVoWiFiSummary(devRecID)
	m.emitState(snap)
}

func (m *Manager) markLineSwitchingCard(devRecID, targetICCID string) {
	r := m.findLineRunner(devRecID, targetICCID)
	if r == nil {
		return
	}
	r.mu.Lock()
	if !r.state.Active {
		r.state.Status = "authenticating"
		r.state.AuthQueued = false
		r.state.UpdatedAt = time.Now()
	}
	snap := m.snapshotBaseLocked(r)
	r.mu.Unlock()
	snap = m.enrichSnapshot(devRecID, snap)
	m.syncDeviceVoWiFiSummary(devRecID)
	m.emitState(snap)
}

func (m *Manager) hasExplicitLineConfig(devRecID, iccid string) bool {
	want := normalizeVoWiFiICCID(iccid)
	if want == "" {
		return false
	}
	for _, c := range m.store.VoWiFiConfigs() {
		if c.DeviceID == devRecID && normalizeVoWiFiICCID(c.ICCID) == want {
			return true
		}
	}
	return false
}

func (m *Manager) pruneDeletedDeviceResources() {
	existing := make(map[string]struct{})
	for _, d := range m.store.Devices() {
		existing[d.ID] = struct{}{}
	}
	var orphanRunners []*deviceRunner
	var orphanSchedulers []*slotAuthScheduler
	m.mu.Lock()
	for key, r := range m.runners {
		if _, ok := existing[r.deviceRecID]; !ok {
			orphanRunners = append(orphanRunners, r)
			delete(m.runners, key)
		}
	}
	for devID, sched := range m.schedulers {
		if _, ok := existing[devID]; !ok {
			orphanSchedulers = append(orphanSchedulers, sched)
			delete(m.schedulers, devID)
		}
	}
	m.mu.Unlock()

	for _, sched := range orphanSchedulers {
		sched.Stop()
	}
	for _, r := range orphanRunners {
		m.stopRunner(r, "closed", "")
	}
}

func (m *Manager) reconcileEnabledConfigs() {
	now := time.Now()
	m.pruneDeletedDeviceResources()

	m.mu.RLock()
	activeRunners := make([]*deviceRunner, 0, len(m.runners))
	for _, r := range m.runners {
		activeRunners = append(activeRunners, r)
	}
	m.mu.RUnlock()

	for _, r := range activeRunners {
		r.mu.Lock()
		isLive := r.running || r.state.Active || r.client != nil || r.simActive
		devRecID := r.deviceRecID
		rawICCID := firstNonEmpty(r.authICCID, r.state.ICCID, r.cfg.ICCID)
		authICCID := normalizeVoWiFiICCID(rawICCID)
		isResident := r.cfg.Resident
		isActiveReg := r.state.Active
		r.mu.Unlock()
		if !isLive {
			continue
		}
		dev, ok := m.store.FindDevice(devRecID)
		if !ok {
			m.stopRunner(r, "offline", "")
			continue
		}
		cfg, hasCfg := m.findLineConfig(dev.ID, rawICCID)
		if !hasCfg || !cfg.Enabled {
			m.stopRunner(r, "idle", "")
			continue
		}
		r.mu.Lock()
		prevCfg := r.cfg
		r.cfg = cfg
		r.state.Enabled = cfg.Enabled
		r.state.Resident = cfg.Resident
		r.syncAtomicsLocked()
		r.mu.Unlock()
		isResident = cfg.Resident
		if vowifiTunnelParamsChanged(prevCfg, cfg) {
			m.stopRunnerClientOnly(r, "idle")
			continue
		}
		if !isResident {
			// Legacy single-card follow mode: tear down when physical device goes offline or switches to another SIM.
			if dev.Status != "online" {
				m.stopRunner(r, "offline", "")
				continue
			}
			curICCID := normalizeVoWiFiICCID(m.currentSlotICCID(dev.ID))
			if curICCID == "" {
				m.stopRunner(r, "idle", "当前插槽无已启用的 SIM / eSIM")
				continue
			}
			if authICCID != "" && curICCID != authICCID {
				m.stopRunner(r, "idle", "SIM / eSIM ICCID 已变更，旧隧道已释放")
				continue
			}
			continue
		}

		// Resident multi-profile mode: keep established tunnels alive across profile switches and transient modem resets!
		if dev.Status == "online" && authICCID != "" && m.isProfileExplicitlyMissing(dev.ID, authICCID) {
			m.stopRunner(r, "idle", "该 eSIM Profile 已从卡内移除或已换卡，常驻隧道已释放")
			continue
		}
		if dev.Status != "online" && !isActiveReg {
			m.stopRunner(r, "offline", "")
			continue
		}
	}

	configs := m.store.VoWiFiConfigs()
	// Prioritize lines matching the slot's currently enabled physical ICCID first so cold-boot requires minimal switches.
	sort.SliceStable(configs, func(i, j int) bool {
		di, okI := m.store.FindDevice(configs[i].DeviceID)
		dj, okJ := m.store.FindDevice(configs[j].DeviceID)
		curI := ""
		if okI {
			curI = normalizeVoWiFiICCID(m.currentSlotICCID(di.ID))
		}
		curJ := ""
		if okJ {
			curJ = normalizeVoWiFiICCID(m.currentSlotICCID(dj.ID))
		}
		matchI := curI != "" && normalizeVoWiFiICCID(firstNonEmpty(configs[i].ICCID, curI)) == curI
		matchJ := curJ != "" && normalizeVoWiFiICCID(firstNonEmpty(configs[j].ICCID, curJ)) == curJ
		if matchI != matchJ {
			return matchI
		}
		return configs[i].DeviceID < configs[j].DeviceID
	})

	for _, cfg := range configs {
		if !cfg.Enabled {
			continue
		}
		dev, ok := m.store.FindDevice(cfg.DeviceID)
		if !ok || dev.Status != "online" {
			continue
		}
		curSlotICCID := m.currentSlotICCID(dev.ID)
		// Skip orphan legacy blank-ICCID rows when an explicit per-ICCID config already exists for the active card.
		if normalizeVoWiFiICCID(cfg.ICCID) == "" && normalizeVoWiFiICCID(curSlotICCID) != "" && m.hasExplicitLineConfig(dev.ID, curSlotICCID) {
			continue
		}
		targetICCID := strings.TrimSpace(firstNonEmpty(cfg.ICCID, curSlotICCID))
		targetNorm := normalizeVoWiFiICCID(targetICCID)
		if targetNorm == "" {
			continue
		}
		if m.isProfileExplicitlyMissing(dev.ID, targetICCID) {
			continue
		}
		// Non-resident configs only auto-connect while their SIM is the slot's active physical SIM.
		if !cfg.Resident && (normalizeVoWiFiICCID(curSlotICCID) == "" || targetNorm != normalizeVoWiFiICCID(curSlotICCID)) {
			continue
		}
		if m.slotCardBusyReason(dev.ID) != "" {
			continue
		}
		if !m.hasCustomCardBackend() {
			sess := m.findActiveSlotSession(dev.ID)
			if sess == nil {
				continue
			}
		}
		r := m.ensureLineRunner(dev, cfg, targetICCID)
		r.mu.Lock()
		alreadyRunning := r.running || r.state.Active
		status := r.state.Status
		switchLimited := r.state.SwitchLimited
		retryReady := r.nextRetryAt.IsZero() || !now.Before(r.nextRetryAt)
		r.mu.Unlock()
		if !alreadyRunning && status != "action_required" && !switchLimited && retryReady {
			epoch, attemptCtx := r.beginConnectAttempt(m.baseContext())
			go func(devID, iccid string, ep uint64, aCtx context.Context) {
				_, _ = m.connectLineWithEpoch(aCtx, devID, iccid, false, ep)
			}(dev.ID, targetICCID, epoch, attemptCtx)
		}
	}
}

func (m *Manager) stopAll() {
	m.mu.RLock()
	runners := make([]*deviceRunner, 0, len(m.runners))
	for _, r := range m.runners {
		runners = append(runners, r)
	}
	schedulers := make([]*slotAuthScheduler, 0, len(m.schedulers))
	for _, s := range m.schedulers {
		schedulers = append(schedulers, s)
	}
	calls := make([]*activeCall, 0, len(m.activeCalls))
	for _, ac := range m.activeCalls {
		calls = append(calls, ac)
	}
	m.mu.RUnlock()

	for _, s := range schedulers {
		s.Stop()
	}
	for _, ac := range calls {
		m.finishActiveCall(ac, "ended", "服务已停止")
	}
	for _, r := range runners {
		m.stopRunner(r, "closed", "")
	}
}

func (m *Manager) findLineRunner(devRecID, iccid string) *deviceRunner {
	norm := normalizeVoWiFiICCID(iccid)
	m.mu.RLock()
	defer m.mu.RUnlock()
	if norm != "" {
		if r, ok := m.runners[lineRunnerKey(devRecID, norm)]; ok {
			return r
		}
		if legacy, ok := m.runners[devRecID]; ok {
			legacy.mu.Lock()
			legNorm := normalizeVoWiFiICCID(firstNonEmpty(legacy.authICCID, legacy.cfg.ICCID, legacy.state.ICCID))
			legacy.mu.Unlock()
			if legNorm == norm {
				return legacy
			}
		}
		return nil
	}
	if r, ok := m.runners[devRecID]; ok {
		return r
	}
	curNorm := normalizeVoWiFiICCID(m.currentSlotICCID(devRecID))
	if curNorm != "" {
		if r, ok := m.runners[lineRunnerKey(devRecID, curNorm)]; ok {
			return r
		}
	}
	return nil
}

func (m *Manager) ensureRunner(dev model.Device, cfg model.VoWiFiConfig) *deviceRunner {
	return m.ensureLineRunner(dev, cfg, firstNonEmpty(cfg.ICCID, dev.ICCID))
}

func (m *Manager) ensureLineRunner(dev model.Device, cfg model.VoWiFiConfig, targetICCID string) *deviceRunner {
	cleanICCID := strings.TrimSpace(firstNonEmpty(targetICCID, cfg.ICCID, dev.ICCID))
	norm := normalizeVoWiFiICCID(cleanICCID)
	key := lineRunnerKey(dev.ID, norm)

	m.mu.Lock()
	r, exists := m.runners[key]
	if !exists && norm != "" {
		// Upgrade an idle legacy device-keyed runner cleanly if it matches or has no ICCID yet.
		if leg, hasLeg := m.runners[dev.ID]; hasLeg {
			leg.mu.Lock()
			legNorm := normalizeVoWiFiICCID(firstNonEmpty(leg.authICCID, leg.cfg.ICCID))
			idleLeg := !leg.running && !leg.state.Active && (legNorm == "" || legNorm == norm)
			leg.mu.Unlock()
			if idleLeg {
				delete(m.runners, dev.ID)
				leg.lineKey = key
				m.runners[key] = leg
				r = leg
				exists = true
			}
		}
	}
	if !exists {
		r = &deviceRunner{
			lineKey:     key,
			deviceRecID: dev.ID,
			terminalID:  dev.DeviceID,
			cfg:         cfg,
			state: model.VoWiFiStateSnapshot{
				LineKey:    key,
				DeviceID:   dev.ID,
				DeviceName: dev.Name,
				Enabled:    cfg.Enabled,
				Resident:   cfg.Resident,
				Status:     "idle",
				ICCID:      cleanICCID,
				IMSI:       m.initialIMSIForLine(dev, cleanICCID),
				MCCMNC:     mccMncFromIMSI(m.initialIMSIForLine(dev, cleanICCID)),
				IMEI:       firstNonEmpty(cfg.IMEI, dev.IMEI),
				EPDG:       cfg.EPDG,
				UpdatedAt:  time.Now(),
			},
		}
		r.syncAtomicsLocked()
		m.runners[key] = r
		m.mu.Unlock()
		return r
	}
	m.mu.Unlock()

	r.mu.Lock()
	r.lineKey = key
	r.terminalID = dev.DeviceID
	r.cfg = cfg
	r.state.LineKey = key
	r.state.DeviceName = dev.Name
	r.state.Enabled = cfg.Enabled
	r.state.Resident = cfg.Resident
	if cleanICCID != "" {
		r.state.ICCID = cleanICCID
	}
	if imsi := m.initialIMSIForLine(dev, cleanICCID); imsi != "" && r.state.IMSI == "" {
		r.state.IMSI = imsi
		r.state.MCCMNC = mccMncFromIMSI(imsi)
	}
	if imei := firstNonEmpty(cfg.IMEI, r.state.IMEI, dev.IMEI); imei != "" {
		r.state.IMEI = imei
	}
	if cfg.EPDG != "" {
		r.state.EPDG = cfg.EPDG
	}
	r.syncAtomicsLocked()
	r.mu.Unlock()
	return r
}

func (m *Manager) initialIMSIForLine(dev model.Device, iccid string) string {
	if normalizeVoWiFiICCID(iccid) != "" && normalizeVoWiFiICCID(iccid) == normalizeVoWiFiICCID(dev.ICCID) {
		return dev.IMSI
	}
	return ""
}

// snapshotBaseLocked copies runner fields and syncs lock-free atomics while holding r.mu.Lock().
// It MUST NOT call into m.store or m.currentSlotICCID (preventing AB-BA deadlocks with Store.mu).
func (m *Manager) snapshotBaseLocked(r *deviceRunner) model.VoWiFiStateSnapshot {
	r.syncAtomicsLocked()
	snap := r.state
	iccid := firstNonEmpty(r.authICCID, snap.ICCID, r.cfg.ICCID)
	snap.ICCID = iccid
	snap.LineKey = lineRunnerKey(r.deviceRecID, iccid)
	snap.Resident = r.cfg.Resident
	snap.Enabled = r.cfg.Enabled || snap.Enabled
	if r.simReader != nil {
		snap.DetachedCard = snap.Active && r.simReader.IsDetached()
	}
	return snap
}

// enrichSnapshot attaches Store profile metadata and live CardActive flags AFTER r.mu is unlocked.
func (m *Manager) enrichSnapshot(devRecID string, snap model.VoWiFiStateSnapshot) model.VoWiFiStateSnapshot {
	curSlotNorm := normalizeVoWiFiICCID(m.currentSlotICCID(devRecID))
	snap.CardActive = curSlotNorm != "" && normalizeVoWiFiICCID(snap.ICCID) == curSlotNorm
	if p, ok := m.findProfileMeta(devRecID, snap.ICCID); ok {
		snap.ProfileID = p.ID
		snap.ProfileName = firstNonEmpty(p.Nickname, p.ProfileName, p.Provider)
		phone := strings.TrimSpace(p.PhoneNumber)
		if phone == "" && p.PhoneNumberConflict == "" && p.PhoneNumberSource != "stale_modem_cache" {
			phone = strings.TrimSpace(p.DetectedPhoneNumber)
		}
		snap.PhoneNumber = phone
	} else if dev, ok := m.store.FindDevice(devRecID); ok && snap.CardActive {
		snap.ProfileName = dev.Operator
		snap.PhoneNumber = dev.PhoneNumber
	}
	return snap
}

func (m *Manager) syncDeviceVoWiFiSummary(devRecID string) {
	dev, ok := m.store.FindDevice(devRecID)
	if !ok {
		return
	}
	m.mu.RLock()
	var devRunners []*deviceRunner
	for _, r := range m.runners {
		if r.deviceRecID == dev.ID {
			devRunners = append(devRunners, r)
		}
	}
	m.mu.RUnlock()

	registeredCount := 0
	connectingCount := 0
	var activeLabels []string
	primaryStatus := "idle"
	primarySummary := ""
	curNorm := normalizeVoWiFiICCID(m.currentSlotICCID(dev.ID))

	for _, r := range devRunners {
		r.mu.Lock()
		st := r.state
		iccid := firstNonEmpty(r.authICCID, st.ICCID, r.cfg.ICCID)
		r.mu.Unlock()

		if st.Active && st.Status == "registered" {
			registeredCount++
			lbl := m.profileDisplayLabel(dev.ID, iccid)
			if lbl != "" {
				activeLabels = append(activeLabels, lbl)
			}
			if primarySummary == "" || normalizeVoWiFiICCID(iccid) == curNorm {
				primarySummary = fmt.Sprintf("IMS 已注册 (%s)", firstNonEmpty(st.InnerIP, "IPSec"))
			}
		} else if st.Status == "connecting" || st.Status == "authenticating" || st.Status == "reconnecting" {
			connectingCount++
			if primaryStatus == "idle" {
				primaryStatus = st.Status
				primarySummary = firstNonEmpty(st.LastError, "正在建立 VoWiFi 隧道...")
			}
		} else if st.Status != "" && st.Status != "idle" && primaryStatus == "idle" {
			primaryStatus = st.Status
			primarySummary = st.LastError
		}
	}

	if registeredCount > 0 {
		primaryStatus = "registered"
		if registeredCount > 1 {
			primarySummary = fmt.Sprintf("%d 个号码 VoWiFi 常驻在线 (%s)", registeredCount, strings.Join(activeLabels, " / "))
		} else if connectingCount > 0 {
			primarySummary = fmt.Sprintf("%s · 另有 %d 号鉴权中", firstNonEmpty(primarySummary, "IMS 已注册"), connectingCount)
		}
	}
	m.store.UpdateDeviceVoWiFiRuntime(dev.ID, primaryStatus, primarySummary)
}

func (m *Manager) States() []model.VoWiFiStateSnapshot {
	devices := m.store.Devices()
	allConfigs := m.store.VoWiFiConfigs()
	out := make([]model.VoWiFiStateSnapshot, 0, len(devices)*2)

	for _, dev := range devices {
		seenNorm := make(map[string]struct{})
		var lineICCIDs []string
		addCandidate := func(iccid string) {
			norm := normalizeVoWiFiICCID(iccid)
			if _, dup := seenNorm[norm]; dup {
				return
			}
			seenNorm[norm] = struct{}{}
			lineICCIDs = append(lineICCIDs, strings.TrimSpace(iccid))
		}

		// 1. All available eSIM profiles on this device
		for _, p := range m.deviceEsimProfiles(dev.ID) {
			if p.Available && normalizeVoWiFiICCID(p.ICCID) != "" {
				addCandidate(p.ICCID)
			}
		}
		// 2. Currently active SIM on the slot (covers physical SIM cards without EsimProfile rows)
		curSlotICCID := m.currentSlotICCID(dev.ID)
		if normalizeVoWiFiICCID(curSlotICCID) != "" {
			addCandidate(curSlotICCID)
		}
		// 3. Any configured VoWiFi lines for this device
		for _, cfg := range allConfigs {
			if cfg.DeviceID == dev.ID && normalizeVoWiFiICCID(cfg.ICCID) != "" && !m.isProfileExplicitlyMissing(dev.ID, cfg.ICCID) {
				addCandidate(cfg.ICCID)
			}
		}
		// 4. Any actively running/registered in-memory runners on this device (excluding idle deleted/missing profiles)
		m.mu.RLock()
		for _, r := range m.runners {
			if r.deviceRecID == dev.ID {
				r.mu.Lock()
				isLive := r.running || r.state.Active || r.simActive
				rICCID := firstNonEmpty(r.authICCID, r.state.ICCID, r.cfg.ICCID)
				r.mu.Unlock()
				if isLive && normalizeVoWiFiICCID(rICCID) != "" && !m.isProfileExplicitlyMissing(dev.ID, rICCID) {
					addCandidate(rICCID)
				}
			}
		}
		m.mu.RUnlock()

		// 5. Fallback empty-card placeholder when slot has no SIM/eSIM at all
		if len(lineICCIDs) == 0 {
			addCandidate("")
		}

		for _, iccid := range lineICCIDs {
			cfg, _ := m.findLineConfig(dev.ID, iccid)
			r := m.ensureLineRunner(dev, cfg, iccid)
			r.mu.Lock()
			snap := m.snapshotBaseLocked(r)
			if dev.Status != "online" && !snap.Active {
				snap.Status = "offline"
			}
			r.mu.Unlock()
			snap = m.enrichSnapshot(dev.ID, snap)
			out = append(out, snap)
		}
	}

	sort.SliceStable(out, func(i, j int) bool {
		if out[i].DeviceID != out[j].DeviceID {
			if out[i].Active != out[j].Active {
				return out[i].Active
			}
			return out[i].DeviceID < out[j].DeviceID
		}
		if out[i].Active != out[j].Active {
			return out[i].Active
		}
		if out[i].CardActive != out[j].CardActive {
			return out[i].CardActive
		}
		if out[i].Enabled != out[j].Enabled {
			return out[i].Enabled
		}
		return out[i].LineKey < out[j].LineKey
	})
	return out
}

func vowifiTunnelParamsChanged(a, b model.VoWiFiConfig) bool {
	return strings.TrimSpace(a.IMEI) != strings.TrimSpace(b.IMEI) ||
		strings.TrimSpace(a.EPDG) != strings.TrimSpace(b.EPDG) ||
		strings.TrimSpace(a.ProxyURL) != strings.TrimSpace(b.ProxyURL) ||
		a.IKEPort != b.IKEPort ||
		strings.ToLower(strings.TrimSpace(a.Transport)) != strings.ToLower(strings.TrimSpace(b.Transport)) ||
		a.SIPPort != b.SIPPort ||
		strings.TrimSpace(a.HomeDomain) != strings.TrimSpace(b.HomeDomain) ||
		strings.TrimSpace(a.PrivateIdentity) != strings.TrimSpace(b.PrivateIdentity) ||
		strings.TrimSpace(a.PublicIdentity) != strings.TrimSpace(b.PublicIdentity) ||
		strings.TrimSpace(a.UserAgent) != strings.TrimSpace(b.UserAgent) ||
		strings.ToUpper(strings.TrimSpace(a.GeolocationCountry)) != strings.ToUpper(strings.TrimSpace(b.GeolocationCountry))
}

func (m *Manager) UpdateConfig(ctx context.Context, req model.VoWiFiConfig) (model.VoWiFiConfig, model.VoWiFiStateSnapshot, error) {
	if _, err := parseSOCKS5ProxyURL(req.ProxyURL); err != nil {
		return model.VoWiFiConfig{}, model.VoWiFiStateSnapshot{}, err
	}
	saved, err := m.store.UpsertVoWiFiConfig(req)
	if err != nil {
		return model.VoWiFiConfig{}, model.VoWiFiStateSnapshot{}, err
	}
	dev, ok := m.store.FindDevice(saved.DeviceID)
	if !ok {
		return saved, model.VoWiFiStateSnapshot{}, errors.New("device not found")
	}
	targetICCID := firstNonEmpty(saved.ICCID, m.currentSlotICCID(dev.ID))
	var prevCfg model.VoWiFiConfig
	alreadyActive := false
	if existing := m.findLineRunner(dev.ID, targetICCID); existing != nil {
		existing.mu.Lock()
		prevCfg = existing.cfg
		alreadyActive = existing.state.Active && (existing.client != nil || existing.simActive)
		existing.mu.Unlock()
	}
	r := m.ensureLineRunner(dev, saved, targetICCID)
	if !saved.Enabled {
		snap := m.stopRunner(r, "idle", "")
		return saved, snap, nil
	}
	if alreadyActive && !vowifiTunnelParamsChanged(prevCfg, saved) {
		r.mu.Lock()
		snap := m.snapshotBaseLocked(r)
		r.mu.Unlock()
		snap = m.enrichSnapshot(dev.ID, snap)
		m.syncDeviceVoWiFiSummary(dev.ID)
		m.emitState(snap)
		return saved, snap, nil
	}
	if dev.Status == "online" {
		curNorm := normalizeVoWiFiICCID(m.currentSlotICCID(dev.ID))
		wantNorm := normalizeVoWiFiICCID(targetICCID)
		// If this profile is already the active SIM on the slot, connect immediately;
		// if it's a standby eSIM profile with Resident=true, enqueue background borrow & connect!
		if wantNorm == curNorm || saved.Resident {
			if wantNorm != curNorm {
				epoch, attemptCtx := r.beginConnectAttempt(m.baseContext())
				r.mu.Lock()
				r.state.Status = "authenticating"
				r.state.AuthQueued = true
				r.state.SwitchLimited = false
				r.state.UpdatedAt = time.Now()
				snap := m.snapshotBaseLocked(r)
				r.mu.Unlock()
				snap = m.enrichSnapshot(dev.ID, snap)
				m.syncDeviceVoWiFiSummary(dev.ID)
				m.emitState(snap)
				go func(devID, iccid string, ep uint64, aCtx context.Context) {
					_, _ = m.connectLineWithEpoch(aCtx, devID, iccid, true, ep)
				}(dev.ID, targetICCID, epoch, attemptCtx)
				return saved, snap, nil
			}
			snap, connErr := m.ConnectLine(ctx, dev.ID, targetICCID)
			return saved, snap, connErr
		}
	}
	r.mu.Lock()
	snap := m.snapshotBaseLocked(r)
	r.mu.Unlock()
	snap = m.enrichSnapshot(dev.ID, snap)
	return saved, snap, nil
}

func computeRetryBackoff(failCount int) time.Duration {
	if failCount <= 1 {
		return 15 * time.Second
	}
	shift := min(failCount-1, 6)
	d := (15 * time.Second) << shift
	if d > 15*time.Minute {
		return 15 * time.Minute
	}
	return d
}

func (m *Manager) countEnabledVoWiFiLinesOnDevice(devRecID string) int {
	count := 0
	for _, cfg := range m.store.VoWiFiConfigs() {
		if cfg.DeviceID == devRecID && (cfg.Enabled || cfg.Resident) {
			count++
		}
	}
	return count
}

func (m *Manager) resolveLineIMEI(dev model.Device, sessionIMEI string, cfg model.VoWiFiConfig, targetICCID string) string {
	if explicit := strings.TrimSpace(cfg.IMEI); len(onlyDigits(explicit)) >= 14 {
		return resolveDeviceIMEI(explicit)
	}
	norm := normalizeVoWiFiICCID(targetICCID)
	if norm != "" && (cfg.Resident || m.countEnabledVoWiFiLinesOnDevice(dev.ID) > 1) {
		return resolveDeviceIMEI(dev.DeviceID + ":" + norm)
	}
	return resolveDeviceIMEI(cfg.IMEI, sessionIMEI, dev.IMEI, dev.DeviceID)
}

func (m *Manager) Connect(ctx context.Context, deviceID string) (model.VoWiFiStateSnapshot, error) {
	return m.ConnectLine(ctx, deviceID, "")
}

func (m *Manager) ConnectLine(ctx context.Context, deviceID, iccid string) (model.VoWiFiStateSnapshot, error) {
	dev, ok := m.store.FindDevice(deviceID)
	if !ok {
		return model.VoWiFiStateSnapshot{}, errors.New("未找到目标终端")
	}
	curSlotICCID := m.currentSlotICCID(dev.ID)
	targetICCID := strings.TrimSpace(firstNonEmpty(iccid, curSlotICCID))
	if normalizeVoWiFiICCID(targetICCID) == "" {
		return model.VoWiFiStateSnapshot{}, errors.New("当前插槽未检测到已启用的 SIM / eSIM Profile，请指定要连接的 eSIM 号码")
	}
	if normalizeVoWiFiICCID(curSlotICCID) != "" && normalizeVoWiFiICCID(targetICCID) != normalizeVoWiFiICCID(curSlotICCID) {
		// Connecting a standby eSIM profile requires ~20-35s eUICC profile switch before AKA handshake:
		// persist enabled+resident immediately and launch the borrow+handshake asynchronously so HTTP responds fast!
		cfg, hasCfg := m.findLineConfig(dev.ID, targetICCID)
		if !hasCfg {
			cfg = model.VoWiFiConfig{
				DeviceID:       dev.ID,
				ICCID:          targetICCID,
				Resident:       true,
				Enabled:        true,
				AutoSMSOverIMS: true,
			}
		} else {
			cfg.ICCID = targetICCID
			cfg.Enabled = true
			cfg.Resident = true
		}
		cfg, _ = m.store.UpsertVoWiFiConfig(cfg)
		m.getSlotScheduler(dev.ID).ResetSwitchLimit(targetICCID)
		r := m.ensureLineRunner(dev, cfg, targetICCID)
		epoch, attemptCtx := r.beginConnectAttempt(m.baseContext())
		r.mu.Lock()
		r.failCount = 0
		r.nextRetryAt = time.Time{}
		r.state.Enabled = true
		r.state.Resident = true
		r.state.SwitchLimited = false
		r.state.AuthQueued = true
		r.state.Status = "authenticating"
		r.state.LastError = ""
		r.state.UpdatedAt = time.Now()
		snap := m.snapshotBaseLocked(r)
		r.mu.Unlock()
		snap = m.enrichSnapshot(dev.ID, snap)
		m.syncDeviceVoWiFiSummary(dev.ID)
		m.emitState(snap)
		go func(devID, lineICCID string, ep uint64, aCtx context.Context) {
			_, _ = m.connectLineWithEpoch(aCtx, devID, lineICCID, true, ep)
		}(dev.ID, targetICCID, epoch, attemptCtx)
		return snap, nil
	}
	return m.connectLineInternal(ctx, dev.ID, targetICCID, true)
}

func (m *Manager) connectLineInternal(ctx context.Context, deviceID, iccid string, manual bool) (model.VoWiFiStateSnapshot, error) {
	dev, ok := m.store.FindDevice(deviceID)
	if !ok {
		return model.VoWiFiStateSnapshot{}, errors.New("未找到目标终端")
	}
	curSlotICCID := m.currentSlotICCID(dev.ID)
	targetICCID := strings.TrimSpace(firstNonEmpty(iccid, curSlotICCID))
	cfg, _ := m.findLineConfig(dev.ID, targetICCID)
	r := m.ensureLineRunner(dev, cfg, targetICCID)
	parentCtx := m.baseContext()
	if ctx != nil && ctx != m.root {
		// Allow caller cancellation, while keeping the runner itself tied to m.baseContext() once launched.
		epoch, attemptCtx := r.beginConnectAttempt(parentCtx)
		stopLink := context.AfterFunc(ctx, func() {
			// Only cancel if caller HTTP context aborted before handshake started
			if ctx.Err() != nil {
				r.mu.Lock()
				if r.connectEpoch == epoch && r.attemptCancel != nil && !r.running {
					r.attemptCancel()
				}
				r.mu.Unlock()
			}
		})
		defer stopLink()
		return m.connectLineWithEpoch(attemptCtx, dev.ID, targetICCID, manual, epoch)
	}
	epoch, attemptCtx := r.beginConnectAttempt(parentCtx)
	return m.connectLineWithEpoch(attemptCtx, dev.ID, targetICCID, manual, epoch)
}

func (m *Manager) connectLineWithEpoch(attemptCtx context.Context, deviceID, iccid string, manual bool, epoch uint64) (model.VoWiFiStateSnapshot, error) {
	dev, ok := m.store.FindDevice(deviceID)
	if !ok {
		return model.VoWiFiStateSnapshot{}, errors.New("未找到目标终端")
	}
	if !m.hasCustomCardBackend() && m.modems == nil {
		return model.VoWiFiStateSnapshot{}, errors.New("串口桥接管理器未启用")
	}
	if !m.hasCustomCardBackend() {
		session := m.modems.FindSession(dev.ID)
		if session == nil || !session.IsActive() {
			return model.VoWiFiStateSnapshot{}, errors.New("目标模组插槽当前离线，无法访问 SIM 卡进行 EAP-AKA 鉴权")
		}
		if session.IsAPDUExclusive() {
			return model.VoWiFiStateSnapshot{}, errors.New("该插槽正在下载 eSIM Profile，请等待完成后再连接 VoWiFi")
		}
	}
	if taskStore, ok := m.store.(esimTaskCheckStore); ok && taskStore.HasActiveEsimTask(dev.ID) {
		return model.VoWiFiStateSnapshot{}, errors.New("该插槽正在执行 eSIM 下载任务，请等待完成后再连接 VoWiFi")
	}

	curSlotICCID := m.currentSlotICCID(dev.ID)
	targetICCID := strings.TrimSpace(firstNonEmpty(iccid, curSlotICCID))
	if normalizeVoWiFiICCID(targetICCID) == "" {
		return model.VoWiFiStateSnapshot{}, errors.New("当前插槽未检测到已启用的 SIM / eSIM Profile，无法连接 Wi-Fi Calling")
	}
	if m.isProfileExplicitlyMissing(dev.ID, targetICCID) {
		return model.VoWiFiStateSnapshot{}, errors.New("目标 eSIM Profile 不在当前卡内")
	}

	cfg, hasCfg := m.findLineConfig(dev.ID, targetICCID)
	_, isEsimProf := m.findProfileMeta(dev.ID, targetICCID)
	if !manual {
		// Reconcile/auto-retry MUST NEVER resurrect a config that the user disabled or deleted!
		if !hasCfg || !cfg.Enabled {
			r := m.ensureLineRunner(dev, cfg, targetICCID)
			r.mu.Lock()
			snap := m.snapshotBaseLocked(r)
			r.mu.Unlock()
			return m.enrichSnapshot(dev.ID, snap), nil
		}
	} else {
		if !hasCfg {
			cfg = model.VoWiFiConfig{
				DeviceID:       dev.ID,
				ICCID:          targetICCID,
				Resident:       isEsimProf,
				Enabled:        true,
				AutoSMSOverIMS: true,
			}
			cfg, _ = m.store.UpsertVoWiFiConfig(cfg)
		} else if !cfg.Enabled {
			cfg.Enabled = true
			if isEsimProf && normalizeVoWiFiICCID(targetICCID) != normalizeVoWiFiICCID(curSlotICCID) {
				cfg.Resident = true
			}
			cfg, _ = m.store.UpsertVoWiFiConfig(cfg)
		}
	}

	r := m.ensureLineRunner(dev, cfg, targetICCID)
	if !manual {
		if !r.connectMu.TryLock() {
			r.mu.Lock()
			snap := m.snapshotBaseLocked(r)
			r.mu.Unlock()
			return m.enrichSnapshot(dev.ID, snap), nil
		}
		defer r.connectMu.Unlock()
	} else {
		r.connectMu.Lock()
		defer r.connectMu.Unlock()
	}

	if attemptCtx.Err() != nil || !r.isAttemptCurrent(epoch) {
		r.mu.Lock()
		snap := m.snapshotBaseLocked(r)
		r.mu.Unlock()
		return m.enrichSnapshot(dev.ID, snap), context.Canceled
	}
	if manual {
		r.mu.Lock()
		r.failCount = 0
		r.nextRetryAt = time.Time{}
		r.state.SwitchLimited = false
		r.mu.Unlock()
	}

	// Tear down any stale active client on THIS line without canceling our current attemptCtx/epoch.
	m.stopRunnerClientOnly(r, "authenticating")

	leaseCtx, leaseCancel := context.WithTimeout(attemptCtx, 3*time.Minute)
	lease, leaseErr := m.acquireCardAuthLease(leaseCtx, dev.ID, targetICCID, manual)
	leaseCancel()
	if leaseErr != nil {
		if attemptCtx.Err() != nil || !r.isAttemptCurrent(epoch) || errors.Is(leaseErr, context.Canceled) {
			r.mu.Lock()
			snap := m.snapshotBaseLocked(r)
			r.mu.Unlock()
			return m.enrichSnapshot(dev.ID, snap), leaseErr
		}
		if errors.Is(leaseErr, errSwitchLimitExceeded) {
			r.mu.Lock()
			r.state.Status = "switch_limited"
			r.state.SwitchLimited = true
			r.state.AuthQueued = false
			r.state.LastError = leaseErr.Error()
			r.state.UpdatedAt = time.Now()
			snap := m.snapshotBaseLocked(r)
			r.mu.Unlock()
			snap = m.enrichSnapshot(dev.ID, snap)
			m.logDevice(dev.DeviceID, "warn", leaseErr.Error())
			m.syncDeviceVoWiFiSummary(dev.ID)
			m.emitState(snap)
			return snap, leaseErr
		}
		m.recordRunnerFailure(r)
		snap := m.updateRunnerError(r, "failed", leaseErr)
		return snap, leaseErr
	}

	// Re-check right after acquiring the card lease in case the user clicked Disconnect while we were queued/switching!
	latestCfg, hasLatestCfg := m.findLineConfig(dev.ID, targetICCID)
	if attemptCtx.Err() != nil || !r.isAttemptCurrent(epoch) || (!hasLatestCfg || !latestCfg.Enabled) {
		lease.Release()
		r.mu.Lock()
		snap := m.snapshotBaseLocked(r)
		r.mu.Unlock()
		return m.enrichSnapshot(dev.ID, snap), context.Canceled
	}
	cfg = latestCfg

	var sessionIMEI, sessionIMSI string
	if lease.session != nil {
		sessionIMEI = lease.session.IMEI()
		sessionIMSI = lease.session.IMSI()
	}
	imei := m.resolveLineIMEI(dev, sessionIMEI, cfg, targetICCID)
	simReader, err := newLeasedUSIMReader(
		m,
		dev.ID,
		targetICCID,
		lease,
		m.simTxFactory,
		func(detached bool) {
			r.mu.Lock()
			r.state.DetachedCard = detached && r.state.Active
			r.state.UpdatedAt = time.Now()
			snap := m.snapshotBaseLocked(r)
			r.mu.Unlock()
			snap = m.enrichSnapshot(dev.ID, snap)
			m.emitState(snap)
		},
		func(limitErr error) {
			m.handleMidSessionSwitchLimit(r, dev, limitErr)
		},
	)
	if err != nil {
		m.recordRunnerFailure(r)
		snap := m.updateRunnerError(r, "failed", err)
		return snap, err
	}

	var client *ims.Client
	if m.connectClientHook == nil {
		imsCfg, cfgErr := buildIMSClientConfig(cfg, imei)
		if cfgErr != nil {
			_ = simReader.Close()
			m.recordRunnerFailure(r)
			snap := m.updateRunnerError(r, "failed", cfgErr)
			return snap, cfgErr
		}
		client, err = ims.New(nonClosingUSIMReader{Reader: simReader}, imsCfg)
		if err != nil {
			_ = simReader.Close()
			m.recordRunnerFailure(r)
			snap := m.updateRunnerError(r, "failed", err)
			return snap, err
		}
	}

	runCtx, cancel := context.WithCancel(m.baseContext())
	r.mu.Lock()
	if r.connectEpoch != epoch || attemptCtx.Err() != nil {
		r.mu.Unlock()
		cancel()
		if client != nil {
			_ = client.Close()
		}
		_ = simReader.Close()
		r.mu.Lock()
		snap := m.snapshotBaseLocked(r)
		r.mu.Unlock()
		return m.enrichSnapshot(dev.ID, snap), context.Canceled
	}
	r.client = client
	r.simReader = simReader
	r.cancelFn = cancel
	r.connectedOnce = false
	r.running = true
	r.authICCID = targetICCID
	r.state.ICCID = targetICCID
	r.state.Enabled = cfg.Enabled
	r.state.Resident = cfg.Resident
	r.state.AuthQueued = false
	r.state.SwitchLimited = false
	r.state.DetachedCard = false
	r.state.Status = "connecting"
	r.state.IMEI = imei
	resolvedEPDG := firstNonEmpty(cfg.EPDG, defaultEPDGDisplay(sessionIMSI, dev.IMSI))
	r.state.EPDG = resolvedEPDG
	r.state.ActionURL = ""
	r.state.ActionPostData = ""
	if manual {
		r.state.LastError = ""
	}
	r.state.UpdatedAt = time.Now()
	snap := m.snapshotBaseLocked(r)
	r.mu.Unlock()
	snap = m.enrichSnapshot(dev.ID, snap)

	m.syncDeviceVoWiFiSummary(dev.ID)
	m.emitState(snap)
	lineLabel := m.profileDisplayLabel(dev.ID, targetICCID)
	m.logDevice(dev.DeviceID, "info", fmt.Sprintf("启动 Wi-Fi Calling 连接 [%s] (IMEI=%s, ePDG=%s, 常驻=%t)",
		firstNonEmpty(lineLabel, targetICCID), maskMiddle(imei), firstNonEmpty(cfg.EPDG, resolvedEPDG, "3GPP 自动解析"), cfg.Resident))

	go m.runDeviceClient(runCtx, r, dev, cfg, imei, client, simReader)
	return snap, nil
}

func (m *Manager) handleMidSessionSwitchLimit(r *deviceRunner, dev model.Device, limitErr error) {
	r.mu.Lock()
	cancel := r.cancelFn
	client := r.client
	simReader := r.simReader
	r.cancelFn = nil
	r.client = nil
	r.simReader = nil
	r.running = false
	r.simActive = false
	r.state.Active = false
	r.state.AuthQueued = false
	r.state.DetachedCard = false
	r.state.SwitchLimited = true
	r.state.Status = "switch_limited"
	if limitErr != nil {
		r.state.LastError = limitErr.Error()
	}
	r.state.UpdatedAt = time.Now()
	snap := m.snapshotBaseLocked(r)
	r.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if client != nil {
		_ = client.Close()
	}
	if simReader != nil {
		_ = simReader.Close()
	}
	m.finishCallsForRunnerClient(r, client, "护卡熔断断开 Wi-Fi Calling")
	snap = m.enrichSnapshot(dev.ID, snap)
	if limitErr != nil {
		m.logDevice(dev.DeviceID, "warn", limitErr.Error())
	}
	m.syncDeviceVoWiFiSummary(dev.ID)
	m.emitState(snap)
}

func (m *Manager) recordRunnerFailure(r *deviceRunner) {
	r.mu.Lock()
	r.failCount++
	r.nextRetryAt = time.Now().Add(computeRetryBackoff(r.failCount))
	r.mu.Unlock()
}

func (m *Manager) Disconnect(ctx context.Context, deviceID string) (model.VoWiFiStateSnapshot, error) {
	return m.DisconnectLine(ctx, deviceID, "")
}

func (m *Manager) DisconnectLine(_ context.Context, deviceID, iccid string) (model.VoWiFiStateSnapshot, error) {
	dev, ok := m.store.FindDevice(deviceID)
	if !ok {
		return model.VoWiFiStateSnapshot{}, errors.New("未找到目标终端")
	}
	targetICCID := strings.TrimSpace(firstNonEmpty(iccid, m.currentSlotICCID(dev.ID)))
	cfg, hasCfg := m.findLineConfig(dev.ID, targetICCID)
	if hasCfg && cfg.Enabled {
		cfg.Enabled = false
		cfg, _ = m.store.UpsertVoWiFiConfig(cfg)
	}
	r := m.ensureLineRunner(dev, cfg, targetICCID)
	snap := m.stopRunner(r, "idle", "")
	m.logDevice(dev.DeviceID, "info", fmt.Sprintf("已断开 Wi-Fi Calling 隧道 [%s]", firstNonEmpty(m.profileDisplayLabel(dev.ID, targetICCID), targetICCID, dev.Name)))
	return snap, nil
}

func (m *Manager) stopRunnerClientOnly(r *deviceRunner, status string) {
	r.mu.Lock()
	client := r.client
	simReader := r.simReader
	cancel := r.cancelFn
	ussdSess := r.ussdSession
	r.client = nil
	r.simReader = nil
	r.cancelFn = nil
	r.ussdSession = nil
	r.authICCID = ""
	r.connectedOnce = false
	r.running = false
	r.simActive = false
	r.state.Status = status
	r.state.Active = false
	r.state.DetachedCard = false
	r.state.InnerIP = ""
	r.state.PCSCFIP = ""
	r.state.UpdatedAt = time.Now()
	snap := m.snapshotBaseLocked(r)
	devRecID := r.deviceRecID
	r.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if ussdSess != nil {
		closeCtx, cCancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, _ = ussdSess.Close(closeCtx)
		cCancel()
	}
	if client != nil {
		_ = client.Close()
	}
	if simReader != nil {
		_ = simReader.Close()
	}
	m.finishCallsForRunnerClient(r, client, "Wi-Fi Calling 连接已重置")
	snap = m.enrichSnapshot(devRecID, snap)
	m.syncDeviceVoWiFiSummary(devRecID)
	m.emitState(snap)
}

func (m *Manager) stopRunner(r *deviceRunner, status, errMsg string) model.VoWiFiStateSnapshot {
	r.mu.Lock()
	r.connectEpoch++
	attemptCancel := r.attemptCancel
	r.attemptCancel = nil
	client := r.client
	simReader := r.simReader
	cancel := r.cancelFn
	ussdSess := r.ussdSession
	r.client = nil
	r.simReader = nil
	r.cancelFn = nil
	r.ussdSession = nil
	r.authICCID = ""
	r.connectedOnce = false
	r.running = false
	r.simActive = false
	if status == "idle" || status == "closed" {
		r.failCount = 0
		r.nextRetryAt = time.Time{}
		r.state.SwitchLimited = false
	}
	if status == "idle" {
		r.state.Enabled = r.cfg.Enabled
	}
	r.state.Status = status
	r.state.Active = false
	r.state.AuthQueued = false
	r.state.DetachedCard = false
	r.state.InnerIP = ""
	r.state.PCSCFIP = ""
	if errMsg != "" {
		r.state.LastError = errMsg
	} else if status == "idle" {
		r.state.LastError = ""
	}
	r.state.UpdatedAt = time.Now()
	snap := m.snapshotBaseLocked(r)
	devRecID := r.deviceRecID
	r.mu.Unlock()

	if attemptCancel != nil {
		attemptCancel()
	}
	if cancel != nil {
		cancel()
	}
	if ussdSess != nil {
		closeCtx, cCancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, _ = ussdSess.Close(closeCtx)
		cCancel()
	}
	if client != nil {
		_ = client.Close()
	}
	if simReader != nil {
		_ = simReader.Close()
	}
	m.finishCallsForRunnerClient(r, nil, "Wi-Fi Calling 已断开")
	snap = m.enrichSnapshot(devRecID, snap)
	m.syncDeviceVoWiFiSummary(devRecID)
	m.emitState(snap)
	return snap
}

func (m *Manager) updateRunnerError(r *deviceRunner, status string, err error) model.VoWiFiStateSnapshot {
	msg := ""
	actionURL := ""
	actionPost := ""
	r.mu.Lock()
	mccMnc := r.state.MCCMNC
	r.mu.Unlock()
	if err != nil {
		msg = translateVoWiFiError(err, mccMnc)
		if wfcErr, ok := errors.AsType[*wfcsetup.Error](err); ok && wfcErr.Result.Websheet != nil {
			status = "action_required"
			actionURL = wfcErr.Result.Websheet.URL
			actionPost = wfcErr.Result.Websheet.Data
		}
	}
	r.mu.Lock()
	if status != "" {
		r.state.Status = status
		r.state.Active = status == "registered"
	}
	r.state.AuthQueued = false
	if actionURL != "" {
		r.state.ActionURL = actionURL
		r.state.ActionPostData = actionPost
	}
	if msg != "" {
		r.state.LastError = msg
	}
	r.state.UpdatedAt = time.Now()
	snap := m.snapshotBaseLocked(r)
	devRecID := r.deviceRecID
	r.mu.Unlock()

	snap = m.enrichSnapshot(devRecID, snap)
	m.syncDeviceVoWiFiSummary(devRecID)
	m.emitState(snap)
	return snap
}

func (m *Manager) runDeviceClient(ctx context.Context, r *deviceRunner, dev model.Device, cfg model.VoWiFiConfig, imei string, client *ims.Client, simReader *leasedUSIMReader) {
	activeClient := client
	defer func() {
		if simReader != nil {
			_ = simReader.Close()
		}
		m.finishCallsForRunnerClient(r, activeClient, "Wi-Fi Calling 连接已断开")
	}()

	if m.connectClientHook != nil {
		if err := m.connectClientHook(ctx, r, dev, simReader); err != nil {
			if errors.Is(err, context.Canceled) {
				return
			}
			if simReader != nil {
				simReader.ReleaseCardNow()
			}
			snap := m.updateRunnerError(r, "failed", err)
			r.mu.Lock()
			r.running = false
			r.simActive = false
			r.failCount++
			r.nextRetryAt = time.Now().Add(computeRetryBackoff(r.failCount))
			r.mu.Unlock()
			m.logDevice(dev.DeviceID, "warn", "Wi-Fi Calling 连接失败: "+snap.LastError)
			return
		}
		if simReader != nil {
			simReader.ReleaseCardNow()
		}
		r.mu.Lock()
		r.connectedOnce = true
		r.simActive = true
		r.failCount = 0
		r.nextRetryAt = time.Time{}
		r.state.Status = "registered"
		r.state.Active = true
		r.state.DetachedCard = simReader != nil && simReader.IsDetached()
		r.state.LastError = ""
		r.state.UpdatedAt = time.Now()
		snap := m.snapshotBaseLocked(r)
		r.mu.Unlock()
		snap = m.enrichSnapshot(dev.ID, snap)
		m.syncDeviceVoWiFiSummary(dev.ID)
		m.emitState(snap)
		<-ctx.Done()
		return
	}

	attachWatchers := func(target *ims.Client) func() {
		ev := target.Events()
		smsEv := target.SMS().Events()
		voiceEv := target.Voice().Events()
		ussdEv := target.USSD().Events()
		stopCh := make(chan struct{})
		var stopOnce sync.Once

		go func() {
			for {
				select {
				case <-ctx.Done():
					return
				case <-stopCh:
					return
				case st, ok := <-ev.State:
					if !ok {
						return
					}
					if st.LastError != nil && isMissingCarrierProfileIPSecError(st.LastError) {
						continue
					}
					m.applyClientState(r, dev, target, st)
				case err, ok := <-ev.Errors:
					if !ok {
						return
					}
					if err == nil || isMissingCarrierProfileIPSecError(err) {
						continue
					}
					r.mu.Lock()
					isCurrent := r.client == target
					wasConnected := r.connectedOnce
					mccMnc := r.state.MCCMNC
					r.mu.Unlock()
					if !isCurrent {
						continue
					}
					m.updateRunnerError(r, "", err)
					// Initial Connect() returns the same terminal error synchronously and logs
					// "Wi-Fi Calling 连接失败"; only emit async event warnings once connected.
					if wasConnected {
						m.logDevice(dev.DeviceID, "warn", "Wi-Fi Calling 事件异常: "+translateVoWiFiError(err, mccMnc))
					}
				case <-ev.RegistrationChanged:
					m.refreshTunnelInfo(r, dev, target)
				case <-ev.ConnectionProgressChanged:
					m.refreshProgressInfo(r, dev, target)
				case inSMS, ok := <-smsEv.Incoming:
					if !ok {
						return
					}
					m.handleIncomingIMSSMS(r, dev, inSMS)
				case inCall, ok := <-voiceEv.Incoming:
					if !ok {
						return
					}
					m.handleIncomingIMSCall(r, dev, inCall)
				case callEv, ok := <-voiceEv.Events:
					if !ok {
						return
					}
					m.handleIMSCallEvent(r, dev, callEv)
				case inUSSD, ok := <-ussdEv.Incoming:
					if !ok {
						return
					}
					m.logDevice(dev.DeviceID, "info", "收到运营商推送 USSD: "+strings.TrimSpace(inUSSD.Message.Text))
				}
			}
		}()

		return func() {
			stopOnce.Do(func() {
				close(stopCh)
				ev.Close()
				smsEv.Close()
				voiceEv.Close()
				ussdEv.Close()
			})
		}
	}

	stopWatchers := attachWatchers(activeClient)
	defer func() {
		if stopWatchers != nil {
			stopWatchers()
		}
	}()

	err := activeClient.Connect(ctx)
	if isMissingCarrierProfileIPSecError(err) && ctx.Err() == nil {
		// Unlisted MCC-MNC carrier not present in DefaultCarrierProfiles(): seamlessly
		// rebuild the IMS client with explicit 3GPP TS 33.203 baseline IPsec algorithms
		// while preserving our already-acquired SIM card lease.
		stopWatchers()
		stopWatchers = nil
		_ = activeClient.Close()

		fallbackCfg, fbCfgErr := buildIMSClientConfigWithFallback(cfg, imei, true)
		if fbCfgErr != nil {
			err = fbCfgErr
		} else if fallbackClient, fbErr := ims.New(nonClosingUSIMReader{Reader: simReader}, fallbackCfg); fbErr != nil {
			err = fbErr
		} else {
			r.mu.Lock()
			stillCurrent := r.client == activeClient && ctx.Err() == nil
			if stillCurrent {
				r.client = fallbackClient
				r.state.Status = "connecting"
				r.state.LastError = ""
			}
			r.mu.Unlock()
			if !stillCurrent {
				_ = fallbackClient.Close()
				return
			}
			activeClient = fallbackClient
			stopWatchers = attachWatchers(activeClient)
			err = activeClient.Connect(ctx)
		}
	}
	if err != nil {
		if simReader != nil {
			simReader.ReleaseCardNow()
		}
		if errors.Is(err, context.Canceled) {
			return
		}
		snap := m.updateRunnerError(r, "failed", err)
		r.mu.Lock()
		if r.client == activeClient {
			r.running = false
			r.failCount++
			r.nextRetryAt = time.Now().Add(computeRetryBackoff(r.failCount))
		}
		r.mu.Unlock()
		m.logDevice(dev.DeviceID, "warn", "Wi-Fi Calling 连接失败: "+snap.LastError)
		_ = activeClient.Close()
		return
	}

	// Detach physical SIM logical channel immediately once initial IKEv2 + SIP registration succeeds,
	// releasing the eUICC card so sibling profiles can switch and authenticate while this tunnel stays online!
	if simReader != nil {
		simReader.ReleaseCardNow()
	}

	regInfo := activeClient.Registration()
	r.mu.Lock()
	if r.client == activeClient {
		r.connectedOnce = true
		r.failCount = 0
		r.nextRetryAt = time.Time{}
		r.state.DetachedCard = simReader != nil && simReader.IsDetached()
		_ = regInfo
		r.syncAtomicsLocked()
	}
	authICCID := r.authICCID
	r.mu.Unlock()
	m.refreshTunnelInfo(r, dev, activeClient)
	m.logDevice(dev.DeviceID, "info", fmt.Sprintf("Wi-Fi Calling (IMS) 注册成功 [%s]，已释放实体卡占用并进入后台常驻",
		firstNonEmpty(m.profileDisplayLabel(dev.ID, authICCID), authICCID)))

	// Keep runner alive until canceled or tunnel enters terminal failure
	<-ctx.Done()
}

func (m *Manager) applyClientState(r *deviceRunner, dev model.Device, client *ims.Client, st ims.ClientState) {
	tun := client.Tunnel()
	innerIP := ""
	if ip := tun.DefaultInnerIP(); ip != nil {
		innerIP = ip.String()
	}
	pcscfIP := ""
	if ip := tun.DefaultPCSCFIP(); ip != nil {
		pcscfIP = ip.String()
	}

	statusStr := string(st.Status)
	if statusStr == "" {
		statusStr = "idle"
	}
	r.mu.Lock()
	mccMnc := r.state.MCCMNC
	r.mu.Unlock()
	errMsg := ""
	if st.LastError != nil {
		errMsg = translateVoWiFiError(st.LastError, mccMnc)
	}

	var deadCancel context.CancelFunc
	r.mu.Lock()
	if r.client != client {
		r.mu.Unlock()
		return
	}
	wasRegistered := r.state.Active || r.connectedOnce
	r.state.Status = statusStr
	r.state.Active = st.Active && st.Status == ims.StatusRegistered
	if innerIP != "" {
		r.state.InnerIP = innerIP
	}
	if pcscfIP != "" {
		r.state.PCSCFIP = pcscfIP
	}
	if st.Status == ims.StatusRegistered {
		r.connectedOnce = true
		r.state.LastError = ""
		r.failCount = 0
		r.nextRetryAt = time.Time{}
	} else if errMsg != "" {
		r.state.LastError = errMsg
	}
	simReader := r.simReader
	// If an already-established tunnel dies later (DPD timeout -> StatusReconnecting -> StatusFailed / StatusClosed),
	// mark running=false and schedule backoff reconnect instead of parking forever on <-ctx.Done().
	if wasRegistered && (st.Status == ims.StatusFailed || st.Status == ims.StatusClosed) {
		r.running = false
		r.failCount++
		r.nextRetryAt = time.Now().Add(computeRetryBackoff(r.failCount))
		deadCancel = r.cancelFn
	}
	r.state.UpdatedAt = time.Now()
	snap := m.snapshotBaseLocked(r)
	r.mu.Unlock()
	snap = m.enrichSnapshot(dev.ID, snap)

	if st.Status == ims.StatusRegistered && simReader != nil {
		// Release any on-demand re-auth SIM channel immediately upon re-registration.
		simReader.ReleaseCardNow()
	}
	if st.Status == ims.StatusFailed || st.Status == ims.StatusClosed || st.Status == ims.StatusReconnecting {
		m.finishCallsForRunnerClient(r, client, "Wi-Fi Calling 隧道中断")
	}
	if deadCancel != nil {
		deadCancel()
		_ = client.Close()
	}
	m.syncDeviceVoWiFiSummary(dev.ID)
	m.emitState(snap)
}

func (m *Manager) refreshTunnelInfo(r *deviceRunner, dev model.Device, client *ims.Client) {
	st := client.State()
	m.applyClientState(r, dev, client, st)
}

func (m *Manager) refreshProgressInfo(r *deviceRunner, dev model.Device, client *ims.Client) {
	prog := client.ConnectionProgress()
	stageLabel := translateStage(string(prog.Stage))
	if stageLabel == "" {
		return
	}
	r.mu.Lock()
	if r.client != client || r.state.Active {
		r.mu.Unlock()
		return
	}
	r.state.UpdatedAt = time.Now()
	snap := m.snapshotBaseLocked(r)
	r.mu.Unlock()
	snap = m.enrichSnapshot(dev.ID, snap)
	m.syncDeviceVoWiFiSummary(dev.ID)
	m.emitState(snap)
}

func (m *Manager) handleIncomingIMSSMS(r *deviceRunner, dev model.Device, msg ims.SMS) {
	ts := msg.ReceivedAt
	if ts.IsZero() {
		ts = time.Now()
	}
	sum := sha1.Sum([]byte(fmt.Sprintf("%s|%s|%s|%d", msg.CallID, msg.From, msg.Text, ts.UnixNano())))
	msgID := fmt.Sprintf("%s-vowifi-%s", dev.DeviceID, hex.EncodeToString(sum[:6]))
	sender := firstNonEmpty(msg.From, msg.FromURI, "未知号码")
	var authICCID, lineIMSI, privID string
	if r != nil {
		r.mu.Lock()
		authICCID = r.authICCID
		lineIMSI = r.state.IMSI
		privID = r.cfg.PrivateIdentity
		r.mu.Unlock()
	}
	curICCID := firstNonEmpty(authICCID, dev.ICCID)
	if curICCID == "" {
		if latestDev, ok := m.store.FindDevice(dev.ID); ok && latestDev.ICCID != "" {
			curICCID = latestDev.ICCID
		}
	}
	cleanTo := strings.TrimSpace(msg.To)
	if cleanTo != "" && !strings.HasPrefix(cleanTo, "+") {
		digitsTo := onlyDigits(cleanTo)
		digitsIMSI := onlyDigits(lineIMSI)
		// Strip 3GPP temporary IMPU (sip:<15-digit-IMSI>@ims.mnc...) so StoreTerminalSMS uses the profile's phone number instead of raw IMSI.
		if (digitsIMSI != "" && digitsTo == digitsIMSI) ||
			(privID != "" && strings.HasPrefix(strings.ToLower(privID), strings.ToLower(cleanTo)+"@")) {
			cleanTo = ""
		}
	}
	_, _, err := m.store.StoreTerminalSMS(model.TerminalSMSRequest{
		DeviceID:          dev.DeviceID,
		TerminalMessageID: msgID,
		ICCID:             curICCID,
		Sender:            sender,
		Recipient:         cleanTo,
		Body:              msg.Text,
		Timestamp:         ts,
		ConcatInfo:        "VoWiFi",
	})
	if err == nil {
		m.logDevice(dev.DeviceID, "info", fmt.Sprintf("通过 Wi-Fi Calling 收到来自 %s 的短信", sender))
	}
}

type imsSMSSendError struct {
	allowFallback bool
	unconfirmed   bool
	err           error
}

func (e *imsSMSSendError) Error() string {
	return e.err.Error()
}

func (e *imsSMSSendError) Unwrap() error {
	return e.err
}

func (e *imsSMSSendError) AllowSMSChannelFallback() bool {
	return e.allowFallback
}

func (e *imsSMSSendError) IsSMSOutcomeUnconfirmed() bool {
	return e.unconfirmed
}

func isAmbiguousIMSTransportError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	lower := strings.ToLower(err.Error())
	for _, token := range []string{
		"timeout",
		"timed out",
		"deadline",
		"eof",
		"connection reset",
		"broken pipe",
		"use of closed network connection",
		"forcibly closed",
	} {
		if strings.Contains(lower, token) {
			return true
		}
	}
	return false
}

var exactPreSubmitIMSErrors = map[string]struct{}{
	"not registered":                                      {},
	"no active registration":                              {},
	"endpoint is closed":                                  {},
	"sending sms: endpoint is closed":                     {},
	"mobile originated transfer in progress":              {},
	"sending sms: mobile originated transfer in progress": {},
	"no free rp reference":                                {},
	"sending sms: no free rp reference":                   {},
	"service center address is empty":                     {},
	"sending sms: service center address is empty":        {},
	"no service center configured":                        {},
	"sending sms: no service center configured":           {},
}

// isSafePreSubmitIMSError implements a strict fail-closed allowlist of errors that prove
// an IMS SMS was never transmitted or was explicitly rejected by SIP/RP on a zero-segment
// submission. It uses typed error checks and normalized exact-string matching only.
func isSafePreSubmitIMSError(err error) bool {
	if err == nil || isAmbiguousIMSTransportError(err) {
		return false
	}
	var partialErr *imssms.PartialSubmissionError
	if errors.As(err, &partialErr) {
		return false
	}
	var sipErr *imssip.ResponseError
	if errors.As(err, &sipErr) {
		// SIP 408 Request Timeout and 504 Server Time-out are ambiguous.
		return sipErr.StatusCode >= 400 && sipErr.StatusCode != 408 && sipErr.StatusCode != 504
	}
	var rpErr *imssms.RPError
	if errors.As(err, &rpErr) {
		return true
	}
	normalized := strings.ToLower(strings.TrimSpace(err.Error()))
	_, ok := exactPreSubmitIMSErrors[normalized]
	return ok
}

func (m *Manager) sendSMSViaIMS(ctx context.Context, terminalDeviceID, phone, body string, preferIMS bool) (string, bool, error) {
	return m.sendSMSViaIMSLine(ctx, terminalDeviceID, "", phone, body, preferIMS)
}

func (m *Manager) sendSMSViaIMSLine(ctx context.Context, terminalDeviceID, targetICCID, phone, body string, preferIMS bool) (string, bool, error) {
	dev, ok := m.store.FindDevice(terminalDeviceID)
	if !ok {
		return "", false, nil
	}
	wantNorm := normalizeVoWiFiICCID(targetICCID)
	curNorm := normalizeVoWiFiICCID(m.currentSlotICCID(dev.ID))
	effectiveICCID := targetICCID
	if wantNorm == "" {
		effectiveICCID = m.currentSlotICCID(dev.ID)
	}
	isStandbyLine := wantNorm != "" && wantNorm != curNorm

	cfg, _ := m.findLineConfig(dev.ID, effectiveICCID)
	if preferIMS && !isStandbyLine && !cfg.AutoSMSOverIMS {
		return "", false, nil
	}
	r := m.registeredRunnerForLine(dev.ID, effectiveICCID)
	if r == nil {
		return "", false, nil
	}
	if m.sendIMSSMSHook != nil {
		msg, err := m.sendIMSSMSHook(ctx, r, phone, body)
		return msg, true, err
	}
	r.mu.Lock()
	client := r.client
	r.mu.Unlock()
	if client == nil {
		return "", false, nil
	}

	sendCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()

	sub, err := client.SMS().Send(sendCtx, phone, body)
	if sub.Updates != nil || sub.ID != "" || len(sub.Segments) > 0 {
		defer sub.Close()
	}
	return evaluateIMSSMSSubmission(sendCtx, sub, err, 10*time.Second)
}

func evaluateIMSSMSSubmission(sendCtx context.Context, sub ims.SMSSubmission, sendErr error, waitTimeout time.Duration) (string, bool, error) {
	if sendErr != nil {
		var partialErr *imssms.PartialSubmissionError
		alreadySubmittedAny := errors.As(sendErr, &partialErr) || len(sub.Segments) > 0 || sub.ID != ""
		if alreadySubmittedAny {
			return "", true, &imsSMSSendError{
				allowFallback: false,
				unconfirmed:   true,
				err:           fmt.Errorf("IMS 长短信已有分片提交，已禁止自动切换蜂窝通道以避免重复计费: %w", sendErr),
			}
		}
		if isSafePreSubmitIMSError(sendErr) {
			return "", true, &imsSMSSendError{allowFallback: true, err: sendErr}
		}
		// Fail closed on any transport/EOF/reset/unknown error whose delivery outcome cannot be proven.
		return "", true, &imsSMSSendError{
			allowFallback: false,
			unconfirmed:   true,
			err:           fmt.Errorf("IMS 发信结果未知（传输中断或未确认提交阶段），已禁止自动切换蜂窝通道以避免重复计费: %w", sendErr),
		}
	}

	// Wait for SMS-SUBMIT-REPORT confirmation from IMS SMSC, deduplicating per SegmentIndex
	// so multiple state transitions for the same segment (Accepted -> Delivered -> Completed) never double-count.
	// Unconfirmed submissions (SMSSubmitUnknown, receipt timeout, or channel close before all segments
	// are accepted) MUST return a non-fallback error instead of reporting success.
	waitTimer := time.NewTimer(waitTimeout)
	defer waitTimer.Stop()
	totalSegments := max(1, sub.SegmentCount)
	acceptedSegments := make(map[int]struct{}, totalSegments)
	for {
		select {
		case upd, ok := <-sub.Updates:
			if !ok {
				if len(acceptedSegments) >= totalSegments {
					return fmt.Sprintf("短信已通过 Wi-Fi Calling (IMS) 发送成功 (%d/%d 段)", len(acceptedSegments), totalSegments), true, nil
				}
				return "", true, &imsSMSSendError{
					allowFallback: false,
					unconfirmed:   true,
					err:           fmt.Errorf("IMS 短信已提交但未收到全部短信中心确认 (%d/%d 段)，结果未知（已禁止自动重发以避免重复计费）", len(acceptedSegments), totalSegments),
				}
			}
			switch upd.State {
			case ims.SMSSubmittedToIMS, ims.SMSDeliveryRetrying:
				// Submitted to IMS or retrying delivery; keep waiting for SMSC acceptance/terminal state.
				continue
			case ims.SMSRejectedBySMSC:
				// Only safe to fall back to cellular for single-segment SMS with zero accepted segments.
				// Multipart submissions already handed all segments to SIP and may have partial acceptance.
				canFallback := len(acceptedSegments) == 0 && totalSegments <= 1
				return "", true, &imsSMSSendError{
					allowFallback: canFallback,
					unconfirmed:   !canFallback,
					err:           fmt.Errorf("IMS 短信中心拒绝提交 (RP-Cause=%d)", upd.RPCause),
				}
			case ims.SMSDeliveryFailed:
				// Delivery failed after submission; forbid blind cellular re-send to prevent duplicate billing.
				return "", true, &imsSMSSendError{
					allowFallback: false,
					err:           fmt.Errorf("IMS 短信投递失败 (RP-Cause=%d)，已禁止自动切换蜂窝通道以避免重复计费", upd.RPCause),
				}
			case ims.SMSSubmitUnknown, ims.SMSSubmissionStateUnknown, ims.SMSDeliveryUnknown:
				return "", true, &imsSMSSendError{
					allowFallback: false,
					unconfirmed:   true,
					err:           fmt.Errorf("IMS 短信提交结果未知 (%s)，已禁止自动切换蜂窝通道以避免重复计费", upd.State.String()),
				}
			case ims.SMSAcceptedBySMSC, ims.SMSDelivered, ims.SMSDeliveryCompleted:
				acceptedSegments[upd.SegmentIndex] = struct{}{}
				if len(acceptedSegments) >= totalSegments {
					return fmt.Sprintf("短信已通过 Wi-Fi Calling (IMS) 发送成功 (%d/%d 段)", len(acceptedSegments), totalSegments), true, nil
				}
			}
		case <-waitTimer.C:
			return "", true, &imsSMSSendError{
				allowFallback: false,
				unconfirmed:   true,
				err:           fmt.Errorf("IMS 短信已提交但等待短信中心确认超时 (%d/%d 段)，结果未知（已禁止自动重发以避免重复计费）", len(acceptedSegments), totalSegments),
			}
		case <-sendCtx.Done():
			// Ambiguous timeout after SIP SUBMIT was already sent: forbid automatic cellular re-send.
			return "", true, &imsSMSSendError{
				allowFallback: false,
				unconfirmed:   true,
				err:           fmt.Errorf("IMS 发信确认超时，结果未知（已禁止自动切换蜂窝通道以避免重复计费）: %w", sendCtx.Err()),
			}
		}
	}
}

func (m *Manager) handleProfileSwitched(terminalDeviceID, newICCID string) {
	m.handleProfileSwitchedEx(terminalDeviceID, newICCID, true)
}

func (m *Manager) handleProfileSwitchedEx(terminalDeviceID, newICCID string, manual bool) {
	dev, ok := m.store.FindDevice(terminalDeviceID)
	if !ok {
		return
	}
	newNorm := normalizeVoWiFiICCID(newICCID)

	// Tear down only NON-RESIDENT runners whose authICCID differs from the newly active physical SIM;
	// RESIDENT runners keep their established host-network IPSec/SIP tunnels online in the background!
	m.mu.RLock()
	var nonResidentToStop []*deviceRunner
	for _, r := range m.runners {
		if r.deviceRecID != dev.ID {
			continue
		}
		r.mu.Lock()
		isLive := r.running || r.state.Active || r.client != nil || r.simActive
		isResident := r.cfg.Resident
		authNorm := normalizeVoWiFiICCID(r.authICCID)
		r.mu.Unlock()
		if isLive && !isResident && (newNorm == "" || authNorm != newNorm) {
			nonResidentToStop = append(nonResidentToStop, r)
		}
	}
	m.mu.RUnlock()

	for _, r := range nonResidentToStop {
		m.stopRunner(r, "idle", "")
	}

	// Refresh CardActive flags on remaining resident runners of this device
	m.mu.RLock()
	var stayRunners []*deviceRunner
	for _, r := range m.runners {
		if r.deviceRecID == dev.ID {
			stayRunners = append(stayRunners, r)
		}
	}
	m.mu.RUnlock()
	for _, r := range stayRunners {
		r.mu.Lock()
		snap := m.snapshotBaseLocked(r)
		r.mu.Unlock()
		snap = m.enrichSnapshot(dev.ID, snap)
		m.emitState(snap)
	}
	m.syncDeviceVoWiFiSummary(dev.ID)

	if !manual || newNorm == "" {
		return
	}
	m.getSlotScheduler(dev.ID).OnManualProfileSwitched(newICCID)
	cfg, hasCfg := m.findLineConfig(dev.ID, newICCID)
	if !hasCfg || !cfg.Enabled {
		return
	}
	if m.IsLineRegistered(dev.ID, newICCID) {
		return
	}
	if m.store.HasActiveKeepaliveRun(dev.ID) {
		m.logDevice(dev.DeviceID, "info", fmt.Sprintf("保活任务临时切卡至 %s，暂停自动重连 Wi-Fi Calling 待保活完成后恢复", newICCID))
		return
	}
	m.logDevice(dev.DeviceID, "info", fmt.Sprintf("检测到 SIM/eSIM 切换至 %s，自动连接 Wi-Fi Calling", newICCID))
	go func(devID, iccid string) {
		_, _ = m.ConnectLine(m.root, devID, iccid)
	}(dev.ID, newICCID)
}

// IsLineRegistered checks lock-free atomic runner flags without acquiring r.mu or calling back into Store,
// making it 100% deadlock-free when invoked from Store hooks while Store.mu is held.
func (m *Manager) IsLineRegistered(deviceID, iccid string) bool {
	targetDev := strings.TrimSpace(deviceID)
	wantNorm := normalizeVoWiFiICCID(iccid)
	if targetDev == "" {
		return false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if wantNorm != "" {
		if r, ok := m.runners[lineRunnerKey(targetDev, wantNorm)]; ok && r.regAtomic.Load() {
			return true
		}
	}
	for _, r := range m.runners {
		if r.deviceRecID != targetDev && r.terminalID != targetDev {
			continue
		}
		if !r.regAtomic.Load() {
			continue
		}
		if wantNorm == "" || r.atomicAuthNorm() == wantNorm {
			return true
		}
	}
	return false
}

func (m *Manager) registeredRunnerForLine(devRecID, targetICCID string) *deviceRunner {
	dev, ok := m.store.FindDevice(devRecID)
	if !ok {
		return nil
	}
	wantNorm := normalizeVoWiFiICCID(targetICCID)
	curNorm := normalizeVoWiFiICCID(m.currentSlotICCID(dev.ID))
	if wantNorm == "" {
		wantNorm = curNorm
	}
	if wantNorm == "" {
		return nil
	}
	r := m.findLineRunner(dev.ID, wantNorm)
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	authNorm := normalizeVoWiFiICCID(r.authICCID)
	if authNorm == "" || authNorm != wantNorm {
		return nil
	}
	if !r.cfg.Resident {
		if dev.Status != "online" || curNorm == "" || authNorm != curNorm {
			return nil
		}
	}
	if r.state.Active && (r.client != nil || r.simActive) {
		return r
	}
	return nil
}

func (m *Manager) registeredClientForDevice(devRecID string) *ims.Client {
	return m.registeredClientForLine(devRecID, "")
}

func (m *Manager) registeredClientForLine(devRecID, targetICCID string) *ims.Client {
	r := m.registeredRunnerForLine(devRecID, targetICCID)
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.client
}

// resolveDialVoWiFiRunner picks the target VoWiFi runner for Dial / USSD without silently hijacking
// unspecified cellular requests onto an unrelated background VoWiFi line:
//  1. If explicitICCID is set, strictly requires that profile's VoWiFi runner.
//  2. Otherwise prefers the currently active physical SIM's VoWiFi runner if registered.
//  3. Otherwise returns all registered standby VoWiFi runners so the caller can decide based on channel/capabilities.
func (m *Manager) resolveDialVoWiFiRunner(devRecID, explicitICCID string) (matched *deviceRunner, standbyRegistered []*deviceRunner) {
	if normalizeVoWiFiICCID(explicitICCID) != "" {
		return m.registeredRunnerForLine(devRecID, explicitICCID), nil
	}
	if r := m.registeredRunnerForLine(devRecID, ""); r != nil {
		return r, nil
	}
	m.mu.RLock()
	for _, r := range m.runners {
		if r.deviceRecID != devRecID {
			continue
		}
		r.mu.Lock()
		ok := r.state.Active && (r.client != nil || r.simActive)
		r.mu.Unlock()
		if ok {
			standbyRegistered = append(standbyRegistered, r)
		}
	}
	m.mu.RUnlock()
	return nil, standbyRegistered
}

func (m *Manager) tryReserveDeviceCall(devRecID string, ac *activeCall) (*activeCall, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, existing := range m.activeCalls {
		if existing.deviceRecID == devRecID {
			return existing, false
		}
	}
	m.activeCalls[ac.callID] = ac
	return nil, true
}

func (m *Manager) updateActiveCall(ac *activeCall, mutate func(rec *model.CallRecord) bool) (model.CallRecord, bool) {
	if ac == nil {
		return model.CallRecord{}, false
	}
	ac.persistMu.Lock()
	defer ac.persistMu.Unlock()

	ac.mu.Lock()
	if ac.finished || ac.record.EndedAt != nil {
		cur := ac.record
		ac.mu.Unlock()
		return cur, false
	}
	if mutate != nil && !mutate(&ac.record) {
		cur := ac.record
		ac.mu.Unlock()
		return cur, false
	}
	toSave := ac.record
	ac.mu.Unlock()

	saved := m.store.SaveCallRecord(toSave)

	ac.mu.Lock()
	if !ac.finished {
		ac.record.Transcript = saved.Transcript
	}
	cur := ac.record
	ac.mu.Unlock()
	return cur, true
}

// Calls returns live in-progress calls merged with persisted call history.
func (m *Manager) Calls(deviceID string) []model.CallRecord {
	records := m.store.CallRecords(deviceID)
	now := time.Now()

	m.mu.RLock()
	activeList := make([]*activeCall, 0, len(m.activeCalls))
	for _, ac := range m.activeCalls {
		activeList = append(activeList, ac)
	}
	m.mu.RUnlock()

	liveByID := make(map[string]model.CallRecord, len(activeList))
	for _, ac := range activeList {
		ac.mu.Lock()
		if ac.finished {
			ac.mu.Unlock()
			continue
		}
		rec := ac.record
		if len(ac.liveSegments) > 0 {
			rec.Transcript = mergeLiveTranscriptSegments(rec.Transcript, ac.liveSegments)
		}
		if rec.AnsweredAt != nil && rec.EndedAt == nil {
			rec.DurationSec = int(now.Sub(*rec.AnsweredAt).Seconds())
		}
		ac.mu.Unlock()
		liveByID[ac.callID] = rec
	}

	seen := make(map[string]struct{}, len(records))
	for i := range records {
		if live, ok := liveByID[records[i].ID]; ok {
			records[i] = live
		}
		seen[records[i].ID] = struct{}{}
	}
	for id, live := range liveByID {
		if _, exists := seen[id]; !exists {
			if deviceID == "" || deviceID == "all" || live.DeviceID == deviceID {
				records = append([]model.CallRecord{live}, records...)
			}
		}
	}
	return records
}

func (m *Manager) Dial(ctx context.Context, req model.DialCallRequest) (model.CallRecord, error) {
	number := strings.TrimSpace(req.Number)
	if number == "" {
		return model.CallRecord{}, errors.New("请输入要拨打的目标号码")
	}
	dev, ok := m.store.FindDevice(req.DeviceID)
	if !ok {
		return model.CallRecord{}, errors.New("请选择有效的在线终端")
	}

	// Prevent concurrent active calls on the same device
	if existing := m.findActiveCallForDevice(dev.ID); existing != nil {
		existing.mu.Lock()
		curNum := existing.record.RemoteNumber
		existing.mu.Unlock()
		return model.CallRecord{}, fmt.Errorf("当前终端已有进行中的通话 (%s)，请先挂断", curNum)
	}

	channel := strings.ToLower(strings.TrimSpace(req.Channel))
	if channel == "" {
		channel = "auto"
	}
	curSlotICCID := m.currentSlotICCID(dev.ID)
	curSlotNorm := normalizeVoWiFiICCID(curSlotICCID)
	wantNorm := normalizeVoWiFiICCID(req.ICCID)
	isStandbyLine := wantNorm != "" && curSlotNorm != "" && wantNorm != curSlotNorm

	var session *modem.SlotSession
	if m.modems != nil {
		session = m.modems.FindSession(dev.ID)
	}
	canUseCellularVoice := session != nil && session.IsActive() &&
		session.CurrentDriver().CellularVoiceState(session.ModemModel()) != model.CapabilityUnsupported

	runner, standbyRunners := m.resolveDialVoWiFiRunner(dev.ID, req.ICCID)
	if runner == nil && wantNorm == "" {
		if channel == "vowifi" || !canUseCellularVoice {
			if len(standbyRunners) == 1 {
				runner = standbyRunners[0]
			} else if len(standbyRunners) > 1 {
				return model.CallRecord{}, errors.New("当前终端有多个号码已连接 Wi-Fi Calling，请先选择要用于呼叫的具体号码线路")
			}
		}
	}

	var client *ims.Client
	var lineICCID string
	if runner != nil {
		runner.mu.Lock()
		client = runner.client
		lineICCID = runner.authICCID
		runner.mu.Unlock()
	} else {
		lineICCID = firstNonEmpty(req.ICCID, curSlotICCID)
	}

	switch channel {
	case "auto":
		if client != nil {
			channel = "vowifi"
		} else if isStandbyLine {
			return model.CallRecord{}, errors.New("所选后台 eSIM 号码尚未连接 Wi-Fi Calling，请先连接其 Wi-Fi Calling 或将该卡切换为蜂窝启用")
		} else {
			if session == nil || !session.IsActive() {
				return model.CallRecord{}, errors.New("目标终端未连接 USB 且未注册 Wi-Fi Calling")
			}
			if !canUseCellularVoice {
				return model.CallRecord{}, fmt.Errorf("当前 %s 数传模组不支持蜂窝基站语音；请先在右侧连接「Wi-Fi Calling」后再发起语音通话", session.ModemModel())
			}
			channel = "cellular"
		}
	case "vowifi":
		if client == nil {
			return model.CallRecord{}, errors.New("所选号码尚未注册 Wi-Fi Calling (IMS)，请先点击「连接 Wi-Fi Calling」并等待状态变为已注册")
		}
	case "cellular":
		if isStandbyLine {
			return model.CallRecord{}, errors.New("所选号码当前为后台待机 Profile（未驻留物理蜂窝基站），请改用 Wi-Fi Calling 通道呼叫")
		}
		if session == nil || !session.IsActive() {
			return model.CallRecord{}, errors.New("目标模组插槽当前离线")
		}
	default:
		return model.CallRecord{}, fmt.Errorf("不支持的呼叫通道 %q", req.Channel)
	}

	now := time.Now()
	rec := model.CallRecord{
		ID:           m.store.NextCallID(),
		DeviceID:     dev.ID,
		DeviceName:   dev.Name,
		ICCID:        lineICCID,
		LineLabel:    m.profileDisplayLabel(dev.ID, lineICCID),
		Channel:      channel,
		Direction:    "outgoing",
		RemoteNumber: number,
		State:        "dialing",
		StartedAt:    now,
	}
	dialCtx, dialCancel := context.WithCancel(m.baseContext())
	ac := &activeCall{
		callID:       rec.ID,
		deviceRecID:  dev.ID,
		channel:      channel,
		direction:    "outgoing",
		record:       rec,
		terminalID:   dev.DeviceID,
		runner:       runner,
		runnerClient: client,
		dialCancel:   dialCancel,
		createdAt:    now,
		lastRingAt:   now,
	}
	if existing, reserved := m.tryReserveDeviceCall(dev.ID, ac); !reserved {
		dialCancel()
		existing.mu.Lock()
		curNum := existing.record.RemoteNumber
		existing.mu.Unlock()
		return model.CallRecord{}, fmt.Errorf("当前终端已有进行中的通话 (%s)，请先挂断", curNum)
	}
	rec, _ = m.updateActiveCall(ac, nil)
	if channel == "vowifi" {
		ac.audio = NewCallAudioBridge(dynamicCallEndpoint{ac: ac})
		ac.audio.Start(dialCtx)
	}

	if channel == "vowifi" {
		if trCfg := m.store.CallTranslationConfig(); trCfg.AutoStart {
			PrewarmCallTranslation(dialCtx, trCfg)
		}
		m.maybeAutoStartCallTranslation(ac)
		ac.mu.Lock()
		rec = ac.record
		ac.mu.Unlock()
		go m.runVoWiFiOutgoingDial(dialCtx, ac, dev, client, number)
	} else {
		cellDialCtx, cellDialStop := context.WithCancel(dialCtx)
		stopAfterReq := context.AfterFunc(ctx, cellDialStop)
		err := session.DialCellular(cellDialCtx, number)
		stopAfterReq()
		cellDialStop()
		if err != nil {
			if dialCtx.Err() != nil {
				m.finishActiveCall(ac, "ended", "主动取消呼叫")
			} else {
				m.finishActiveCall(ac, "failed", err.Error())
			}
			return model.CallRecord{}, err
		}
		if updated, ok := m.updateActiveCall(ac, func(r *model.CallRecord) bool {
			if r.State != "dialing" {
				return false
			}
			r.State = "ringing"
			return true
		}); ok {
			rec = updated
		} else {
			ac.mu.Lock()
			rec = ac.record
			ac.mu.Unlock()
		}
		m.logDevice(dev.DeviceID, "info", fmt.Sprintf("蜂窝直拨已发起 -> %s", number))
	}

	return rec, nil
}

func (m *Manager) runVoWiFiOutgoingDial(ctx context.Context, ac *activeCall, dev model.Device, client *ims.Client, number string) {
	m.logDevice(dev.DeviceID, "info", fmt.Sprintf("通过 Wi-Fi Calling 呼叫 %s", number))
	call, err := client.Voice().Dial(ctx, imsvoice.DialRequest{To: number})
	if err != nil {
		if errors.Is(err, context.Canceled) {
			m.finishActiveCall(ac, "ended", "已取消呼叫")
			return
		}
		m.finishActiveCall(ac, "failed", translateCallError(err))
		m.logDevice(dev.DeviceID, "warn", fmt.Sprintf("呼叫 %s 失败: %s", number, translateCallError(err)))
		return
	}

	now := time.Now()
	media := call.Media()
	ac.mu.Lock()
	if ctx.Err() != nil || ac.finished || ac.record.EndedAt != nil {
		ac.mu.Unlock()
		hangCtx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		_ = call.Hangup(hangCtx)
		cancel()
		return
	}
	ac.imsCall = call
	ac.imsCallID = call.ID()
	ac.mu.Unlock()

	if _, ok := m.updateActiveCall(ac, func(r *model.CallRecord) bool {
		r.State = "active"
		r.Codec = string(media.Codec)
		if r.AnsweredAt == nil {
			r.AnsweredAt = &now
		}
		return true
	}); !ok {
		hangCtx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		_ = call.Hangup(hangCtx)
		cancel()
		return
	}
	m.maybeAutoStartCallTranslation(ac)
}

func (m *Manager) handleIncomingIMSCall(r *deviceRunner, dev model.Device, inc ims.IncomingCall) {
	remote := firstNonEmpty(inc.FromNumber, inc.From, inc.FromURI, "未知来电")
	var lineICCID string
	var runnerClient *ims.Client
	if r != nil {
		r.mu.Lock()
		lineICCID = r.authICCID
		runnerClient = r.client
		r.mu.Unlock()
	}
	lineICCID = firstNonEmpty(lineICCID, dev.ICCID)
	lineLabel := m.profileDisplayLabel(dev.ID, lineICCID)

	monoNow := time.Now()
	now := inc.ReceivedAt
	if now.IsZero() {
		now = monoNow
	}
	rec := model.CallRecord{
		ID:           m.store.NextCallID(),
		DeviceID:     dev.ID,
		DeviceName:   dev.Name,
		ICCID:        lineICCID,
		LineLabel:    lineLabel,
		Channel:      "vowifi",
		Direction:    "incoming",
		RemoteNumber: remote,
		State:        "ringing",
		StartedAt:    now,
	}
	callCtx, callCancel := context.WithCancel(m.baseContext())
	var imsCallID string
	if inc.Call != nil {
		imsCallID = inc.Call.ID()
	}
	ac := &activeCall{
		callID:       rec.ID,
		deviceRecID:  dev.ID,
		channel:      "vowifi",
		direction:    "incoming",
		record:       rec,
		terminalID:   dev.DeviceID,
		runner:       r,
		runnerClient: runnerClient,
		imsCall:      inc.Call,
		imsCallID:    imsCallID,
		dialCancel:   callCancel,
		createdAt:    monoNow,
		lastRingAt:   monoNow,
	}
	if _, reserved := m.tryReserveDeviceCall(dev.ID, ac); !reserved {
		callCancel()
		if inc.Call != nil {
			rejectCtx, cancel := context.WithTimeout(m.baseContext(), 4*time.Second)
			_ = inc.Call.Reject(rejectCtx, 486, "Busy Here")
			cancel()
		}
		endedAt := time.Now()
		rec.State = "missed"
		rec.Cause = "通话占线自动拒接"
		rec.EndedAt = &endedAt
		_ = m.store.SaveCallRecord(rec)
		m.logDevice(dev.DeviceID, "info", fmt.Sprintf("当前通话占线，已自动拒接来自 %s 的第二路来电 [%s]", remote, firstNonEmpty(lineLabel, lineICCID)))
		return
	}
	rec, _ = m.updateActiveCall(ac, nil)

	// Guard against select-order race between voiceEv.Events (CallStateEnded on immediate SIP CANCEL)
	// and voiceEv.Incoming: if the underlying SIP call already terminated before reservation completed,
	// transition straight to "missed" instead of stranding the call in "ringing".
	if inc.Call != nil {
		if st := inc.Call.State(); st == imsvoice.CallStateEnded || st == imsvoice.CallStateFailed || st == imsvoice.CallStateEnding {
			m.finishActiveCall(ac, "missed", "对方已取消呼叫")
			m.logDevice(dev.DeviceID, "info", fmt.Sprintf("Wi-Fi Calling 来电在振铃建立瞬间已取消: %s [%s]", remote, firstNonEmpty(lineLabel, lineICCID)))
			return
		}
	}

	ac.audio = NewCallAudioBridge(dynamicCallEndpoint{ac: ac})
	ac.audio.Start(callCtx)

	if trCfg := m.store.CallTranslationConfig(); trCfg.AutoStart {
		PrewarmCallTranslation(callCtx, trCfg)
	}

	m.logDevice(dev.DeviceID, "info", fmt.Sprintf("收到 Wi-Fi Calling 来电: %s [%s]", remote, firstNonEmpty(lineLabel, lineICCID)))
}

func (m *Manager) handleIMSCallEvent(r *deviceRunner, dev model.Device, ev ims.CallEvent) {
	ac := m.matchIMSCall(dev.ID, r, ev.Call, ev.CallID)
	if ac == nil {
		return
	}

	switch ev.State {
	case imsvoice.CallStateDialing:
		ac.mu.Lock()
		if !ac.finished {
			if ev.Call != nil {
				ac.imsCall = ev.Call
			}
			if ev.CallID != "" {
				ac.imsCallID = ev.CallID
			}
		}
		ac.mu.Unlock()
		m.updateActiveCall(ac, func(rec *model.CallRecord) bool {
			rec.State = "dialing"
			return true
		})

	case imsvoice.CallStateRinging:
		now := time.Now()
		ac.mu.Lock()
		if !ac.finished {
			if ev.Call != nil {
				ac.imsCall = ev.Call
			}
			ac.lastRingAt = now
		}
		ac.mu.Unlock()
		m.updateActiveCall(ac, func(rec *model.CallRecord) bool {
			rec.State = "ringing"
			return true
		})

	case imsvoice.CallStateEarlyMedia:
		codec := ""
		if ev.Call != nil {
			codec = string(ev.Call.Media().Codec)
		}
		ac.mu.Lock()
		if !ac.finished && ev.Call != nil {
			ac.imsCall = ev.Call
		}
		ac.mu.Unlock()
		if _, ok := m.updateActiveCall(ac, func(rec *model.CallRecord) bool {
			if codec != "" {
				rec.Codec = codec
			}
			rec.State = "early_media"
			return true
		}); ok {
			m.maybeAutoStartCallTranslation(ac)
		}

	case imsvoice.CallStateAnswering:
		m.updateActiveCall(ac, func(rec *model.CallRecord) bool {
			rec.State = "answering"
			return true
		})

	case imsvoice.CallStateConfirmed, imsvoice.CallStateActive:
		now := time.Now()
		codec := ""
		if ev.Call != nil {
			codec = string(ev.Call.Media().Codec)
		}
		ac.mu.Lock()
		if !ac.finished && ev.Call != nil {
			ac.imsCall = ev.Call
		}
		ac.mu.Unlock()
		if _, ok := m.updateActiveCall(ac, func(rec *model.CallRecord) bool {
			if codec != "" {
				rec.Codec = codec
			}
			rec.State = "active"
			if rec.AnsweredAt == nil {
				rec.AnsweredAt = &now
			}
			return true
		}); ok {
			m.maybeAutoStartCallTranslation(ac)
		}

	case imsvoice.CallStateEnded:
		m.finishActiveCall(ac, "ended", ev.Cause)

	case imsvoice.CallStateFailed:
		m.finishActiveCall(ac, "failed", ev.Cause)
	}
}

func (m *Manager) handleCellularCallEvent(ev modem.CellularCallEvent) {
	dev, ok := m.store.FindDevice(ev.DeviceID)
	if !ok {
		return
	}
	existing := m.findActiveCallForDevice(dev.ID)

	switch ev.State {
	case "ringing":
		now := time.Now()
		if existing != nil {
			if existing.channel == "cellular" {
				existing.mu.Lock()
				if !existing.finished {
					existing.lastRingAt = now
				}
				existing.mu.Unlock()
				if ev.RemoteNumber != "" {
					m.updateActiveCall(existing, func(rec *model.CallRecord) bool {
						if ev.AuthoritativeCLIP && rec.State == "ringing" && rec.RemoteNumber != ev.RemoteNumber {
							rec.RemoteNumber = ev.RemoteNumber
							return true
						}
						if rec.RemoteNumber == "" || rec.RemoteNumber == "未知来电" {
							rec.RemoteNumber = ev.RemoteNumber
							return true
						}
						return false
					})
				}
				return
			}
			// Cross-channel busy: a VoWiFi call is active on this device while a cellular incoming call rings.
			// Record a debounced missed-call entry (once per 20s window) so the caller is visible in history.
			m.mu.Lock()
			lastBusy := m.lastBusyCellularRing[dev.ID]
			shouldRecord := lastBusy.IsZero() || now.Sub(lastBusy) > 20*time.Second
			if shouldRecord {
				m.lastBusyCellularRing[dev.ID] = now
			}
			m.mu.Unlock()
			if shouldRecord && (ev.AuthoritativeCLIP || ev.RemoteNumber != "") {
				curICCID := m.currentSlotICCID(dev.ID)
				busyRec := model.CallRecord{
					ID:           m.store.NextCallID(),
					DeviceID:     dev.ID,
					DeviceName:   dev.Name,
					ICCID:        curICCID,
					LineLabel:    m.profileDisplayLabel(dev.ID, curICCID),
					Channel:      "cellular",
					Direction:    "incoming",
					RemoteNumber: firstNonEmpty(ev.RemoteNumber, "未知来电"),
					State:        "missed",
					Cause:        "通话占线",
					StartedAt:    now,
					EndedAt:      &now,
				}
				_ = m.store.SaveCallRecord(busyRec)
			}
			return
		}
		curICCID := m.currentSlotICCID(dev.ID)
		rec := model.CallRecord{
			ID:           m.store.NextCallID(),
			DeviceID:     dev.ID,
			DeviceName:   dev.Name,
			ICCID:        curICCID,
			LineLabel:    m.profileDisplayLabel(dev.ID, curICCID),
			Channel:      "cellular",
			Direction:    "incoming",
			RemoteNumber: firstNonEmpty(ev.RemoteNumber, "未知来电"),
			State:        "ringing",
			StartedAt:    now,
		}
		ac := &activeCall{
			callID:      rec.ID,
			deviceRecID: dev.ID,
			channel:     "cellular",
			direction:   "incoming",
			record:      rec,
			terminalID:  dev.DeviceID,
			createdAt:   now,
			lastRingAt:  now,
		}
		if _, reserved := m.tryReserveDeviceCall(dev.ID, ac); !reserved {
			return
		}
		rec, _ = m.updateActiveCall(ac, nil)
		m.logDevice(dev.DeviceID, "info", fmt.Sprintf("收到蜂窝来电: %s", rec.RemoteNumber))

	case "active":
		if existing == nil || existing.channel != "cellular" {
			return
		}
		now := time.Now()
		m.updateActiveCall(existing, func(rec *model.CallRecord) bool {
			rec.State = "active"
			if rec.AnsweredAt == nil {
				rec.AnsweredAt = &now
			}
			return true
		})

	case "ended", "failed":
		if existing != nil && existing.channel == "cellular" {
			m.finishActiveCall(existing, ev.State, ev.Cause)
		}
	}
}

func (m *Manager) Answer(ctx context.Context, callID string) (model.CallRecord, error) {
	ac := m.getActiveCall(callID)
	if ac == nil {
		if rec, ok := m.reconcileOrphanStoreCall(callID, "超时未接听"); ok && rec.State == "missed" {
			return model.CallRecord{}, errors.New("该来电已结束，已自动更新为未接来电")
		}
		return model.CallRecord{}, errors.New("该通话已结束或不存在")
	}
	ac.mu.Lock()
	channel := ac.record.Channel
	devID := ac.record.DeviceID
	imsCall := ac.imsCall
	lastRingAt := ac.lastRingAt
	ac.mu.Unlock()

	if channel == "vowifi" {
		if imsCall == nil {
			m.finishActiveCall(ac, "missed", "来电会话已失效")
			return model.CallRecord{}, errors.New("来电已结束，已自动更新为未接来电")
		}
		ansCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if err := imsCall.Answer(ansCtx, imsvoice.MediaOffer{}); err != nil {
			if st := imsCall.State(); st != imsvoice.CallStateRinging && st != imsvoice.CallStateAnswering && st != imsvoice.CallStateConfirmed && st != imsvoice.CallStateActive {
				m.finishActiveCall(ac, "missed", "对方已挂断")
				return model.CallRecord{}, errors.New("对方已挂断，已自动更新为未接来电")
			}
			return model.CallRecord{}, fmt.Errorf("接听失败: %w", err)
		}
		now := time.Now()
		codec := string(imsCall.Media().Codec)
		rec, ok := m.updateActiveCall(ac, func(r *model.CallRecord) bool {
			r.State = "active"
			r.Codec = codec
			if r.AnsweredAt == nil {
				r.AnsweredAt = &now
			}
			return true
		})
		if !ok {
			return rec, errors.New("通话已结束")
		}
		m.maybeAutoStartCallTranslation(ac)
		return rec, nil
	}

	if m.modems == nil {
		m.finishActiveCall(ac, "missed", "串口桥接不可用")
		return model.CallRecord{}, errors.New("串口桥接不可用")
	}
	session := m.modems.FindSession(devID)
	if session == nil || !session.IsActive() {
		m.finishActiveCall(ac, "missed", "模组已离线")
		return model.CallRecord{}, errors.New("模组已离线，来电已更新为未接状态")
	}
	if err := session.AnswerCellular(ctx); err != nil {
		voiceUnsupported := session.CurrentDriver().CellularVoiceState(session.ModemModel()) == model.CapabilityUnsupported
		if !voiceUnsupported {
			cCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			hasCall, supported := m.checkCellularCallPresent(cCtx, devID, session)
			cancel()
			ringQuiet := !lastRingAt.IsZero() && time.Since(lastRingAt) >= m.cellularRingSilenceTimeout()/2
			if (supported && !hasCall) || ringQuiet || strings.Contains(strings.ToUpper(err.Error()), "NO CARRIER") {
				m.finishActiveCall(ac, "missed", "对方已挂断")
				return model.CallRecord{}, errors.New("对方已挂断，已自动更新为未接来电")
			}
		}
		return model.CallRecord{}, err
	}
	now := time.Now()
	rec, ok := m.updateActiveCall(ac, func(r *model.CallRecord) bool {
		r.State = "active"
		if r.AnsweredAt == nil {
			r.AnsweredAt = &now
		}
		return true
	})
	if !ok {
		return rec, errors.New("通话已结束")
	}
	return rec, nil
}

func (m *Manager) Hangup(ctx context.Context, callID string) (model.CallRecord, error) {
	ac := m.getActiveCall(callID)
	if ac == nil {
		if item, ok := m.reconcileOrphanStoreCall(callID, "主动拒接"); ok {
			return item, nil
		}
		return model.CallRecord{}, errors.New("通话不存在")
	}

	ac.mu.Lock()
	channel := ac.record.Channel
	devID := ac.record.DeviceID
	direction := ac.record.Direction
	answered := ac.record.AnsweredAt != nil
	imsCall := ac.imsCall
	dialCancel := ac.dialCancel
	ac.mu.Unlock()

	cause := "主动挂断"
	if direction == "incoming" && !answered {
		cause = "主动拒接"
	}

	if dialCancel != nil {
		dialCancel()
	}

	if channel == "vowifi" {
		if imsCall != nil {
			hangCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 6*time.Second)
			_ = imsCall.Hangup(hangCtx)
			cancel()
		}
		return m.finishActiveCall(ac, "ended", cause), nil
	}

	if m.modems != nil {
		if session := m.modems.FindSession(devID); session != nil {
			_ = session.HangupCellular(ctx)
		}
	}
	return m.finishActiveCall(ac, "ended", cause), nil
}

func (m *Manager) SetMute(callID string, muted bool) (model.CallRecord, error) {
	ac := m.getActiveCall(callID)
	if ac == nil {
		return model.CallRecord{}, errors.New("当前无活动通话")
	}
	ac.mu.Lock()
	if ac.finished || ac.record.EndedAt != nil {
		ac.mu.Unlock()
		return model.CallRecord{}, errors.New("当前无活动通话")
	}
	if ac.audio != nil {
		ac.audio.SetMuted(muted)
	}
	ac.mu.Unlock()

	rec, ok := m.updateActiveCall(ac, func(r *model.CallRecord) bool {
		r.Muted = muted
		return true
	})
	if !ok {
		return model.CallRecord{}, errors.New("当前无活动通话")
	}
	return rec, nil
}

func (m *Manager) maybeAutoStartCallTranslation(ac *activeCall) {
	if ac == nil {
		return
	}
	cfg := m.store.CallTranslationConfig()
	if !cfg.AutoStart {
		return
	}
	if ValidateCallTranslationConfig(cfg) != nil {
		return
	}
	ac.mu.Lock()
	already := ac.translator != nil || ac.translateOptOut || ac.audio == nil || ac.record.EndedAt != nil
	callID := ac.record.ID
	ac.mu.Unlock()
	if already {
		return
	}
	_, _ = m.SetCallTranslation(callID, true)
}

func (m *Manager) SetCallTranslation(callID string, enabled bool) (model.CallRecord, error) {
	ac := m.getActiveCall(callID)
	if ac == nil {
		return model.CallRecord{}, errors.New("当前无活动通话")
	}

	if !enabled {
		ac.mu.Lock()
		ac.translateOptOut = true
		tr := ac.translator
		ac.translator = nil
		var clearedIDs []string
		for segID := range ac.liveSegments {
			clearedIDs = append(clearedIDs, segID)
		}
		ac.liveSegments = nil
		ac.mu.Unlock()
		rec, _ := m.updateActiveCall(ac, func(r *model.CallRecord) bool {
			r.TranslateEnabled = false
			r.TranslateError = ""
			return true
		})
		if tr != nil {
			tr.Stop(false)
		}
		for _, segID := range clearedIDs {
			m.store.EmitTransientEvent("call.transcript_live", model.CallTranscriptLiveEvent{
				CallID:    callID,
				SegmentID: segID,
				Clear:     true,
			})
		}
		return rec, nil
	}
	ac.mu.Lock()
	if ac.audio == nil || ac.record.Channel != "vowifi" {
		ac.mu.Unlock()
		return model.CallRecord{}, errors.New("实时语音识别翻译仅支持 Wi-Fi Calling 通话音频流")
	}
	if ac.translator != nil {
		rec := ac.record
		ac.mu.Unlock()
		return rec, nil
	}
	bridge := ac.audio
	id := ac.record.ID
	ac.translateOptOut = false
	ac.mu.Unlock()

	cfg := m.store.CallTranslationConfig()
	if err := ValidateCallTranslationConfig(cfg); err != nil {
		return model.CallRecord{}, err
	}
	tr, err := startCallTranslator(
		m.root,
		id,
		bridge,
		cfg,
		func(ev model.CallTranscriptLiveEvent) {
			ac.mu.Lock()
			if ac.record.EndedAt != nil && !ev.Clear {
				ac.mu.Unlock()
				return
			}
			if ac.liveSegments == nil {
				ac.liveSegments = make(map[string]model.CallTranscriptSegment)
			}
			if ev.Clear {
				delete(ac.liveSegments, ev.SegmentID)
			} else if ev.Segment != nil {
				if prev, ok := ac.liveSegments[ev.SegmentID]; !ok || ev.Segment.Revision >= prev.Revision {
					ac.liveSegments[ev.SegmentID] = *ev.Segment
				} else {
					ac.mu.Unlock()
					return
				}
			}
			ac.mu.Unlock()
			m.store.EmitTransientEvent("call.transcript_live", ev)
		},
		func(seg model.CallTranscriptSegment) {
			ac.mu.Lock()
			delete(ac.liveSegments, seg.ID)
			ac.mu.Unlock()
			if updated, ok := m.store.AppendCallTranscript(id, seg); ok {
				ac.mu.Lock()
				ac.record.Transcript = updated.Transcript
				ac.record.TranslateError = updated.TranslateError
				ac.mu.Unlock()
			}
		},
		func(errMsg string) {
			m.updateActiveCall(ac, func(r *model.CallRecord) bool {
				if !r.TranslateEnabled || r.EndedAt != nil {
					return false
				}
				r.TranslateError = errMsg
				return true
			})
		},
	)
	if err != nil {
		return model.CallRecord{}, err
	}

	ac.mu.Lock()
	if ac.finished || ac.record.EndedAt != nil {
		cur := ac.record
		ac.mu.Unlock()
		tr.Stop(false)
		return cur, errors.New("通话已结束")
	}
	if ac.translator != nil {
		rec := ac.record
		ac.mu.Unlock()
		tr.Stop(false)
		return rec, nil
	}
	ac.translator = tr
	ac.mu.Unlock()

	rec, ok := m.updateActiveCall(ac, func(r *model.CallRecord) bool {
		r.TranslateEnabled = true
		r.TranslateError = ""
		return true
	})
	if !ok {
		ac.mu.Lock()
		if ac.translator == tr {
			ac.translator = nil
		}
		ac.mu.Unlock()
		tr.Stop(false)
		return rec, errors.New("通话已结束")
	}
	return rec, nil
}

func (m *Manager) SendDTMF(ctx context.Context, callID, digits string) error {
	digits = strings.TrimSpace(digits)
	if digits == "" {
		return errors.New("DTMF 按键不能为空")
	}
	ac := m.getActiveCall(callID)
	if ac == nil {
		return errors.New("当前无活动通话")
	}
	ac.mu.Lock()
	channel := ac.record.Channel
	devID := ac.record.DeviceID
	imsCall := ac.imsCall
	ac.mu.Unlock()

	if channel == "vowifi" {
		if imsCall == nil {
			return errors.New("呼叫尚未接通，无法发送 DTMF")
		}
		dtmfCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		return imsCall.SendDTMF(dtmfCtx, imsvoice.DTMFRequest{Digits: digits})
	}

	if m.modems == nil {
		return errors.New("串口桥接不可用")
	}
	session := m.modems.FindSession(devID)
	if session == nil {
		return errors.New("模组已离线")
	}
	return session.SendDTMFCellular(ctx, digits)
}

func (m *Manager) DeleteCall(callID string) error {
	if ac := m.getActiveCall(callID); ac != nil {
		return errors.New("进行中的通话不可删除，请先挂断")
	}
	return m.store.DeleteCallRecord(callID)
}

func (m *Manager) AttachAudio(callID string) (<-chan []byte, func([]byte), func(), error) {
	ac := m.getActiveCall(callID)
	if ac == nil {
		return nil, nil, nil, errors.New("call is not active")
	}
	ac.mu.Lock()
	bridge := ac.audio
	ac.mu.Unlock()
	if bridge == nil {
		return nil, nil, nil, errors.New("audio stream is only available on VoWiFi calls")
	}
	ch, unsub := bridge.Subscribe()
	return ch, bridge.PushMicPCM16LE, unsub, nil
}

func (m *Manager) SendUSSD(ctx context.Context, req model.USSDRequest) (model.USSDResponse, error) {
	dev, ok := m.store.FindDevice(req.DeviceID)
	if !ok {
		return model.USSDResponse{}, errors.New("请选择有效的在线终端")
	}
	channel := strings.ToLower(strings.TrimSpace(req.Channel))
	if channel == "" {
		channel = "auto"
	}

	curSlotICCID := m.currentSlotICCID(dev.ID)
	curSlotNorm := normalizeVoWiFiICCID(curSlotICCID)
	wantNorm := normalizeVoWiFiICCID(req.ICCID)
	isStandbyLine := wantNorm != "" && curSlotNorm != "" && wantNorm != curSlotNorm

	var session *modem.SlotSession
	if m.modems != nil {
		session = m.modems.FindSession(dev.ID)
	}
	canUseCellularUSSD := session != nil && session.IsActive()

	runner, standbyRunners := m.resolveDialVoWiFiRunner(dev.ID, req.ICCID)
	if runner == nil && wantNorm == "" {
		if channel == "vowifi" || !canUseCellularUSSD {
			if len(standbyRunners) == 1 {
				runner = standbyRunners[0]
			} else if len(standbyRunners) > 1 {
				return model.USSDResponse{}, errors.New("当前终端有多个号码已连接 Wi-Fi Calling，请先指定要发送 USSD 的号码线路 (iccid)")
			}
		}
	}
	var client *ims.Client
	if runner != nil {
		runner.mu.Lock()
		client = runner.client
		runner.mu.Unlock()
	}

	switch channel {
	case "auto":
		if client != nil {
			channel = "vowifi"
		} else if isStandbyLine {
			return model.USSDResponse{}, errors.New("所选后台 eSIM 号码尚未连接 Wi-Fi Calling，无法发送 IMS USSD")
		} else {
			channel = "cellular"
		}
	case "vowifi":
		if client == nil {
			return model.USSDResponse{}, errors.New("所选号码尚未注册 Wi-Fi Calling，无法使用 IMS USSD")
		}
	case "cellular":
		if isStandbyLine {
			return model.USSDResponse{}, errors.New("所选号码当前为后台待机 Profile（未驻留蜂窝基站），请改用 Wi-Fi Calling 通道发送 USSD")
		}
		if session == nil || !session.IsActive() {
			return model.USSDResponse{}, errors.New("目标模组插槽离线")
		}
	default:
		return model.USSDResponse{}, fmt.Errorf("不支持的 USSD 通道 %q", req.Channel)
	}

	if channel == "vowifi" {
		return m.sendUSSDViaIMS(ctx, dev, runner, client, req)
	}
	if session == nil || !session.IsActive() {
		return model.USSDResponse{}, errors.New("目标模组离线且未连接 Wi-Fi Calling")
	}
	text, waiting, err := session.SendUSSDCellular(ctx, req.Code, req.Cancel)
	if err != nil {
		return model.USSDResponse{}, err
	}
	return model.USSDResponse{
		DeviceID:     dev.ID,
		ICCID:        curSlotICCID,
		LineLabel:    m.profileDisplayLabel(dev.ID, curSlotICCID),
		Channel:      "cellular",
		Text:         text,
		Closed:       !waiting,
		WaitingReply: waiting,
		ReceivedAt:   time.Now(),
	}, nil
}

func (m *Manager) sendUSSDViaIMS(ctx context.Context, dev model.Device, r *deviceRunner, client *ims.Client, req model.USSDRequest) (model.USSDResponse, error) {
	if r == nil || client == nil {
		return model.USSDResponse{}, errors.New("VoWiFi 会话未初始化")
	}

	ussdCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	r.mu.Lock()
	existing := r.ussdSession
	lineICCID := firstNonEmpty(r.authICCID, r.state.ICCID, req.ICCID)
	r.mu.Unlock()
	lineLabel := m.profileDisplayLabel(dev.ID, lineICCID)

	if req.Cancel {
		if existing != nil {
			_, _ = existing.Close(ussdCtx)
			r.mu.Lock()
			if r.ussdSession == existing {
				r.ussdSession = nil
			}
			r.mu.Unlock()
		}
		return model.USSDResponse{
			DeviceID:   dev.ID,
			ICCID:      lineICCID,
			LineLabel:  lineLabel,
			Channel:    "vowifi",
			Text:       "USSD 会话已结束",
			Closed:     true,
			ReceivedAt: time.Now(),
		}, nil
	}

	code := strings.TrimSpace(req.Code)
	if code == "" {
		return model.USSDResponse{}, errors.New("USSD 指令或回复内容不能为空")
	}

	if req.Reply && existing != nil {
		res, err := existing.Reply(ussdCtx, code)
		if err != nil {
			r.mu.Lock()
			if r.ussdSession == existing {
				r.ussdSession = nil
			}
			r.mu.Unlock()
			return model.USSDResponse{}, err
		}
		waiting := !res.Closed && res.Message.Request
		if !waiting {
			r.mu.Lock()
			if r.ussdSession == existing {
				r.ussdSession = nil
			}
			r.mu.Unlock()
		}
		return model.USSDResponse{
			DeviceID:     dev.ID,
			ICCID:        lineICCID,
			LineLabel:    lineLabel,
			Channel:      "vowifi",
			Text:         firstNonEmpty(res.Message.Text, "(运营商无文本返回)"),
			Closed:       res.Closed || !waiting,
			WaitingReply: waiting,
			ReceivedAt:   time.Now(),
		}, nil
	}

	if existing != nil {
		_, _ = existing.Close(ussdCtx)
	}
	sess, err := client.USSD().Start()
	if err != nil {
		return model.USSDResponse{}, err
	}
	res, err := sess.Send(ussdCtx, code)
	if err != nil {
		return model.USSDResponse{}, err
	}
	waiting := !res.Closed && res.Message.Request
	r.mu.Lock()
	if waiting {
		r.ussdSession = sess
	} else {
		r.ussdSession = nil
	}
	r.mu.Unlock()

	return model.USSDResponse{
		DeviceID:     dev.ID,
		ICCID:        lineICCID,
		LineLabel:    lineLabel,
		Channel:      "vowifi",
		Text:         firstNonEmpty(res.Message.Text, "(运营商无文本返回)"),
		Closed:       res.Closed || !waiting,
		WaitingReply: waiting,
		ReceivedAt:   time.Now(),
	}, nil
}

func (m *Manager) getActiveCall(callID string) *activeCall {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.activeCalls[strings.TrimSpace(callID)]
}

func (m *Manager) findActiveCallForDevice(devRecID string) *activeCall {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, ac := range m.activeCalls {
		if ac.deviceRecID == devRecID {
			return ac
		}
	}
	return nil
}

func (m *Manager) matchIMSCall(devRecID string, r *deviceRunner, call *imsvoice.Call, imsCallID string) *activeCall {
	m.mu.RLock()
	candidates := make([]*activeCall, 0, len(m.activeCalls))
	for _, ac := range m.activeCalls {
		if ac.deviceRecID == devRecID && ac.channel == "vowifi" {
			candidates = append(candidates, ac)
		}
	}
	m.mu.RUnlock()

	allowOutgoingFallback := call == nil && imsCallID == ""
	if call != nil && call.Direction() == imsvoice.CallDirectionOutgoing {
		allowOutgoingFallback = true
	}

	var fallback *activeCall
	for _, ac := range candidates {
		ac.mu.Lock()
		finished := ac.finished
		exact := !finished && ((call != nil && ac.imsCall == call) || (imsCallID != "" && ac.imsCallID == imsCallID))
		pendingOut := !finished && allowOutgoingFallback && (r == nil || ac.runner == r) && ac.imsCall == nil && ac.direction == "outgoing"
		ac.mu.Unlock()
		if exact {
			return ac
		}
		if pendingOut && fallback == nil {
			fallback = ac
		}
	}
	return fallback
}

const (
	defaultIMSRingingTimeout       = 60 * time.Second
	defaultIMSRingbackTimeout      = 75 * time.Second
	defaultCellularRingSilence     = 12 * time.Second
	defaultIncomingRingMaxDuration = 65 * time.Second
	defaultOutgoingRingMaxDuration = 90 * time.Second
	defaultCallWatchdogInterval    = 2 * time.Second
)

func (m *Manager) cellularRingSilenceTimeout() time.Duration {
	if m.cellularRingSilenceDur > 0 {
		return m.cellularRingSilenceDur
	}
	return defaultCellularRingSilence
}

func (m *Manager) incomingRingMaxDuration() time.Duration {
	if m.incomingRingMaxDur > 0 {
		return m.incomingRingMaxDur
	}
	return defaultIncomingRingMaxDuration
}

func (m *Manager) outgoingRingMaxDuration() time.Duration {
	if m.outgoingRingMaxDur > 0 {
		return m.outgoingRingMaxDur
	}
	return defaultOutgoingRingMaxDuration
}

func (m *Manager) callWatchdogTickInterval() time.Duration {
	if m.callWatchdogInterval > 0 {
		return m.callWatchdogInterval
	}
	return defaultCallWatchdogInterval
}

func isNonTerminalCallState(state string) bool {
	switch strings.TrimSpace(state) {
	case "dialing", "ringing", "early_media", "answering", "active", "ending":
		return true
	default:
		return false
	}
}

func (m *Manager) queryCellularCallsCLCC(ctx context.Context, devRecID string, sess *modem.SlotSession) ([]modem.CLCCCall, bool) {
	if m.cellularCallsCLCCHook != nil {
		return m.cellularCallsCLCCHook(devRecID)
	}
	if m.cellularCallCheckHook != nil {
		hasCall, ok := m.cellularCallCheckHook(devRecID)
		if !ok {
			return nil, false
		}
		if hasCall {
			return []modem.CLCCCall{{ID: 1, Dir: 1, Stat: 4}}, true
		}
		return nil, true
	}
	if sess == nil {
		return nil, false
	}
	return sess.QueryCellularCallsCLCC(ctx)
}

func (m *Manager) checkCellularCallPresent(ctx context.Context, devRecID string, sess *modem.SlotSession) (hasCall bool, supported bool) {
	calls, ok := m.queryCellularCallsCLCC(ctx, devRecID, sess)
	return len(calls) > 0, ok
}

func (m *Manager) reconcileOrphanStoreCall(callID, cause string) (model.CallRecord, bool) {
	if m.store == nil {
		return model.CallRecord{}, false
	}
	for _, item := range m.store.CallRecords("") {
		if item.ID != callID {
			continue
		}
		if !isNonTerminalCallState(item.State) {
			return item, true
		}
		now := time.Now()
		if item.EndedAt == nil {
			item.EndedAt = &now
		}
		if item.AnsweredAt != nil {
			item.DurationSec = max(0, int(now.Sub(*item.AnsweredAt).Seconds()))
			item.State = "ended"
		} else if item.Direction == "incoming" && item.State != "active" {
			item.State = "missed"
		} else {
			item.State = "ended"
		}
		if strings.TrimSpace(cause) != "" && strings.TrimSpace(item.Cause) == "" {
			item.Cause = strings.TrimSpace(cause)
		}
		item.TranslateEnabled = false
		saved := m.store.SaveCallRecord(item)
		return saved, true
	}
	return model.CallRecord{}, false
}

func (m *Manager) finishCallsForRunnerClient(r *deviceRunner, client *ims.Client, cause string) {
	if r == nil {
		return
	}
	m.mu.RLock()
	var matched []*activeCall
	for _, ac := range m.activeCalls {
		if ac.runner == r && (client == nil || ac.runnerClient == nil || ac.runnerClient == client) {
			matched = append(matched, ac)
		}
	}
	m.mu.RUnlock()

	for _, ac := range matched {
		m.finishActiveCall(ac, "ended", cause)
	}
}

func (m *Manager) sweepActiveCalls(now time.Time) {
	m.mu.RLock()
	calls := make([]*activeCall, 0, len(m.activeCalls))
	liveIDs := make(map[string]struct{}, len(m.activeCalls))
	for id, ac := range m.activeCalls {
		calls = append(calls, ac)
		liveIDs[id] = struct{}{}
	}
	m.mu.RUnlock()

	ringSilenceDur := m.cellularRingSilenceTimeout()
	maxInRingDur := m.incomingRingMaxDuration()
	maxOutRingDur := m.outgoingRingMaxDuration()

	for _, ac := range calls {
		ac.mu.Lock()
		finished := ac.finished
		rec := ac.record
		createdAt := ac.createdAt
		lastRingAt := ac.lastRingAt
		lastCLCCAt := ac.lastCLCCCheckAt
		imsCall := ac.imsCall
		ac.mu.Unlock()
		runner := ac.runner
		runnerClient := ac.runnerClient

		if finished || !isNonTerminalCallState(rec.State) {
			m.mu.Lock()
			if cur, ok := m.activeCalls[rec.ID]; ok && cur == ac {
				delete(m.activeCalls, rec.ID)
			}
			m.mu.Unlock()
			continue
		}
		if createdAt.IsZero() {
			createdAt = rec.StartedAt
			if createdAt.IsZero() {
				createdAt = now
			}
		}
		if lastRingAt.IsZero() {
			lastRingAt = createdAt
		}

		// 1. Unanswered incoming call lifecycle & missed-call protection
		if rec.Direction == "incoming" && rec.AnsweredAt == nil {
			if rec.Channel == "vowifi" {
				if imsCall != nil {
					if st := imsCall.State(); st == imsvoice.CallStateEnded || st == imsvoice.CallStateFailed || st == imsvoice.CallStateEnding {
						m.finishActiveCall(ac, "missed", "对方已挂断")
						continue
					}
				}
				if runner != nil {
					runner.mu.Lock()
					runnerAlive := (runner.running || runner.state.Active || runner.client != nil || runner.simActive) &&
						(runnerClient == nil || runner.client == nil || runner.client == runnerClient)
					runner.mu.Unlock()
					if !runnerAlive {
						m.finishActiveCall(ac, "missed", "Wi-Fi Calling 连接已断开")
						continue
					}
				}
			}

			if now.Sub(createdAt) >= maxInRingDur {
				if rec.Channel == "vowifi" && imsCall != nil {
					rCtx, cancel := context.WithTimeout(m.baseContext(), 2*time.Second)
					_ = imsCall.Reject(rCtx, 480, "Temporarily Unavailable")
					cancel()
				} else if rec.Channel == "cellular" && m.modems != nil {
					if sess := m.modems.FindSession(rec.DeviceID); sess != nil && sess.IsActive() {
						hCtx, cancel := context.WithTimeout(m.baseContext(), 3*time.Second)
						_ = sess.HangupCellular(hCtx)
						cancel()
					}
				}
				m.finishActiveCall(ac, "missed", "超时未接听")
				continue
			}

			if rec.Channel == "cellular" && rec.State == "ringing" && now.Sub(lastRingAt) >= ringSilenceDur {
				var sess *modem.SlotSession
				if m.modems != nil {
					sess = m.modems.FindSession(rec.DeviceID)
				}
				if m.cellularCallCheckHook == nil && m.cellularCallsCLCCHook == nil && (sess == nil || !sess.IsActive()) {
					m.finishActiveCall(ac, "missed", "终端已离线")
					continue
				}
				cCtx, cancel := context.WithTimeout(m.baseContext(), 2500*time.Millisecond)
				hasCall, supported := m.checkCellularCallPresent(cCtx, rec.DeviceID, sess)
				cancel()

				checkNow := time.Now()
				ac.mu.Lock()
				stillRinging := !ac.finished && ac.record.AnsweredAt == nil && ac.record.State == "ringing"
				recentRing := !ac.lastRingAt.IsZero() && checkNow.Sub(ac.lastRingAt) < ringSilenceDur
				if stillRinging && !recentRing && supported && hasCall {
					ac.lastRingAt = checkNow
					ac.mu.Unlock()
					continue
				}
				ac.mu.Unlock()
				if !stillRinging || recentRing {
					continue
				}
				m.finishActiveCall(ac, "missed", "对方已挂断")
				continue
			}
			continue
		}

		// 2. Outgoing call lifecycle & AT+CLCC answer/release sync (preventing 90s hangup of COLP-less answered calls)
		if rec.Direction == "outgoing" && rec.AnsweredAt == nil && (rec.State == "dialing" || rec.State == "ringing" || rec.State == "early_media") {
			if rec.Channel == "cellular" {
				clccPollDur := min(5*time.Second, maxOutRingDur/2)
				if clccPollDur <= 0 {
					clccPollDur = 50 * time.Millisecond
				}
				dueForTimeout := now.Sub(createdAt) >= maxOutRingDur
				dueForCLCC := dueForTimeout || (rec.State == "ringing" && (lastCLCCAt.IsZero() || now.Sub(lastCLCCAt) >= clccPollDur))
				if dueForCLCC {
					var sess *modem.SlotSession
					if m.modems != nil {
						sess = m.modems.FindSession(rec.DeviceID)
					}
					if m.cellularCallCheckHook == nil && m.cellularCallsCLCCHook == nil && (sess == nil || !sess.IsActive()) {
						m.finishActiveCall(ac, "ended", "终端已离线")
						continue
					}
					cCtx, cancel := context.WithTimeout(m.baseContext(), 2500*time.Millisecond)
					clccList, supported := m.queryCellularCallsCLCC(cCtx, rec.DeviceID, sess)
					cancel()
					checkNow := time.Now()
					ac.mu.Lock()
					ac.lastCLCCCheckAt = checkNow
					ac.mu.Unlock()
					if supported {
						hasConnected := false
						for _, entry := range clccList {
							if entry.Stat == 0 || entry.Stat == 1 {
								hasConnected = true
								break
							}
						}
						if hasConnected {
							m.updateActiveCall(ac, func(r *model.CallRecord) bool {
								r.State = "active"
								if r.AnsweredAt == nil {
									r.AnsweredAt = &checkNow
								}
								return true
							})
							continue
						}
						if len(clccList) == 0 && rec.State == "ringing" {
							m.finishActiveCall(ac, "ended", "呼叫已结束")
							continue
						}
					}
				}
			}

			if now.Sub(createdAt) >= maxOutRingDur {
				if rec.Channel == "vowifi" && imsCall != nil {
					hCtx, cancel := context.WithTimeout(m.baseContext(), 3*time.Second)
					_ = imsCall.Hangup(hCtx)
					cancel()
				} else if rec.Channel == "cellular" && m.modems != nil {
					if sess := m.modems.FindSession(rec.DeviceID); sess != nil && sess.IsActive() {
						hCtx, cancel := context.WithTimeout(m.baseContext(), 3*time.Second)
						_ = sess.HangupCellular(hCtx)
						cancel()
					}
				}
				m.finishActiveCall(ac, "ended", "超时无人接听")
				continue
			}
			continue
		}

		// 3. Answered active cellular call hangup sweep (recovers if a vendor hangup URC was missed during AT polling)
		if rec.Channel == "cellular" && rec.AnsweredAt != nil && rec.State == "active" {
			activePollDur := min(10*time.Second, ringSilenceDur)
			if activePollDur <= 0 {
				activePollDur = 50 * time.Millisecond
			}
			if lastCLCCAt.IsZero() || now.Sub(lastCLCCAt) >= activePollDur {
				var sess *modem.SlotSession
				if m.modems != nil {
					sess = m.modems.FindSession(rec.DeviceID)
				}
				if m.cellularCallCheckHook == nil && m.cellularCallsCLCCHook == nil && (sess == nil || !sess.IsActive()) {
					m.finishActiveCall(ac, "ended", "终端已离线")
					continue
				}
				cCtx, cancel := context.WithTimeout(m.baseContext(), 2500*time.Millisecond)
				clccList, supported := m.queryCellularCallsCLCC(cCtx, rec.DeviceID, sess)
				cancel()
				checkNow := time.Now()
				ac.mu.Lock()
				ac.lastCLCCCheckAt = checkNow
				ac.mu.Unlock()
				if supported && len(clccList) == 0 {
					m.finishActiveCall(ac, "ended", "通话已结束")
					continue
				}
			}
		}
	}

	// 3. Reconcile any orphaned non-terminal call records in Store that have no activeCall entry
	if m.store != nil {
		orphanGrace := 5 * time.Second
		if m.cellularRingSilenceDur > 0 && m.cellularRingSilenceDur < orphanGrace {
			orphanGrace = m.cellularRingSilenceDur
		}
		for _, item := range m.store.CallRecords("") {
			if !isNonTerminalCallState(item.State) {
				continue
			}
			if _, ok := liveIDs[item.ID]; ok {
				continue
			}
			if !item.StartedAt.IsZero() && now.Sub(item.StartedAt) < orphanGrace {
				continue
			}
			m.mu.RLock()
			_, liveNow := m.activeCalls[item.ID]
			m.mu.RUnlock()
			if liveNow {
				continue
			}
			cause := "通话已结束"
			if item.Direction == "incoming" && item.AnsweredAt == nil && item.State != "active" {
				cause = "超时未接听"
			}
			m.reconcileOrphanStoreCall(item.ID, cause)
		}
	}
}

func (m *Manager) finishActiveCall(ac *activeCall, finalState, cause string) model.CallRecord {
	ac.persistMu.Lock()
	now := time.Now()
	ac.mu.Lock()
	if ac.finished {
		saved := ac.record
		ac.mu.Unlock()
		ac.persistMu.Unlock()
		m.mu.Lock()
		if cur, ok := m.activeCalls[saved.ID]; ok && cur == ac {
			delete(m.activeCalls, saved.ID)
		}
		m.mu.Unlock()
		return saved
	}
	ac.finished = true
	id := ac.record.ID
	if id == "" {
		id = ac.callID
	}
	if ac.record.EndedAt == nil {
		ac.record.EndedAt = &now
	}
	if ac.record.AnsweredAt != nil {
		ac.record.DurationSec = max(0, int(now.Sub(*ac.record.AnsweredAt).Seconds()))
	} else if ac.record.Direction == "incoming" && (finalState == "ended" || finalState == "failed" || finalState == "missed") {
		finalState = "missed"
	}
	ac.record.State = finalState
	if strings.TrimSpace(cause) != "" && ac.record.Cause == "" {
		ac.record.Cause = strings.TrimSpace(cause)
	}
	ac.record.TranslateEnabled = false
	toSave := ac.record
	audio := ac.audio
	tr := ac.translator
	ac.translator = nil
	dialCancel := ac.dialCancel
	ac.dialCancel = nil
	ac.mu.Unlock()

	saved := m.store.SaveCallRecord(toSave)

	ac.mu.Lock()
	ac.record = saved
	ac.mu.Unlock()
	ac.persistMu.Unlock()

	m.mu.Lock()
	if cur, ok := m.activeCalls[id]; ok && cur == ac {
		delete(m.activeCalls, id)
	}
	m.mu.Unlock()

	if tr != nil {
		tr.Stop(true)
	}
	if audio != nil {
		audio.Stop()
	}
	if dialCancel != nil {
		dialCancel()
	}
	return saved
}

func (m *Manager) logDevice(terminalDeviceID, level, msg string) {
	if terminalDeviceID == "" {
		return
	}
	_ = m.store.StoreTerminalLogs(model.TerminalLogRequest{
		DeviceID: terminalDeviceID,
		Logs:     []model.LogInput{{Level: level, Message: msg}},
	})
}

func buildIMSClientConfig(cfg model.VoWiFiConfig, imei string) (*ims.Config, error) {
	return buildIMSClientConfigWithFallback(cfg, imei, false)
}

func buildIMSClientConfigWithFallback(cfg model.VoWiFiConfig, imei string, includeFallbackIPSec bool) (*ims.Config, error) {
	underlay, err := newVoWiFiUnderlay(cfg.ProxyURL)
	if err != nil {
		return nil, err
	}
	tunCfg := swutunnel.Config{
		// Fail fast (~15s per candidate ePDG IP) instead of exceeding the 2-minute client Connect deadline
		// on the very first unreachable IP, allowing multi-IP failover and clear ErrIKESAInitNoResponse reporting.
		IKERetransmitDelays: []time.Duration{
			1 * time.Second,
			2 * time.Second,
			4 * time.Second,
			8 * time.Second,
		},
	}
	if cfg.IKEPort == 500 || cfg.IKEPort == 4500 {
		tunCfg.InitialPort = cfg.IKEPort
	}
	if cfg.SIPPort > 0 {
		tunCfg.SIPPort = cfg.SIPPort
	}
	transport := strings.ToLower(strings.TrimSpace(cfg.Transport))
	if transport != "udp" && transport != "tcp" {
		transport = ""
	}
	svcCfg := ims.ServiceConfig{
		Transport:          transport,
		HomeDomain:         strings.TrimSpace(cfg.HomeDomain),
		PrivateIdentity:    strings.TrimSpace(cfg.PrivateIdentity),
		PublicIdentity:     strings.TrimSpace(cfg.PublicIdentity),
		UserAgent:          strings.TrimSpace(cfg.UserAgent),
		GeolocationCountry: strings.ToUpper(strings.TrimSpace(cfg.GeolocationCountry)),
		SIPServerPort:      cfg.SIPPort,
		Voice: imsvoice.Config{
			Codecs:          PureGoVoiceCodecs(),
			RingingTimeout:  defaultIMSRingingTimeout,
			RingbackTimeout: defaultIMSRingbackTimeout,
		},
	}
	// Leave IPsec algorithm slices empty by default so matching DefaultCarrierProfiles() entries
	// apply their exact per-carrier integrity/encryption/mode capabilities without being shadowed.
	// Only populate explicit 3GPP TS 33.203 baseline algorithms when an unlisted PLMN requires fallback.
	if includeFallbackIPSec {
		svcCfg.IPSecIntegrityAlgorithms = append([]string(nil), defaultIMSIPSecIntegrityAlgorithms...)
		svcCfg.IPSecEncryptionAlgorithms = append([]string(nil), defaultIMSIPSecEncryptionAlgorithms...)
		svcCfg.IPSecModes = append([]string(nil), defaultIMSIPSecModes...)
		if svcCfg.UserAgent == "" {
			svcCfg.UserAgent = "Samsung_SM-S911U1*Android 14*UP1A.231005.007"
		}
	}
	return &ims.Config{
		Carriers: DefaultCarrierProfiles(),
		Terminal: ims.TerminalInfo{
			ID:              imei,
			Vendor:          "Samsung",
			Model:           "SM-S911U1",
			SoftwareVersion: "14",
			Build:           "UP1A.231005.007",
			Type:            "Smartphone",
			HardwareSKU:     "SM-S911U1",
		},
		Access: ims.VoWiFi(ims.VoWiFiConfig{
			EPDG:     strings.TrimSpace(cfg.EPDG),
			Tunnel:   tunCfg,
			Underlay: underlay,
		}),
		IMS: svcCfg,
	}, nil
}

func isMissingCarrierProfileIPSecError(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "carrier profile not found; explicit IPsec integrity algorithms are required")
}

func resolveDeviceIMEI(candidates ...string) string {
	for _, c := range candidates {
		digits := onlyDigits(c)
		if len(digits) >= 14 && len(digits) <= 16 {
			return digits
		}
	}
	// Deterministic Luhn-valid 15-digit fallback based on Samsung S23 TAC 35391811
	seed := "smshub"
	if len(candidates) > 0 && candidates[len(candidates)-1] != "" {
		seed = candidates[len(candidates)-1]
	}
	sum := sha1.Sum([]byte(seed))
	base := "35391811"
	for i := 0; len(base) < 14; i++ {
		base += fmt.Sprintf("%d", sum[i%len(sum)]%10)
	}
	base = base[:14]
	return base + luhnCheckDigit(base)
}

func luhnCheckDigit(digits14 string) string {
	total := 0
	for i := 0; i < len(digits14); i++ {
		d := int(digits14[i] - '0')
		if i%2 == 1 {
			d *= 2
			if d > 9 {
				d -= 9
			}
		}
		total += d
	}
	check := (10 - (total % 10)) % 10
	return fmt.Sprintf("%d", check)
}

func onlyDigits(raw string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(raw) {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func isNorthAmericaThreeDigitMCC(mcc string) bool {
	return mcc == "310" || mcc == "311" || mcc == "312" || mcc == "313" || mcc == "302" || mcc == "334"
}

func mccMncFromIMSI(imsi string) string {
	d := onlyDigits(imsi)
	if len(d) < 5 {
		return ""
	}
	mcc := d[:3]
	if isNorthAmericaThreeDigitMCC(mcc) {
		if len(d) >= 6 {
			return mcc + "-" + d[3:6]
		}
	}
	return mcc + "-" + d[3:5]
}

func defaultEPDGDisplay(imsiCandidates ...string) string {
	for _, imsi := range imsiCandidates {
		d := onlyDigits(imsi)
		if len(d) >= 5 {
			mcc := d[:3]
			rawMNC := d[3:5]
			paddedMNC := "0" + rawMNC
			if isNorthAmericaThreeDigitMCC(mcc) && len(d) >= 6 {
				rawMNC = d[3:6]
				paddedMNC = rawMNC
			}
			if epdg := builtinCarrierEPDG(mcc, rawMNC); epdg != "" {
				return epdg
			}
			return fmt.Sprintf("epdg.epc.mnc%s.mcc%s.pub.3gppnetwork.org", paddedMNC, mcc)
		}
	}
	return ""
}

func translateStage(stage string) string {
	switch stage {
	case "sim_setup":
		return "正在通过串口读取 USIM/ISIM 鉴权文件..."
	case "wfc_entitlement", "wfc_setup":
		return "正在检查运营商 TS.43 Wi-Fi Calling 授权..."
	case "epdg_resolve":
		return "正在解析运营商 ePDG 网关 DNS..."
	case "epdg_ike_init":
		return "正在协商 IKEv2 / EAP-AKA 安全隧道..."
	case "ims_pdn":
		return "正在建立 IMS PDN 虚拟网卡隧道..."
	case "ims_transport", "pcscf_connect":
		return "正在连接运营商 P-CSCF SIP 服务器..."
	case "ims_registration_slot", "ims_register_challenge":
		return "正在向 P-CSCF 发起 SIP REGISTER 握手..."
	case "ims_aka":
		return "正在执行 SIM 卡 IMS AKA 鉴权响应..."
	case "ims_ipsec":
		return "正在建立 SIP IPsec 安全关联 (SA)..."
	case "ims_register_final", "ims_starting":
		return "正在完成 IMS 注册确认..."
	case "retry_wait":
		return "等待退避重试连接..."
	default:
		return ""
	}
}

func translateVoWiFiError(err error, mccMnc string) string {
	if err == nil {
		return ""
	}
	raw := err.Error()
	lower := strings.ToLower(raw)
	switch {
	case errors.Is(err, wfcsetup.ErrUserActionRequired):
		return "运营商要求先登记紧急联络地址 (E911 Websheet) 后才能激活 Wi-Fi Calling"
	case strings.Contains(raw, "SOCKS5") || strings.Contains(raw, "HTTP 代理不支持"):
		return raw
	case strings.Contains(lower, "no such host") || strings.Contains(lower, "lookup epdg") || strings.Contains(lower, "no valid epdg"):
		return fmt.Sprintf("无法解析运营商 ePDG 域名（部分海外运营商仅对本国 IP 返回 DNS，请配置归属国 SOCKS5 代理或手动填写 ePDG IP）：%s", raw)
	case strings.Contains(raw, "198.18.") || strings.Contains(raw, "198.19."):
		return fmt.Sprintf("检测到代理 Fake-IP (198.18.0.0/15) 劫持了 ePDG 域名且未转发 IKEv2 UDP 500/4500 流量；建议在下方填写支持 UDP 的归属国 socks5:// 代理：%s", raw)
	case errors.Is(err, swutunnel.ErrIKESAInitNoResponse) ||
		strings.Contains(lower, "ike_sa_init") ||
		(strings.Contains(lower, "connecting swu") && strings.Contains(lower, "context deadline exceeded")):
		targets := summarizeSWUTargets(raw)
		if strings.HasPrefix(mccMnc, "234-") {
			return fmt.Sprintf("英国运营商 (%s, 如 giffgaff / O2 UK) 限制仅允许【英国 (GB) 原生 IP】且开启【UDP 500/4500 转发】的网络接入 Wi-Fi Calling（已自动绕过 Fake-IP 轮询 %s 均被静默丢包）。请将代理切换至支持 UDP 的英国节点，或在下方填入英国出口的 socks5:// 代理。", mccMnc, firstNonEmpty(targets, raw))
		}
		return fmt.Sprintf("运营商 ePDG 网关 (%s) IKEv2 UDP 500/4500 握手无响应。常见原因：① 运营商封锁了境外 IP（需切换至卡归属国出口节点）；② 当前网络或代理未开启 UDP 500/4500 转发（可在下方配置支持 UDP 的 socks5:// 代理，或切换至 UDP 4500 NAT-T 端口重试）。", firstNonEmpty(targets, raw))
	case strings.Contains(lower, "authentication_failed") || strings.Contains(lower, "eap failure"):
		return fmt.Sprintf("运营商拒绝 SIM 卡 VoWiFi 鉴权（请确认该号码已在运营商侧开通 Wi-Fi Calling，或尝试在高级参数中切换手机认证 IMEI）：%s", raw)
	case strings.Contains(lower, "reg09") ||
		(strings.Contains(lower, "registering ims") && strings.Contains(raw, "403") &&
			(strings.HasPrefix(mccMnc, "310-") || strings.HasPrefix(mccMnc, "311-") || strings.HasPrefix(mccMnc, "312-"))):
		return fmt.Sprintf("美国运营商 (%s, 如 Tello / T-Mobile) P-CSCF 拒绝 IMS 注册 (SIP 403)：请先登录运营商官网后台（如 Tello -> My Settings -> Wi-Fi Calling）保存有效的美国紧急联络地址 (E911 Address) 后再重试：%s", firstNonEmpty(mccMnc, "US"), raw)
	case strings.Contains(lower, "bad header field: security-client") || strings.Contains(lower, "no compatible ipsec-3gpp security mechanism"):
		return fmt.Sprintf("运营商 P-CSCF SIP 安全协商失败（Security-Client / Security-Server IPsec 参数不匹配）：%s", raw)
	default:
		return raw
	}
}

func summarizeSWUTargets(raw string) string {
	lines := strings.Split(raw, "\n")
	var addrs []string
	seen := make(map[string]struct{})
	for _, ln := range lines {
		idx := strings.Index(ln, "via ")
		if idx < 0 {
			continue
		}
		rest := ln[idx+4:]
		if colon := strings.Index(rest, ": connecting "); colon > 0 {
			addr := strings.TrimSpace(rest[:colon])
			if addr != "" {
				if _, dup := seen[addr]; !dup {
					seen[addr] = struct{}{}
					addrs = append(addrs, addr)
				}
			}
		}
	}
	if len(addrs) == 0 {
		return ""
	}
	return strings.Join(addrs, " / ")
}

func translateCallError(err error) string {
	if err == nil {
		return ""
	}
	raw := err.Error()
	switch {
	case strings.Contains(raw, "486"):
		return "对方忙线或拒接 (SIP 486)"
	case strings.Contains(raw, "480"):
		return "对方暂时无法接通 (SIP 480)"
	case strings.Contains(raw, "404"):
		return "空号或号码格式有误 (SIP 404)"
	case strings.Contains(raw, "403"):
		return "运营商拒绝呼出（余额不足或未开通语音权限，SIP 403）"
	case strings.Contains(raw, "487"):
		return "呼叫已取消"
	default:
		return raw
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func maskMiddle(s string) string {
	if len(s) <= 8 {
		return s
	}
	return s[:4] + "****" + s[len(s)-4:]
}

func init() {
	// Ensure DefaultCarrierProfiles is pre-validated on package load.
	_ = DefaultCarrierProfiles()
}
