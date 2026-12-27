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
	"syscall"
	"time"

	ims "github.com/damonto/ims-go"
	imssip "github.com/damonto/ims-go/ims/sip"
	imssms "github.com/damonto/ims-go/ims/sms"
	imsvoice "github.com/damonto/ims-go/ims/voice"
	swutunnel "github.com/damonto/ims-go/swu/tunnel"
	"github.com/damonto/ims-go/wfcsetup"
	usim "github.com/damonto/wwan-go/sim"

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

type deviceRunner struct {
	mu          sync.Mutex
	connectMu   sync.Mutex
	deviceRecID string
	terminalID  string
	authICCID   string
	cfg         model.VoWiFiConfig
	state       model.VoWiFiStateSnapshot
	client      *ims.Client
	simTx       *modem.SIMAPDUTransmitter
	ussdSession *ims.USSDSession
	cancelFn    context.CancelFunc
	running     bool
	failCount   int
	nextRetryAt time.Time
}

type activeCall struct {
	mu              sync.Mutex
	record          model.CallRecord
	terminalID      string
	imsCall         *imsvoice.Call
	imsCallID       string
	dialCancel      context.CancelFunc
	audio           *CallAudioBridge
	translator      *callTranslatorSession
	liveSegments    map[string]model.CallTranscriptSegment
	translateOptOut bool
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

// Manager coordinates per-device VoWiFi (IMS over IKEv2/IPSec), Dual-Channel Voice Calls,
// browser PCM16 audio bridges, IMS SMS fallback, and interactive USSD sessions.
type Manager struct {
	store  StoreBackend
	modems ModemProvider
	root   context.Context

	mu             sync.RWMutex
	runners        map[string]*deviceRunner // keyed by Device.ID ("dev-100")
	activeCalls    map[string]*activeCall   // keyed by CallRecord.ID ("call-101")
	onStateChanged func(model.VoWiFiStateSnapshot)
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
	log.Printf("vowifi engine initialized (pure-Go IKEv2/IPSec + SIP/RTP AMR-WB/AMR/PCMU)")
	m := &Manager{
		store:       store,
		modems:      modems,
		root:        context.Background(),
		runners:     make(map[string]*deviceRunner),
		activeCalls: make(map[string]*activeCall),
	}
	if modems != nil {
		modems.SetCellularCallHandler(m.handleCellularCallEvent)
		modems.SetIMSSMSSender(m.sendSMSViaIMS)
		modems.SetProfileSwitchedHandler(m.handleProfileSwitched)
	}
	return m
}

func (m *Manager) Start(ctx context.Context) {
	m.root = ctx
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

func (m *Manager) reconcileEnabledConfigs() {
	now := time.Now()

	// Tear down any active host-network IPSec/SIP tunnel whose underlying physical modem/SIM went offline,
	// was ejected, or switched to a different ICCID.
	m.mu.RLock()
	activeRunners := make([]*deviceRunner, 0, len(m.runners))
	for _, r := range m.runners {
		activeRunners = append(activeRunners, r)
	}
	m.mu.RUnlock()
	for _, r := range activeRunners {
		r.mu.Lock()
		isLive := r.running || r.state.Active || r.client != nil
		devRecID := r.deviceRecID
		authICCID := normalizeVoWiFiICCID(r.authICCID)
		r.mu.Unlock()
		if !isLive {
			continue
		}
		dev, ok := m.store.FindDevice(devRecID)
		if !ok || dev.Status != "online" {
			m.stopRunner(r, "offline", "")
			continue
		}
		curICCID := normalizeVoWiFiICCID(dev.ICCID)
		if curICCID == "" {
			m.stopRunner(r, "idle", "当前插槽无已启用的 SIM / eSIM")
			continue
		}
		if authICCID != "" && curICCID != authICCID {
			m.stopRunner(r, "idle", "SIM / eSIM ICCID 已变更，旧隧道已释放")
			continue
		}
	}

	for _, cfg := range m.store.VoWiFiConfigs() {
		if !cfg.Enabled {
			continue
		}
		dev, ok := m.store.FindDevice(cfg.DeviceID)
		if !ok || dev.Status != "online" || normalizeVoWiFiICCID(dev.ICCID) == "" {
			continue
		}
		if m.store.HasActiveKeepaliveRun(dev.ID) {
			continue
		}
		if m.modems == nil {
			continue
		}
		sess := m.modems.FindSession(dev.ID)
		if sess == nil || !sess.IsActive() || sess.IsAPDUExclusive() {
			continue
		}
		r := m.ensureRunner(dev, cfg)
		r.mu.Lock()
		alreadyRunning := r.running
		status := r.state.Status
		retryReady := r.nextRetryAt.IsZero() || !now.Before(r.nextRetryAt)
		r.mu.Unlock()
		if !alreadyRunning && status != "action_required" && retryReady {
			go func(devID string) {
				_, _ = m.connectInternal(m.root, devID, false)
			}(dev.ID)
		}
	}
}

func (m *Manager) stopAll() {
	m.mu.RLock()
	runners := make([]*deviceRunner, 0, len(m.runners))
	for _, r := range m.runners {
		runners = append(runners, r)
	}
	calls := make([]*activeCall, 0, len(m.activeCalls))
	for _, ac := range m.activeCalls {
		calls = append(calls, ac)
	}
	m.mu.RUnlock()

	for _, ac := range calls {
		if ac.audio != nil {
			ac.audio.Stop()
		}
	}
	for _, r := range runners {
		m.stopRunner(r, "closed", "")
	}
}

func (m *Manager) ensureRunner(dev model.Device, cfg model.VoWiFiConfig) *deviceRunner {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, exists := m.runners[dev.ID]
	if !exists {
		r = &deviceRunner{
			deviceRecID: dev.ID,
			terminalID:  dev.DeviceID,
			cfg:         cfg,
			state: model.VoWiFiStateSnapshot{
				DeviceID:   dev.ID,
				DeviceName: dev.Name,
				Enabled:    cfg.Enabled,
				Status:     "idle",
				ICCID:      dev.ICCID,
				IMSI:       dev.IMSI,
				MCCMNC:     mccMncFromIMSI(dev.IMSI),
				IMEI:       firstNonEmpty(cfg.IMEI, dev.IMEI),
				EPDG:       cfg.EPDG,
				UpdatedAt:  time.Now(),
			},
		}
		m.runners[dev.ID] = r
		return r
	}
	r.mu.Lock()
	r.terminalID = dev.DeviceID
	r.cfg = cfg
	r.state.DeviceName = dev.Name
	r.state.Enabled = cfg.Enabled
	if dev.ICCID != "" {
		r.state.ICCID = dev.ICCID
	}
	if dev.IMSI != "" {
		r.state.IMSI = dev.IMSI
		r.state.MCCMNC = mccMncFromIMSI(dev.IMSI)
	}
	if imei := firstNonEmpty(cfg.IMEI, dev.IMEI); imei != "" {
		r.state.IMEI = imei
	}
	if cfg.EPDG != "" {
		r.state.EPDG = cfg.EPDG
	}
	r.mu.Unlock()
	return r
}

func (m *Manager) States() []model.VoWiFiStateSnapshot {
	devices := m.store.Devices()
	out := make([]model.VoWiFiStateSnapshot, 0, len(devices))
	for _, dev := range devices {
		cfg, _ := m.store.FindVoWiFiConfig(dev.ID)
		r := m.ensureRunner(dev, cfg)
		r.mu.Lock()
		snap := r.state
		if dev.Status != "online" && !snap.Active {
			snap.Status = "offline"
		}
		r.mu.Unlock()
		out = append(out, snap)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Active != out[j].Active {
			return out[i].Active
		}
		return out[i].DeviceID < out[j].DeviceID
	})
	return out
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
	r := m.ensureRunner(dev, saved)
	if !saved.Enabled {
		snap := m.stopRunner(r, "idle", "")
		return saved, snap, nil
	}
	if dev.Status == "online" {
		snap, connErr := m.Connect(ctx, dev.ID)
		return saved, snap, connErr
	}
	r.mu.Lock()
	snap := r.state
	r.mu.Unlock()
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

func (m *Manager) Connect(ctx context.Context, deviceID string) (model.VoWiFiStateSnapshot, error) {
	return m.connectInternal(ctx, deviceID, true)
}

func (m *Manager) connectInternal(_ context.Context, deviceID string, resetBackoff bool) (model.VoWiFiStateSnapshot, error) {
	dev, ok := m.store.FindDevice(deviceID)
	if !ok {
		return model.VoWiFiStateSnapshot{}, errors.New("未找到目标终端")
	}
	if m.modems == nil {
		return model.VoWiFiStateSnapshot{}, errors.New("串口桥接管理器未启用")
	}
	session := m.modems.FindSession(dev.ID)
	if session == nil || !session.IsActive() {
		return model.VoWiFiStateSnapshot{}, errors.New("目标模组插槽当前离线，无法访问 SIM 卡进行 EAP-AKA 鉴权")
	}
	if session.IsAPDUExclusive() {
		return model.VoWiFiStateSnapshot{}, errors.New("该插槽正在下载 eSIM Profile，请等待完成后再连接 VoWiFi")
	}

	cfg, hasCfg := m.store.FindVoWiFiConfig(dev.ID)
	if !hasCfg {
		cfg = model.VoWiFiConfig{DeviceID: dev.ID, Enabled: true, AutoSMSOverIMS: true}
		cfg, _ = m.store.UpsertVoWiFiConfig(cfg)
	} else if !cfg.Enabled {
		cfg.Enabled = true
		cfg, _ = m.store.UpsertVoWiFiConfig(cfg)
	}

	r := m.ensureRunner(dev, cfg)
	if !resetBackoff {
		if !r.connectMu.TryLock() {
			r.mu.Lock()
			snap := r.state
			r.mu.Unlock()
			return snap, nil
		}
		defer r.connectMu.Unlock()
	} else {
		r.connectMu.Lock()
		defer r.connectMu.Unlock()
		r.mu.Lock()
		r.failCount = 0
		r.nextRetryAt = time.Time{}
		r.mu.Unlock()
	}

	// Stop any stale client and SIM logical channel first
	m.stopRunner(r, "connecting", "")

	simICCID := firstNonEmpty(session.ICCID(), dev.ICCID)
	if normalizeVoWiFiICCID(simICCID) == "" {
		return model.VoWiFiStateSnapshot{}, errors.New("当前插槽未检测到已启用的 SIM / eSIM Profile，无法连接 Wi-Fi Calling")
	}

	imei := resolveDeviceIMEI(cfg.IMEI, session.IMEI(), dev.IMEI, dev.DeviceID)
	simTx := session.NewSIMAPDUTransmitter()
	simReader, err := usim.NewReader(simTx)
	if err != nil {
		_ = simTx.Close()
		m.recordRunnerFailure(r)
		snap := m.updateRunnerError(r, "failed", err)
		return snap, err
	}

	imsCfg, err := buildIMSClientConfig(cfg, imei)
	if err != nil {
		_ = simTx.Close()
		m.recordRunnerFailure(r)
		snap := m.updateRunnerError(r, "failed", err)
		return snap, err
	}
	client, err := ims.New(simReader, imsCfg)
	if err != nil {
		_ = simTx.Close()
		m.recordRunnerFailure(r)
		snap := m.updateRunnerError(r, "failed", err)
		return snap, err
	}

	runCtx, cancel := context.WithCancel(m.root)
	r.mu.Lock()
	r.client = client
	r.simTx = simTx
	r.cancelFn = cancel
	r.running = true
	r.authICCID = simICCID
	r.state.ICCID = simICCID
	r.state.Enabled = true
	r.state.Status = "connecting"
	r.state.IMEI = imei
	r.state.EPDG = firstNonEmpty(cfg.EPDG, defaultEPDGDisplay(session.IMSI(), dev.IMSI))
	r.state.ActionURL = ""
	r.state.ActionPostData = ""
	if resetBackoff {
		r.state.LastError = ""
	}
	r.state.UpdatedAt = time.Now()
	snap := r.state
	r.mu.Unlock()

	m.store.UpdateDeviceVoWiFiRuntime(dev.ID, "connecting", "正在建立 ePDG IPSec 隧道...")
	m.logDevice(dev.DeviceID, "info", fmt.Sprintf("启动 Wi-Fi Calling 连接 (IMEI=%s, ePDG=%s)", maskMiddle(imei), firstNonEmpty(cfg.EPDG, "3GPP 自动解析")))

	go m.runDeviceClient(runCtx, r, dev, client, simTx)
	return snap, nil
}

func (m *Manager) recordRunnerFailure(r *deviceRunner) {
	r.mu.Lock()
	r.failCount++
	r.nextRetryAt = time.Now().Add(computeRetryBackoff(r.failCount))
	r.mu.Unlock()
}

func (m *Manager) Disconnect(_ context.Context, deviceID string) (model.VoWiFiStateSnapshot, error) {
	dev, ok := m.store.FindDevice(deviceID)
	if !ok {
		return model.VoWiFiStateSnapshot{}, errors.New("未找到目标终端")
	}
	cfg, hasCfg := m.store.FindVoWiFiConfig(dev.ID)
	if hasCfg && cfg.Enabled {
		cfg.Enabled = false
		cfg, _ = m.store.UpsertVoWiFiConfig(cfg)
	}
	r := m.ensureRunner(dev, cfg)
	snap := m.stopRunner(r, "idle", "")
	m.logDevice(dev.DeviceID, "info", "已断开 Wi-Fi Calling 隧道")
	return snap, nil
}

func (m *Manager) stopRunner(r *deviceRunner, status, errMsg string) model.VoWiFiStateSnapshot {
	r.mu.Lock()
	client := r.client
	simTx := r.simTx
	cancel := r.cancelFn
	ussdSess := r.ussdSession
	r.client = nil
	r.simTx = nil
	r.cancelFn = nil
	r.ussdSession = nil
	r.authICCID = ""
	r.running = false
	if status == "idle" || status == "closed" {
		r.failCount = 0
		r.nextRetryAt = time.Time{}
	}
	r.state.Status = status
	r.state.Active = false
	r.state.InnerIP = ""
	r.state.PCSCFIP = ""
	if errMsg != "" {
		r.state.LastError = errMsg
	}
	r.state.UpdatedAt = time.Now()
	snap := r.state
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
	if simTx != nil {
		_ = simTx.Close()
	}
	m.store.UpdateDeviceVoWiFiRuntime(devRecID, status, errMsg)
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
	effectiveStatus := r.state.Status
	if actionURL != "" {
		r.state.ActionURL = actionURL
		r.state.ActionPostData = actionPost
	}
	if msg != "" {
		r.state.LastError = msg
	}
	r.state.UpdatedAt = time.Now()
	snap := r.state
	devRecID := r.deviceRecID
	r.mu.Unlock()

	m.store.UpdateDeviceVoWiFiRuntime(devRecID, effectiveStatus, msg)
	m.emitState(snap)
	return snap
}

func (m *Manager) runDeviceClient(ctx context.Context, r *deviceRunner, dev model.Device, client *ims.Client, simTx *modem.SIMAPDUTransmitter) {
	ev := client.Events()
	smsEv := client.SMS().Events()
	voiceEv := client.Voice().Events()
	ussdEv := client.USSD().Events()
	defer func() {
		ev.Close()
		smsEv.Close()
		voiceEv.Close()
		ussdEv.Close()
		if simTx != nil {
			_ = simTx.Close()
		}
	}()

	doneWatch := make(chan struct{})
	defer close(doneWatch)

	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-doneWatch:
				return
			case st, ok := <-ev.State:
				if !ok {
					return
				}
				m.applyClientState(r, dev, client, st)
			case err, ok := <-ev.Errors:
				if !ok {
					return
				}
				if err != nil {
					r.mu.Lock()
					mccMnc := r.state.MCCMNC
					r.mu.Unlock()
					m.updateRunnerError(r, "", err)
					m.logDevice(dev.DeviceID, "warn", "Wi-Fi Calling 事件异常: "+translateVoWiFiError(err, mccMnc))
				}
			case <-ev.RegistrationChanged:
				m.refreshTunnelInfo(r, dev, client)
			case <-ev.ConnectionProgressChanged:
				m.refreshProgressInfo(r, dev, client)
			case inSMS, ok := <-smsEv.Incoming:
				if !ok {
					return
				}
				m.handleIncomingIMSSMS(r, dev, inSMS)
			case inCall, ok := <-voiceEv.Incoming:
				if !ok {
					return
				}
				m.handleIncomingIMSCall(dev, inCall)
			case callEv, ok := <-voiceEv.Events:
				if !ok {
					return
				}
				m.handleIMSCallEvent(dev, callEv)
			case inUSSD, ok := <-ussdEv.Incoming:
				if !ok {
					return
				}
				m.logDevice(dev.DeviceID, "info", "收到运营商推送 USSD: "+strings.TrimSpace(inUSSD.Message.Text))
			}
		}
	}()

	err := client.Connect(ctx)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return
		}
		snap := m.updateRunnerError(r, "failed", err)
		r.mu.Lock()
		if r.client == client {
			r.running = false
			r.failCount++
			r.nextRetryAt = time.Now().Add(computeRetryBackoff(r.failCount))
		}
		r.mu.Unlock()
		m.logDevice(dev.DeviceID, "warn", "Wi-Fi Calling 连接失败: "+snap.LastError)
		_ = client.Close()
		return
	}

	r.mu.Lock()
	if r.client == client {
		r.failCount = 0
		r.nextRetryAt = time.Time{}
	}
	r.mu.Unlock()
	m.refreshTunnelInfo(r, dev, client)
	m.logDevice(dev.DeviceID, "info", "Wi-Fi Calling (IMS) 注册成功，语音通话 / 短信 / USSD 已就绪")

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
	wasRegistered := r.state.Active
	r.state.Status = statusStr
	r.state.Active = st.Active && st.Status == ims.StatusRegistered
	if innerIP != "" {
		r.state.InnerIP = innerIP
	}
	if pcscfIP != "" {
		r.state.PCSCFIP = pcscfIP
	}
	if st.Status == ims.StatusRegistered {
		r.state.LastError = ""
		r.failCount = 0
		r.nextRetryAt = time.Time{}
	} else if errMsg != "" {
		r.state.LastError = errMsg
	}
	// If an already-established tunnel dies later (DPD timeout / NAT rebind / SIP failure),
	// mark running=false and schedule backoff reconnect instead of parking forever on <-ctx.Done().
	if wasRegistered && (st.Status == ims.StatusFailed || st.Status == ims.StatusClosed) {
		r.running = false
		r.failCount++
		r.nextRetryAt = time.Now().Add(computeRetryBackoff(r.failCount))
		deadCancel = r.cancelFn
	}
	r.state.UpdatedAt = time.Now()
	summary := errMsg
	if r.state.Active {
		summary = fmt.Sprintf("IMS 已注册 (%s)", firstNonEmpty(innerIP, "IPSec"))
	}
	snap := r.state
	r.mu.Unlock()

	if deadCancel != nil {
		deadCancel()
		_ = client.Close()
	}
	m.store.UpdateDeviceVoWiFiRuntime(dev.ID, statusStr, summary)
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
	status := r.state.Status
	snap := r.state
	r.mu.Unlock()
	m.store.UpdateDeviceVoWiFiRuntime(dev.ID, status, stageLabel)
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
	var authICCID string
	if r != nil {
		r.mu.Lock()
		authICCID = r.authICCID
		r.mu.Unlock()
	}
	curICCID := firstNonEmpty(authICCID, dev.ICCID)
	if curICCID == "" {
		if latestDev, ok := m.store.FindDevice(dev.ID); ok && latestDev.ICCID != "" {
			curICCID = latestDev.ICCID
		}
	}
	_, _, err := m.store.StoreTerminalSMS(model.TerminalSMSRequest{
		DeviceID:          dev.DeviceID,
		TerminalMessageID: msgID,
		ICCID:             curICCID,
		Sender:            sender,
		Recipient:         msg.To,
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
	dev, ok := m.store.FindDevice(terminalDeviceID)
	if !ok {
		return "", false, nil
	}
	cfg, _ := m.store.FindVoWiFiConfig(dev.ID)
	if preferIMS && !cfg.AutoSMSOverIMS {
		return "", false, nil
	}
	client := m.registeredClientForDevice(dev.ID)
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
	dev, ok := m.store.FindDevice(terminalDeviceID)
	if !ok {
		return
	}
	cfg, hasCfg := m.store.FindVoWiFiConfig(dev.ID)
	// Always tear down any active VoWiFi tunnel bound to the previous SIM/eSIM synchronously BEFORE returning
	// so subsequent outbound SMS / keepalive runs never transmit over the old profile's IPSec/SIP tunnel.
	m.mu.RLock()
	existingRunner := m.runners[dev.ID]
	m.mu.RUnlock()
	if existingRunner != nil {
		m.stopRunner(existingRunner, "idle", "")
	}
	if !hasCfg || !cfg.Enabled || normalizeVoWiFiICCID(newICCID) == "" {
		return
	}
	if m.store.HasActiveKeepaliveRun(dev.ID) {
		m.logDevice(dev.DeviceID, "info", fmt.Sprintf("保活任务临时切卡至 %s，暂停自动重连 Wi-Fi Calling 待保活完成后恢复", newICCID))
		return
	}
	m.logDevice(dev.DeviceID, "info", fmt.Sprintf("检测到 SIM/eSIM 切换至 %s，自动重连 Wi-Fi Calling", newICCID))
	go func(devID string) {
		_, _ = m.Connect(m.root, devID)
	}(dev.ID)
}

func (m *Manager) registeredClientForDevice(devRecID string) *ims.Client {
	dev, ok := m.store.FindDevice(devRecID)
	if !ok || dev.Status != "online" {
		return nil
	}
	curICCID := normalizeVoWiFiICCID(dev.ICCID)
	if curICCID == "" {
		return nil
	}
	m.mu.RLock()
	r := m.runners[devRecID]
	m.mu.RUnlock()
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	authICCID := normalizeVoWiFiICCID(r.authICCID)
	if authICCID == "" || authICCID != curICCID {
		return nil
	}
	if r.client != nil && r.state.Active {
		return r.client
	}
	return nil
}

// Calls returns live in-progress calls merged with persisted call history.
func (m *Manager) Calls(deviceID string) []model.CallRecord {
	records := m.store.CallRecords(deviceID)
	now := time.Now()

	m.mu.RLock()
	liveByID := make(map[string]model.CallRecord, len(m.activeCalls))
	for id, ac := range m.activeCalls {
		ac.mu.Lock()
		rec := ac.record
		if len(ac.liveSegments) > 0 {
			rec.Transcript = mergeLiveTranscriptSegments(rec.Transcript, ac.liveSegments)
		}
		if rec.AnsweredAt != nil && rec.EndedAt == nil {
			rec.DurationSec = int(now.Sub(*rec.AnsweredAt).Seconds())
		}
		ac.mu.Unlock()
		liveByID[id] = rec
	}
	m.mu.RUnlock()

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
	client := m.registeredClientForDevice(dev.ID)
	var session *modem.SlotSession
	if m.modems != nil {
		session = m.modems.FindSession(dev.ID)
	}

	switch channel {
	case "auto":
		if client != nil {
			channel = "vowifi"
		} else {
			if session == nil || !session.IsActive() {
				return model.CallRecord{}, errors.New("目标终端未连接 USB 且未注册 Wi-Fi Calling")
			}
			if session.CurrentDriver().CellularVoiceState(session.ModemModel()) == model.CapabilityUnsupported {
				return model.CallRecord{}, fmt.Errorf("当前 %s 数传模组不支持蜂窝基站语音；请先在右侧连接「Wi-Fi Calling」后再发起语音通话", session.ModemModel())
			}
			channel = "cellular"
		}
	case "vowifi":
		if client == nil {
			return model.CallRecord{}, errors.New("当前终端尚未注册 Wi-Fi Calling (IMS)，请先点击「连接 Wi-Fi Calling」并等待状态变为已注册")
		}
	case "cellular":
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
		Channel:      channel,
		Direction:    "outgoing",
		RemoteNumber: number,
		State:        "dialing",
		StartedAt:    now,
	}
	rec = m.store.SaveCallRecord(rec)

	dialCtx, dialCancel := context.WithCancel(m.root)
	ac := &activeCall{
		record:     rec,
		terminalID: dev.DeviceID,
		dialCancel: dialCancel,
	}
	if channel == "vowifi" {
		ac.audio = NewCallAudioBridge(dynamicCallEndpoint{ac: ac})
		ac.audio.Start(dialCtx)
	}

	m.mu.Lock()
	m.activeCalls[rec.ID] = ac
	m.mu.Unlock()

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
		if err := session.DialCellular(ctx, number); err != nil {
			m.finishActiveCall(ac, "failed", err.Error())
			return model.CallRecord{}, err
		}
		ac.mu.Lock()
		ac.record.State = "ringing"
		rec = m.store.SaveCallRecord(ac.record)
		ac.mu.Unlock()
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
	if ctx.Err() != nil || ac.record.EndedAt != nil {
		ac.mu.Unlock()
		hangCtx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		_ = call.Hangup(hangCtx)
		cancel()
		return
	}
	ac.imsCall = call
	ac.imsCallID = call.ID()
	ac.record.State = "active"
	ac.record.Codec = string(media.Codec)
	if ac.record.AnsweredAt == nil {
		ac.record.AnsweredAt = &now
	}
	saved := m.store.SaveCallRecord(ac.record)
	ac.record = saved
	ac.mu.Unlock()
	m.maybeAutoStartCallTranslation(ac)
}

func (m *Manager) handleIncomingIMSCall(dev model.Device, inc ims.IncomingCall) {
	remote := firstNonEmpty(inc.FromNumber, inc.From, inc.FromURI, "未知来电")
	if existing := m.findActiveCallForDevice(dev.ID); existing != nil {
		// Busy: reject second simultaneous incoming call cleanly
		rejectCtx, cancel := context.WithTimeout(m.root, 4*time.Second)
		_ = inc.Call.Reject(rejectCtx, 486, "Busy Here")
		cancel()
		return
	}

	now := inc.ReceivedAt
	if now.IsZero() {
		now = time.Now()
	}
	rec := model.CallRecord{
		ID:           m.store.NextCallID(),
		DeviceID:     dev.ID,
		DeviceName:   dev.Name,
		Channel:      "vowifi",
		Direction:    "incoming",
		RemoteNumber: remote,
		State:        "ringing",
		StartedAt:    now,
	}
	rec = m.store.SaveCallRecord(rec)

	callCtx, callCancel := context.WithCancel(m.root)
	ac := &activeCall{
		record:     rec,
		terminalID: dev.DeviceID,
		imsCall:    inc.Call,
		imsCallID:  inc.Call.ID(),
		dialCancel: callCancel,
	}
	ac.audio = NewCallAudioBridge(dynamicCallEndpoint{ac: ac})
	ac.audio.Start(callCtx)

	m.mu.Lock()
	m.activeCalls[rec.ID] = ac
	m.mu.Unlock()

	if trCfg := m.store.CallTranslationConfig(); trCfg.AutoStart {
		PrewarmCallTranslation(callCtx, trCfg)
	}

	m.logDevice(dev.DeviceID, "info", fmt.Sprintf("收到 Wi-Fi Calling 来电: %s", remote))
}

func (m *Manager) handleIMSCallEvent(dev model.Device, ev ims.CallEvent) {
	ac := m.matchIMSCall(dev.ID, ev.Call, ev.CallID)
	if ac == nil {
		return
	}

	switch ev.State {
	case imsvoice.CallStateDialing:
		ac.mu.Lock()
		if ev.Call != nil {
			ac.imsCall = ev.Call
		}
		if ev.CallID != "" {
			ac.imsCallID = ev.CallID
		}
		ac.record.State = "dialing"
		ac.record = m.store.SaveCallRecord(ac.record)
		ac.mu.Unlock()

	case imsvoice.CallStateRinging:
		ac.mu.Lock()
		if ev.Call != nil {
			ac.imsCall = ev.Call
		}
		ac.record.State = "ringing"
		ac.record = m.store.SaveCallRecord(ac.record)
		ac.mu.Unlock()

	case imsvoice.CallStateEarlyMedia:
		ac.mu.Lock()
		if ev.Call != nil {
			ac.imsCall = ev.Call
			ac.record.Codec = string(ev.Call.Media().Codec)
		}
		ac.record.State = "early_media"
		ac.record = m.store.SaveCallRecord(ac.record)
		ac.mu.Unlock()
		m.maybeAutoStartCallTranslation(ac)

	case imsvoice.CallStateAnswering:
		ac.mu.Lock()
		ac.record.State = "answering"
		ac.record = m.store.SaveCallRecord(ac.record)
		ac.mu.Unlock()

	case imsvoice.CallStateConfirmed, imsvoice.CallStateActive:
		now := time.Now()
		ac.mu.Lock()
		if ev.Call != nil {
			ac.imsCall = ev.Call
			ac.record.Codec = string(ev.Call.Media().Codec)
		}
		ac.record.State = "active"
		if ac.record.AnsweredAt == nil {
			ac.record.AnsweredAt = &now
		}
		ac.record = m.store.SaveCallRecord(ac.record)
		ac.mu.Unlock()
		m.maybeAutoStartCallTranslation(ac)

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
		if existing != nil {
			existing.mu.Lock()
			if ev.RemoteNumber != "" && (existing.record.RemoteNumber == "" || existing.record.RemoteNumber == "未知来电") {
				existing.record.RemoteNumber = ev.RemoteNumber
				existing.record = m.store.SaveCallRecord(existing.record)
			}
			existing.mu.Unlock()
			return
		}
		now := time.Now()
		rec := model.CallRecord{
			ID:           m.store.NextCallID(),
			DeviceID:     dev.ID,
			DeviceName:   dev.Name,
			Channel:      "cellular",
			Direction:    "incoming",
			RemoteNumber: firstNonEmpty(ev.RemoteNumber, "未知来电"),
			State:        "ringing",
			StartedAt:    now,
		}
		rec = m.store.SaveCallRecord(rec)
		m.mu.Lock()
		m.activeCalls[rec.ID] = &activeCall{record: rec, terminalID: dev.DeviceID}
		m.mu.Unlock()
		m.logDevice(dev.DeviceID, "info", fmt.Sprintf("收到蜂窝来电: %s", rec.RemoteNumber))

	case "active":
		if existing == nil {
			return
		}
		now := time.Now()
		existing.mu.Lock()
		existing.record.State = "active"
		if existing.record.AnsweredAt == nil {
			existing.record.AnsweredAt = &now
		}
		existing.record = m.store.SaveCallRecord(existing.record)
		existing.mu.Unlock()

	case "ended", "failed":
		if existing != nil && existing.record.Channel == "cellular" {
			m.finishActiveCall(existing, ev.State, ev.Cause)
		}
	}
}

func (m *Manager) Answer(ctx context.Context, callID string) (model.CallRecord, error) {
	ac := m.getActiveCall(callID)
	if ac == nil {
		return model.CallRecord{}, errors.New("该通话已结束或不存在")
	}
	ac.mu.Lock()
	channel := ac.record.Channel
	devID := ac.record.DeviceID
	imsCall := ac.imsCall
	ac.mu.Unlock()

	if channel == "vowifi" {
		if imsCall == nil {
			return model.CallRecord{}, errors.New("IMS 来电会话不可用")
		}
		ansCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if err := imsCall.Answer(ansCtx, imsvoice.MediaOffer{}); err != nil {
			return model.CallRecord{}, fmt.Errorf("接听失败: %w", err)
		}
		now := time.Now()
		ac.mu.Lock()
		ac.record.State = "active"
		ac.record.Codec = string(imsCall.Media().Codec)
		if ac.record.AnsweredAt == nil {
			ac.record.AnsweredAt = &now
		}
		rec := m.store.SaveCallRecord(ac.record)
		ac.record = rec
		ac.mu.Unlock()
		m.maybeAutoStartCallTranslation(ac)
		return rec, nil
	}

	if m.modems == nil {
		return model.CallRecord{}, errors.New("串口桥接不可用")
	}
	session := m.modems.FindSession(devID)
	if session == nil {
		return model.CallRecord{}, errors.New("模组已离线")
	}
	if err := session.AnswerCellular(ctx); err != nil {
		return model.CallRecord{}, err
	}
	now := time.Now()
	ac.mu.Lock()
	ac.record.State = "active"
	if ac.record.AnsweredAt == nil {
		ac.record.AnsweredAt = &now
	}
	rec := m.store.SaveCallRecord(ac.record)
	ac.record = rec
	ac.mu.Unlock()
	return rec, nil
}

func (m *Manager) Hangup(ctx context.Context, callID string) (model.CallRecord, error) {
	ac := m.getActiveCall(callID)
	if ac == nil {
		// Already finished; return historical record if present
		for _, item := range m.store.CallRecords("") {
			if item.ID == callID {
				return item, nil
			}
		}
		return model.CallRecord{}, errors.New("通话不存在")
	}

	ac.mu.Lock()
	channel := ac.record.Channel
	devID := ac.record.DeviceID
	imsCall := ac.imsCall
	dialCancel := ac.dialCancel
	ac.mu.Unlock()

	if channel == "vowifi" {
		if imsCall != nil {
			hangCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 6*time.Second)
			_ = imsCall.Hangup(hangCtx)
			cancel()
		}
		if dialCancel != nil {
			dialCancel()
		}
		return m.finishActiveCall(ac, "ended", "主动挂断"), nil
	}

	if m.modems != nil {
		if session := m.modems.FindSession(devID); session != nil {
			_ = session.HangupCellular(ctx)
		}
	}
	return m.finishActiveCall(ac, "ended", "主动挂断"), nil
}

func (m *Manager) SetMute(callID string, muted bool) (model.CallRecord, error) {
	ac := m.getActiveCall(callID)
	if ac == nil {
		return model.CallRecord{}, errors.New("当前无活动通话")
	}
	ac.mu.Lock()
	ac.record.Muted = muted
	if ac.audio != nil {
		ac.audio.SetMuted(muted)
	}
	rec := m.store.SaveCallRecord(ac.record)
	ac.record = rec
	ac.mu.Unlock()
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

	ac.mu.Lock()
	if !enabled {
		ac.translateOptOut = true
		tr := ac.translator
		ac.translator = nil
		var clearedIDs []string
		for segID := range ac.liveSegments {
			clearedIDs = append(clearedIDs, segID)
		}
		ac.liveSegments = nil
		ac.record.TranslateEnabled = false
		ac.record.TranslateError = ""
		rec := m.store.SaveCallRecord(ac.record)
		ac.record = rec
		ac.mu.Unlock()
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
			ac.mu.Lock()
			if ac.record.TranslateEnabled && ac.record.EndedAt == nil {
				ac.record.TranslateError = errMsg
				ac.record = m.store.SaveCallRecord(ac.record)
			}
			ac.mu.Unlock()
		},
	)
	if err != nil {
		return model.CallRecord{}, err
	}

	ac.mu.Lock()
	if ac.record.EndedAt != nil {
		ac.mu.Unlock()
		tr.Stop(false)
		return ac.record, errors.New("通话已结束")
	}
	if ac.translator != nil {
		rec := ac.record
		ac.mu.Unlock()
		tr.Stop(false)
		return rec, nil
	}
	ac.translator = tr
	ac.record.TranslateEnabled = true
	ac.record.TranslateError = ""
	rec := m.store.SaveCallRecord(ac.record)
	ac.record = rec
	ac.mu.Unlock()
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

	client := m.registeredClientForDevice(dev.ID)
	var session *modem.SlotSession
	if m.modems != nil {
		session = m.modems.FindSession(dev.ID)
	}

	switch channel {
	case "auto":
		if client != nil {
			channel = "vowifi"
		} else {
			channel = "cellular"
		}
	case "vowifi":
		if client == nil {
			return model.USSDResponse{}, errors.New("当前终端尚未注册 Wi-Fi Calling，无法使用 IMS USSD")
		}
	case "cellular":
		if session == nil || !session.IsActive() {
			return model.USSDResponse{}, errors.New("目标模组插槽离线")
		}
	default:
		return model.USSDResponse{}, fmt.Errorf("不支持的 USSD 通道 %q", req.Channel)
	}

	if channel == "vowifi" {
		return m.sendUSSDViaIMS(ctx, dev, client, req)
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
		Channel:      "cellular",
		Text:         text,
		Closed:       !waiting,
		WaitingReply: waiting,
		ReceivedAt:   time.Now(),
	}, nil
}

func (m *Manager) sendUSSDViaIMS(ctx context.Context, dev model.Device, client *ims.Client, req model.USSDRequest) (model.USSDResponse, error) {
	m.mu.RLock()
	r := m.runners[dev.ID]
	m.mu.RUnlock()
	if r == nil {
		return model.USSDResponse{}, errors.New("VoWiFi 会话未初始化")
	}

	ussdCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	r.mu.Lock()
	existing := r.ussdSession
	r.mu.Unlock()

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
		ac.mu.Lock()
		match := ac.record.DeviceID == devRecID
		ac.mu.Unlock()
		if match {
			return ac
		}
	}
	return nil
}

func (m *Manager) matchIMSCall(devRecID string, call *imsvoice.Call, imsCallID string) *activeCall {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var fallback *activeCall
	for _, ac := range m.activeCalls {
		ac.mu.Lock()
		sameDev := ac.record.DeviceID == devRecID && ac.record.Channel == "vowifi"
		exact := sameDev && ((call != nil && ac.imsCall == call) || (imsCallID != "" && ac.imsCallID == imsCallID))
		pendingOut := sameDev && ac.imsCall == nil && ac.record.Direction == "outgoing"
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

func (m *Manager) finishActiveCall(ac *activeCall, finalState, cause string) model.CallRecord {
	now := time.Now()
	ac.mu.Lock()
	id := ac.record.ID
	if ac.record.EndedAt == nil {
		ac.record.EndedAt = &now
	}
	if ac.record.AnsweredAt != nil {
		ac.record.DurationSec = max(0, int(now.Sub(*ac.record.AnsweredAt).Seconds()))
	} else if finalState == "ended" && ac.record.Direction == "incoming" {
		finalState = "missed"
	}
	ac.record.State = finalState
	if strings.TrimSpace(cause) != "" && ac.record.Cause == "" {
		ac.record.Cause = strings.TrimSpace(cause)
	}
	ac.record.TranslateEnabled = false
	saved := m.store.SaveCallRecord(ac.record)
	ac.record = saved
	audio := ac.audio
	tr := ac.translator
	ac.translator = nil
	dialCancel := ac.dialCancel
	ac.dialCancel = nil
	ac.mu.Unlock()

	m.mu.Lock()
	delete(m.activeCalls, id)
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
	return &ims.Config{
		Carriers: DefaultCarrierProfiles(),
		Terminal: ims.TerminalInfo{
			ID:              imei,
			Vendor:          "Samsung",
			Model:           "SM-S911U1",
			SoftwareVersion: "14",
			Build:           "UP1A.231005.007",
		},
		Access: ims.VoWiFi(ims.VoWiFiConfig{
			EPDG:     strings.TrimSpace(cfg.EPDG),
			Tunnel:   tunCfg,
			Underlay: underlay,
		}),
		IMS: ims.ServiceConfig{
			Transport:                 transport,
			HomeDomain:                strings.TrimSpace(cfg.HomeDomain),
			PrivateIdentity:           strings.TrimSpace(cfg.PrivateIdentity),
			PublicIdentity:            strings.TrimSpace(cfg.PublicIdentity),
			UserAgent:                 strings.TrimSpace(cfg.UserAgent),
			GeolocationCountry:        strings.ToUpper(strings.TrimSpace(cfg.GeolocationCountry)),
			SIPServerPort:             cfg.SIPPort,
			IPSecIntegrityAlgorithms:  []string{"hmac-sha-1-96", "hmac-sha2-256-128", "hmac-md5-96"},
			IPSecEncryptionAlgorithms: []string{"aes-cbc", "aes-gcm", "null"},
			IPSecModes:                []string{"trans", "UDP-enc-tun"},
			Voice: imsvoice.Config{
				Codecs: PureGoVoiceCodecs(),
			},
		},
	}, nil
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

func mccMncFromIMSI(imsi string) string {
	d := onlyDigits(imsi)
	if len(d) < 5 {
		return ""
	}
	mcc := d[:3]
	if strings.HasPrefix(mcc, "310") || strings.HasPrefix(mcc, "311") || strings.HasPrefix(mcc, "302") {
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
			mnc := "0" + d[3:5]
			if (mcc == "310" || mcc == "311" || mcc == "302") && len(d) >= 6 {
				mnc = d[3:6]
			}
			return fmt.Sprintf("epdg.epc.mnc%s.mcc%s.pub.3gppnetwork.org", mnc, mcc)
		}
	}
	return ""
}

func translateStage(stage string) string {
	switch stage {
	case "sim_setup":
		return "正在通过串口读取 USIM/ISIM 鉴权文件..."
	case "wfc_entitlement":
		return "正在检查运营商 TS.43 Wi-Fi Calling 授权..."
	case "epdg_resolve":
		return "正在解析运营商 ePDG 网关 DNS..."
	case "epdg_ike_init":
		return "正在协商 IKEv2 / EAP-AKA 安全隧道..."
	case "ims_pdn":
		return "正在建立 IMS PDN 虚拟网卡隧道..."
	case "ims_transport":
		return "正在连接运营商 P-CSCF SIP 服务器..."
	case "ims_starting":
		return "正在执行 IMS AKA 注册..."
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
