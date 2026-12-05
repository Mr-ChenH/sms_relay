package modem

import (
	"context"
	"errors"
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
	portName string
	bridge   *serialmux.Bridge
	slots    []*SlotSession
}

// Manager discovers USB ESP32-C3 Dual-UART Bridges, manages SlotSessions,
// dispatches device commands, and implements lpa.Transport.
type Manager struct {
	store      StoreBackend
	cfg        Config
	openPortFn func(name string, baud int) (io.ReadWriteCloser, error)
	listPortFn func() ([]string, error)

	mu                sync.RWMutex
	runCtx            context.Context
	bridges           map[string]*managedBridge // keyed by OS portName
	sessions          map[string]*SlotSession   // keyed by terminal DeviceID (e.g. "c3-xxx-slot1")
	probing           map[string]struct{}
	rescanCh          chan struct{}
	onCellularCall    func(CellularCallEvent)
	imsSMSSender      func(ctx context.Context, deviceID, phone, body string, preferIMS bool) (string, bool, error)
	onProfileSwitched func(deviceID, iccid string)
}

func NewManager(store StoreBackend, cfg Config) *Manager {
	if cfg.BaudRate <= 0 {
		cfg.BaudRate = serialmux.DefaultBaudRate
	}
	return &Manager{
		store:      store,
		cfg:        cfg,
		openPortFn: serialmux.OpenPort,
		listPortFn: serialmux.ListPorts,
		bridges:    make(map[string]*managedBridge),
		sessions:   make(map[string]*SlotSession),
		probing:    make(map[string]struct{}),
		rescanCh:   make(chan struct{}, 1),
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
			Port:        mb.portName,
			BridgeID:    info.BridgeID,
			Firmware:    info.Firmware,
			Slots:       info.Slots,
			ActiveSlots: activeSlots,
			DeviceIDs:   slotIDs,
			SlotStates:  slotStates,
			FreeHeapKB:  int(info.FreeHeap / 1024),
			UptimeSec:   int64(info.UptimeMs / 1000),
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

	if session != nil && session.IsActive() {
		session.EnqueueCommand(command)
		return
	}

	if bridgeSlot != nil && (command.Type == "modem_poweron" || command.Type == "modem_poweroff") {
		go m.executeOfflineSlotPowerCommand(bridgeSlot, command)
	}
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

func (m *Manager) SetProfileSwitchedHandler(fn func(deviceID, iccid string)) {
	m.mu.Lock()
	m.onProfileSwitched = fn
	sessions := m.allBridgeSlotsLocked()
	m.mu.Unlock()
	for _, s := range sessions {
		s.SetProfileSwitchedHandler(fn)
	}
}

// AttachReadWriteCloser connects an already-opened stream (used in unit/integration tests or custom transports).
func (m *Manager) AttachReadWriteCloser(ctx context.Context, portName string, rwc io.ReadWriteCloser) error {
	m.mu.Lock()
	if m.runCtx == nil {
		m.runCtx = ctx
	}
	m.mu.Unlock()
	return m.attachPort(ctx, portName, rwc)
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

func (m *Manager) scanOnce(ctx context.Context) {
	for _, portName := range m.candidatePorts() {
		m.mu.Lock()
		_, connected := m.bridges[portName]
		_, inFlight := m.probing[portName]
		if connected || inFlight {
			m.mu.Unlock()
			continue
		}
		m.probing[portName] = struct{}{}
		m.mu.Unlock()

		go func(p string) {
			defer func() {
				m.mu.Lock()
				delete(m.probing, p)
				m.mu.Unlock()
			}()
			rwc, err := m.openPortFn(p, m.cfg.BaudRate)
			if err != nil {
				return
			}
			if err := m.attachPort(ctx, p, rwc); err != nil {
				_ = rwc.Close()
			}
		}(portName)
	}
}

func (m *Manager) attachPort(ctx context.Context, portName string, rwc io.ReadWriteCloser) error {
	handshakeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	bridge, err := serialmux.ConnectBridge(handshakeCtx, portName, rwc)
	cancel()
	if err != nil {
		return err
	}

	info := bridge.Info()
	log.Printf("usb bridge connected port=%s bridgeId=%s fw=%s slots=%d", portName, info.BridgeID, info.Firmware, info.Slots)

	s0 := NewSlotSession(bridge, bridge.Slot(serialmux.ChannelSlot0), 1, m.store)
	s1 := NewSlotSession(bridge, bridge.Slot(serialmux.ChannelSlot1), 2, m.store)
	m.mu.RLock()
	callFn := m.onCellularCall
	smsFn := m.imsSMSSender
	profFn := m.onProfileSwitched
	m.mu.RUnlock()
	for _, ss := range []*SlotSession{s0, s1} {
		if callFn != nil {
			ss.SetCellularCallHandler(callFn)
		}
		if smsFn != nil {
			ss.SetIMSSMSSender(smsFn)
		}
		if profFn != nil {
			ss.SetProfileSwitchedHandler(profFn)
		}
	}
	slots := []*SlotSession{s0, s1}

	mb := &managedBridge{
		portName: portName,
		bridge:   bridge,
		slots:    slots,
	}

	m.mu.Lock()
	m.bridges[portName] = mb
	m.mu.Unlock()

	// Probe both hardware UART slots concurrently so startup is fast
	var wg sync.WaitGroup
	for _, slot := range slots {
		wg.Add(1)
		go func(ss *SlotSession) {
			defer wg.Done()
			if ss.Start(ctx) {
				m.mu.Lock()
				m.sessions[ss.DeviceID()] = ss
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
		m.mu.Unlock()
		log.Printf("usb bridge disconnected port=%s bridgeId=%s", portName, info.BridgeID)
	}()

	return nil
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
