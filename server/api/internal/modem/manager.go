package modem

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"sort"
	"strings"
	"sync"
	"time"

	"sms-forwarding/server/api/internal/lpa"
	"sms-forwarding/server/api/internal/model"
	"sms-forwarding/server/api/internal/serialmux"
	"sms-forwarding/server/api/internal/store"
)

type Config struct {
	SerialPorts string // "", "auto", "none", or comma-separated e.g. "COM4,COM5" or "/dev/ttyACM0"
	BaudRate    int
}

type managedBridge struct {
	portName     string
	usbDeviceKey string
	bridge       *serialmux.Bridge
	slots        []*SlotSession
}

// Manager discovers USB ESP32-C3 Dual-UART Bridges and direct USB AT modems (e.g. ML307R/ML307A),
// manages SlotSessions, dispatches device commands, and implements lpa.Transport.
type Manager struct {
	store          StoreBackend
	cfg            Config
	openPortFn     func(name string, baud int) (io.ReadWriteCloser, error)
	listPortFn     func() ([]string, error)
	classifyPortFn func(name string) serialmux.PortKind
	usbDeviceKeyFn func(name string) string

	mu                  sync.RWMutex
	runCtx              context.Context
	bridges             map[string]*managedBridge // keyed by OS portName
	sessions            map[string]*SlotSession   // keyed by terminal DeviceID (e.g. "c3-xxx-slot1" or "usb-xxx-slot1")
	probing             map[string]struct{}
	probingUSBKeys      map[string]struct{}
	probeBackoff        map[string]time.Time
	rescanCh            chan struct{}
	onCellularCall      func(CellularCallEvent)
	imsSMSSender        func(ctx context.Context, deviceID, phone, body string, preferIMS bool) (string, bool, error)
	imsSMSLineSender    func(ctx context.Context, deviceID, targetICCID, phone, body string, preferIMS bool) (string, bool, error)
	imsSMSLineAvailable func(deviceID, targetICCID string) bool
	isCardBorrowing     func(deviceID string) bool
	onProfileSwitched   func(deviceID, iccid string)
	onProfileSwitchedEx func(deviceID, iccid string, manual bool)
}

func NewManager(store StoreBackend, cfg Config) *Manager {
	if cfg.BaudRate <= 0 {
		cfg.BaudRate = serialmux.DefaultBaudRate
	}
	return &Manager{
		store:          store,
		cfg:            cfg,
		openPortFn:     serialmux.OpenPort,
		listPortFn:     serialmux.ListPorts,
		classifyPortFn: serialmux.ClassifyPort,
		usbDeviceKeyFn: serialmux.PortUSBDeviceKey,
		bridges:        make(map[string]*managedBridge),
		sessions:       make(map[string]*SlotSession),
		probing:        make(map[string]struct{}),
		probingUSBKeys: make(map[string]struct{}),
		probeBackoff:   make(map[string]time.Time),
		rescanCh:       make(chan struct{}, 1),
	}
}

func (m *Manager) Enabled() bool {
	mode := strings.ToLower(strings.TrimSpace(m.cfg.SerialPorts))
	return mode != "none" && mode != "off" && mode != "false"
}

func (m *Manager) baseContext() context.Context {
	m.mu.RLock()
	ctx := m.runCtx
	m.mu.RUnlock()
	if ctx != nil {
		return ctx
	}
	return context.Background()
}

func (m *Manager) Start(ctx context.Context) {
	m.mu.Lock()
	m.runCtx = ctx
	m.mu.Unlock()
	if !m.Enabled() {
		log.Printf("serial bridge discovery disabled (SMS_HUB_SERIAL_PORTS=%s)", m.cfg.SerialPorts)
		return
	}
	go func() {
		m.scanOnce(ctx)
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		ticks := 0
		for {
			select {
			case <-ctx.Done():
				m.closeAll()
				return
			case <-m.rescanCh:
				m.scanOnce(ctx)
			case <-ticker.C:
				ticks++
				m.scanOnce(ctx)
				if ticks%2 == 0 {
					m.quickProbeInactiveSlots(ctx)
				}
			}
		}
	}()
}

func (m *Manager) quickProbeInactiveSlots(ctx context.Context) {
	m.mu.RLock()
	var inactive []*SlotSession
	for _, mb := range m.bridges {
		for _, ss := range mb.slots {
			if !ss.IsActive() {
				inactive = append(inactive, ss)
			}
		}
	}
	m.mu.RUnlock()

	for _, ss := range inactive {
		if ss.TryQuickStart(ctx) {
			m.mu.Lock()
			m.sessions[ss.DeviceID()] = ss
			m.mu.Unlock()
		}
	}
}

// Rescan triggers an immediate serial port scan and also re-probes any unpopulated slots on connected bridges.
func (m *Manager) Rescan(ctx context.Context) []model.BridgeStatus {
	if !m.Enabled() {
		return nil
	}
	// Long-lived slot workers and newly discovered bridges MUST be bound to the manager's
	// lifecycle context rather than a caller's short-lived HTTP request context.
	runCtx := m.baseContext()
	if runCtx == nil {
		runCtx = ctx
	}

	m.mu.RLock()
	var inactive []*SlotSession
	for _, mb := range m.bridges {
		for _, ss := range mb.slots {
			if !ss.IsActive() {
				inactive = append(inactive, ss)
			}
		}
	}
	m.mu.RUnlock()

	for _, ss := range inactive {
		if ctx.Err() != nil {
			break
		}
		if ss.Start(runCtx) {
			m.mu.Lock()
			m.sessions[ss.DeviceID()] = ss
			m.mu.Unlock()
		}
	}

	if ctx.Err() == nil {
		m.mu.Lock()
		clear(m.probeBackoff)
		m.mu.Unlock()
		m.scanOnce(runCtx)
	}
	return m.Bridges()
}

func (m *Manager) Bridges() []model.BridgeStatus {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]model.BridgeStatus, 0, len(m.bridges))
	for _, mb := range m.bridges {
		info := mb.bridge.Info()
		activeSlots := 0
		var slotIDs []string
		slotStates := make([]model.BridgeSlotStatus, 0, len(mb.slots))
		for _, s := range mb.slots {
			isActive := s.IsActive()
			if isActive {
				activeSlots++
				slotIDs = append(slotIDs, s.DeviceID())
			}
			slotStates = append(slotStates, model.BridgeSlotStatus{
				Slot:     s.slotIndex,
				DeviceID: s.DeviceID(),
				Active:   isActive,
				PowerOn:  s.slot.IsDesiredPowerOn(),
			})
		}
		sort.SliceStable(slotStates, func(i, j int) bool {
			return slotStates[i].Slot < slotStates[j].Slot
		})
		out = append(out, model.BridgeStatus{
			Port:                mb.portName,
			BridgeID:            info.BridgeID,
			Firmware:            info.Firmware,
			IdentityProvisional: info.IdentityProvisional,
			Slots:               info.Slots,
			ActiveSlots:         activeSlots,
			DeviceIDs:           slotIDs,
			SlotStates:          slotStates,
			FreeHeapKB:          int(info.FreeHeap / 1024),
			UptimeSec:           int64(info.UptimeMs / 1000),
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].BridgeID != out[j].BridgeID {
			return out[i].BridgeID < out[j].BridgeID
		}
		return out[i].Port < out[j].Port
	})
	return out
}

// FindBridgeSlotByDeviceID locates a connected physical bridge slot by its terminal deviceId (e.g. "c3-xxx-slot1"),
// even when the slot is currently powered off and not yet registered in SQLite.
func (m *Manager) FindBridgeSlotByDeviceID(deviceID string) (string, int, bool) {
	target := strings.TrimSpace(deviceID)
	if target == "" {
		return "", 0, false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, mb := range m.bridges {
		bridgeID := mb.bridge.Info().BridgeID
		for _, ss := range mb.slots {
			if strings.EqualFold(ss.DeviceID(), target) {
				return bridgeID, ss.slotIndex, true
			}
		}
	}
	return "", 0, false
}

// PowerSlot explicitly powers on or off a physical slot on a connected USB bridge by (bridgeID, 1-based slot).
// This allows enabling a newly connected board whose slots default to OFF before any device record exists in SQLite.
func (m *Manager) PowerSlot(ctx context.Context, bridgeID string, slot int, powerOn bool) (model.BridgeSlotStatus, error) {
	key := strings.TrimSpace(bridgeID)
	if key == "" || slot <= 0 {
		return model.BridgeSlotStatus{}, store.ErrValidation
	}
	m.mu.RLock()
	var target *SlotSession
	for _, mb := range m.bridges {
		info := mb.bridge.Info()
		if !strings.EqualFold(info.BridgeID, key) && !strings.EqualFold(mb.portName, key) {
			continue
		}
		for _, ss := range mb.slots {
			if ss.slotIndex == slot {
				target = ss
				break
			}
		}
		if target != nil {
			break
		}
	}
	m.mu.RUnlock()
	if target == nil {
		return model.BridgeSlotStatus{}, store.ErrNotFound
	}

	cmdCtx, cancel := context.WithTimeout(ctx, 28*time.Second)
	defer cancel()

	var err error
	if powerOn {
		err = target.PowerOnAndStart(m.baseContext(), cmdCtx)
		if target.IsActive() {
			m.mu.Lock()
			m.sessions[target.DeviceID()] = target
			m.mu.Unlock()
		}
	} else {
		err = target.PowerOffSlot(cmdCtx)
		if !target.IsActive() {
			m.mu.Lock()
			if m.sessions[target.DeviceID()] == target {
				delete(m.sessions, target.DeviceID())
			}
			m.mu.Unlock()
		}
	}

	status := model.BridgeSlotStatus{
		Slot:     target.slotIndex,
		DeviceID: target.DeviceID(),
		Active:   target.IsActive(),
		PowerOn:  target.slot.IsDesiredPowerOn(),
	}
	if err != nil {
		switch {
		case errors.Is(err, serialmux.ErrDirectNoPowerControl):
			return status, errors.New("USB 直连模组不支持硬件断电关机（无 EN 电源控制脚）")
		case errors.Is(err, serialmux.ErrModemPowerOff):
			return status, errors.New("外部模组电源 (J1 MODEM_5V) 未接通，无法上电开启槽位")
		case errors.Is(err, serialmux.ErrPowerNVSPersist) && !powerOn:
			return status, errors.New("已关机 (EN=LOW, TX=LOW)，但跨重启保存失败（桥接器 NVS 写入异常）")
		case errors.Is(err, serialmux.ErrPowerNVSPersist):
			return status, errors.New("已开机，但跨重启保存失败（桥接器 NVS 写入异常）")
		default:
			return status, err
		}
	}
	return status, nil
}

// DispatchCommand satisfies Store.SetCommandCreatedHook.
func (m *Manager) DispatchCommand(command model.DeviceCommand, device model.Device) {
	m.mu.RLock()
	session := m.sessions[device.DeviceID]
	lineSMSFn := m.imsSMSLineSender
	availFn := m.imsSMSLineAvailable
	borrowFn := m.isCardBorrowing
	var bridgeSlot *SlotSession
	if session == nil || !session.IsActive() {
		for _, mb := range m.bridges {
			for _, ss := range mb.slots {
				if ss.DeviceID() == device.DeviceID {
					bridgeSlot = ss
					break
				}
			}
			if bridgeSlot != nil {
				break
			}
		}
	}
	m.mu.RUnlock()

	if command.Type == "send_sms" && lineSMSFn != nil {
		targetICCID := ""
		if command.Payload != nil {
			if raw, ok := command.Payload["iccid"].(string); ok {
				targetICCID = strings.TrimSpace(raw)
			}
		}
		wantNorm := normalizeSessionICCID(targetICCID)
		if wantNorm != "" && availFn != nil && availFn(device.ID, targetICCID) {
			// Target line has an active Resident VoWiFi tunnel: send over IMS directly without waiting on UART opMu.
			go m.executeDirectIMSSMSCommand(device.DeviceID, command, targetICCID, lineSMSFn)
			return
		}
		if session != nil && session.IsActive() && !session.IsIdentityProvisional() {
			slotNorm := normalizeSessionICCID(session.ICCID())
			borrowing := session.isSlotBorrowingNow() || (borrowFn != nil && (borrowFn(device.ID) || borrowFn(device.DeviceID)))
			if wantNorm != "" && slotNorm != "" && wantNorm != slotNorm {
				if borrowing {
					// Physical slot is mid-borrow: enqueue onto session.cmdQueue so it waits for anchor restoration
					// instead of failing closed while the 4G Cellular Anchor is momentarily displaced.
					session.EnqueueCommand(command)
					return
				}
				// Background standby eSIM number with VoWiFi offline: fail closed immediately.
				go m.executeDirectIMSSMSCommand(device.DeviceID, command, targetICCID, lineSMSFn)
				return
			}
		} else if wantNorm != "" && normalizeSessionICCID(device.ICCID) != "" && wantNorm != normalizeSessionICCID(device.ICCID) {
			// Standby eSIM profile with VoWiFi disconnected: fail closed immediately instead of leaving command stuck pending.
			go m.executeDirectIMSSMSCommand(device.DeviceID, command, targetICCID, lineSMSFn)
			return
		}
	}

	if session != nil && session.IsActive() && !session.IsIdentityProvisional() {
		session.EnqueueCommand(command)
		return
	}

	if bridgeSlot != nil && (command.Type == "modem_poweron" || command.Type == "modem_poweroff") {
		go m.executeOfflineSlotPowerCommand(bridgeSlot, command)
	}
}

func (m *Manager) executeDirectIMSSMSCommand(
	terminalDeviceID string,
	cmd model.DeviceCommand,
	targetICCID string,
	lineSMSFn func(ctx context.Context, deviceID, targetICCID, phone, body string, preferIMS bool) (string, bool, error),
) {
	_, _ = m.store.UpdateCommandStatus(cmd.ID, model.TerminalCommandResultRequest{
		DeviceID: terminalDeviceID,
		Status:   "claimed",
	})
	phone := ""
	body := ""
	if cmd.Payload != nil {
		if p, ok := cmd.Payload["phone"].(string); ok {
			phone = strings.TrimSpace(p)
		}
		if b, ok := cmd.Payload["body"].(string); ok {
			body = b
		}
	}
	var status, result string
	if phone == "" || strings.TrimSpace(body) == "" {
		status = "failed"
		result = "missing phone or body"
	} else {
		imsMsg, used, imsErr := lineSMSFn(m.baseContext(), terminalDeviceID, targetICCID, phone, body, true)
		if !used {
			status = "failed"
			result = "目标后台 eSIM 号码当前未连接 Wi-Fi Calling，请先连接该号码的 Wi-Fi Calling 或切换至蜂窝启用状态"
		} else if imsErr == nil {
			status = "succeeded"
			result = imsMsg
			_ = m.store.StoreTerminalLogs(model.TerminalLogRequest{
				DeviceID: terminalDeviceID,
				Logs:     []model.LogInput{{Level: "info", Message: imsMsg}},
			})
		} else if isUnconfirmedSMSError(imsErr) {
			status = "submitted_unconfirmed"
			result = imsErr.Error() + "；IMS 短信已尝试提交，但未收到运营商确认，请勿立即重复发送"
		} else {
			status = "failed"
			result = imsErr.Error()
		}
	}
	_, _ = m.store.CompleteCommand(cmd.ID, model.TerminalCommandResultRequest{
		DeviceID: terminalDeviceID,
		Status:   status,
		Result:   result,
	})
}

func (m *Manager) executeOfflineSlotPowerCommand(ss *SlotSession, cmd model.DeviceCommand) {
	_, _ = m.store.UpdateCommandStatus(cmd.ID, model.TerminalCommandResultRequest{
		DeviceID: ss.DeviceID(),
		Status:   "claimed",
	})
	cmdCtx, cancel := context.WithTimeout(m.baseContext(), 28*time.Second)
	defer cancel()

	var err error
	var msg string
	if cmd.Type == "modem_poweroff" {
		err = ss.PowerOffSlot(cmdCtx)
		msg = "槽位已手动关机断电 (EN=LOW, TX=LOW)，跨 C3/服务重启与断复电均保持关闭"
	} else {
		err = ss.PowerOnAndStart(m.baseContext(), cmdCtx)
		if ss.IsActive() {
			m.mu.Lock()
			m.sessions[ss.DeviceID()] = ss
			m.mu.Unlock()
		}
		if err == nil {
			msg = "槽位已重新上电并恢复在线"
		}
	}

	status := "succeeded"
	if err != nil {
		status = "failed"
		switch {
		case errors.Is(err, serialmux.ErrDirectNoPowerControl):
			msg = "USB 直连模组不支持硬件断电关机（无 EN 电源控制脚）"
		case errors.Is(err, serialmux.ErrModemPowerOff):
			msg = "外部模组电源 (J1 MODEM_5V) 未接通，无法上电开启槽位"
		case errors.Is(err, serialmux.ErrPowerNVSPersist) && cmd.Type == "modem_poweroff":
			msg = "已关机 (EN=LOW, TX=LOW)，但跨重启保存失败（桥接器 NVS 写入异常）"
		case errors.Is(err, serialmux.ErrPowerNVSPersist):
			msg = "已开机，但跨重启保存失败（桥接器 NVS 写入异常）"
		default:
			msg = err.Error()
		}
	}
	_, _ = m.store.CompleteCommand(cmd.ID, model.TerminalCommandResultRequest{
		DeviceID: ss.DeviceID(),
		Status:   status,
		Result:   msg,
	})
}

// Exchange implements lpa.Transport directly over the target slot's USB mux session.
func (m *Manager) Exchange(ctx context.Context, deviceID string, request lpa.APDURequest) (lpa.APDUResponse, error) {
	session := m.FindSession(deviceID)
	if session == nil || !session.IsActive() {
		return lpa.APDUResponse{}, errors.New("目标终端未通过 USB 桥接在线")
	}
	return session.ExchangeAPDU(ctx, request)
}

// FindSession looks up an active SlotSession by either terminal DeviceID ("c3-...-slot1")
// or database Device record ID ("dev-100").
func (m *Manager) FindSession(deviceOrRecordID string) *SlotSession {
	key := strings.TrimSpace(deviceOrRecordID)
	if key == "" {
		return nil
	}
	m.mu.RLock()
	if s, ok := m.sessions[key]; ok && s.IsActive() {
		m.mu.RUnlock()
		return s
	}
	m.mu.RUnlock()

	if finder, ok := m.store.(interface {
		FindDevice(id string) (model.Device, bool)
	}); ok {
		if dev, exists := finder.FindDevice(key); exists && dev.DeviceID != "" {
			m.mu.RLock()
			s := m.sessions[dev.DeviceID]
			m.mu.RUnlock()
			if s != nil && s.IsActive() {
				return s
			}
		}
	}
	return nil
}

func (m *Manager) allBridgeSlotsLocked() []*SlotSession {
	seen := make(map[*SlotSession]struct{})
	var out []*SlotSession
	for _, mb := range m.bridges {
		for _, s := range mb.slots {
			if _, ok := seen[s]; !ok {
				seen[s] = struct{}{}
				out = append(out, s)
			}
		}
	}
	for _, s := range m.sessions {
		if _, ok := seen[s]; !ok {
			seen[s] = struct{}{}
			out = append(out, s)
		}
	}
	return out
}

func (m *Manager) SetCellularCallHandler(fn func(CellularCallEvent)) {
	m.mu.Lock()
	m.onCellularCall = fn
	sessions := m.allBridgeSlotsLocked()
	m.mu.Unlock()
	for _, s := range sessions {
		s.SetCellularCallHandler(fn)
	}
}

func (m *Manager) SetIMSSMSSender(fn func(ctx context.Context, deviceID, phone, body string, preferIMS bool) (string, bool, error)) {
	m.mu.Lock()
	m.imsSMSSender = fn
	sessions := m.allBridgeSlotsLocked()
	m.mu.Unlock()
	for _, s := range sessions {
		s.SetIMSSMSSender(fn)
	}
}

func (m *Manager) SetIMSSMSLineSender(fn func(ctx context.Context, deviceID, targetICCID, phone, body string, preferIMS bool) (string, bool, error)) {
	m.mu.Lock()
	m.imsSMSLineSender = fn
	sessions := m.allBridgeSlotsLocked()
	m.mu.Unlock()
	for _, s := range sessions {
		s.SetIMSSMSLineSender(fn)
	}
}

func (m *Manager) SetIMSSMSAvailabilityChecker(fn func(deviceID, targetICCID string) bool) {
	m.mu.Lock()
	m.imsSMSLineAvailable = fn
	m.mu.Unlock()
}

func (m *Manager) SetCardBorrowChecker(fn func(deviceID string) bool) {
	m.mu.Lock()
	m.isCardBorrowing = fn
	sessions := m.allBridgeSlotsLocked()
	m.mu.Unlock()
	for _, s := range sessions {
		s.SetCardBorrowChecker(fn)
	}
}

func (m *Manager) SetProfileSwitchedHandler(fn func(deviceID, iccid string)) {
	m.mu.Lock()
	m.onProfileSwitched = fn
	sessions := m.allBridgeSlotsLocked()
	m.mu.Unlock()
	for _, s := range sessions {
		s.SetProfileSwitchedHandler(fn)
	}
}

func (m *Manager) SetProfileSwitchedExHandler(fn func(deviceID, iccid string, manual bool)) {
	m.mu.Lock()
	m.onProfileSwitchedEx = fn
	sessions := m.allBridgeSlotsLocked()
	m.mu.Unlock()
	for _, s := range sessions {
		s.SetProfileSwitchedExHandler(fn)
	}
}

// AttachReadWriteCloser connects an already-opened ESP32-C3 mux stream (used in tests or custom transports).
func (m *Manager) AttachReadWriteCloser(ctx context.Context, portName string, rwc io.ReadWriteCloser) error {
	m.mu.Lock()
	if m.runCtx == nil {
		m.runCtx = ctx
	}
	m.mu.Unlock()
	return m.attachPort(ctx, portName, rwc)
}

// AttachDirectReadWriteCloser connects an already-opened direct USB AT modem stream.
func (m *Manager) AttachDirectReadWriteCloser(ctx context.Context, portName string, rwc io.ReadWriteCloser) error {
	m.mu.Lock()
	if m.runCtx == nil {
		m.runCtx = ctx
	}
	m.mu.Unlock()
	return m.attachDirectPort(ctx, portName, rwc)
}

func (m *Manager) candidatePorts() []string {
	spec := strings.TrimSpace(m.cfg.SerialPorts)
	if spec == "" || strings.EqualFold(spec, "auto") {
		ports, err := m.listPortFn()
		if err != nil {
			return nil
		}
		return ports
	}
	parts := strings.Split(spec, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func (m *Manager) setProbeBackoff(portName string, d time.Duration) {
	until := time.Now().Add(d)
	m.mu.Lock()
	if existing, ok := m.probeBackoff[portName]; !ok || until.After(existing) {
		m.probeBackoff[portName] = until
	}
	m.mu.Unlock()
}

func (m *Manager) hasActiveUSBDeviceLocked(usbKey string) bool {
	if usbKey == "" {
		return false
	}
	for _, mb := range m.bridges {
		if mb.usbDeviceKey == usbKey {
			return true
		}
	}
	return false
}

func (m *Manager) scanOnce(ctx context.Context) {
	candidates := m.candidatePorts()
	present := make(map[string]struct{}, len(candidates))
	for _, p := range candidates {
		present[p] = struct{}{}
	}
	now := time.Now()
	m.mu.Lock()
	for p := range m.probeBackoff {
		if _, ok := present[p]; !ok {
			delete(m.probeBackoff, p)
		}
	}
	m.mu.Unlock()

	for _, portName := range candidates {
		usbKey := ""
		if m.usbDeviceKeyFn != nil {
			usbKey = m.usbDeviceKeyFn(portName)
		}

		m.mu.Lock()
		_, connected := m.bridges[portName]
		_, inFlight := m.probing[portName]
		backoffUntil, hasBackoff := m.probeBackoff[portName]
		usbBusy := usbKey != "" && (m.hasActiveUSBDeviceLocked(usbKey) || func() bool { _, ok := m.probingUSBKeys[usbKey]; return ok }())
		if connected || inFlight || usbBusy || (hasBackoff && now.Before(backoffUntil)) {
			m.mu.Unlock()
			continue
		}
		m.probing[portName] = struct{}{}
		if usbKey != "" {
			m.probingUSBKeys[usbKey] = struct{}{}
		}
		m.mu.Unlock()

		go func(p, key string) {
			defer func() {
				m.mu.Lock()
				delete(m.probing, p)
				if key != "" {
					delete(m.probingUSBKeys, key)
				}
				m.mu.Unlock()
			}()
			kind := serialmux.PortKindUnknown
			if m.classifyPortFn != nil {
				kind = m.classifyPortFn(p)
			}
			m.probeAndAttachPort(ctx, p, kind)
		}(portName, usbKey)
	}
}

func (m *Manager) probeAndAttachPort(ctx context.Context, portName string, kind serialmux.PortKind) {
	openAndAttach := func(direct bool) error {
		rwc, err := m.openPortFn(portName, m.cfg.BaudRate)
		if err != nil {
			return err
		}
		if direct {
			err = m.attachDirectPort(ctx, portName, rwc)
		} else {
			err = m.attachPort(ctx, portName, rwc)
		}
		if err != nil {
			_ = rwc.Close()
		}
		return err
	}

	switch kind {
	case serialmux.PortKindEspressif:
		if err := openAndAttach(false); err != nil {
			m.setProbeBackoff(portName, 10*time.Second)
		}
	case serialmux.PortKindModemUSB:
		if err := openAndAttach(true); err != nil {
			// Composite USB modems expose non-AT Diag/NMEA/Modem ports alongside the active AT port.
			// Back off for 5m (cleared immediately on USB replug, bridge disconnect, or manual Rescan)
			// so we do not repeatedly poke sibling interfaces on the same USB device.
			m.setProbeBackoff(portName, 5*time.Minute)
		}
	default:
		if err := openAndAttach(false); err == nil {
			return
		}
		if ctx.Err() != nil {
			return
		}
		if err := openAndAttach(true); err != nil {
			m.setProbeBackoff(portName, 2*time.Minute)
		}
	}
}

func (m *Manager) attachPort(ctx context.Context, portName string, rwc io.ReadWriteCloser) error {
	handshakeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	bridge, err := serialmux.ConnectBridge(handshakeCtx, portName, rwc)
	cancel()
	if err != nil {
		return err
	}
	return m.attachConnectedBridge(ctx, portName, bridge)
}

func (m *Manager) attachDirectPort(ctx context.Context, portName string, rwc io.ReadWriteCloser) error {
	handshakeCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	bridge, err := serialmux.ConnectDirectModem(handshakeCtx, portName, rwc)
	cancel()
	if err != nil {
		return err
	}
	return m.attachConnectedBridge(ctx, portName, bridge)
}

func (m *Manager) attachConnectedBridge(ctx context.Context, portName string, bridge *serialmux.Bridge) error {
	info := bridge.Info()
	modeLabel := "usb bridge"
	if bridge.IsDirect() {
		modeLabel = "direct usb modem"
	}

	m.mu.RLock()
	callFn := m.onCellularCall
	smsFn := m.imsSMSSender
	lineSMSFn := m.imsSMSLineSender
	borrowFn := m.isCardBorrowing
	profFn := m.onProfileSwitched
	profExFn := m.onProfileSwitchedEx
	m.mu.RUnlock()

	slots := make([]*SlotSession, 0, 2)
	if s0Port := bridge.Slot(serialmux.ChannelSlot0); s0Port != nil {
		slots = append(slots, NewSlotSession(bridge, s0Port, 1, m.store))
	}
	if info.Slots >= 2 {
		if s1Port := bridge.Slot(serialmux.ChannelSlot1); s1Port != nil {
			slots = append(slots, NewSlotSession(bridge, s1Port, 2, m.store))
		}
	}
	for _, ss := range slots {
		if callFn != nil {
			ss.SetCellularCallHandler(callFn)
		}
		if smsFn != nil {
			ss.SetIMSSMSSender(smsFn)
		}
		if lineSMSFn != nil {
			ss.SetIMSSMSLineSender(lineSMSFn)
		}
		if borrowFn != nil {
			ss.SetCardBorrowChecker(borrowFn)
		}
		if profFn != nil {
			ss.SetProfileSwitchedHandler(profFn)
		}
		if profExFn != nil {
			ss.SetProfileSwitchedExHandler(profExFn)
		}
		ss.SetIdentityPromoteResolver(func(promoted *SlotSession, oldID, imei string) (string, bool) {
			return m.promoteProvisionalSession(promoted, oldID, imei)
		})
	}

	usbKey := ""
	if m.usbDeviceKeyFn != nil {
		usbKey = m.usbDeviceKeyFn(portName)
	}

	mb := &managedBridge{
		portName:     portName,
		usbDeviceKey: usbKey,
		bridge:       bridge,
		slots:        slots,
	}

	m.mu.Lock()
	for existingPort, existingMB := range m.bridges {
		if existingPort != portName && strings.EqualFold(existingMB.bridge.Info().BridgeID, info.BridgeID) {
			m.probeBackoff[portName] = time.Now().Add(10 * time.Minute)
			m.mu.Unlock()
			_ = bridge.Close()
			log.Printf("skipping duplicate %s on port=%s (bridgeId=%s already active on %s)", modeLabel, portName, info.BridgeID, existingPort)
			return errors.New("duplicate bridgeId already connected")
		}
	}
	delete(m.probeBackoff, portName)
	m.bridges[portName] = mb
	m.mu.Unlock()

	log.Printf("%s connected port=%s bridgeId=%s fw=%s slots=%d", modeLabel, portName, info.BridgeID, info.Firmware, len(slots))

	// Probe hardware UART slots concurrently so startup is fast
	var wg sync.WaitGroup
	for _, slot := range slots {
		wg.Add(1)
		go func(ss *SlotSession) {
			defer wg.Done()
			if ss.Start(ctx) && !ss.IsIdentityProvisional() {
				m.mu.Lock()
				devID := ss.DeviceID()
				if existing, ok := m.sessions[devID]; !ok || existing == nil || !existing.IsActive() || existing == ss {
					m.sessions[devID] = ss
				}
				m.mu.Unlock()
			}
		}(slot)
	}
	wg.Wait()

	// Clean up automatically when USB cable is unplugged or bridge disconnects
	go func() {
		select {
		case <-bridge.Done():
		case <-ctx.Done():
			_ = bridge.Close()
		}
		for _, ss := range slots {
			ss.Stop()
			m.mu.Lock()
			if m.sessions[ss.DeviceID()] == ss {
				delete(m.sessions, ss.DeviceID())
			}
			m.mu.Unlock()
		}
		m.mu.Lock()
		if m.bridges[portName] == mb {
			delete(m.bridges, portName)
		}
		// Clear sibling-port backoffs on disconnect so failover or re-enumeration attaches immediately,
		// while preserving any active duplicate-rejection backoff placed on this port itself.
		selfBackoff, hasSelfBackoff := m.probeBackoff[portName]
		clear(m.probeBackoff)
		if hasSelfBackoff && time.Now().Before(selfBackoff) {
			m.probeBackoff[portName] = selfBackoff
		}
		m.mu.Unlock()
		log.Printf("%s disconnected port=%s bridgeId=%s", modeLabel, portName, info.BridgeID)
	}()

	return nil
}

// promoteProvisionalSession atomically checks identity uniqueness under Manager.mu before
// promoting a provisional direct USB modem to its verified IMEI identity. If another active
// bridge or session already owns that IMEI, the original stays untouched and the duplicate
// provisional bridge is closed cleanly.
func (m *Manager) promoteProvisionalSession(ss *SlotSession, oldDeviceID, imei string) (string, bool) {
	cleanIMEI := strings.TrimSpace(imei)
	if ss == nil || cleanIMEI == "" {
		return "", false
	}
	candidateBridgeID := "usb-" + cleanIMEI
	candidateDeviceID := fmt.Sprintf("%s-slot%d", candidateBridgeID, ss.slotIndex)
	portName := ss.bridge.PortName()

	m.mu.Lock()
	for existingPort, existingMB := range m.bridges {
		if existingPort != portName && strings.EqualFold(existingMB.bridge.Info().BridgeID, candidateBridgeID) {
			m.probeBackoff[portName] = time.Now().Add(10 * time.Minute)
			m.mu.Unlock()
			log.Printf("rejecting duplicate provisional promotion on port=%s (bridgeId=%s already active on %s); closing duplicate port", portName, candidateBridgeID, existingPort)
			_ = ss.bridge.Close()
			return "", false
		}
	}
	if existing, ok := m.sessions[candidateDeviceID]; ok && existing != nil && existing != ss && existing.IsActive() {
		m.probeBackoff[portName] = time.Now().Add(10 * time.Minute)
		m.mu.Unlock()
		log.Printf("rejecting duplicate provisional promotion on port=%s (deviceId=%s already owned by active session); closing duplicate port", portName, candidateDeviceID)
		_ = ss.bridge.Close()
		return "", false
	}
	newBridgeID, promoted := ss.bridge.PromoteDirectIdentity(cleanIMEI)
	if !promoted || newBridgeID == "" {
		m.mu.Unlock()
		return "", false
	}
	if oldDeviceID != "" && m.sessions[oldDeviceID] == ss {
		delete(m.sessions, oldDeviceID)
	}
	m.sessions[candidateDeviceID] = ss
	m.mu.Unlock()
	return candidateDeviceID, true
}

func (m *Manager) closeAll() {
	m.mu.RLock()
	var bridges []*serialmux.Bridge
	for _, mb := range m.bridges {
		bridges = append(bridges, mb.bridge)
	}
	m.mu.RUnlock()
	for _, b := range bridges {
		_ = b.Close()
	}
}
