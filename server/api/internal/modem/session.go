package modem

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"sms-forwarding/server/api/internal/esim"
	"sms-forwarding/server/api/internal/lpa"
	"sms-forwarding/server/api/internal/model"
	"sms-forwarding/server/api/internal/pdu"
	"sms-forwarding/server/api/internal/serialmux"
	"sms-forwarding/server/api/internal/smsc"
)

// StoreBackend decouples modem sessions from the concrete SQLite Store.
type StoreBackend interface {
	RegisterTerminal(req model.TerminalRegisterRequest) (model.Device, error)
	Heartbeat(req model.TerminalHeartbeatRequest) (model.Device, error)
	MarkTerminalOffline(deviceID string) error
	StoreTerminalSMS(req model.TerminalSMSRequest) (model.SMSMessage, bool, error)
	StoreTerminalLogs(req model.TerminalLogRequest) error
	ReplaceTerminalEsimProfiles(req model.TerminalEsimProfilesRequest) ([]model.EsimProfile, error)
	UpdateCommandStatus(commandID string, req model.TerminalCommandResultRequest) (model.DeviceCommand, error)
	CompleteCommand(commandID string, req model.TerminalCommandResultRequest) (model.DeviceCommand, error)
	ActiveProfileSMSC(deviceID, iccid string) string
}

type adminDisableBackend interface {
	SetTerminalAdminDisabled(deviceID string, disabled bool) error
	IsTerminalAdminDisabled(deviceID string) bool
}

type concatKey struct {
	Sender            string
	Ref               int
	Total             int
	ClusterAnchorUnix int64  // earliest segment Unix timestamp in a ±30m proximity cluster
	FirstStorage      string // storage of anchor segment ("ME", "SM", or "")
	FirstIndex        int    // smallest modem index in FirstStorage within this cluster
}

// cmgsRejectedError marks an explicit, whitelisted SMSC/network rejection (+CMS ERROR),
// distinguishing definite non-delivery from ambiguous timeouts (e.g. +CMS ERROR: 332) or link drops.
type cmgsRejectedError struct {
	code   int
	detail string
}

func (e *cmgsRejectedError) Error() string {
	return e.detail
}

const (
	apduExclusiveWatchdog   = 10 * time.Minute
	orphanSegmentMaxAge     = 5 * time.Minute
	multipartClusterMaxSpan = 30 * time.Minute
)

// SlotSession drives one physical 4G modem slot over a serialmux.SlotPort.
type SlotSession struct {
	bridge    *serialmux.Bridge
	slot      *serialmux.SlotPort
	slotIndex int // 1-based display index (1 or 2)
	deviceID  string
	store     StoreBackend

	opMu          sync.Mutex
	wire          *wireEngine
	esimClient    *esim.Client
	apduMu        sync.Mutex
	apduSession   *esim.APDUSession
	apduActive    atomic.Bool
	apduLastUnix  atomic.Int64
	reservedSIMCh atomic.Int32

	active                atomic.Bool
	authSwitchInProgress  atomic.Bool
	activeAuthCardHolds   atomic.Int32
	concatSeq             atomic.Uint32
	forceDualSMSScan      atomic.Bool
	smsScanSeq            atomic.Uint32
	concatFirstSeen       map[concatKey]time.Time
	ambiguousConcatLogged map[string]struct{}
	smsWakeCh             chan struct{}
	ussdCh                chan string
	pingURCCh             chan string
	cmdQueue              chan model.DeviceCommand
	queuedMu              sync.Mutex
	queuedIDs             map[string]struct{}
	lifecycleMu           sync.Mutex
	done                  chan struct{}

	stateMu             sync.RWMutex
	modemModel          string
	driver              ModemDriver
	imei                string
	imeiProbed          bool
	simAbsent           bool
	iccid               string
	imsi                string
	eid                 string
	esimInfo            esim.EUICCInfo
	operator            string
	activeProfileHint   string
	csca                string
	detectedPhone       string
	lastCLIP            string
	lastCLIPAt          time.Time
	csq                 int
	rssi                int
	atFailStreak        int
	esimSupported       bool
	simAPDUState        model.CapabilityState
	esimState           model.CapabilityState
	smsSendReady        bool
	smsRecvReady        bool
	smsStorage          string
	smsStorages         []string
	smsReadyNote        string
	onIdentityPromote   func(ss *SlotSession, oldDeviceID, imei string) (string, bool)
	onCellularCall      func(CellularCallEvent)
	imsSMSSender        func(ctx context.Context, deviceID, phone, body string, preferIMS bool) (string, bool, error)
	imsSMSLineSender    func(ctx context.Context, deviceID, targetICCID, phone, body string, preferIMS bool) (string, bool, error)
	isCardBorrowing     func(deviceID string) bool
	onProfileSwitched   func(deviceID, iccid string)
	onProfileSwitchedEx func(deviceID, iccid string, manual bool)
}

type wireEngine struct {
	slot       *serialmux.SlotPort
	execMu     sync.Mutex
	mu         sync.Mutex
	capturing  bool
	captureBuf strings.Builder
	notifyCh   chan struct{}
	urcLineBuf strings.Builder
	onURCLine  func(line string)
}

func isAsyncURCLine(trimmed string) bool {
	return strings.HasPrefix(trimmed, "+CMTI:") ||
		trimmed == "SMS DONE" ||
		strings.HasPrefix(trimmed, "+CUSD:") ||
		strings.HasPrefix(trimmed, "+CLIP:") ||
		trimmed == "RING" ||
		strings.HasPrefix(trimmed, "+CRING:") ||
		strings.HasPrefix(trimmed, "+MPING:") ||
		strings.HasPrefix(trimmed, "+MPINGSTAT:") ||
		isCellularCallConnectURC(trimmed) ||
		isCellularCallEndURC(trimmed)
}

func newWireEngine(slot *serialmux.SlotPort, onURCLine func(string)) *wireEngine {
	w := &wireEngine{
		slot:      slot,
		notifyCh:  make(chan struct{}, 1),
		onURCLine: onURCLine,
	}
	go w.rxLoop()
	return w
}

func (w *wireEngine) rxLoop() {
	for chunk := range w.slot.RxChan() {
		if len(chunk) == 0 {
			continue
		}
		text := string(chunk)
		var urcLines []string

		w.mu.Lock()
		wasCapturing := w.capturing
		if wasCapturing {
			w.captureBuf.WriteString(text)
			select {
			case w.notifyCh <- struct{}{}:
			default:
			}
		}
		// Always reassemble lines across arbitrary USB mux chunk boundaries so split URCs
		// (+CMTI, RING, +CLIP, +CUSD, +COLP, NO CARRIER) are never lost during active AT commands.
		for i := 0; i < len(text); i++ {
			c := text[i]
			if c == '\n' {
				line := strings.TrimSpace(strings.TrimSuffix(w.urcLineBuf.String(), "\r"))
				w.urcLineBuf.Reset()
				if line != "" && (!wasCapturing || isAsyncURCLine(line)) {
					urcLines = append(urcLines, line)
				}
			} else if c != '\r' {
				if w.urcLineBuf.Len() < 4096 {
					w.urcLineBuf.WriteByte(c)
				} else {
					w.urcLineBuf.Reset()
				}
			}
		}
		w.mu.Unlock()

		for _, line := range urcLines {
			if w.onURCLine != nil {
				w.onURCLine(line)
			}
		}
	}
}

func (w *wireEngine) ExecAT(ctx context.Context, cmd string, timeout time.Duration) (string, error) {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	w.execMu.Lock()
	defer w.execMu.Unlock()

	w.mu.Lock()
	w.capturing = true
	w.captureBuf.Reset()
	for len(w.notifyCh) > 0 {
		<-w.notifyCh
	}
	w.mu.Unlock()

	defer func() {
		w.mu.Lock()
		w.capturing = false
		w.mu.Unlock()
	}()

	trimmedCmd := strings.TrimRight(cmd, "\r\n")
	if strings.ContainsAny(trimmedCmd, "\r\n") {
		return "", errors.New("AT command must not contain embedded line breaks")
	}
	cleanCmd := trimmedCmd + "\r"
	if _, err := w.slot.Write([]byte(cleanCmd)); err != nil {
		return "", err
	}

	deadline := time.NewTimer(timeout)
	defer deadline.Stop()

	for {
		w.mu.Lock()
		current := w.captureBuf.String()
		w.mu.Unlock()

		if done, _ := hasCompleteATFinalResponse(current); done {
			if !strings.HasSuffix(current, "\n") {
				time.Sleep(12 * time.Millisecond)
				w.mu.Lock()
				current = w.captureBuf.String()
				w.mu.Unlock()
			}
			return current, nil
		}

		select {
		case <-w.notifyCh:
		case <-w.slot.Bridge().Done():
			return current, serialmux.ErrClosed
		case <-ctx.Done():
			return current, ctx.Err()
		case <-deadline.C:
			return current, fmt.Errorf("AT command %q timed out", strings.TrimSpace(cmd))
		}
	}
}

func (w *wireEngine) SendCMGSPDU(ctx context.Context, tpduLen int, pduHex string, timeout time.Duration) (string, error) {
	if timeout <= 0 {
		timeout = 45 * time.Second
	}
	w.execMu.Lock()
	defer w.execMu.Unlock()

	w.mu.Lock()
	w.capturing = true
	w.captureBuf.Reset()
	for len(w.notifyCh) > 0 {
		<-w.notifyCh
	}
	w.mu.Unlock()

	pduPromptPending := false
	defer func() {
		if pduPromptPending {
			// Ensure modem never stays wedged in '>' PDU input mode on timeout or context cancel
			_, _ = w.slot.Write([]byte{0x1B, '\r'})
			time.Sleep(40 * time.Millisecond)
		}
		w.mu.Lock()
		w.capturing = false
		w.mu.Unlock()
	}()

	// Step 1: Send AT+CMGS=<length><CR> ONLY (no LF '\n' so we never corrupt the first PDU byte!)
	cmgsCmd := fmt.Sprintf("AT+CMGS=%d\r", tpduLen)
	if _, err := w.slot.Write([]byte(cmgsCmd)); err != nil {
		return "", err
	}
	pduPromptPending = true

	promptTimer := time.NewTimer(8 * time.Second)
	defer promptTimer.Stop()

	for {
		w.mu.Lock()
		current := w.captureBuf.String()
		w.mu.Unlock()

		if strings.Contains(current, ">") {
			break
		}
		if done, ok := hasCompleteATFinalResponse(current); done && !ok {
			pduPromptPending = false
			summary := extractATErrorSummary(current)
			if code, explicit := isExplicitSMSCRejection(summary); explicit {
				return current, &cmgsRejectedError{code: code, detail: summary}
			}
			return current, errors.New(summary)
		}

		select {
		case <-w.notifyCh:
		case <-w.slot.Bridge().Done():
			pduPromptPending = false
			return current, serialmux.ErrClosed
		case <-ctx.Done():
			return current, ctx.Err()
		case <-promptTimer.C:
			return current, fmt.Errorf("未收到 '>' 提示符: %s", extractATErrorSummary(current))
		}
	}

	// Reset capture buffer so Step 2 only inspects the post-PDU response
	w.mu.Lock()
	w.captureBuf.Reset()
	for len(w.notifyCh) > 0 {
		<-w.notifyCh
	}
	w.mu.Unlock()

	// Step 2: Send uppercase HEX PDU + SINGLE 0x1A (Ctrl+Z)
	payload := make([]byte, len(pduHex)+1)
	copy(payload, pduHex)
	payload[len(pduHex)] = 0x1A
	if _, err := w.slot.Write(payload); err != nil {
		return "", err
	}
	pduPromptPending = false

	submitTimer := time.NewTimer(timeout)
	defer submitTimer.Stop()

	for {
		w.mu.Lock()
		current := w.captureBuf.String()
		w.mu.Unlock()

		if done, ok := hasCompleteATFinalResponse(current); done {
			if !strings.HasSuffix(current, "\n") {
				time.Sleep(12 * time.Millisecond)
				w.mu.Lock()
				current = w.captureBuf.String()
				w.mu.Unlock()
			}
			if !ok {
				summary := extractATErrorSummary(current)
				if code, explicit := isExplicitSMSCRejection(summary); explicit {
					return current, &cmgsRejectedError{code: code, detail: summary}
				}
				return current, errors.New(summary)
			}
			return current, nil
		}

		select {
		case <-w.notifyCh:
		case <-w.slot.Bridge().Done():
			return current, serialmux.ErrClosed
		case <-ctx.Done():
			return current, ctx.Err()
		case <-submitTimer.C:
			return current, fmt.Errorf("短信网络提交超时: %s", extractATErrorSummary(current))
		}
	}
}

func NewSlotSession(bridge *serialmux.Bridge, slot *serialmux.SlotPort, slotIndex int, store StoreBackend) *SlotSession {
	deviceID := fmt.Sprintf("%s-slot%d", bridge.Info().BridgeID, slotIndex)
	s := &SlotSession{
		bridge:                bridge,
		slot:                  slot,
		slotIndex:             slotIndex,
		deviceID:              deviceID,
		store:                 store,
		driver:                genericDriver{},
		modemModel:            "Cellular Modem",
		concatFirstSeen:       make(map[concatKey]time.Time),
		ambiguousConcatLogged: make(map[string]struct{}),
		smsWakeCh:             make(chan struct{}, 1),
		ussdCh:                make(chan string, 4),
		pingURCCh:             make(chan string, 32),
		cmdQueue:              make(chan model.DeviceCommand, 64),
		queuedIDs:             make(map[string]struct{}),
		csq:                   99,
	}
	s.forceDualSMSScan.Store(true)
	s.wire = newWireEngine(slot, s.handleURCLine)
	s.esimClient = esim.NewClient(s.wire)
	s.esimClient.SetReservedChannelCheck(s.isReservedSIMChannel)
	s.apduSession = esim.NewAPDUSession(s.wire)
	s.apduSession.SetReservedChannelCheck(s.isReservedSIMChannel)
	// Immediately stop workerLoop self-healing if PowerOff is invoked directly on SlotPort or synced from HELLO_ACK.
	slot.SetPowerOffListener(func() {
		s.Stop()
	})
	return s
}

func (s *SlotSession) setReservedSIMChannel(ch int) {
	if ch > 0 {
		s.reservedSIMCh.Store(int32(ch))
	}
}

func (s *SlotSession) clearReservedSIMChannel(ch int) {
	if ch > 0 {
		s.reservedSIMCh.CompareAndSwap(int32(ch), 0)
	}
}

func (s *SlotSession) isReservedSIMChannel(ch int) bool {
	return ch > 0 && int(s.reservedSIMCh.Load()) == ch
}

func (s *SlotSession) isAdminDisabled() bool {
	if adm, ok := s.store.(adminDisableBackend); ok {
		return adm.IsTerminalAdminDisabled(s.deviceID)
	}
	return false
}

func (s *SlotSession) setAdminDisabled(disabled bool) {
	if adm, ok := s.store.(adminDisableBackend); ok {
		_ = adm.SetTerminalAdminDisabled(s.deviceID, disabled)
	}
}

// PowerOffSlot powers off the hardware slot first, then persists manual disable state and stops the session.
// Even when NVS persistence on the bridge fails (ErrPowerNVSPersist), EN/TX are physically pulled LOW now,
// so the active session is stopped while ErrPowerNVSPersist is returned to surface the save warning/failure.
func (s *SlotSession) PowerOffSlot(ctx context.Context) error {
	err := s.slot.PowerOff(ctx)
	if err == nil || errors.Is(err, serialmux.ErrPowerNVSPersist) {
		s.setAdminDisabled(true)
		s.Stop()
	}
	return err
}

// PowerOnAndStart issues explicit PowerOn to the bridge first, clears manual disable state only
// after the bridge physically enables the slot, and starts the session.
func (s *SlotSession) PowerOnAndStart(runCtx, cmdCtx context.Context) error {
	pwrErr := s.slot.PowerOn(cmdCtx)
	if pwrErr != nil && !errors.Is(pwrErr, serialmux.ErrPowerNVSPersist) {
		return pwrErr
	}
	s.setAdminDisabled(false)
	select {
	case <-time.After(750 * time.Millisecond):
	case <-cmdCtx.Done():
		return cmdCtx.Err()
	}
	if !s.Start(runCtx) {
		return errors.New("槽位上电后未检测到模组 AT 响应")
	}
	return pwrErr
}

func (s *SlotSession) DeviceID() string {
	s.stateMu.RLock()
	id := s.deviceID
	s.stateMu.RUnlock()
	return id
}

func (s *SlotSession) IsIdentityProvisional() bool {
	return s.bridge.IsDirect() && s.bridge.Info().IdentityProvisional
}

func (s *SlotSession) SetIdentityPromoteResolver(fn func(ss *SlotSession, oldDeviceID, imei string) (string, bool)) {
	s.stateMu.Lock()
	s.onIdentityPromote = fn
	s.stateMu.Unlock()
}

func (s *SlotSession) CurrentDriver() ModemDriver {
	s.stateMu.RLock()
	drv := s.driver
	mdl := s.modemModel
	s.stateMu.RUnlock()
	if drv != nil {
		return drv
	}
	return SelectDriver(mdl)
}

func (s *SlotSession) Capabilities() model.ModemCapabilities {
	s.stateMu.RLock()
	drv := s.driver
	mdl := s.modemModel
	smsSend := s.smsSendReady
	smsRecv := s.smsRecvReady
	smsSt := s.smsStorage
	smsNote := s.smsReadyNote
	simAPDUSt := s.simAPDUState
	esimSt := s.esimState
	s.stateMu.RUnlock()
	return BuildModemCapabilities(drv, mdl, s.bridge.IsDirect(), smsSend, smsRecv, smsSt, smsNote, simAPDUSt, esimSt)
}

func (s *SlotSession) IsActive() bool { return s.active.Load() }

func (s *SlotSession) IMEI() string {
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	return s.imei
}

func (s *SlotSession) IMSI() string {
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	return s.imsi
}

func (s *SlotSession) ICCID() string {
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	return s.iccid
}

func (s *SlotSession) ModemModel() string {
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	return s.modemModel
}

func (s *SlotSession) SetCellularCallHandler(fn func(CellularCallEvent)) {
	s.stateMu.Lock()
	s.onCellularCall = fn
	s.stateMu.Unlock()
}

func (s *SlotSession) SetIMSSMSSender(fn func(ctx context.Context, deviceID, phone, body string, preferIMS bool) (string, bool, error)) {
	s.stateMu.Lock()
	s.imsSMSSender = fn
	s.stateMu.Unlock()
}

func (s *SlotSession) SetIMSSMSLineSender(fn func(ctx context.Context, deviceID, targetICCID, phone, body string, preferIMS bool) (string, bool, error)) {
	s.stateMu.Lock()
	s.imsSMSLineSender = fn
	s.stateMu.Unlock()
}

func (s *SlotSession) SetProfileSwitchedHandler(fn func(deviceID, iccid string)) {
	s.stateMu.Lock()
	s.onProfileSwitched = fn
	s.stateMu.Unlock()
}

func (s *SlotSession) SetProfileSwitchedExHandler(fn func(deviceID, iccid string, manual bool)) {
	s.stateMu.Lock()
	s.onProfileSwitchedEx = fn
	s.stateMu.Unlock()
}

func (s *SlotSession) SetCardBorrowChecker(fn func(deviceID string) bool) {
	s.stateMu.Lock()
	s.isCardBorrowing = fn
	s.stateMu.Unlock()
}

func (s *SlotSession) clearLastCLIP() {
	if s == nil {
		return
	}
	s.stateMu.Lock()
	s.lastCLIP = ""
	s.lastCLIPAt = time.Time{}
	s.stateMu.Unlock()
}

func (s *SlotSession) isSlotBorrowingNow() bool {
	if s == nil {
		return false
	}
	if s.HasActiveAuthCardHold() || s.authSwitchInProgress.Load() {
		return true
	}
	s.stateMu.RLock()
	fn := s.isCardBorrowing
	devID := s.deviceID
	s.stateMu.RUnlock()
	return fn != nil && devID != "" && fn(devID)
}

func normalizeSessionICCID(raw string) string {
	return strings.ToLower(strings.TrimRight(strings.TrimSpace(raw), "Ff"))
}

func (s *SlotSession) notifyProfileSwitched(devID, iccid string, manual bool) {
	s.stateMu.RLock()
	exFn := s.onProfileSwitchedEx
	baseFn := s.onProfileSwitched
	s.stateMu.RUnlock()
	if exFn != nil {
		exFn(devID, iccid, manual)
		return
	}
	if baseFn != nil {
		baseFn(devID, iccid)
	}
}

func (s *SlotSession) invokeIMSSMSSender(ctx context.Context, deviceID, targetICCID, phone, body string, preferIMS bool) (string, bool, bool, error) {
	s.stateMu.RLock()
	lineFn := s.imsSMSLineSender
	baseFn := s.imsSMSSender
	s.stateMu.RUnlock()
	if lineFn != nil {
		msg, used, err := lineFn(ctx, deviceID, targetICCID, phone, body, preferIMS)
		return msg, used, true, err
	}
	if baseFn != nil {
		msg, used, err := baseFn(ctx, deviceID, phone, body, preferIMS)
		return msg, used, true, err
	}
	return "", false, false, nil
}

// Start probes whether a physical 4G modem is attached to this UART slot,
// initializes it if present, and launches background polling and command workers.
func (s *SlotSession) Start(ctx context.Context) bool {
	return s.startWithMode(ctx, true)
}

// TryQuickStart checks if an inactive slot has begun responding to AT without toggling EN/PWRKEY.
func (s *SlotSession) TryQuickStart(ctx context.Context) bool {
	if s.IsActive() {
		return false
	}
	return s.startWithMode(ctx, false)
}

func (s *SlotSession) startWithMode(ctx context.Context, allowPowerPulse bool) bool {
	if s.isAdminDisabled() {
		s.opMu.Lock()
		if s.slot.IsDesiredPowerOn() {
			_ = s.slot.PowerOff(ctx)
		}
		s.opMu.Unlock()
		log.Printf("modem slot %s skipped startup: admin_disabled=true", s.deviceID)
		return false
	}
	if !s.slot.IsDesiredPowerOn() {
		log.Printf("modem slot %s skipped startup: desiredPowerOn=false on bridge", s.deviceID)
		return false
	}

	s.opMu.Lock()
	var ok bool
	if allowPowerPulse {
		ok = s.probeAndInitLocked(ctx, false)
	} else {
		ok = s.quickProbeAndInitLocked(ctx)
	}
	s.opMu.Unlock()
	if !ok {
		return false
	}

	s.lifecycleMu.Lock()
	if s.active.Swap(true) {
		s.lifecycleMu.Unlock()
		return false
	}
	doneCh := make(chan struct{})
	s.done = doneCh
	s.lifecycleMu.Unlock()

	if s.IsIdentityProvisional() {
		s.tryPromoteProvisionalIdentity()
		select {
		case <-s.bridge.Done():
			s.Stop()
			return false
		default:
		}
	}

	if s.IsIdentityProvisional() {
		log.Printf("modem slot %s connected with provisional identity on %s (IMEI unavailable); deferring persistent device registration until identity is verified", s.DeviceID(), s.bridge.PortName())
		go s.workerLoop(ctx, doneCh)
		return true
	}

	s.registerAndHydrateSession(ctx)
	go s.workerLoop(ctx, doneCh)
	return true
}

func (s *SlotSession) tryPromoteProvisionalIdentity() bool {
	if !s.IsIdentityProvisional() {
		return false
	}
	s.stateMu.RLock()
	imei := s.imei
	oldID := s.deviceID
	resolver := s.onIdentityPromote
	s.stateMu.RUnlock()
	if imei == "" {
		return false
	}
	var newDeviceID string
	if resolver != nil {
		var ok bool
		newDeviceID, ok = resolver(s, oldID, imei)
		if !ok || newDeviceID == "" {
			return false
		}
	} else {
		newBridgeID, promoted := s.bridge.PromoteDirectIdentity(imei)
		if !promoted || newBridgeID == "" {
			return false
		}
		newDeviceID = fmt.Sprintf("%s-slot%d", newBridgeID, s.slotIndex)
	}
	s.stateMu.Lock()
	s.deviceID = newDeviceID
	s.stateMu.Unlock()
	log.Printf("promoted provisional direct modem %s -> %s (port=%s)", oldID, newDeviceID, s.bridge.PortName())
	return true
}

func (s *SlotSession) registerAndHydrateSession(ctx context.Context) {
	info := s.bridge.Info()
	caps := s.Capabilities()
	s.stateMu.RLock()
	deviceID := s.deviceID
	hwModel := fmt.Sprintf("%s · %s Slot %d", s.modemModel, s.bridge.PortName(), s.slotIndex)
	displayName := fmt.Sprintf("%s-插槽%d", info.BridgeID, s.slotIndex)
	readyMsg := fmt.Sprintf("USB 桥接模组就绪: port=%s slot=%d model=%s", s.bridge.PortName(), s.slotIndex, hwModel)
	if s.bridge.IsDirect() {
		hwModel = fmt.Sprintf("%s · %s USB直连", s.modemModel, s.bridge.PortName())
		shortID := strings.TrimPrefix(info.BridgeID, "usb-")
		if len(shortID) > 6 {
			shortID = shortID[len(shortID)-6:]
		}
		modelLabel := strings.TrimSpace(s.modemModel)
		if modelLabel != "" && !strings.EqualFold(modelLabel, "Cellular Modem") {
			displayName = fmt.Sprintf("%s-%s", modelLabel, strings.ToUpper(shortID))
		} else {
			displayName = fmt.Sprintf("%s-直连", info.BridgeID)
		}
		readyMsg = fmt.Sprintf("USB 直连模组就绪: port=%s model=%s", s.bridge.PortName(), hwModel)
	}
	s.stateMu.RUnlock()

	_, _ = s.store.RegisterTerminal(model.TerminalRegisterRequest{
		DeviceID:        deviceID,
		Name:            displayName,
		FirmwareVersion: info.Firmware,
		HardwareModel:   hwModel,
		SerialPort:      s.bridge.PortName(),
		BridgeID:        info.BridgeID,
		Slot:            s.slotIndex,
		Capabilities:    &caps,
	})
	s.logInfo(readyMsg)

	s.opMu.Lock()
	s.refreshIdentityLocked(ctx)
	s.syncEsimProfilesLocked(ctx)
	s.scanStoredSMSLocked(ctx)
	s.opMu.Unlock()
	s.pushHeartbeat()
}

func (s *SlotSession) sessionDone() <-chan struct{} {
	s.lifecycleMu.Lock()
	ch := s.done
	s.lifecycleMu.Unlock()
	return ch
}

func (s *SlotSession) Stop() {
	s.lifecycleMu.Lock()
	doneCh := s.done
	s.done = nil
	wasActive := s.active.Swap(false)
	s.lifecycleMu.Unlock()

	if doneCh != nil {
		close(doneCh)
	}
	if wasActive {
		s.stateMu.Lock()
		s.lastCLIP = ""
		s.lastCLIPAt = time.Time{}
		cb := s.onCellularCall
		devID := s.deviceID
		s.stateMu.Unlock()
		if cb != nil && devID != "" && !s.IsIdentityProvisional() {
			cb(CellularCallEvent{DeviceID: devID, State: "ended", Cause: "终端离线"})
		}
	}
	if wasActive && !s.IsIdentityProvisional() {
		_ = s.store.MarkTerminalOffline(s.DeviceID())
	}
}

func (s *SlotSession) EnqueueCommand(cmd model.DeviceCommand) bool {
	if !s.active.Load() {
		return false
	}
	s.queuedMu.Lock()
	if cmd.ID != "" {
		if _, dup := s.queuedIDs[cmd.ID]; dup {
			s.queuedMu.Unlock()
			return true
		}
		s.queuedIDs[cmd.ID] = struct{}{}
	}
	s.queuedMu.Unlock()

	select {
	case s.cmdQueue <- cmd:
		return true
	default:
		if cmd.ID != "" {
			s.queuedMu.Lock()
			delete(s.queuedIDs, cmd.ID)
			s.queuedMu.Unlock()
		}
		return false
	}
}

// AcquireAuthCardHold marks an active VoWiFi EAP-AKA card lease on this slot so conflicting
// manual card/power commands do not reset the modem mid-authentication.
func (s *SlotSession) AcquireAuthCardHold() {
	if s != nil {
		s.activeAuthCardHolds.Add(1)
	}
}

func (s *SlotSession) ReleaseAuthCardHold() {
	if s != nil {
		if s.activeAuthCardHolds.Add(-1) < 0 {
			s.activeAuthCardHolds.Store(0)
		}
	}
}

func (s *SlotSession) HasActiveAuthCardHold() bool {
	return s != nil && s.activeAuthCardHolds.Load() > 0
}

// IsAPDUExclusive returns true while an LPA eSIM download session is active,
// automatically recovering if an external LPA process crashed without disconnecting.
func (s *SlotSession) IsAPDUExclusive() bool {
	if !s.apduActive.Load() {
		return false
	}
	lastUnix := s.apduLastUnix.Load()
	if lastUnix > 0 && time.Since(time.Unix(0, lastUnix)) > apduExclusiveWatchdog {
		if s.apduActive.CompareAndSwap(true, false) {
			s.logWarn("LPA APDU 会话超时未释放，已自动回收 eUICC 逻辑通道")
			go func() {
				cleanCtx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
				defer cancel()
				s.apduMu.Lock()
				s.opMu.Lock()
				s.apduSession.ForceClose(cleanCtx)
				s.opMu.Unlock()
				s.apduMu.Unlock()
			}()
		}
		return false
	}
	return true
}

func (s *SlotSession) ExchangeAPDU(ctx context.Context, req lpa.APDURequest) (lpa.APDUResponse, error) {
	if !s.active.Load() {
		return lpa.APDUResponse{ECode: -1, Error: "terminal slot is offline"}, errors.New("terminal slot is offline")
	}
	s.apduMu.Lock()
	defer s.apduMu.Unlock()

	s.apduLastUnix.Store(time.Now().UnixNano())
	if req.Func == "connect" {
		s.apduActive.Store(true)
	}

	s.opMu.Lock()
	resp, err := s.apduSession.Exchange(ctx, req)
	if req.Func == "disconnect" || (req.Func == "connect" && err != nil) {
		s.apduActive.Store(false)
		if req.Func == "disconnect" {
			_ = s.syncEsimProfilesLocked(ctx)
			s.refreshIdentityLocked(ctx)
			go s.pushHeartbeat()
		}
	}
	s.opMu.Unlock()
	return resp, err
}

func (s *SlotSession) handleURCLine(line string) {
	trimmed := strings.TrimSpace(line)
	switch {
	case strings.HasPrefix(trimmed, "+CMTI:"):
		if st := parseCMTIStorage(trimmed); st != "" {
			s.stateMu.RLock()
			pref := s.smsStorage
			s.stateMu.RUnlock()
			if pref == "" || !strings.EqualFold(st, pref) {
				s.forceDualSMSScan.Store(true)
			}
		}
		select {
		case s.smsWakeCh <- struct{}{}:
		default:
		}
	case trimmed == "SMS DONE":
		// Qualcomm MDM9x07 modems (e.g. CLM920_NC3) emit "SMS DONE" once SIM EF_SMS finishes loading
		// and reset AT+CPMS to ("ME","ME","SM"); trigger immediate dual-storage drain & CPMS re-alignment.
		s.forceDualSMSScan.Store(true)
		select {
		case s.smsWakeCh <- struct{}{}:
		default:
		}
	case strings.HasPrefix(trimmed, "+CUSD:"):
		select {
		case s.ussdCh <- trimmed:
		default:
		}
	case strings.HasPrefix(trimmed, "+MPING:") || strings.HasPrefix(trimmed, "+MPINGSTAT:"):
		select {
		case s.pingURCCh <- trimmed:
		default:
		}
	case strings.HasPrefix(trimmed, "+CLIP:"):
		if num := parseCLIPNumber(trimmed); num != "" {
			now := time.Now()
			s.stateMu.Lock()
			s.lastCLIP = num
			s.lastCLIPAt = now
			cb := s.onCellularCall
			s.stateMu.Unlock()
			if cb != nil {
				cb(CellularCallEvent{DeviceID: s.deviceID, State: "ringing", Direction: "incoming", RemoteNumber: num, AuthoritativeCLIP: true})
			}
		}
	case trimmed == "RING" || strings.HasPrefix(trimmed, "+CRING:"):
		s.stateMu.RLock()
		num := ""
		if s.lastCLIP != "" && !s.lastCLIPAt.IsZero() && time.Since(s.lastCLIPAt) <= 4*time.Second {
			num = s.lastCLIP
		}
		cb := s.onCellularCall
		s.stateMu.RUnlock()
		if cb != nil {
			cb(CellularCallEvent{DeviceID: s.deviceID, State: "ringing", Direction: "incoming", RemoteNumber: num})
		}
	case isCellularCallConnectURC(trimmed):
		s.stateMu.RLock()
		cb := s.onCellularCall
		s.stateMu.RUnlock()
		if cb != nil {
			cb(CellularCallEvent{DeviceID: s.deviceID, State: "active", Direction: "outgoing"})
		}
	case isCellularCallEndURC(trimmed):
		s.stateMu.Lock()
		s.lastCLIP = ""
		s.lastCLIPAt = time.Time{}
		cb := s.onCellularCall
		s.stateMu.Unlock()
		if cb != nil {
			cb(CellularCallEvent{DeviceID: s.deviceID, State: "ended", Cause: trimmed})
		}
	}
}

func (s *SlotSession) workerLoop(ctx context.Context, doneCh <-chan struct{}) {
	defer s.Stop()

	pollTicker := time.NewTicker(15 * time.Second)
	smsTicker := time.NewTicker(30 * time.Second)
	defer pollTicker.Stop()
	defer smsTicker.Stop()

	for {
		// Always drain interactive user/system commands ahead of background tickers
		select {
		case cmd := <-s.cmdQueue:
			s.runCommand(ctx, cmd)
			continue
		default:
		}

		select {
		case <-ctx.Done():
			return
		case <-s.bridge.Done():
			return
		case <-doneCh:
			return

		case cmd := <-s.cmdQueue:
			s.runCommand(ctx, cmd)

		case <-s.smsWakeCh:
			if s.IsAPDUExclusive() {
				continue
			}
			// Brief debounce so multi-part SMS segments finish writing to ME storage
			select {
			case <-time.After(1500 * time.Millisecond):
			case <-ctx.Done():
				return
			case <-s.bridge.Done():
				return
			case <-doneCh:
				return
			}
			s.opMu.Lock()
			s.scanStoredSMSLocked(ctx)
			s.opMu.Unlock()

		case <-smsTicker.C:
			if s.IsIdentityProvisional() || s.IsAPDUExclusive() {
				continue
			}
			s.opMu.Lock()
			s.scanStoredSMSLocked(ctx)
			s.opMu.Unlock()

		case <-pollTicker.C:
			if s.IsIdentityProvisional() {
				s.opMu.Lock()
				imei := s.queryIMEILocked(ctx)
				if imei != "" {
					s.stateMu.Lock()
					s.imei = imei
					s.stateMu.Unlock()
				}
				s.opMu.Unlock()
				if s.tryPromoteProvisionalIdentity() {
					s.registerAndHydrateSession(ctx)
				} else {
					select {
					case <-s.bridge.Done():
						return
					default:
					}
				}
				continue
			}
			if s.IsAPDUExclusive() {
				// Keep LastSeenAt fresh while VoWiFi/eSIM holds exclusive APDU access so store never falsely marks device offline.
				s.pushHeartbeat()
				continue
			}
			s.opMu.Lock()
			alive := s.refreshIdentityLocked(ctx)
			s.opMu.Unlock()
			if !alive {
				s.stateMu.RLock()
				streak := s.atFailStreak
				s.stateMu.RUnlock()
				if streak >= 3 {
					s.logWarn("模组连续多次无 AT 响应，标记离线并等待恢复")
					return
				}
				continue
			}
			s.pushHeartbeat()
		}
	}
}

func (s *SlotSession) probeAndInitLocked(ctx context.Context, forceReset bool) bool {
	ok, _ := s.probeAndInitWithReasonLocked(ctx, forceReset)
	return ok
}

func (s *SlotSession) probeAndInitWithReasonLocked(ctx context.Context, forceReset bool) (bool, error) {
	if s.isAdminDisabled() || !s.slot.IsDesiredPowerOn() {
		return false, serialmux.ErrSlotPoweredOff
	}
	_ = s.slot.FlushUART(ctx)
	// Send ESC + CR in case modem UART was left inside a '>' PDU prompt
	_, _ = s.slot.Write([]byte{0x1B, '\r'})
	time.Sleep(80 * time.Millisecond)
	_ = s.slot.FlushUART(ctx)

	pollAT := func(tries int, timeout time.Duration) bool {
		for i := 0; i < tries; i++ {
			resp, err := s.wire.ExecAT(ctx, "AT", timeout)
			if err == nil && strings.Contains(resp, "OK") {
				return true
			}
			select {
			case <-time.After(200 * time.Millisecond):
			case <-ctx.Done():
				return false
			}
		}
		return false
	}

	powerPulseAndPoll := func(holdLowMs uint16) (bool, error) {
		if err := s.slot.PowerReset(ctx, holdLowMs); err != nil {
			return false, err
		}
		waitDur := time.Duration(holdLowMs)*time.Millisecond + 5500*time.Millisecond
		select {
		case <-time.After(waitDur):
		case <-ctx.Done():
			return false, ctx.Err()
		}
		_ = s.slot.FlushUART(ctx)
		if !pollAT(12, 900*time.Millisecond) {
			return false, errors.New("AT timed out after hardware reset")
		}
		return true, nil
	}

	atOK := false
	var resetErr error
	if !forceReset || s.bridge.IsDirect() {
		// Wait passively first so a newly powered or momentarily busy modem responds naturally
		// without an unnecessary EN/PWRKEY pulse (and direct USB modems have no EN pin).
		atOK = pollAT(8, 900*time.Millisecond)
	}
	if !atOK && !s.bridge.IsDirect() {
		// Hardware EN/PWRKEY cycle matching proven ML307 timing (1200ms LOW + 5500ms boot settle)
		atOK, resetErr = powerPulseAndPoll(1200)
	}
	if !atOK {
		// When J1 (MODEM_5V) is unpowered or the slot was manually powered off, preserve desiredPowerOn.
		// For an unpopulated/unresponsive slot with J1 powered, use PowerPark so TX=LOW, EN=LOW (0.0V)
		// without setting desiredPowerOn=false (allowing future Rescan / service restarts to re-probe).
		if !errors.Is(resetErr, serialmux.ErrModemPowerOff) && !errors.Is(resetErr, serialmux.ErrSlotPoweredOff) {
			_ = s.slot.PowerPark(ctx)
		}
		log.Printf("modem slot %s probe: no AT response (err=%v)", s.deviceID, resetErr)
		return false, resetErr
	}
	log.Printf("modem slot %s probe: AT ready", s.deviceID)

	_, _ = s.wire.ExecAT(ctx, "ATE0", 1500*time.Millisecond)
	_, _ = s.wire.ExecAT(ctx, "AT+CMEE=2", 1500*time.Millisecond)

	modelName := "Cellular Modem"
	if atiResp, err := s.wire.ExecAT(ctx, "ATI", 2*time.Second); err == nil {
		modelName = parseATIModel(atiResp)
	}
	if modelName == "" || strings.EqualFold(modelName, "Cellular Modem") {
		if cgmmResp, err := s.wire.ExecAT(ctx, "AT+CGMM", 2*time.Second); err == nil {
			modelName = parseATIModel(cgmmResp)
		}
	}
	imei := s.queryIMEILocked(ctx)
	_, _ = s.wire.ExecAT(ctx, "AT+CLIP=1", 1200*time.Millisecond)
	s.stateMu.Lock()
	s.modemModel = modelName
	s.driver = SelectDriver(modelName)
	if imei != "" {
		s.imei = imei
	}
	s.imeiProbed = true
	s.atFailStreak = 0
	s.stateMu.Unlock()

	s.configureSMSModeLocked(ctx)
	return true, nil
}

func (s *SlotSession) quickProbeAndInitLocked(ctx context.Context) bool {
	// Passively check if an already-powered slot (e.g. restored after J1 MODEM_5V came up)
	// is responding to AT WITHOUT toggling PowerOn/PowerOff, so an intentionally PowerOff'd
	// slot is never turned back on by background polling.
	resp, err := s.wire.ExecAT(ctx, "AT", 450*time.Millisecond)
	if err != nil || !strings.Contains(resp, "OK") {
		return false
	}
	_, _ = s.wire.ExecAT(ctx, "ATE0", 1200*time.Millisecond)
	_, _ = s.wire.ExecAT(ctx, "AT+CMEE=2", 1200*time.Millisecond)
	modelName := "Cellular Modem"
	if atiResp, err := s.wire.ExecAT(ctx, "ATI", 2*time.Second); err == nil {
		modelName = parseATIModel(atiResp)
	}
	if modelName == "" || strings.EqualFold(modelName, "Cellular Modem") {
		if cgmmResp, err := s.wire.ExecAT(ctx, "AT+CGMM", 2*time.Second); err == nil {
			modelName = parseATIModel(cgmmResp)
		}
	}
	imei := s.queryIMEILocked(ctx)
	_, _ = s.wire.ExecAT(ctx, "AT+CLIP=1", 1200*time.Millisecond)
	s.stateMu.Lock()
	s.modemModel = modelName
	s.driver = SelectDriver(modelName)
	if imei != "" {
		s.imei = imei
	}
	s.imeiProbed = true
	s.atFailStreak = 0
	s.stateMu.Unlock()
	s.configureSMSModeLocked(ctx)
	return true
}

func (s *SlotSession) execATOKLocked(ctx context.Context, cmd string, timeout time.Duration) (string, bool, error) {
	resp, err := s.wire.ExecAT(ctx, cmd, timeout)
	if err != nil {
		return resp, false, err
	}
	done, ok := hasCompleteATFinalResponse(resp)
	return resp, done && ok, nil
}

func (s *SlotSession) queryIMEILocked(ctx context.Context) string {
	for _, cmd := range []string{"AT+CGSN=1", "AT+CGSN", "AT+GSN"} {
		if r, err := s.wire.ExecAT(ctx, cmd, 1500*time.Millisecond); err == nil {
			if imei := parseIMEI(r); imei != "" {
				return imei
			}
		}
	}
	return ""
}

// queryICCIDLocked queries SIM ICCID using the active modem driver's ordered AT dialect list
// (e.g. ML307: MCCID->ICCID->CCID; CLM920: CCID->ICCID->MCCID; Quectel: QCCID->CCID->ICCID).
func (s *SlotSession) queryICCIDLocked(ctx context.Context) (iccid string, rawResp string, cmdUsed string) {
	cmds := s.CurrentDriver().ICCIDCommands()
	if len(cmds) == 0 {
		cmds = []string{"AT+CCID", "AT+ICCID", "AT+QCCID", "AT+MCCID"}
	}
	var lastResp, lastCmd string
	for _, cmd := range cmds {
		resp, err := s.wire.ExecAT(ctx, cmd, 2500*time.Millisecond)
		if err != nil {
			continue
		}
		lastResp = resp
		lastCmd = cmd
		if parsed := parseICCID(resp); parsed != "" {
			return parsed, resp, cmd
		}
	}
	return "", lastResp, lastCmd
}

func parseSupportedCPMSStorages(resp string) []string {
	upper := strings.ToUpper(resp)
	preferred := []string{"ME", "SM", "MT"}
	var found []string
	for _, st := range preferred {
		if strings.Contains(upper, `"`+st+`"`) {
			found = append(found, st)
		}
	}
	if len(found) == 0 {
		return preferred
	}
	return found
}

func parseActiveCPMSStorage(resp string) string {
	for _, rawLine := range strings.Split(strings.ReplaceAll(resp, "\r", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		if !strings.HasPrefix(strings.ToUpper(line), "+CPMS:") {
			continue
		}
		rest := strings.TrimSpace(line[6:])
		parts := strings.Split(rest, ",")
		if len(parts) > 0 {
			st := strings.Trim(strings.TrimSpace(parts[0]), `"`)
			if st != "" {
				return strings.ToUpper(st)
			}
		}
	}
	return ""
}

func (s *SlotSession) configureSMSModeLocked(ctx context.Context) (bool, bool) {
	_, _ = s.wire.ExecAT(ctx, "AT+CMEE=2", 1500*time.Millisecond)

	var notes []string
	_, cmgfOK, _ := s.execATOKLocked(ctx, "AT+CMGF=0", 1500*time.Millisecond)
	if !cmgfOK {
		notes = append(notes, "PDU 模式 (AT+CMGF=0) 配置失败")
	}

	candidates := []string{"ME", "SM", "MT"}
	var physStorages []string
	if probeResp, ok, _ := s.execATOKLocked(ctx, "AT+CPMS=?", 1500*time.Millisecond); ok {
		candidates = parseSupportedCPMSStorages(probeResp)
		physStorages = extractPhysicalCPMSStorages(probeResp)
	}

	activeStorage := ""
	for _, st := range candidates {
		cmd := fmt.Sprintf(`AT+CPMS="%s","%s","%s"`, st, st, st)
		if _, ok, _ := s.execATOKLocked(ctx, cmd, 2*time.Second); ok {
			activeStorage = st
			break
		}
	}
	if readback, ok, _ := s.execATOKLocked(ctx, "AT+CPMS?", 1500*time.Millisecond); ok {
		if parsed := parseActiveCPMSStorage(readback); parsed != "" {
			activeStorage = parsed
		}
	}
	if activeStorage == "" {
		notes = append(notes, "短信存储位置 (AT+CPMS) 配置失败")
	}

	_, cnmiOK, _ := s.execATOKLocked(ctx, "AT+CNMI=2,1,0,0,0", 1500*time.Millisecond)
	if !cnmiOK {
		_, cnmiOK, _ = s.execATOKLocked(ctx, "AT+CNMI=2,1", 1500*time.Millisecond)
	}
	if !cnmiOK {
		notes = append(notes, "新短信主动上报 (AT+CNMI) 未接受，已退回定时轮询收信")
	}

	readyNote := strings.Join(notes, "；")
	smsSendReady := cmgfOK
	smsRecvReady := cmgfOK && activeStorage != ""
	s.forceDualSMSScan.Store(true)

	s.stateMu.Lock()
	prevNote := s.smsReadyNote
	s.smsSendReady = smsSendReady
	s.smsRecvReady = smsRecvReady
	s.smsStorage = activeStorage
	if len(physStorages) > 0 {
		s.smsStorages = physStorages
	}
	s.smsReadyNote = readyNote
	s.stateMu.Unlock()

	if !s.IsIdentityProvisional() {
		if readyNote != "" && readyNote != prevNote {
			s.logWarn("短信收发初始化存在异常: " + readyNote)
		} else if readyNote == "" && prevNote != "" && smsRecvReady {
			s.logInfo("短信收发初始化已恢复就绪 (存储分区: " + activeStorage + ")")
		}
	}
	return smsSendReady, smsRecvReady
}

func (s *SlotSession) refreshIdentityLocked(ctx context.Context) bool {
	atAlive := false
	for attempt := 0; attempt < 2; attempt++ {
		if ping, err := s.wire.ExecAT(ctx, "AT", 2*time.Second); err == nil && strings.Contains(ping, "OK") {
			atAlive = true
			break
		}
		select {
		case <-time.After(250 * time.Millisecond):
		case <-ctx.Done():
			return false
		}
	}
	if !atAlive {
		s.stateMu.Lock()
		s.atFailStreak++
		streak := s.atFailStreak
		s.stateMu.Unlock()
		if streak >= 3 {
			if s.bridge.IsDirect() {
				s.logWarn("USB 直连模组连续 3 次无 AT 响应，尝试重新握手恢复")
			} else {
				s.logWarn("模组连续无 AT 响应，触发硬件自愈重启")
			}
			if !s.probeAndInitLocked(ctx, true) {
				return false
			}
		} else {
			return false
		}
	}

	s.stateMu.Lock()
	s.atFailStreak = 0
	needIMEI := s.imei == "" && !s.imeiProbed
	s.imeiProbed = true
	esimActive := s.esimSupported
	esimUnknown := s.esimState == "" || s.esimState == model.CapabilityUnknown
	expectedEsimICCID := strings.TrimRight(strings.TrimSpace(s.iccid), "Ff")
	s.stateMu.Unlock()

	imei := ""
	if needIMEI {
		imei = s.queryIMEILocked(ctx)
	}

	cpinResp, cpinErr := s.wire.ExecAT(ctx, "AT+CPIN?", 2*time.Second)
	cpinReady := cpinErr == nil && strings.Contains(strings.ToUpper(cpinResp), "READY")
	cpinLower := strings.ToLower(cpinResp)
	explicitCardNotInserted := cpinErr == nil && (strings.Contains(cpinLower, "sim not inserted") ||
		strings.Contains(cpinLower, "sim not present") ||
		strings.Contains(cpinLower, "+cme error: 10"))

	simRemoved := cpinErr == nil && isSIMAbsentResponse(cpinResp) && !esimActive
	if esimActive && explicitCardNotInserted {
		// Distinguish an ejected removable eUICC card (9eSIM/ESTK/小白卡) from an inserted eUICC with all profiles disabled.
		if probeErr := s.esimClient.Probe(ctx); probeErr != nil {
			simRemoved = true
			esimActive = false
			s.stateMu.Lock()
			s.esimSupported = false
			s.esimState = model.CapabilityUnknown
			s.eid = ""
			s.esimInfo = esim.EUICCInfo{}
			s.activeProfileHint = ""
			s.stateMu.Unlock()
		}
	}
	// On an eUICC, switching to an invalid/expired/uninitialized profile can leave AT+CPIN? non-READY
	// while the modem still serves stale ICCID / AT+CNUM values from the previous profile.
	// Retry eSIM capability & profile sync if initial cold-boot probe hit a transient SIM-busy state.
	if !esimActive && esimUnknown && !simRemoved && cpinReady {
		if s.syncEsimProfilesLocked(ctx) == nil {
			s.stateMu.RLock()
			esimActive = s.esimSupported
			expectedEsimICCID = strings.TrimRight(strings.TrimSpace(s.iccid), "Ff")
			s.stateMu.RUnlock()
		}
	}
	esimSimUnavailable := esimActive && !cpinReady && !simRemoved

	iccid := ""
	imsi := ""
	oper := ""
	cnum := ""
	csca := ""
	if !simRemoved && !esimSimUnavailable {
		iccid, _, _ = s.queryICCIDLocked(ctx)
		normICCID := strings.TrimRight(strings.TrimSpace(iccid), "Ff")
		if esimActive && normICCID != "" && expectedEsimICCID != "" && !strings.EqualFold(normICCID, expectedEsimICCID) {
			// Removable eUICC card may have been hot-swapped for a physical SIM / another eUICC, or profile switched externally.
			syncErr := s.syncEsimProfilesLocked(ctx)
			if syncErr == nil {
				s.stateMu.RLock()
				expectedEsimICCID = strings.TrimRight(strings.TrimSpace(s.iccid), "Ff")
				esimActive = s.esimSupported
				s.stateMu.RUnlock()
			} else if errors.Is(syncErr, esim.ErrEUICCNotPresent) || errors.Is(syncErr, esim.ErrAPDUUnsupported) {
				esimActive = false
				expectedEsimICCID = ""
				s.stateMu.Lock()
				s.esimSupported = false
				s.esimState = model.CapabilityUnsupported
				s.eid = ""
				s.esimInfo = esim.EUICCInfo{}
				s.activeProfileHint = ""
				s.stateMu.Unlock()
				_, _ = s.store.ReplaceTerminalEsimProfiles(model.TerminalEsimProfilesRequest{DeviceID: s.deviceID})
			}
		}
		// When eUICC already reported an authoritative active ICCID, only trust AT+CNUM/IMSI/COPS/CSCA
		// if AT+MCCID confirms the modem SIM stack is actually reading that same profile.
		esimICCIDMismatch := esimActive && expectedEsimICCID != "" && (normICCID == "" || !strings.EqualFold(normICCID, expectedEsimICCID))
		if !esimICCIDMismatch {
			if r, err := s.wire.ExecAT(ctx, "AT+CIMI", 2500*time.Millisecond); err == nil {
				imsi = parseIMSI(r)
			}
			if r, err := s.wire.ExecAT(ctx, "AT+COPS?", 4*time.Second); err == nil {
				oper = parseOperator(r)
			}
			if r, err := s.wire.ExecAT(ctx, "AT+CNUM", 2500*time.Millisecond); err == nil {
				cnum = parseCNUM(r)
			}
			if r, err := s.wire.ExecAT(ctx, "AT+CSCA?", 2500*time.Millisecond); err == nil {
				csca = parseCSCA(r)
			}
		} else {
			iccid = ""
		}
	}
	csq := 99
	if r, err := s.wire.ExecAT(ctx, "AT+CSQ", 2500*time.Millisecond); err == nil {
		csq = parseCSQ(r)
	}
	rssi := 0
	if csq >= 0 && csq <= 31 {
		rssi = -113 + 2*csq
	}

	s.stateMu.Lock()
	prevICCID := strings.TrimRight(strings.TrimSpace(s.iccid), "Ff")
	if imei != "" {
		s.imei = imei
	}
	if simRemoved {
		s.simAbsent = true
		s.iccid = ""
		s.imsi = ""
		s.operator = ""
		s.csca = ""
		s.detectedPhone = ""
	} else {
		s.simAbsent = false
		if iccid != "" && s.iccid != "" && !strings.EqualFold(strings.TrimRight(iccid, "Ff"), strings.TrimRight(s.iccid, "Ff")) {
			s.detectedPhone = ""
		}
		if iccid != "" && (!esimActive || expectedEsimICCID == "") {
			s.iccid = iccid
		}
		s.imsi = imsi
		s.operator = oper
		s.csca = csca
		s.detectedPhone = cnum
	}
	s.csq = csq
	s.rssi = rssi
	nextICCID := strings.TrimRight(strings.TrimSpace(s.iccid), "Ff")
	devID := s.deviceID
	rawNextICCID := s.iccid
	s.stateMu.Unlock()

	if nextICCID != "" && !strings.EqualFold(prevICCID, nextICCID) {
		s.forceDualSMSScan.Store(true)
		if prevICCID != "" {
			select {
			case s.smsWakeCh <- struct{}{}:
			default:
			}
		}
	}
	if prevICCID != "" && !strings.EqualFold(prevICCID, nextICCID) && !s.authSwitchInProgress.Load() {
		s.notifyProfileSwitched(devID, rawNextICCID, true)
	}
	return true
}

func (s *SlotSession) syncEsimProfilesLocked(ctx context.Context) error {
	if err := s.esimClient.Probe(ctx); err != nil {
		s.stateMu.Lock()
		if errors.Is(err, esim.ErrAPDUUnsupported) {
			// Only mark unsupported when firmware explicitly rejects APDU AT commands and was not previously verified.
			if s.simAPDUState != model.CapabilitySupported {
				s.simAPDUState = model.CapabilityUnsupported
			}
			if s.esimState != model.CapabilitySupported {
				s.esimSupported = false
				s.esimState = model.CapabilityUnsupported
			}
		} else {
			// Transient timeout, USB disconnect, or SIM-busy must never downgrade capabilities to unsupported;
			// preserve previously verified support or report unknown.
			if s.simAPDUState == "" {
				s.simAPDUState = model.CapabilityUnknown
			}
			if s.esimState == "" {
				s.esimState = model.CapabilityUnknown
			}
		}
		s.stateMu.Unlock()
		return err
	}

	s.stateMu.Lock()
	s.simAPDUState = model.CapabilitySupported
	simAbsent := s.simAbsent
	s.stateMu.Unlock()

	profiles, err := s.esimClient.ListProfiles(ctx)
	if err != nil {
		markProfilesMissing := !simAbsent && errors.Is(err, esim.ErrEUICCNotPresent)
		s.stateMu.Lock()
		if markProfilesMissing {
			s.esimSupported = false
			s.esimState = model.CapabilityUnsupported
			s.eid = ""
			s.esimInfo = esim.EUICCInfo{}
			s.activeProfileHint = ""
		} else if s.esimState != model.CapabilitySupported {
			s.esimSupported = false
			s.esimState = model.CapabilityUnknown
		}
		s.stateMu.Unlock()
		if markProfilesMissing {
			_, _ = s.store.ReplaceTerminalEsimProfiles(model.TerminalEsimProfilesRequest{DeviceID: s.deviceID})
		}
		s.logWarn("esim profile sync failed: " + err.Error())
		return err
	}
	eid, _ := s.esimClient.GetEID(ctx)
	info, _ := s.esimClient.GetInfo(ctx)

	inputs := make([]model.TerminalEsimProfileInput, 0, len(profiles))
	activeICCID := ""
	activeProvider := ""
	activeHint := ""
	for _, p := range profiles {
		inputs = append(inputs, model.TerminalEsimProfileInput{
			ICCID:       p.ICCID,
			AID:         p.AID,
			Nickname:    p.Nickname,
			Provider:    p.ServiceProviderName,
			ProfileName: p.ProfileName,
			State:       p.State,
		})
		if p.State == "enabled" && p.ICCID != "" {
			activeICCID = p.ICCID
			activeProvider = p.ServiceProviderName
			activeHint = strings.TrimSpace(p.ServiceProviderName + " " + p.ProfileName + " " + p.Nickname)
		}
	}

	s.stateMu.Lock()
	s.esimSupported = true
	s.esimState = model.CapabilitySupported
	if eid != "" {
		s.eid = eid
	}
	s.esimInfo = info
	if activeICCID != "" {
		iccidChanged := !strings.EqualFold(strings.TrimRight(s.iccid, "Ff"), strings.TrimRight(activeICCID, "Ff"))
		s.simAbsent = false
		s.iccid = activeICCID
		s.activeProfileHint = activeHint
		if iccidChanged {
			// Clear previous profile's cached identity before any concurrent heartbeat fires.
			s.imsi = ""
			s.operator = ""
			s.csca = ""
			s.detectedPhone = ""
		}
		if s.operator == "" && activeProvider != "" {
			s.operator = activeProvider
		}
	} else {
		// All eSIM profiles are disabled/deleted — clear active SIM identity
		s.simAbsent = true
		s.iccid = ""
		s.imsi = ""
		s.operator = ""
		s.activeProfileHint = ""
		s.csca = ""
		s.detectedPhone = ""
	}
	s.stateMu.Unlock()

	_, err = s.store.ReplaceTerminalEsimProfiles(model.TerminalEsimProfilesRequest{
		DeviceID: s.deviceID,
		Profiles: inputs,
	})
	return err
}

func (s *SlotSession) pushHeartbeat() {
	if s.IsIdentityProvisional() {
		return
	}
	info := s.bridge.Info()
	caps := s.Capabilities()
	s.stateMu.RLock()
	deviceID := s.deviceID
	profileSMSC := s.store.ActiveProfileSMSC(deviceID, s.iccid)
	carrierHint := strings.TrimSpace(s.activeProfileHint + " " + s.operator)
	resolvedSMSC, _ := smsc.ResolveWithProvider(profileSMSC, s.csca, carrierHint, s.imsi)
	if s.simAbsent {
		resolvedSMSC = ""
	}
	phoneForDevice := ""
	if !s.esimSupported {
		phoneForDevice = s.detectedPhone
	}
	hwModel := fmt.Sprintf("%s · %s Slot %d", s.modemModel, s.bridge.PortName(), s.slotIndex)
	if s.bridge.IsDirect() {
		hwModel = fmt.Sprintf("%s · %s USB直连", s.modemModel, s.bridge.PortName())
	}
	req := model.TerminalHeartbeatRequest{
		DeviceID:                   deviceID,
		FirmwareVersion:            info.Firmware,
		HardwareModel:              hwModel,
		SerialPort:                 s.bridge.PortName(),
		BridgeID:                   info.BridgeID,
		Slot:                       s.slotIndex,
		Capabilities:               &caps,
		IMEI:                       s.imei,
		IMSI:                       s.imsi,
		SMSC:                       resolvedSMSC,
		ICCID:                      s.iccid,
		EID:                        s.eid,
		EsimProfileVersion:         s.esimInfo.ProfileVersion,
		EsimSVN:                    s.esimInfo.SVN,
		EsimFirmwareVersion:        s.esimInfo.FirmwareVersion,
		EsimGlobalPlatformVersion:  s.esimInfo.GlobalPlatformVersion,
		EsimCategory:               s.esimInfo.Category,
		EsimSASAccreditationNumber: s.esimInfo.SASAccreditationNumber,
		EsimInstalledApplications:  s.esimInfo.InstalledApplications,
		EsimFreeNVMemory:           s.esimInfo.FreeNonVolatileMemory,
		EsimFreeVolatileMemory:     s.esimInfo.FreeVolatileMemory,
		Operator:                   s.operator,
		PhoneNumber:                phoneForDevice,
		DetectedPhoneNumber:        s.detectedPhone,
		ClearSIMIdentity:           s.simAbsent,
		CellularRSSI:               s.rssi,
		CellularCSQ:                s.csq,
		FreeHeapKB:                 int(info.FreeHeap / 1024),
		Uptime:                     fmt.Sprintf("%ds", info.UptimeMs/1000),
	}
	s.stateMu.RUnlock()

	_, _ = s.store.Heartbeat(req)
}

func (s *SlotSession) scanStoredSMSLocked(ctx context.Context) {
	s.stateMu.RLock()
	needSMSReinit := (!s.smsRecvReady || s.smsStorage == "") && s.imeiProbed && !s.simAbsent
	s.stateMu.RUnlock()
	if needSMSReinit {
		s.configureSMSModeLocked(ctx)
	}

	if _, ok, _ := s.execATOKLocked(ctx, "AT+CMGF=0", 1500*time.Millisecond); !ok {
		s.stateMu.Lock()
		s.smsSendReady = false
		s.smsRecvReady = false
		if s.smsReadyNote == "" {
			s.smsReadyNote = "PDU 模式 (AT+CMGF=0) 配置失败"
		}
		s.stateMu.Unlock()
		return
	}

	cpmsResp, cpmsQueryOK, _ := s.execATOKLocked(ctx, "AT+CPMS?", 1500*time.Millisecond)
	var cpmsStatus cpmsReadStatus
	if cpmsQueryOK {
		cpmsStatus = parseCPMSReadStatus(cpmsResp)
	}

	s.stateMu.RLock()
	configuredStorage := strings.ToUpper(strings.TrimSpace(s.smsStorage))
	supportedStorages := append([]string(nil), s.smsStorages...)
	s.stateMu.RUnlock()

	preferred := configuredStorage
	if preferred == "" && cpmsStatus.HasLine && cpmsStatus.Mem1.Storage != "" {
		preferred = cpmsStatus.Mem1.Storage
	}

	altStorage := ""
	switch preferred {
	case "ME":
		altStorage = "SM"
	case "SM":
		altStorage = "ME"
	}

	isStorageSupported := func(st string) bool {
		if st == "" {
			return false
		}
		if strings.EqualFold(cpmsStatus.Mem1.Storage, st) ||
			strings.EqualFold(cpmsStatus.Mem2.Storage, st) ||
			strings.EqualFold(cpmsStatus.Mem3.Storage, st) {
			return true
		}
		if len(supportedStorages) > 0 {
			for _, sup := range supportedStorages {
				if strings.EqualFold(sup, st) {
					return true
				}
			}
			return false
		}
		return cpmsStatus.HasLine
	}

	cpmsDrifted := false
	altHasUsedInCPMS := false
	if cpmsStatus.HasLine && preferred != "" {
		for _, slot := range []cpmsSlotInfo{cpmsStatus.Mem1, cpmsStatus.Mem2, cpmsStatus.Mem3} {
			if slot.Storage != "" && !strings.EqualFold(slot.Storage, preferred) {
				cpmsDrifted = true
			}
			if altStorage != "" && strings.EqualFold(slot.Storage, altStorage) && slot.Used > 0 {
				altHasUsedInCPMS = true
			}
		}
	}

	forceDual := s.forceDualSMSScan.Swap(false)
	scanSeq := s.smsScanSeq.Add(1)
	hasPendingMultipart := len(s.concatFirstSeen) > 0 || len(s.ambiguousConcatLogged) > 0
	inspectAlt := cpmsStatus.HasLine && altStorage != "" && isStorageSupported(altStorage) &&
		(forceDual || cpmsDrifted || altHasUsedInCPMS || hasPendingMultipart || scanSeq%4 == 0)

	currentMem1 := ""
	if cpmsStatus.HasLine && cpmsStatus.Mem1.Storage != "" {
		currentMem1 = cpmsStatus.Mem1.Storage
	}
	needFullRestore := cpmsDrifted

	selectReadStorage := func(target string) (used int, total int, ok bool) {
		if target == "" || !cpmsStatus.HasLine {
			return -1, -1, true
		}
		if strings.EqualFold(currentMem1, target) {
			if strings.EqualFold(cpmsStatus.Mem1.Storage, target) {
				return cpmsStatus.Mem1.Used, cpmsStatus.Mem1.Total, true
			}
			return -1, -1, true
		}
		wResp, wOK, _ := s.execATOKLocked(ctx, fmt.Sprintf(`AT+CPMS="%s"`, target), 2*time.Second)
		if !wOK {
			wResp, wOK, _ = s.execATOKLocked(ctx, fmt.Sprintf(`AT+CPMS="%s","%s","%s"`, target, target, target), 2*time.Second)
			if wOK {
				needFullRestore = true
			}
		}
		if !wOK {
			return -1, -1, false
		}
		if u1, t1, hasLine := parseCPMSWriteCounts(wResp); hasLine {
			currentMem1 = target
			return u1, t1, true
		}
		rbResp, rbOK, _ := s.execATOKLocked(ctx, "AT+CPMS?", 1500*time.Millisecond)
		if rbOK {
			if rb := parseCPMSReadStatus(rbResp); rb.HasLine && strings.EqualFold(rb.Mem1.Storage, target) {
				currentMem1 = target
				return rb.Mem1.Used, rb.Mem1.Total, true
			}
		}
		return -1, -1, false
	}

	defer func() {
		if !cpmsStatus.HasLine || preferred == "" {
			return
		}
		if needFullRestore || !strings.EqualFold(currentMem1, preferred) {
			cmd := fmt.Sprintf(`AT+CPMS="%s","%s","%s"`, preferred, preferred, preferred)
			if _, ok, _ := s.execATOKLocked(ctx, cmd, 2*time.Second); ok {
				currentMem1 = preferred
			} else if !strings.EqualFold(currentMem1, preferred) {
				if _, ok1, _ := s.execATOKLocked(ctx, fmt.Sprintf(`AT+CPMS="%s"`, preferred), 2*time.Second); ok1 {
					currentMem1 = preferred
				}
			}
		}
		if cpmsDrifted {
			// Re-apply +CNMI URC forwarding when firmware events (such as CLM920 "SMS DONE") reset CPMS to ("ME","ME","SM").
			if _, ok, _ := s.execATOKLocked(ctx, "AT+CNMI=2,1,0,0,0", 1500*time.Millisecond); !ok {
				_, _, _ = s.execATOKLocked(ctx, "AT+CNMI=2,1", 1500*time.Millisecond)
			}
		}
	}()

	type taggedCMGLEntry struct {
		Storage string
		cmglEntry
	}
	var entries []taggedCMGLEntry

	primaryTarget := ""
	if cpmsStatus.HasLine {
		primaryTarget = preferred
	}
	if _, _, ok := selectReadStorage(primaryTarget); ok {
		resp, err := s.wire.ExecAT(ctx, "AT+CMGL=4", 15*time.Second)
		if err != nil {
			return
		}
		for _, e := range parseCMGL(resp) {
			entries = append(entries, taggedCMGLEntry{Storage: primaryTarget, cmglEntry: e})
		}
	}

	if inspectAlt {
		if u1, t1, ok := selectReadStorage(altStorage); ok {
			needAltCMGL := forceDual || cpmsDrifted || altHasUsedInCPMS || hasPendingMultipart || !(u1 == 0 && t1 > 0)
			if needAltCMGL {
				if altResp, err := s.wire.ExecAT(ctx, "AT+CMGL=4", 15*time.Second); err == nil {
					for _, e := range parseCMGL(altResp) {
						entries = append(entries, taggedCMGLEntry{Storage: altStorage, cmglEntry: e})
					}
				}
			}
		}
	}

	if len(entries) == 0 {
		clear(s.concatFirstSeen)
		clear(s.ambiguousConcatLogged)
		return
	}

	deleteStoredSMS := func(storage string, index int) {
		if storage != "" && cpmsStatus.HasLine {
			if _, _, ok := selectReadStorage(storage); !ok {
				s.logWarn(fmt.Sprintf("切换短信存储分区 %s 失败，跳过删除 index=%d 以免误删其他分区短信", storage, index))
				return
			}
		}
		_, _ = s.wire.ExecAT(ctx, fmt.Sprintf("AT+CMGD=%d", index), 5*time.Second)
	}

	formatLoc := func(storage string, index int) string {
		if storage == "" {
			return fmt.Sprintf("index=%d", index)
		}
		return fmt.Sprintf("storage=%s index=%d", storage, index)
	}

	type partRecord struct {
		storage string
		index   int
		msg     pdu.DeliveredSMS
	}
	type concatBaseKey struct {
		Sender string
		Ref    int
		Total  int
	}
	byBase := make(map[concatBaseKey][]partRecord)
	now := time.Now()

	for _, entry := range entries {
		// Only process incoming SMS: 0=REC UNREAD, 1=REC READ
		if entry.Stat != 0 && entry.Stat != 1 {
			continue
		}
		decoded, decErr := pdu.DecodeDeliver(entry.PDU)
		if decErr != nil {
			s.logWarn(fmt.Sprintf("PDU 解码失败 %s: %v", formatLoc(entry.Storage, entry.Index), decErr))
			continue
		}
		rawTS := decoded.Timestamp
		if normTS, adjusted := pdu.NormalizeSCTSTimestamp(rawTS, now, time.Local); adjusted {
			decoded.Timestamp = normTS
			if !rawTS.IsZero() {
				s.logInfo(fmt.Sprintf("SMS SCTS 时间异常已校正 %s: raw=%s -> %s",
					formatLoc(entry.Storage, entry.Index), rawTS.Format(time.RFC3339), normTS.Format(time.RFC3339)))
			}
		} else {
			decoded.Timestamp = normTS
		}

		if decoded.Concat.Total <= 1 || decoded.Concat.Part <= 0 || decoded.Concat.Part > decoded.Concat.Total {
			sum := sha1.Sum([]byte(entry.PDU))
			msgID := fmt.Sprintf("%s-%s", s.deviceID, hex.EncodeToString(sum[:6]))
			if _, _, storeErr := s.store.StoreTerminalSMS(model.TerminalSMSRequest{
				DeviceID:          s.deviceID,
				TerminalMessageID: msgID,
				ICCID:             s.ICCID(),
				Sender:            decoded.Sender,
				Body:              decoded.Body,
				Timestamp:         decoded.Timestamp,
				ConcatInfo:        "1/1",
			}); storeErr == nil {
				deleteStoredSMS(entry.Storage, entry.Index)
			} else {
				s.logWarn(fmt.Sprintf("短信持久化失败 %s，保留模组原件待重试: %v", formatLoc(entry.Storage, entry.Index), storeErr))
			}
			continue
		}

		base := concatBaseKey{Sender: decoded.Sender, Ref: decoded.Concat.Ref, Total: decoded.Concat.Total}
		byBase[base] = append(byBase[base], partRecord{storage: entry.Storage, index: entry.Index, msg: decoded})
	}

	// Partition segments of the same (Sender, Ref, Total) into time-connected windows separated by
	// > multipartClusterMaxSpan. Within any single time window, if a part number appears more than
	// once (e.g. interleaved A1, B1, B2, A2 at the same second), multiple valid pairings exist and
	// modem slot order cannot prove ownership: preserve the raw segments on the modem, mark ambiguity,
	// and never forward a guessed stitch or delete the original segments.
	type concatCluster struct {
		key     concatKey
		records []partRecord
	}
	var allClusters []concatCluster
	activeKeys := make(map[concatKey]struct{})
	activeAmbiguous := make(map[string]struct{})
	if s.ambiguousConcatLogged == nil {
		s.ambiguousConcatLogged = make(map[string]struct{})
	}
	for base, recs := range byBase {
		sort.SliceStable(recs, func(i, j int) bool {
			if !recs[i].msg.Timestamp.Equal(recs[j].msg.Timestamp) {
				return recs[i].msg.Timestamp.Before(recs[j].msg.Timestamp)
			}
			if recs[i].storage != recs[j].storage {
				return recs[i].storage < recs[j].storage
			}
			return recs[i].index < recs[j].index
		})
		var windows [][]partRecord
		for _, rec := range recs {
			if len(windows) == 0 {
				windows = append(windows, []partRecord{rec})
				continue
			}
			lastWin := windows[len(windows)-1]
			prev := lastWin[len(lastWin)-1]
			if !prev.msg.Timestamp.IsZero() && !rec.msg.Timestamp.IsZero() && rec.msg.Timestamp.Sub(prev.msg.Timestamp) > multipartClusterMaxSpan {
				windows = append(windows, []partRecord{rec})
			} else {
				windows[len(windows)-1] = append(lastWin, rec)
			}
		}

		for _, win := range windows {
			partCounts := make(map[int]int, len(win))
			hasDuplicatePart := false
			for _, rec := range win {
				partCounts[rec.msg.Concat.Part]++
				if partCounts[rec.msg.Concat.Part] > 1 {
					hasDuplicatePart = true
				}
			}
			if hasDuplicatePart {
				segTokens := make([]string, 0, len(win))
				for _, rec := range win {
					if rec.storage != "" {
						segTokens = append(segTokens, fmt.Sprintf("%s:idx=%d(part=%d/%d)", rec.storage, rec.index, rec.msg.Concat.Part, rec.msg.Concat.Total))
					} else {
						segTokens = append(segTokens, fmt.Sprintf("idx=%d(part=%d/%d)", rec.index, rec.msg.Concat.Part, rec.msg.Concat.Total))
					}
				}
				sig := fmt.Sprintf("%s|%d|%d|%s", base.Sender, base.Ref, base.Total, strings.Join(segTokens, ","))
				activeAmbiguous[sig] = struct{}{}
				if _, already := s.ambiguousConcatLogged[sig]; !already {
					s.ambiguousConcatLogged[sig] = struct{}{}
					s.logWarn(fmt.Sprintf("长短信分片存在多种合法配对歧义，已保留模组原始分片且未拼接转发/删除: sender=%s ref=%d total=%d segments=[%s]",
						base.Sender, base.Ref, base.Total, strings.Join(segTokens, ", ")))
				}
				continue
			}

			anchorUnix := int64(0)
			if !win[0].msg.Timestamp.IsZero() {
				anchorUnix = win[0].msg.Timestamp.UTC().Unix()
			}
			firstStorage := win[0].storage
			firstIndex := win[0].index
			for _, r := range win[1:] {
				if r.storage < firstStorage || (r.storage == firstStorage && r.index < firstIndex) {
					firstStorage = r.storage
					firstIndex = r.index
				}
			}
			key := concatKey{
				Sender:            base.Sender,
				Ref:               base.Ref,
				Total:             base.Total,
				ClusterAnchorUnix: anchorUnix,
				FirstStorage:      firstStorage,
				FirstIndex:        firstIndex,
			}
			activeKeys[key] = struct{}{}
			allClusters = append(allClusters, concatCluster{key: key, records: win})
		}
	}

	for sig := range s.ambiguousConcatLogged {
		if _, active := activeAmbiguous[sig]; !active {
			delete(s.ambiguousConcatLogged, sig)
		}
	}

	for seenKey := range s.concatFirstSeen {
		if _, active := activeKeys[seenKey]; !active {
			delete(s.concatFirstSeen, seenKey)
		}
	}

	for _, cl := range allClusters {
		key := cl.key
		records := cl.records
		firstSeen, ok := s.concatFirstSeen[key]
		if !ok {
			firstSeen = now
			s.concatFirstSeen[key] = firstSeen
		}

		parts := make(map[int]partRecord, key.Total)
		for _, rec := range records {
			if _, exists := parts[rec.msg.Concat.Part]; !exists {
				parts[rec.msg.Concat.Part] = rec
			}
		}

		// Always base orphan expiration on how long WE have waited since first seeing this group locally
		// (firstSeen), never on carrier SCTS age: queued/offline/roaming multipart SMS often carry an
		// SCTS hours or days in the past while their segments stream over the air seconds apart.
		expiredOrphan := len(parts) < key.Total && now.Sub(firstSeen) >= orphanSegmentMaxAge
		if len(parts) < key.Total && !expiredOrphan {
			// Leave incomplete multipart segments in modem storage briefly until remaining parts arrive
			continue
		}

		ordered := make([]pdu.DeliveredSMS, 0, key.Total)
		usedRecords := make([]partRecord, 0, len(parts))
		var hashInput strings.Builder
		var firstTS time.Time
		for partNum := 1; partNum <= key.Total; partNum++ {
			rec, present := parts[partNum]
			if !present {
				missing := fmt.Sprintf("[缺失第%d/%d段]", partNum, key.Total)
				ordered = append(ordered, pdu.DeliveredSMS{Body: missing})
				hashInput.WriteString(missing)
				continue
			}
			if firstTS.IsZero() {
				firstTS = rec.msg.Timestamp
			}
			ordered = append(ordered, rec.msg)
			usedRecords = append(usedRecords, rec)
			hashInput.WriteString(rec.msg.Body)
		}
		fullBody := pdu.StitchMultipartBodies(ordered)
		tsToken := ""
		if !firstTS.IsZero() {
			tsToken = firstTS.UTC().Format(time.RFC3339)
		}
		sum := sha1.Sum([]byte(fmt.Sprintf("%s|%d|%d|%s|%s", key.Sender, key.Ref, key.Total, tsToken, hashInput.String())))
		msgID := fmt.Sprintf("%s-concat-%s", s.deviceID, hex.EncodeToString(sum[:6]))
		concatLabel := fmt.Sprintf("%d/%d", len(parts), key.Total)
		if _, _, storeErr := s.store.StoreTerminalSMS(model.TerminalSMSRequest{
			DeviceID:          s.deviceID,
			TerminalMessageID: msgID,
			ICCID:             s.ICCID(),
			Sender:            key.Sender,
			Body:              fullBody,
			Timestamp:         firstTS,
			ConcatInfo:        concatLabel,
		}); storeErr == nil {
			for _, rec := range usedRecords {
				deleteStoredSMS(rec.storage, rec.index)
			}
			delete(s.concatFirstSeen, key)
		} else {
			s.logWarn(fmt.Sprintf("长短信持久化失败 ref=%d，保留模组原件待重试: %v", key.Ref, storeErr))
		}
	}
}

func (s *SlotSession) waitRegisteredLocked(ctx context.Context, maxWait time.Duration) bool {
	deadline := time.Now().Add(maxWait)
	for {
		if r, err := s.wire.ExecAT(ctx, "AT+CEREG?", 2*time.Second); err == nil && isRegisteredStat(parseRegStat(r, "+CEREG:")) {
			return true
		}
		if r, err := s.wire.ExecAT(ctx, "AT+CREG?", 2*time.Second); err == nil && isRegisteredStat(parseRegStat(r, "+CREG:")) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		select {
		case <-time.After(1 * time.Second):
		case <-ctx.Done():
			return false
		}
	}
}

func (s *SlotSession) sendSMSLocked(ctx context.Context, phone, body, explicitSMSC string) (string, error) {
	sendReady, _ := s.configureSMSModeLocked(ctx)
	if !sendReady {
		return "", &smsSendError{
			outcome: smsOutcomeNotSubmitted,
			err:     errors.New("模组蜂窝短信 PDU 模式 (AT+CMGF=0) 初始化失败，已阻止蜂窝 PDU 提交"),
		}
	}
	if !s.waitRegisteredLocked(ctx, 12*time.Second) {
		return "", &smsSendError{
			outcome: smsOutcomeNotSubmitted,
			err:     errors.New("模组当前未注册蜂窝网络 (AT+CEREG?/AT+CREG? 未就绪)"),
		}
	}

	// Refresh live CSCA & IMSI right before encoding to ensure accurate 4-tier SMSC resolution
	s.refreshIdentityLocked(ctx)
	s.stateMu.RLock()
	iccid := s.iccid
	liveCSCA := s.csca
	imsi := s.imsi
	carrierHint := strings.TrimSpace(s.activeProfileHint + " " + s.operator)
	s.stateMu.RUnlock()

	profileSMSC := strings.TrimSpace(explicitSMSC)
	if profileSMSC == "" {
		profileSMSC = s.store.ActiveProfileSMSC(s.DeviceID(), iccid)
	}
	resolvedSMSC, smscSource := smsc.ResolveWithProvider(profileSMSC, liveCSCA, carrierHint, imsi)
	if resolvedSMSC == "" {
		return "", &smsSendError{
			outcome: smsOutcomeNotSubmitted,
			err:     fmt.Errorf("当前 SIM/eSIM 短信中心号码 (+CSCA) 为空且无法从 IMSI (%s) 自动匹配，请在「eSIM Profile 管理」中填写 SMSC 号码", firstNonEmptyText(imsi, "未知")),
		}
	}

	// Switch temporarily to numeric CMEE=1 so ML307R reports exact 3GPP TS 24.011/27.005 +CMS ERROR codes
	// instead of collapsing network RP-ERROR rejections into "+CMS ERROR: unknown error".
	_, _ = s.wire.ExecAT(ctx, "AT+CMEE=1", 1500*time.Millisecond)
	defer func() {
		_, _ = s.wire.ExecAT(context.Background(), "AT+CMEE=2", 1500*time.Millisecond)
	}()

	type sendAttemptResult struct {
		confirmedParts  int
		totalParts      int
		canFallbackSMSC bool
		err             error
	}
	trySend := func(targetSMSC, source string) sendAttemptResult {
		if strings.TrimSpace(liveCSCA) == "" && strings.HasPrefix(targetSMSC, "+") {
			// Populate volatile/SIM CSCA when EF_SMSP is blank (+CSCA: "",128) for Cat.1 firmwares that check it
			_, _ = s.wire.ExecAT(ctx, fmt.Sprintf(`AT+CSCA="%s",145`, targetSMSC), 2*time.Second)
		}
		ref := uint8(s.concatSeq.Add(1))
		segments, encErr := pdu.EncodeSubmit(phone, body, targetSMSC, ref)
		if encErr != nil {
			return sendAttemptResult{
				err: &smsSendError{
					outcome: smsOutcomeNotSubmitted,
					err:     fmt.Errorf("PDU 编码失败: %w", encErr),
				},
			}
		}
		confirmed := 0
		for _, seg := range segments {
			if _, sendErr := s.wire.SendCMGSPDU(ctx, seg.TPDULength, seg.PDUHex, 45*time.Second); sendErr != nil {
				var rejected *cmgsRejectedError
				explicitlyRejected := errors.As(sendErr, &rejected)
				explained := explainCMSError(sendErr.Error(), imsi, carrierHint)
				if confirmed > 0 {
					return sendAttemptResult{
						confirmedParts:  confirmed,
						totalParts:      seg.Total,
						canFallbackSMSC: false,
						err: &smsSendError{
							outcome: smsOutcomePartialSubmitted,
							err: fmt.Errorf("长短信已确认发送 %d/%d 段，第 %d/%d 段失败 (SMSC=%s [%s]): %s；已停止切换通道/备用 SMSC 以免重复计费",
								confirmed, seg.Total, seg.Part, seg.Total, targetSMSC, source, explained),
						},
					}
				}
				if errors.Is(sendErr, serialmux.ErrClosed) || errors.Is(sendErr, io.EOF) {
					return sendAttemptResult{
						confirmedParts:  0,
						totalParts:      seg.Total,
						canFallbackSMSC: false,
						err: &smsSendError{
							outcome: smsOutcomeTransportDisconnected,
							err: fmt.Errorf("发送第 %d/%d 段期间串口已断开 (SMSC=%s [%s]): %s；结果未知，已停止自动切换通道以免重复计费",
								seg.Part, seg.Total, targetSMSC, source, explained),
						},
					}
				}
				if !explicitlyRejected {
					return sendAttemptResult{
						confirmedParts:  0,
						totalParts:      seg.Total,
						canFallbackSMSC: false,
						err: &smsSendError{
							outcome: smsOutcomeAmbiguousTimeout,
							err: fmt.Errorf("发送第 %d/%d 段结果未知 (SMSC=%s [%s]): %s；已停止自动切换通道/备用 SMSC 以免重复计费",
								seg.Part, seg.Total, targetSMSC, source, explained),
						},
					}
				}
				return sendAttemptResult{
					confirmedParts:  0,
					totalParts:      seg.Total,
					canFallbackSMSC: true,
					err: &smsSendError{
						outcome: smsOutcomeExplicitlyRejected,
						err: fmt.Errorf("发送第 %d/%d 段被短信中心拒绝 (SMSC=%s [%s]): %s",
							seg.Part, seg.Total, targetSMSC, source, explained),
					},
				}
			}
			confirmed++
		}
		return sendAttemptResult{confirmedParts: confirmed, totalParts: len(segments)}
	}

	res := trySend(resolvedSMSC, smscSource)
	if res.err != nil && res.canFallbackSMSC && (smscSource == "provider_dict" || smscSource == "imsi_dict") {
		baseSource := smscSource
		for _, alt := range smsc.AlternateSMSCs(imsi, resolvedSMSC) {
			altSource := baseSource + "_alt"
			altRes := trySend(alt, altSource)
			if altRes.err == nil {
				resolvedSMSC = alt
				smscSource = altSource
				res = altRes
				break
			}
			res = altRes
			if !altRes.canFallbackSMSC {
				break
			}
		}
	}
	if res.err != nil {
		return "", res.err
	}

	segCount := max(1, res.totalParts)
	summary := fmt.Sprintf("短信发送成功 (%d/%d 段, SMSC=%s [%s])", segCount, segCount, resolvedSMSC, smscSource)
	s.logInfo(summary)
	return summary, nil
}

func (s *SlotSession) runCommand(ctx context.Context, cmd model.DeviceCommand) {
	if cmd.ID != "" {
		s.queuedMu.Lock()
		delete(s.queuedIDs, cmd.ID)
		s.queuedMu.Unlock()
	}
	_, _ = s.store.UpdateCommandStatus(cmd.ID, model.TerminalCommandResultRequest{
		DeviceID: s.deviceID,
		Status:   "claimed",
	})

	s.opMu.Lock()
	var status, result string
	if cmd.Type == "send_sms" {
		status, result = s.executeSendSMSCommandLocked(ctx, cmd)
	} else {
		var ok bool
		ok, result = s.executeCommandLocked(ctx, cmd)
		if ok {
			status = "succeeded"
		} else {
			status = "failed"
		}
	}
	s.opMu.Unlock()

	if status == "submitted_unconfirmed" {
		s.logWarn(fmt.Sprintf("命令 %s (%s) 已提交未确认: %s", cmd.ID, cmd.Type, result))
	} else if status != "succeeded" {
		s.logWarn(fmt.Sprintf("命令 %s (%s) 失败: %s", cmd.ID, cmd.Type, result))
	}

	_, _ = s.store.CompleteCommand(cmd.ID, model.TerminalCommandResultRequest{
		DeviceID: s.deviceID,
		Status:   status,
		Result:   result,
	})
	if s.IsActive() {
		s.pushHeartbeat()
	}
}

func (s *SlotSession) executeSendSMSCommandLocked(ctx context.Context, cmd model.DeviceCommand) (string, string) {
	strArg := func(key string) string {
		if cmd.Payload == nil {
			return ""
		}
		v, _ := cmd.Payload[key]
		if sVal, ok := v.(string); ok {
			return strings.TrimSpace(sVal)
		}
		return ""
	}
	phone := strArg("phone")
	body := ""
	if cmd.Payload != nil {
		if rawBody, ok := cmd.Payload["body"].(string); ok {
			body = rawBody
		}
	}
	if phone == "" || strings.TrimSpace(body) == "" {
		return "failed", "missing phone or body"
	}
	targetICCID := strArg("iccid")
	wantNorm := normalizeSessionICCID(targetICCID)

	// If a specific targetICCID is requested and its Resident VoWiFi tunnel is online, send over IMS immediately
	// without waiting for any ongoing temporary SIM card borrow on the physical slot.
	if wantNorm != "" && wantNorm != normalizeSessionICCID(s.ICCID()) {
		if imsMsg, used, hasSender, imsErr := s.invokeIMSSMSSender(ctx, s.DeviceID(), targetICCID, phone, body, true); hasSender && used {
			if imsErr == nil {
				s.logInfo(imsMsg)
				return "succeeded", imsMsg
			}
			if isUnconfirmedSMSError(imsErr) {
				return "submitted_unconfirmed", imsErr.Error() + "；IMS 短信已尝试提交，但未收到运营商确认，请勿立即重复发送"
			}
			return "failed", imsErr.Error()
		}
	}

	// If the physical slot is temporarily borrowing a standby SIM for VoWiFi EAP-AKA authentication,
	// briefly release opMu and wait for the scheduler to finish borrowing and restore the 4G Cellular Anchor
	// so we neither fail closed on the anchor card nor bill the temporarily borrowed SIM when targetICCID=="".
	if s.isSlotBorrowingNow() {
		waitDeadline := time.Now().Add(25 * time.Second)
		s.opMu.Unlock()
		for time.Now().Before(waitDeadline) && s.isSlotBorrowingNow() {
			select {
			case <-time.After(200 * time.Millisecond):
			case <-ctx.Done():
				s.opMu.Lock()
				return "failed", ctx.Err().Error()
			}
		}
		s.opMu.Lock()
		if !s.IsActive() {
			return "failed", "模组插槽已离线"
		}
	}

	slotICCID := s.ICCID()
	slotNorm := normalizeSessionICCID(slotICCID)
	standbyTarget := wantNorm != "" && wantNorm != slotNorm

	if standbyTarget {
		// Target is a background standby eSIM profile: send strictly over its Resident VoWiFi tunnel
		// and NEVER fall back to the physically active cellular SIM (preventing wrong-number/wrong-card billing).
		imsMsg, used, hasSender, imsErr := s.invokeIMSSMSSender(ctx, s.DeviceID(), targetICCID, phone, body, true)
		if !hasSender || !used {
			return "failed", "目标后台 eSIM 号码当前未连接 Wi-Fi Calling，请先连接该号码的 Wi-Fi Calling 或在 eSIM 页面切换至蜂窝启用状态"
		}
		if imsErr == nil {
			s.logInfo(imsMsg)
			return "succeeded", imsMsg
		}
		if isUnconfirmedSMSError(imsErr) {
			return "submitted_unconfirmed", imsErr.Error() + "；IMS 短信已尝试提交，但未收到运营商确认，请勿立即重复发送"
		}
		return "failed", imsErr.Error()
	}

	effectiveICCID := firstNonEmptyText(targetICCID, slotICCID)
	if imsMsg, used, hasSender, imsErr := s.invokeIMSSMSSender(ctx, s.DeviceID(), effectiveICCID, phone, body, true); hasSender && used {
		if imsErr == nil {
			s.logInfo(imsMsg)
			return "succeeded", imsMsg
		}
		if !allowSMSChannelFallback(imsErr) {
			s.logWarn("Wi-Fi Calling 优先发信结果未知，禁止自动回退蜂窝通道: " + imsErr.Error())
			if isUnconfirmedSMSError(imsErr) {
				return "submitted_unconfirmed", imsErr.Error() + "；IMS 短信已尝试提交，但未收到运营商确认，请勿立即重复发送"
			}
			return "failed", imsErr.Error()
		}
		s.logWarn("Wi-Fi Calling 优先发信被明确拒绝或未提交，回退蜂窝通道: " + imsErr.Error())
	}
	msg, err := s.sendSMSLocked(ctx, phone, body, strArg("smsc"))
	if err != nil {
		if allowSMSChannelFallback(err) {
			if imsMsg, used, hasSender, imsErr := s.invokeIMSSMSSender(ctx, s.DeviceID(), effectiveICCID, phone, body, false); hasSender && used {
				if imsErr == nil {
					s.logInfo(imsMsg)
					return "succeeded", imsMsg
				}
				combined := fmt.Sprintf("蜂窝发送失败：%v；IMS 回退结果：%v", err, imsErr)
				if isUnconfirmedSMSError(imsErr) {
					return "submitted_unconfirmed", combined + "（IMS 短信已尝试提交，但未收到运营商确认，请勿立即重复发送）"
				}
				return "failed", combined
			}
		}
		if isUnconfirmedSMSError(err) {
			return "submitted_unconfirmed", err.Error() + "（短信已尝试提交，但未收到运营商确认，请勿立即重复发送）"
		}
		return "failed", err.Error()
	}
	return "succeeded", msg
}

func (s *SlotSession) executeCommandLocked(ctx context.Context, cmd model.DeviceCommand) (bool, string) {
	strArg := func(key string) string {
		if cmd.Payload == nil {
			return ""
		}
		v, _ := cmd.Payload[key]
		if sVal, ok := v.(string); ok {
			return strings.TrimSpace(sVal)
		}
		return ""
	}

	switch cmd.Type {
	case "modem_poweroff", "modem_hardreset", "modem_airplane_toggle",
		"esim_enable_profile", "esim_disable_profile", "esim_delete_profile":
		if s.HasActiveAuthCardHold() {
			return false, "当前插槽正在使用 SIM 卡完成 Wi-Fi Calling 鉴权，请等待几秒鉴权释放后再执行此操作"
		}
	}

	switch cmd.Type {
	case "send_sms":
		status, res := s.executeSendSMSCommandLocked(ctx, cmd)
		return status == "succeeded", res

	case "at_command":
		atCmd := strArg("command")
		if atCmd == "" {
			atCmd = "AT"
		}
		upperCmd := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(atCmd), " ", ""))
		if reason := s.CurrentDriver().BlockedATCommandReason(upperCmd, s.ModemModel()); reason != "" {
			return false, reason
		}
		resp, err := s.wire.ExecAT(ctx, atCmd, 8*time.Second)
		if err != nil {
			return false, err.Error()
		}
		_, ok := hasCompleteATFinalResponse(resp)
		if ok && (strings.HasPrefix(upperCmd, "AT+CPOWD") || strings.HasPrefix(upperCmd, "AT+MSO")) {
			// User explicitly shut down the modem via AT command: sync manual PowerOff to bridge & DB so self-heal will not reboot it
			_ = s.PowerOffSlot(ctx)
		}
		return ok, strings.TrimSpace(resp)

	case "query_signal":
		resp, err := s.wire.ExecAT(ctx, "AT+CSQ", 3*time.Second)
		if err != nil {
			return false, err.Error()
		}
		s.refreshIdentityLocked(ctx)
		_, ok := hasCompleteATFinalResponse(resp)
		return ok, strings.TrimSpace(resp)

	case "query_sim":
		rPin, pinOK, _ := s.execATOKLocked(ctx, "AT+CPIN?", 3*time.Second)
		rImsi, _ := s.wire.ExecAT(ctx, "AT+CIMI", 3*time.Second)
		iccidVal, rIccid, iccidCmd := s.queryICCIDLocked(ctx)
		rCsca, _ := s.wire.ExecAT(ctx, "AT+CSCA?", 3*time.Second)
		s.refreshIdentityLocked(ctx)
		iccidLine := strings.TrimSpace(rIccid)
		if iccidCmd != "" && iccidLine != "" {
			iccidLine = fmt.Sprintf("[%s]\n%s", iccidCmd, iccidLine)
		}
		combined := strings.TrimSpace(strings.Join([]string{
			strings.TrimSpace(rPin),
			strings.TrimSpace(rImsi),
			iccidLine,
			strings.TrimSpace(rCsca),
		}, "\n"))
		if !pinOK {
			return false, combined
		}
		if strings.Contains(strings.ToUpper(rPin), "READY") && iccidVal == "" {
			return false, combined + "\n(SIM 已就绪，但未能读取到 ICCID)"
		}
		return true, combined

	case "query_network":
		r1, _ := s.wire.ExecAT(ctx, "AT+CEREG?", 3*time.Second)
		r2, _ := s.wire.ExecAT(ctx, "AT+COPS?", 5*time.Second)
		s.refreshIdentityLocked(ctx)
		_, ok1 := hasCompleteATFinalResponse(r1)
		_, ok2 := hasCompleteATFinalResponse(r2)
		return ok1 && ok2, strings.TrimSpace(r1) + "\n" + strings.TrimSpace(r2)

	case "query_status":
		s.forceDualSMSScan.Store(true)
		s.refreshIdentityLocked(ctx)
		_ = s.syncEsimProfilesLocked(ctx)
		s.scanStoredSMSLocked(ctx)
		return true, "终端身份、信号、短信存储与 eSIM 状态已刷新"

	case "ping":
		host := strArg("host")
		if host == "" {
			host = "8.8.8.8"
		}
		if !isValidPingHost(host) {
			return false, "invalid ping host: only hostname or IP characters are allowed"
		}
		summary, err := s.runDataKeepaliveLocked(ctx, host, "1KB")
		if err != nil {
			return false, err.Error()
		}
		return true, summary

	case "data_keepalive":
		host := strArg("host")
		if host == "" {
			host = "1.1.1.1"
		}
		if !isValidPingHost(host) {
			return false, "invalid ping host: only hostname or IP characters are allowed"
		}
		mode := strArg("mode")
		summary, err := s.runDataKeepaliveLocked(ctx, host, mode)
		if err != nil {
			return false, err.Error()
		}
		return true, summary

	case "modem_poweroff":
		if err := s.PowerOffSlot(ctx); err != nil {
			if errors.Is(err, serialmux.ErrDirectNoPowerControl) {
				return false, "USB 直连模组不支持硬件断电关机（无 EN 电源控制脚）"
			}
			if errors.Is(err, serialmux.ErrPowerNVSPersist) {
				return false, "已关机 (EN=LOW, TX=LOW)，但跨重启保存失败（桥接器 NVS 写入异常）"
			}
			return false, "槽位断电失败: " + err.Error()
		}
		return true, "槽位已手动关机断电 (EN=LOW, TX=LOW)，跨 C3/服务重启与断复电均保持关闭"

	case "modem_poweron":
		var pwrErr error
		if !s.slot.IsDesiredPowerOn() {
			pwrErr = s.slot.PowerOn(ctx)
			if pwrErr != nil && !errors.Is(pwrErr, serialmux.ErrPowerNVSPersist) {
				return false, "槽位上电失败: " + pwrErr.Error()
			}
		}
		s.setAdminDisabled(false)
		if errors.Is(pwrErr, serialmux.ErrPowerNVSPersist) {
			return false, "已开机，但跨重启保存失败（桥接器 NVS 写入异常）"
		}
		return true, "槽位已处于开机在线状态"

	case "modem_hardreset":
		if s.bridge.IsDirect() {
			cmds := s.CurrentDriver().SoftResetCommands()
			if len(cmds) == 0 {
				cmds = []string{"AT+CFUN=1,1"}
			}
			var failures []string
			for _, cmd := range cmds {
				resp, err := s.wire.ExecAT(ctx, cmd, 3*time.Second)
				if err != nil {
					if errors.Is(err, serialmux.ErrClosed) || errors.Is(err, io.EOF) {
						return true, fmt.Sprintf("已下发软重启指令 (%s)，模组已断开 USB 等待重新枚举恢复", cmd)
					}
					failures = append(failures, fmt.Sprintf("%s: %v", cmd, err))
					continue
				}
				if done, ok := hasCompleteATFinalResponse(resp); done && ok {
					return true, fmt.Sprintf("模组已接受软重启指令 (%s)，等待 USB 短暂断开并重新枚举恢复", cmd)
				}
				failures = append(failures, fmt.Sprintf("%s: %s", cmd, extractATErrorSummary(resp)))
			}
			return false, "USB 直连模组软重启失败: " + strings.Join(failures, "; ")
		}
		ok, err := s.probeAndInitWithReasonLocked(ctx, true)
		if !ok {
			if errors.Is(err, serialmux.ErrModemPowerOff) {
				return false, "外部模组电源 (J1 MODEM_5V) 已断电，桥接器拒绝执行硬重启"
			}
			if errors.Is(err, serialmux.ErrSlotPoweredOff) {
				return false, "当前槽位已被手动关机，请先执行「槽位上电开机」"
			}
			if err != nil {
				return false, "模组硬重启失败: " + err.Error()
			}
			return false, "模组硬重启后 AT 未响应"
		}
		s.refreshIdentityLocked(ctx)
		_ = s.syncEsimProfilesLocked(ctx)
		return true, "模组硬重启并重新初始化完成"

	case "modem_airplane_toggle":
		r1, err := s.wire.ExecAT(ctx, "AT+CFUN?", 3*time.Second)
		if err != nil {
			return false, err.Error()
		}
		targetCmd := "AT+CFUN=4"
		if strings.Contains(r1, "+CFUN: 4") {
			targetCmd = "AT+CFUN=1"
		}
		r2, err := s.wire.ExecAT(ctx, targetCmd, 6*time.Second)
		if err != nil {
			return false, err.Error()
		}
		if targetCmd == "AT+CFUN=1" {
			s.configureSMSModeLocked(ctx)
			s.refreshIdentityLocked(ctx)
		}
		_, ok := hasCompleteATFinalResponse(r2)
		return ok, strings.TrimSpace(r1) + "\n" + strings.TrimSpace(r2)

	case "esim_refresh_profiles":
		if err := s.syncEsimProfilesLocked(ctx); err != nil {
			return false, "Profile 刷新失败: " + err.Error()
		}
		s.refreshIdentityLocked(ctx)
		return true, "profiles refreshed"

	case "esim_enable_profile":
		iccid := strArg("iccid")
		if iccid == "" {
			return false, "missing target iccid"
		}
		isManual := strArg("keepaliveRunId") == ""
		summary, err := s.enableEsimProfileLocked(ctx, iccid, isManual)
		if err != nil {
			return false, err.Error()
		}
		return true, summary

	case "esim_disable_profile":
		iccid := strArg("iccid")
		if iccid == "" {
			return false, "missing target iccid"
		}
		if !s.IsIdentityProvisional() && !s.IsAPDUExclusive() {
			s.forceDualSMSScan.Store(true)
			s.scanStoredSMSLocked(ctx)
		}
		needsReset, err := s.esimClient.DisableProfile(ctx, iccid)
		if err != nil {
			return false, "profile disable failed: " + err.Error()
		}
		if needsReset {
			_ = s.probeAndInitLocked(ctx, true)
		}
		_ = s.syncEsimProfilesLocked(ctx)
		s.refreshIdentityLocked(ctx)
		s.pushHeartbeat()
		s.stateMu.RLock()
		remICCID := s.iccid
		devID := s.deviceID
		s.stateMu.RUnlock()
		s.notifyProfileSwitched(devID, remICCID, true)
		return true, "profile disabled"

	case "esim_delete_profile":
		iccid := strArg("iccid")
		if iccid == "" {
			return false, "missing target iccid"
		}
		if err := s.esimClient.DeleteProfile(ctx, iccid); err != nil {
			return false, "profile delete failed: " + err.Error()
		}
		_ = s.syncEsimProfilesLocked(ctx)
		s.pushHeartbeat()
		s.stateMu.RLock()
		remICCID := s.iccid
		devID := s.deviceID
		s.stateMu.RUnlock()
		if remICCID == "" {
			s.notifyProfileSwitched(devID, "", true)
		}
		return true, "profile deleted"

	default:
		return false, "unsupported command type: " + cmd.Type
	}
}

// AcquireAndEnsureProfileForAuth atomically acquires an active AuthCardHold under slot opMu and ensures
// the target eUICC profile is physically enabled, eliminating any TOCTOU window against manual profile
// switches or LPA APDU sessions even when the target profile appeared already enabled before locking opMu.
func (s *SlotSession) AcquireAndEnsureProfileForAuth(ctx context.Context, targetICCID string) error {
	wantNorm := normalizeSessionICCID(targetICCID)
	if wantNorm == "" {
		return errors.New("目标 eSIM Profile ICCID 不能为空")
	}
	if !s.IsActive() {
		return errors.New("目标模组插槽当前离线")
	}
	if s.IsAPDUExclusive() {
		return errors.New("当前插槽正在下载 eSIM Profile，暂缓借卡切换")
	}
	s.opMu.Lock()
	defer s.opMu.Unlock()
	if !s.IsActive() {
		return errors.New("目标模组插槽当前离线")
	}
	if s.IsAPDUExclusive() {
		return errors.New("当前插槽正在下载 eSIM Profile，暂缓借卡切换")
	}
	s.AcquireAuthCardHold()
	if normalizeSessionICCID(s.ICCID()) == wantNorm && s.verifyProfileEnabledLocked(ctx, targetICCID) {
		return nil
	}
	if _, err := s.enableEsimProfileLocked(ctx, targetICCID, false); err != nil {
		s.ReleaseAuthCardHold()
		return err
	}
	return nil
}

// SwitchProfileForAuth switches the physical eUICC profile under slot opMu so VoWiFi EAP-AKA
// authentication can temporarily borrow a standby profile without disrupting resident tunnels.
func (s *SlotSession) SwitchProfileForAuth(ctx context.Context, targetICCID string) error {
	wantNorm := normalizeSessionICCID(targetICCID)
	if wantNorm == "" {
		return errors.New("目标 eSIM Profile ICCID 不能为空")
	}
	if !s.IsActive() {
		return errors.New("目标模组插槽当前离线")
	}
	if s.IsAPDUExclusive() {
		return errors.New("当前插槽正在下载 eSIM Profile，暂缓借卡切换")
	}
	s.opMu.Lock()
	defer s.opMu.Unlock()
	if !s.IsActive() {
		return errors.New("目标模组插槽当前离线")
	}
	if s.IsAPDUExclusive() {
		return errors.New("当前插槽正在下载 eSIM Profile，暂缓借卡切换")
	}
	if normalizeSessionICCID(s.ICCID()) == wantNorm && s.verifyProfileEnabledLocked(ctx, targetICCID) {
		return nil
	}
	_, err := s.enableEsimProfileLocked(ctx, targetICCID, false)
	return err
}

func (s *SlotSession) enableEsimProfileLocked(ctx context.Context, iccid string, manual bool) (string, error) {
	s.authSwitchInProgress.Store(true)
	defer s.authSwitchInProgress.Store(false)

	targetID := strings.TrimSpace(iccid)
	wantNorm := normalizeSessionICCID(targetID)
	if profiles, listErr := s.esimClient.ListProfiles(ctx); listErr == nil && wantNorm != "" {
		for _, p := range profiles {
			if normalizeSessionICCID(p.ICCID) == wantNorm {
				targetID = p.ICCID
				if p.State == "enabled" {
					_ = s.syncEsimProfilesLocked(ctx)
					s.configureSMSModeLocked(ctx)
					s.refreshIdentityLocked(ctx)
					s.pushHeartbeat()
					return "profile already enabled and verified", nil
				}
				break
			}
		}
	}

	// Drain any unread SMS stored in modem "ME" / "SM" memory before switching away from the current profile
	// so inbound messages that arrived during workerLoop's debounce window are never misattributed to the next ICCID.
	if !s.IsIdentityProvisional() && !s.IsAPDUExclusive() {
		s.forceDualSMSScan.Store(true)
		s.scanStoredSMSLocked(ctx)
	}

	needsReset, err := s.esimClient.SwitchProfile(ctx, targetID)
	if err != nil {
		if strings.Contains(err.Error(), "不是禁用状态") && s.verifyProfileEnabledLocked(ctx, targetID) {
			_ = s.syncEsimProfilesLocked(ctx)
			s.configureSMSModeLocked(ctx)
			s.refreshIdentityLocked(ctx)
			s.pushHeartbeat()
			return "profile already enabled and verified", nil
		}
		return "", errors.New("profile enable failed: " + err.Error())
	}

	select {
	case <-time.After(2 * time.Second):
	case <-ctx.Done():
		return "", ctx.Err()
	}
	if needsReset || !s.verifyProfileEnabledLocked(ctx, targetID) {
		_ = s.probeAndInitLocked(ctx, true)
		select {
		case <-time.After(1500 * time.Millisecond):
		case <-ctx.Done():
			return "", ctx.Err()
		}
		if !s.verifyProfileEnabledLocked(ctx, targetID) {
			_ = s.syncEsimProfilesLocked(ctx)
			return "", errors.New("profile switch accepted, but target profile is still not enabled after modem reset")
		}
	}

	// Always re-apply PDU/CNMI mode and refresh CSCA/IMSI/operator after UICC refresh
	s.configureSMSModeLocked(ctx)
	s.stateMu.Lock()
	s.csca = ""
	s.imsi = ""
	s.detectedPhone = ""
	s.operator = ""
	s.stateMu.Unlock()
	_ = s.syncEsimProfilesLocked(ctx)
	s.refreshIdentityLocked(ctx)
	s.pushHeartbeat()
	s.stateMu.RLock()
	newICCID := s.iccid
	devID := s.deviceID
	s.stateMu.RUnlock()
	s.notifyProfileSwitched(devID, newICCID, manual)
	return "profile enabled and verified", nil
}

func (s *SlotSession) verifyProfileEnabledLocked(ctx context.Context, id string) bool {
	profiles, err := s.esimClient.ListProfiles(ctx)
	if err != nil {
		return false
	}
	wantNorm := normalizeSessionICCID(id)
	for _, p := range profiles {
		if p.ICCID == id || p.AID == id || (wantNorm != "" && normalizeSessionICCID(p.ICCID) == wantNorm) {
			return p.State == "enabled"
		}
	}
	return false
}

func (s *SlotSession) logInfo(msg string) {
	_ = s.store.StoreTerminalLogs(model.TerminalLogRequest{
		DeviceID: s.deviceID,
		Logs:     []model.LogInput{{Level: "info", Message: msg}},
	})
}

func (s *SlotSession) logWarn(msg string) {
	_ = s.store.StoreTerminalLogs(model.TerminalLogRequest{
		DeviceID: s.deviceID,
		Logs:     []model.LogInput{{Level: "warn", Message: msg}},
	})
}

func firstNonEmptyText(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func (s *SlotSession) runDataKeepaliveLocked(ctx context.Context, primaryHost, mode string) (string, error) {
	drv := s.CurrentDriver()
	if !drv.SupportsDataPing() {
		return "", fmt.Errorf("当前模组 (%s / driver=%s) 暂未适配蜂窝 AT Ping 流量保活指令，请改用短信保活或 ML307 模组", s.ModemModel(), drv.Name())
	}
	if !s.waitRegisteredLocked(ctx, 15*time.Second) {
		return "", errors.New("模组当前未注册蜂窝数据网络 (AT+CEREG? 未就绪)")
	}

	s.refreshIdentityLocked(ctx)
	s.stateMu.RLock()
	imsi := s.imsi
	hint := strings.TrimSpace(s.activeProfileHint + " " + s.operator)
	s.stateMu.RUnlock()

	// Ensure PDP data call (CID 1) is active; if we activate it ourselves, close it immediately after Ping.
	mipResp, _ := s.wire.ExecAT(ctx, "AT+MIPCALL?", 2500*time.Millisecond)
	pdpAlreadyUp := strings.Contains(mipResp, "+MIPCALL: 1,1") || (strings.Contains(mipResp, "+MIPCALL: 1,\"") && !strings.Contains(mipResp, "\"0.0.0.0\""))
	if !pdpAlreadyUp {
		if cgdResp, err := s.wire.ExecAT(ctx, "AT+CGDCONT?", 2*time.Second); err == nil {
			if apn := inferCarrierAPN(imsi, hint); apn != "" && strings.Contains(cgdResp, `+CGDCONT: 1,"IP",""`) {
				_, _ = s.wire.ExecAT(ctx, fmt.Sprintf(`AT+CGDCONT=1,"IP","%s"`, apn), 2500*time.Millisecond)
			}
		}
		_, _ = s.wire.ExecAT(ctx, "AT+MIPCALL=1", 6*time.Second)
		defer func() {
			_, _ = s.wire.ExecAT(context.Background(), "AT+MIPCALL=0", 3*time.Second)
		}()
		waitDeadline := time.Now().Add(8 * time.Second)
		for time.Now().Before(waitDeadline) {
			r, _ := s.wire.ExecAT(ctx, "AT+MIPCALL?", 2*time.Second)
			if strings.Contains(r, "+MIPCALL: 1,1") || (strings.Contains(r, "+MIPCALL: 1,\"") && !strings.Contains(r, "\"0.0.0.0\"")) {
				pdpAlreadyUp = true
				break
			}
			time.Sleep(800 * time.Millisecond)
		}
		if !pdpAlreadyUp {
			return "", errors.New("蜂窝数据 PDP 激活失败 (AT+MIPCALL? 未分配 IP，请确认账户有余额且未关闭漫游数据)")
		}
	}

	batches, countPerBatch, pktSize := 3, 10, 1024 // Default "60KB": ~61.6 KB bidirectional (~1.2p on giffgaff 20p/MB)
	switch strings.ToUpper(strings.TrimSpace(mode)) {
	case "1KB":
		batches, countPerBatch, pktSize = 1, 2, 256
	case "15KB":
		batches, countPerBatch, pktSize = 1, 7, 1024
	}

	candidates := make([]string, 0, 4)
	for _, h := range []string{strings.TrimSpace(primaryHost), "1.1.1.1", "8.8.8.8", "223.5.5.5"} {
		if h == "" || !isValidPingHost(h) {
			continue
		}
		dup := false
		for _, existing := range candidates {
			if strings.EqualFold(existing, h) {
				dup = true
				break
			}
		}
		if !dup {
			candidates = append(candidates, h)
		}
	}

	selectedHost := ""
	totalSent := 0
	totalRcvd := 0
	var lastErr error

	for _, cand := range candidates {
		sent, rcvd, err := s.execMPINGBatchLocked(ctx, cand, countPerBatch, pktSize)
		totalSent += sent
		totalRcvd += rcvd
		if err == nil && rcvd > 0 {
			selectedHost = cand
			break
		}
		lastErr = err
	}
	if selectedHost == "" {
		if lastErr != nil {
			return "", fmt.Errorf("蜂窝 Ping 探测未收到回包: %w", lastErr)
		}
		return "", errors.New("蜂窝 Ping 探测未收到任何回包 (请确认卡内有可用漫游余额)")
	}

	for b := 1; b < batches; b++ {
		sent, rcvd, _ := s.execMPINGBatchLocked(ctx, selectedHost, countPerBatch, pktSize)
		totalSent += sent
		totalRcvd += rcvd
	}

	// Each IPv4 ICMP packet carries 20B IP header + 8B ICMP header + pktSize payload.
	approxBytes := (totalSent + totalRcvd) * (pktSize + 28)
	approxKB := float64(approxBytes) / 1024.0
	summary := fmt.Sprintf("蜂窝流量 Ping 保活成功 (目标 %s, 收发 %d/%d 包, 消耗流量约 %.1f KB)", selectedHost, totalRcvd, totalSent, approxKB)
	s.logInfo(summary)
	return summary, nil
}

func (s *SlotSession) execMPINGBatchLocked(ctx context.Context, host string, count, pktSize int) (sent int, rcvd int, err error) {
	for len(s.pingURCCh) > 0 {
		<-s.pingURCCh
	}
	cmd := fmt.Sprintf(`AT+MPING="%s",5,%d,%d`, host, count, pktSize)
	resp, execErr := s.wire.ExecAT(ctx, cmd, 8*time.Second)
	if execErr != nil {
		return 0, 0, execErr
	}
	if done, ok := hasCompleteATFinalResponse(resp); !done || !ok {
		return 0, 0, errors.New(extractATErrorSummary(resp))
	}

	// Check if +MPING: "statistics",... or +MPINGSTAT:... already arrived inside the immediate response buffer
	echoReplies := countMPINGEchoSuccess(resp)
	if sSent, sRcvd, ok := parseMPINGStat(resp); ok {
		if sSent <= 0 {
			sSent = count
		}
		if sRcvd <= 0 && echoReplies > 0 {
			sRcvd = echoReplies
		}
		if sRcvd <= 0 {
			return sSent, 0, fmt.Errorf("目标 %s Ping 无回包 (0/%d)", host, sSent)
		}
		return sSent, sRcvd, nil
	}

	waitDur := time.Duration(count*6+4) * time.Second
	timer := time.NewTimer(waitDur)
	defer timer.Stop()
	doneCh := s.sessionDone()

	for {
		select {
		case line := <-s.pingURCCh:
			if sSent, sRcvd, ok := parseMPINGStat(line); ok {
				if sSent <= 0 {
					sSent = count
				}
				if sRcvd <= 0 && echoReplies > 0 {
					sRcvd = echoReplies
				}
				if sRcvd <= 0 {
					return sSent, 0, fmt.Errorf("目标 %s Ping 无回包 (0/%d)", host, sSent)
				}
				return sSent, sRcvd, nil
			}
			if isMPINGEchoSuccess(line) {
				echoReplies++
			}
		case <-s.bridge.Done():
			return count, echoReplies, serialmux.ErrClosed
		case <-doneCh:
			return count, echoReplies, errors.New("模组会话已停止")
		case <-ctx.Done():
			return count, echoReplies, ctx.Err()
		case <-timer.C:
			if echoReplies > 0 {
				return count, echoReplies, nil
			}
			return count, 0, fmt.Errorf("等待 %s Ping 回包超时", host)
		}
	}
}

func isMPINGEchoSuccess(line string) bool {
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, "+MPING:") {
		return false
	}
	rest := strings.TrimSpace(trimmed[len("+MPING:"):])
	parts := strings.Split(rest, ",")
	if len(parts) < 3 {
		return false
	}
	first := strings.Trim(strings.TrimSpace(parts[0]), `"`)
	if strings.EqualFold(first, "statistics") {
		return false
	}
	// ML307R: +MPING: 0,"1.1.1.1",1024,185,55  (result=0 means Echo Reply received)
	if first == "0" && len(parts) >= 4 {
		return true
	}
	// Alternate firmware: +MPING: "1.1.1.1",1024,185,55
	if strings.HasPrefix(strings.TrimSpace(parts[0]), `"`) && len(parts) >= 3 {
		return true
	}
	return false
}

func countMPINGEchoSuccess(text string) int {
	n := 0
	for _, line := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		if isMPINGEchoSuccess(line) {
			n++
		}
	}
	return n
}

func parseMPINGStat(text string) (sent int, rcvd int, ok bool) {
	for _, rawLine := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		// ML307R / ML307A native summary: +MPING: "statistics",<sent>,<lost>,<min_rtt>,<max_rtt>,<avg_rtt>
		if strings.HasPrefix(line, "+MPING:") {
			rest := strings.TrimSpace(line[len("+MPING:"):])
			parts := strings.Split(rest, ",")
			if len(parts) >= 3 && strings.EqualFold(strings.Trim(strings.TrimSpace(parts[0]), `"`), "statistics") {
				sVal, err1 := strconv.Atoi(strings.TrimSpace(parts[1]))
				lostVal, err2 := strconv.Atoi(strings.TrimSpace(parts[2]))
				if err1 == nil && err2 == nil {
					rVal := sVal - lostVal
					if rVal < 0 {
						rVal = 0
					}
					return sVal, rVal, true
				}
			}
		}
		// Legacy / alternate summary: +MPINGSTAT: <status>,<sent>,<rcvd>,<lost>[,<min>,<max>,<avg>]
		if strings.HasPrefix(line, "+MPINGSTAT:") {
			rest := strings.TrimSpace(line[len("+MPINGSTAT:"):])
			parts := strings.Split(rest, ",")
			if len(parts) >= 3 {
				sVal, err1 := strconv.Atoi(strings.TrimSpace(parts[1]))
				rVal, err2 := strconv.Atoi(strings.TrimSpace(parts[2]))
				if err1 == nil && err2 == nil {
					return sVal, rVal, true
				}
			}
			if len(parts) == 1 && strings.TrimSpace(parts[0]) != "" && strings.TrimSpace(parts[0]) != "0" {
				return 0, 0, true
			}
		}
	}
	return 0, 0, false
}

func inferCarrierAPN(imsi, hint string) string {
	lower := strings.ToLower(hint)
	digits := strings.TrimSpace(imsi)
	switch {
	case strings.Contains(lower, "giffgaff") || strings.HasPrefix(digits, "23410"):
		return "giffgaff.com"
	case strings.Contains(lower, "simyo") || strings.HasPrefix(digits, "20408"):
		return "portalmmm.nl"
	case strings.Contains(lower, "educom") || strings.Contains(lower, "drei") || strings.HasPrefix(digits, "23205") || strings.HasPrefix(digits, "23210"):
		return "drei.at"
	case strings.Contains(lower, "dito") || strings.HasPrefix(digits, "51566"):
		return "internet.dito.ph"
	default:
		return "internet"
	}
}
