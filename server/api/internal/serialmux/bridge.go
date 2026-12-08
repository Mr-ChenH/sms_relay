package serialmux

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"
)

type ctrlWaitEntry struct {
	ackType uint8
	match   func(Frame) bool
	ch      chan Frame
}

// Bridge manages one multiplexed USB connection to an ESP32-C3 Dual-UART Bridge,
// or a single-slot direct USB AT modem connection (direct=true).
type Bridge struct {
	portName   string
	rwc        io.ReadWriteCloser
	direct     bool
	startedAt  time.Time
	writeMu    sync.Mutex
	infoMu     sync.RWMutex
	info       BridgeInfo
	slots      map[uint8]*SlotPort
	ctrlOpMu   sync.Mutex
	ctrlWaitMu sync.Mutex
	ctrlWaiter *ctrlWaitEntry
	lastRxUnix atomic.Int64
	pingSeq    atomic.Uint32
	done       chan struct{}
	closeOnce  sync.Once
}

// SlotPort represents a single hardware UART + EN pin slot on a Bridge.
type SlotPort struct {
	bridge     *Bridge
	channel    uint8
	rxCh       chan []byte
	desiredOff atomic.Bool
	hookMu     sync.RWMutex
	onPowerOff func()
}

// ConnectBridge performs the Mux Protocol v1 HELLO handshake over rwc and starts
// background read and keepalive loops. If rwc is NOT an SMSHub ESP32-C3 bridge,
// ConnectBridge closes rwc and returns an error.
func ConnectBridge(ctx context.Context, portName string, rwc io.ReadWriteCloser) (*Bridge, error) {
	b := &Bridge{
		portName: portName,
		rwc:      rwc,
		slots:    make(map[uint8]*SlotPort, 2),
		done:     make(chan struct{}),
	}
	b.slots[ChannelSlot0] = &SlotPort{bridge: b, channel: ChannelSlot0, rxCh: make(chan []byte, 256)}
	b.slots[ChannelSlot1] = &SlotPort{bridge: b, channel: ChannelSlot1, rxCh: make(chan []byte, 256)}
	b.lastRxUnix.Store(time.Now().UnixNano())

	go b.readLoop()

	info, err := b.handshake(ctx)
	if err != nil {
		_ = b.Close()
		return nil, err
	}
	b.applyHelloInfo(info)

	go b.keepaliveLoop()
	return b, nil
}

func (b *Bridge) applyHelloInfo(info BridgeInfo) {
	b.infoMu.Lock()
	b.info = info
	b.infoMu.Unlock()

	for idx, ch := range []uint8{ChannelSlot0, ChannelSlot1} {
		if idx >= len(info.SlotDesired) {
			break
		}
		slot := b.slots[ch]
		if slot == nil {
			continue
		}
		off := !info.SlotDesired[idx]
		wasOff := slot.desiredOff.Swap(off)
		if off && !wasOff {
			slot.notifyPowerOff()
		}
	}
}

func (b *Bridge) PortName() string { return b.portName }

func (b *Bridge) IsDirect() bool { return b.direct }

func (b *Bridge) Done() <-chan struct{} { return b.done }

func (b *Bridge) Info() BridgeInfo {
	b.infoMu.RLock()
	info := b.info
	b.infoMu.RUnlock()
	if b.direct && !b.startedAt.IsZero() {
		info.UptimeMs = uint64(time.Since(b.startedAt).Milliseconds())
	}
	return info
}

func (b *Bridge) Slot(channel uint8) *SlotPort {
	return b.slots[channel]
}

func (b *Bridge) Close() error {
	var err error
	b.closeOnce.Do(func() {
		close(b.done)
		err = b.rwc.Close()
	})
	return err
}

func (b *Bridge) SendFrame(f Frame) error {
	select {
	case <-b.done:
		return ErrClosed
	default:
	}
	wire, err := EncodeFrame(f)
	if err != nil {
		return err
	}
	b.writeMu.Lock()
	defer b.writeMu.Unlock()
	_, err = b.rwc.Write(wire)
	return err
}

func (b *Bridge) controlRoundTrip(ctx context.Context, req Frame, ackType uint8, match func(Frame) bool, timeout time.Duration) (Frame, error) {
	b.ctrlOpMu.Lock()
	defer b.ctrlOpMu.Unlock()

	entry := &ctrlWaitEntry{
		ackType: ackType,
		match:   match,
		ch:      make(chan Frame, 1),
	}
	b.ctrlWaitMu.Lock()
	b.ctrlWaiter = entry
	b.ctrlWaitMu.Unlock()
	defer func() {
		b.ctrlWaitMu.Lock()
		if b.ctrlWaiter == entry {
			b.ctrlWaiter = nil
		}
		b.ctrlWaitMu.Unlock()
	}()

	if err := b.SendFrame(req); err != nil {
		return Frame{}, err
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case resp := <-entry.ch:
		if resp.Type == TypeError {
			return Frame{}, fmt.Errorf("bridge control error on %s: %s", b.portName, string(resp.Payload))
		}
		return resp, nil
	case <-b.done:
		return Frame{}, ErrClosed
	case <-ctx.Done():
		return Frame{}, ctx.Err()
	case <-timer.C:
		return Frame{}, fmt.Errorf("bridge control command 0x%02x timed out on %s", req.Type, b.portName)
	}
}

func (b *Bridge) handshake(ctx context.Context) (BridgeInfo, error) {
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		resp, err := b.controlRoundTrip(ctx, Frame{Channel: ChannelControl, Type: TypeHello}, TypeHelloAck, nil, 700*time.Millisecond)
		if err != nil {
			lastErr = err
			select {
			case <-ctx.Done():
				return BridgeInfo{}, ctx.Err()
			case <-time.After(150 * time.Millisecond):
			}
			continue
		}
		var info BridgeInfo
		if err := json.Unmarshal(resp.Payload, &info); err != nil {
			return BridgeInfo{}, fmt.Errorf("invalid HELLO_ACK payload on %s: %w", b.portName, err)
		}
		if info.BridgeID == "" || info.Proto != int(ProtoVer) {
			return BridgeInfo{}, fmt.Errorf("unsupported bridge on %s: id=%q proto=%d", b.portName, info.BridgeID, info.Proto)
		}
		if info.Slots <= 0 {
			info.Slots = 2
		}
		return info, nil
	}
	return BridgeInfo{}, fmt.Errorf("not an SMSHub USB bridge on %s: %w", b.portName, lastErr)
}

func (b *Bridge) readLoop() {
	defer func() {
		for _, slot := range b.slots {
			close(slot.rxCh)
		}
	}()
	var dec Decoder
	buf := make([]byte, 1024)
	frames := make([]Frame, 0, 8)
	for {
		select {
		case <-b.done:
			return
		default:
		}
		n, err := b.rwc.Read(buf)
		if n > 0 {
			b.lastRxUnix.Store(time.Now().UnixNano())
			frames = dec.Feed(buf[:n], frames[:0])
			for _, f := range frames {
				b.dispatchFrame(f)
			}
		}
		if err != nil {
			_ = b.Close()
			return
		}
	}
}

func (b *Bridge) dispatchFrame(f Frame) {
	if f.Channel == ChannelControl {
		if f.Type == TypeHelloAck {
			var info BridgeInfo
			if json.Unmarshal(f.Payload, &info) == nil && info.BridgeID != "" {
				b.applyHelloInfo(info)
			}
		}
		b.ctrlWaitMu.Lock()
		waiter := b.ctrlWaiter
		b.ctrlWaitMu.Unlock()
		if waiter != nil {
			matched := f.Type == TypeError || (f.Type == waiter.ackType && (waiter.match == nil || waiter.match(f)))
			if matched {
				select {
				case waiter.ch <- f:
				default:
				}
			}
		}
		return
	}

	slot := b.slots[f.Channel]
	if slot != nil && f.Type == TypeUARTData && len(f.Payload) > 0 {
		select {
		case slot.rxCh <- f.Payload:
		default:
			// Drop oldest chunk only if consumer is severely stalled to prevent wedging Slot 1 when Slot 0 stalls
			select {
			case <-slot.rxCh:
			default:
			}
			select {
			case slot.rxCh <- f.Payload:
			default:
			}
		}
	}
}

func (b *Bridge) keepaliveLoop() {
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-b.done:
			return
		case <-ticker.C:
			lastRx := time.Unix(0, b.lastRxUnix.Load())
			if time.Since(lastRx) > 10*time.Second {
				_ = b.Close()
				return
			}
			var token [4]byte
			binary.LittleEndian.PutUint32(token[:], b.pingSeq.Add(1))
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			// Refresh bridge FreeHeap/Uptime periodically via HELLO every 4th tick, else token-verified PING
			if b.pingSeq.Load()%4 == 0 {
				_, _ = b.controlRoundTrip(ctx, Frame{Channel: ChannelControl, Type: TypeHello}, TypeHelloAck, nil, 1500*time.Millisecond)
			} else {
				expectedToken := token
				_, _ = b.controlRoundTrip(ctx, Frame{Channel: ChannelControl, Type: TypePing, Payload: token[:]}, TypePong, func(resp Frame) bool {
					return bytes.Equal(resp.Payload, expectedToken[:])
				}, 1500*time.Millisecond)
			}
			cancel()
		}
	}
}

func (s *SlotPort) Bridge() *Bridge { return s.bridge }

func (s *SlotPort) RxChan() <-chan []byte { return s.rxCh }

// IsDesiredPowerOn reports whether the bridge's desired power state for this slot is ON
// (defaults to true until PowerOff is called or HELLO_ACK reports slotDesired=false).
func (s *SlotPort) IsDesiredPowerOn() bool {
	return !s.desiredOff.Load()
}

// SetPowerOffListener registers a callback invoked immediately whenever this slot
// transitions to manual PowerOff (either via PowerOff() or synced from HELLO_ACK).
func (s *SlotPort) SetPowerOffListener(fn func()) {
	s.hookMu.Lock()
	s.onPowerOff = fn
	s.hookMu.Unlock()
}

func (s *SlotPort) notifyPowerOff() {
	s.hookMu.RLock()
	fn := s.onPowerOff
	s.hookMu.RUnlock()
	if fn != nil {
		fn()
	}
}

func (s *SlotPort) Write(p []byte) (int, error) {
	if s.bridge.direct {
		select {
		case <-s.bridge.done:
			return 0, ErrClosed
		default:
		}
		s.bridge.writeMu.Lock()
		defer s.bridge.writeMu.Unlock()
		return s.bridge.rwc.Write(p)
	}
	total := 0
	for start := 0; start < len(p); start += UARTChunk {
		end := start + UARTChunk
		if end > len(p) {
			end = len(p)
		}
		chunk := make([]byte, end-start)
		copy(chunk, p[start:end])
		if err := s.bridge.SendFrame(Frame{Channel: s.channel, Type: TypeUARTData, Payload: chunk}); err != nil {
			return total, err
		}
		total += len(chunk)
	}
	return total, nil
}

func decodePowerAckError(actionLabel string, payload []byte) error {
	if len(payload) < 3 {
		return fmt.Errorf("bridge returned truncated %s ack", actionLabel)
	}
	switch payload[2] {
	case PowerStatusOK:
		return nil
	case PowerStatusNoRail:
		return fmt.Errorf("bridge rejected %s: %w", actionLabel, ErrModemPowerOff)
	case PowerStatusSlotOff:
		return fmt.Errorf("bridge rejected %s: %w", actionLabel, ErrSlotPoweredOff)
	case PowerStatusNVSFail:
		return fmt.Errorf("%s: %w", actionLabel, ErrPowerNVSPersist)
	default:
		return fmt.Errorf("bridge rejected %s (status=%d)", actionLabel, payload[2])
	}
}

func (s *SlotPort) setPowerAction(ctx context.Context, action uint8) error {
	payload := [2]byte{s.channel, action}
	resp, err := s.bridge.controlRoundTrip(ctx, Frame{Channel: ChannelControl, Type: TypeSlotPower, Payload: payload[:]}, TypeSlotPowerAck, func(f Frame) bool {
		return len(f.Payload) >= 2 && f.Payload[0] == s.channel && f.Payload[1] == action
	}, 2*time.Second)
	if err != nil {
		return err
	}
	return decodePowerAckError("slot power action", resp.Payload)
}

func (s *SlotPort) PowerOff(ctx context.Context) error {
	if s.bridge.direct {
		return ErrDirectNoPowerControl
	}
	err := s.setPowerAction(ctx, PowerOff)
	if err == nil || errors.Is(err, ErrPowerNVSPersist) {
		// Hardware EN/TX ARE driven LOW now even if NVS commit failed: update RAM state & notify listeners
		s.desiredOff.Store(true)
		s.notifyPowerOff()
	}
	return err
}

func (s *SlotPort) PowerOn(ctx context.Context) error {
	if s.bridge.direct {
		s.desiredOff.Store(false)
		return nil
	}
	err := s.setPowerAction(ctx, PowerOn)
	if err == nil || errors.Is(err, ErrPowerNVSPersist) {
		s.desiredOff.Store(false)
	}
	return err
}

// PowerPark parks an empty/unresponsive slot's pins LOW (0.0V) without marking it
// as manually powered off, so future Rescan / service restarts can still probe it.
// Falls back cleanly if connected to legacy (< v2.2.2) bridge firmware.
func (s *SlotPort) PowerPark(ctx context.Context) error {
	if s.bridge.direct {
		return nil
	}
	payload := [2]byte{s.channel, PowerPark}
	resp, err := s.bridge.controlRoundTrip(ctx, Frame{Channel: ChannelControl, Type: TypeSlotPower, Payload: payload[:]}, TypeSlotPowerAck, func(f Frame) bool {
		return len(f.Payload) >= 2 && f.Payload[0] == s.channel && f.Payload[1] == PowerPark
	}, 2*time.Second)
	if err != nil {
		return err
	}
	if len(resp.Payload) >= 3 && resp.Payload[2] == PowerStatusInvalid {
		// Legacy firmware (< v2.2.2) without PowerPark action: fall back to low-level PowerOff wire frame
		// WITHOUT setting local desiredOff, and propagate transport/ack errors truthfully.
		legacy := [2]byte{s.channel, PowerOff}
		legacyResp, legacyErr := s.bridge.controlRoundTrip(ctx, Frame{Channel: ChannelControl, Type: TypeSlotPower, Payload: legacy[:]}, TypeSlotPowerAck, func(f Frame) bool {
			return len(f.Payload) >= 2 && f.Payload[0] == s.channel && f.Payload[1] == PowerOff
		}, 2*time.Second)
		if legacyErr != nil {
			return legacyErr
		}
		return decodePowerAckError("legacy slot power park", legacyResp.Payload)
	}
	return decodePowerAckError("slot power park", resp.Payload)
}

func (s *SlotPort) PowerReset(ctx context.Context, holdLowMs uint16) error {
	if s.bridge.direct {
		return ErrDirectNoPowerControl
	}
	if holdLowMs == 0 {
		holdLowMs = 1200
	}
	var payload [4]byte
	payload[0] = s.channel
	payload[1] = PowerReset
	binary.LittleEndian.PutUint16(payload[2:4], holdLowMs)
	resp, err := s.bridge.controlRoundTrip(ctx, Frame{Channel: ChannelControl, Type: TypeSlotPower, Payload: payload[:]}, TypeSlotPowerAck, func(f Frame) bool {
		return len(f.Payload) >= 2 && f.Payload[0] == s.channel && f.Payload[1] == PowerReset
	}, 2*time.Second)
	if err != nil {
		return err
	}
	err = decodePowerAckError("slot power reset", resp.Payload)
	if errors.Is(err, ErrSlotPoweredOff) {
		s.desiredOff.Store(true)
	}
	return err
}

func (s *SlotPort) ConfigureUART(ctx context.Context, baud uint32, flush bool) error {
	if s.bridge.direct {
		if flush {
			s.drainRx()
		}
		return nil
	}
	var payload [6]byte
	payload[0] = s.channel
	if flush {
		payload[1] = 0x01
	}
	binary.LittleEndian.PutUint32(payload[2:6], baud)
	resp, err := s.bridge.controlRoundTrip(ctx, Frame{Channel: ChannelControl, Type: TypeUARTConfig, Payload: payload[:]}, TypeUARTConfigAck, func(f Frame) bool {
		return len(f.Payload) >= 1 && f.Payload[0] == s.channel
	}, 2*time.Second)
	if err != nil {
		return err
	}
	if len(resp.Payload) < 2 || resp.Payload[1] != 0 {
		return errors.New("bridge rejected UART configuration")
	}
	return nil
}

func (s *SlotPort) FlushUART(ctx context.Context) error {
	return s.ConfigureUART(ctx, 0, true)
}
