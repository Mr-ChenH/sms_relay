package serialmux

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"
)

const DirectBridgeFirmware = "direct-usb-at"

var reDirectIMEI = regexp.MustCompile(`\b\d{15}\b`)

// ConnectDirectModem probes a raw USB/TTL serial stream for a direct AT cellular
// modem (e.g. ML307R/ML307A/CLM920 plugged directly into host USB without an ESP32-C3 bridge).
// Device identity priority:
//  1. Verified 15-digit IMEI ("usb-<imei>")
//  2. Reliable physical USB serial number ("usb-sn-<serial>")
//  3. Unique ephemeral provisional identity ("usb-tmp-<rand>") with IdentityProvisional=true
//     so two distinct physical modems on the same OS port NEVER inherit each other's device record.
//
// On failure, rwc is closed and an error is returned.
func ConnectDirectModem(ctx context.Context, portName string, rwc io.ReadWriteCloser) (*Bridge, error) {
	now := time.Now()
	b := &Bridge{
		portName:  portName,
		rwc:       rwc,
		direct:    true,
		startedAt: now,
		slots:     make(map[uint8]*SlotPort, 1),
		done:      make(chan struct{}),
	}
	slot0 := &SlotPort{bridge: b, channel: ChannelSlot0, rxCh: make(chan []byte, 256)}
	b.slots[ChannelSlot0] = slot0
	b.lastRxUnix.Store(now.UnixNano())

	go b.directReadLoop(slot0)

	// Escape any stale SMS prompt and discard initial boot noise
	_, _ = slot0.Write([]byte{0x1B, '\r'})
	select {
	case <-time.After(60 * time.Millisecond):
	case <-ctx.Done():
		_ = b.Close()
		return nil, ctx.Err()
	}
	slot0.drainRx()

	atOK := false
	for attempt := 0; attempt < 3; attempt++ {
		resp, err := directProbeAT(ctx, slot0, "AT", 650*time.Millisecond)
		if err == nil && hasExactATOK(resp) {
			atOK = true
			break
		}
		select {
		case <-time.After(150 * time.Millisecond):
		case <-ctx.Done():
			_ = b.Close()
			return nil, ctx.Err()
		}
	}
	if !atOK {
		_ = b.Close()
		return nil, fmt.Errorf("not a direct AT modem on %s: AT probe did not return OK", portName)
	}

	_, _ = directProbeAT(ctx, slot0, "ATE0", 500*time.Millisecond)

	imei := probeDirectIMEI(ctx, slot0)
	if imei == "" {
		// Brief settle retry for freshly booted modems whose NV IMEI becomes readable shortly after AT ready
		select {
		case <-time.After(200 * time.Millisecond):
		case <-ctx.Done():
			_ = b.Close()
			return nil, ctx.Err()
		}
		imei = probeDirectIMEI(ctx, slot0)
	}

	bridgeID := ""
	identitySource := "provisional"
	provisional := false
	switch {
	case imei != "":
		bridgeID = "usb-" + imei
		identitySource = "imei"
	case PortUSBSerial(portName) != "":
		bridgeID = "usb-sn-" + sanitizeDirectPortID(PortUSBSerial(portName))
		identitySource = "usb_serial"
	default:
		bridgeID = "usb-tmp-" + randomDirectToken()
		identitySource = "provisional"
		provisional = true
	}

	railOK := true
	b.infoMu.Lock()
	b.info = BridgeInfo{
		BridgeID:            bridgeID,
		Proto:               int(ProtoVer),
		Firmware:            DirectBridgeFirmware,
		Slots:               1,
		IdentitySource:      identitySource,
		IdentityProvisional: provisional,
		RailOK:              &railOK,
		SlotDesired:         []bool{true},
		UptimeMs:            uint64(time.Since(now).Milliseconds()),
	}
	b.infoMu.Unlock()

	slot0.drainRx()
	return b, nil
}

// PromoteDirectIdentity upgrades a provisional direct bridge's identity once a verified
// 15-digit IMEI is read after boot.
func (b *Bridge) PromoteDirectIdentity(imei string) (string, bool) {
	clean := extractDirectIMEI(imei)
	if !b.direct || clean == "" {
		return "", false
	}
	newID := "usb-" + clean
	b.infoMu.Lock()
	defer b.infoMu.Unlock()
	if !b.info.IdentityProvisional && b.info.BridgeID == newID {
		return newID, false
	}
	b.info.BridgeID = newID
	b.info.IdentitySource = "imei"
	b.info.IdentityProvisional = false
	return newID, true
}

func probeDirectIMEI(ctx context.Context, slot *SlotPort) string {
	for _, cmd := range []string{"AT+CGSN=1", "AT+CGSN", "AT+GSN"} {
		if resp, err := directProbeAT(ctx, slot, cmd, 800*time.Millisecond); err == nil {
			if imei := extractDirectIMEI(resp); imei != "" {
				return imei
			}
		}
	}
	return ""
}

func randomDirectToken() string {
	var raw [6]byte
	if _, err := rand.Read(raw[:]); err == nil {
		return hex.EncodeToString(raw[:])
	}
	return fmt.Sprintf("%x", time.Now().UnixNano()&0xffffffffffff)
}

func (b *Bridge) directReadLoop(slot *SlotPort) {
	defer close(slot.rxCh)
	buf := make([]byte, 1024)
	for {
		select {
		case <-b.done:
			return
		default:
		}
		n, err := b.rwc.Read(buf)
		if n > 0 {
			b.lastRxUnix.Store(time.Now().UnixNano())
			chunk := make([]byte, n)
			copy(chunk, buf[:n])
			select {
			case slot.rxCh <- chunk:
			default:
				select {
				case <-slot.rxCh:
				default:
				}
				select {
				case slot.rxCh <- chunk:
				default:
				}
			}
		}
		if err != nil {
			_ = b.Close()
			return
		}
	}
}

func (s *SlotPort) drainRx() {
	for {
		select {
		case _, ok := <-s.rxCh:
			if !ok {
				return
			}
		default:
			return
		}
	}
}

func directProbeAT(ctx context.Context, slot *SlotPort, cmd string, timeout time.Duration) (string, error) {
	slot.drainRx()
	if _, err := slot.Write([]byte(cmd + "\r\n")); err != nil {
		return "", err
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	var sb strings.Builder
	for {
		select {
		case chunk, ok := <-slot.rxCh:
			if !ok {
				return sb.String(), ErrClosed
			}
			sb.Write(chunk)
			text := sb.String()
			if hasExactATOK(text) || hasExactATError(text) {
				return text, nil
			}
			if sb.Len() > 4096 {
				return text, nil
			}
		case <-slot.bridge.done:
			return sb.String(), ErrClosed
		case <-ctx.Done():
			return sb.String(), ctx.Err()
		case <-timer.C:
			return sb.String(), context.DeadlineExceeded
		}
	}
}

func hasExactATOK(resp string) bool {
	for _, line := range strings.Split(strings.ReplaceAll(resp, "\r", "\n"), "\n") {
		if strings.TrimSpace(line) == "OK" {
			return true
		}
	}
	return false
}

func hasExactATError(resp string) bool {
	for _, line := range strings.Split(strings.ReplaceAll(resp, "\r", "\n"), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "ERROR" || strings.HasPrefix(trimmed, "+CME ERROR") || strings.HasPrefix(trimmed, "+CMS ERROR") {
			return true
		}
	}
	return false
}

func extractDirectIMEI(resp string) string {
	return reDirectIMEI.FindString(resp)
}

func sanitizeDirectPortID(portName string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(portName)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "modem"
	}
	return b.String()
}
