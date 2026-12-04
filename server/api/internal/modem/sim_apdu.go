package modem

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"sms-forwarding/server/api/internal/esim"
)

// SIMAPDUTransmitter adapts a SlotSession into a thread-safe ISO-7816 APDU
// transmitter (compatible with github.com/damonto/wwan-go/sim/card.Transmitter)
// over AT+CSIM, with automatic fallback to AT+CCHO / AT+CGLA logical channels
// when a modem restricts AT+CSIM basic channel AID selection.
type SIMAPDUTransmitter struct {
	session     *SlotSession
	mu          sync.Mutex
	closed      bool
	logicalCh   int
	selectedAID string
}

func (s *SlotSession) NewSIMAPDUTransmitter() *SIMAPDUTransmitter {
	return &SIMAPDUTransmitter{session: s}
}

func (t *SIMAPDUTransmitter) Transmit(ctx context.Context, req []byte) ([]byte, error) {
	if len(req) < 4 {
		return nil, errors.New("sim apdu: command shorter than 4 bytes")
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return nil, errors.New("sim apdu: transmitter closed")
	}
	if !t.session.IsActive() {
		return nil, errors.New("sim apdu: modem slot is offline")
	}
	if t.session.IsAPDUExclusive() {
		return nil, errors.New("sim apdu: eSIM LPA download is active on this slot")
	}

	t.session.opMu.Lock()
	defer t.session.opMu.Unlock()

	if isSelectMasterFile(req) && t.logicalCh > 0 {
		t.closeLogicalLocked(ctx)
	}

	// Handle SELECT by AID (00 A4 04 ...): prefer AT+CCHO logical channel so basic channel 0 DF state
	// is isolated from AT+CNUM / AT+CSCA?, falling back to AT+CSIM if logical channels are unsupported.
	if isSelectByAID(req) {
		if t.logicalCh > 0 {
			t.closeLogicalLocked(ctx)
		}
		lc := int(req[4])
		if len(req) >= 5+lc && lc > 0 {
			aidHex := strings.ToUpper(hex.EncodeToString(req[5 : 5+lc]))
			ch, openErr := t.openLogicalLocked(ctx, aidHex)
			if openErr == nil && ch > 0 {
				t.logicalCh = ch
				t.selectedAID = aidHex
				t.session.setReservedSIMChannel(ch)
				// Synthesize minimal valid 3GPP ADF FCI TLV (62 04 82 02 41 38) + 9000
				return []byte{0x62, 0x04, 0x82, 0x02, 0x41, 0x38, 0x90, 0x00}, nil
			}
		}
		resp, err := t.transmitCSIMLocked(ctx, req)
		if err == nil {
			return resp, nil
		}
		return nil, err
	}

	// If an ADF is currently open on a logical channel via AT+CCHO, route subsequent APDUs exclusively via AT+CGLA
	if t.logicalCh > 0 {
		resp, err := t.transmitCGLALocked(ctx, t.logicalCh, req)
		if err != nil && t.selectedAID != "" {
			// Self-heal if modem closed or invalidated our logical channel
			t.closeLogicalLocked(ctx)
			if ch, openErr := t.openLogicalLocked(ctx, t.selectedAID); openErr == nil && ch > 0 {
				t.logicalCh = ch
				t.session.setReservedSIMChannel(ch)
				return t.transmitCGLALocked(ctx, t.logicalCh, req)
			}
		}
		return resp, err
	}

	return t.transmitCSIMLocked(ctx, req)
}

func (t *SIMAPDUTransmitter) Close() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return nil
	}
	t.closed = true
	if t.logicalCh > 0 && t.session.IsActive() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		t.session.opMu.Lock()
		t.closeLogicalLocked(ctx)
		t.session.opMu.Unlock()
		cancel()
	}
	return nil
}

func (t *SIMAPDUTransmitter) transmitCSIMLocked(ctx context.Context, apduBytes []byte) ([]byte, error) {
	resp, err := t.execCSIMOnceLocked(ctx, apduBytes)
	if err != nil {
		return nil, err
	}
	// Auto-retry ISO-7816 SW1=0x6C (wrong Le, exact length in SW2)
	if len(apduBytes) == 5 && len(resp) == 2 && resp[0] == 0x6C {
		retry := append([]byte(nil), apduBytes...)
		retry[4] = resp[1]
		return t.execCSIMOnceLocked(ctx, retry)
	}
	return resp, nil
}

func (t *SIMAPDUTransmitter) execCSIMOnceLocked(ctx context.Context, apduBytes []byte) ([]byte, error) {
	hexCmd := strings.ToUpper(hex.EncodeToString(apduBytes))
	cmd := fmt.Sprintf(`AT+CSIM=%d,"%s"`, len(hexCmd), hexCmd)
	raw, err := t.session.wire.ExecAT(ctx, cmd, 10*time.Second)
	if err != nil {
		return nil, err
	}
	if done, ok := hasCompleteATFinalResponse(raw); !done || !ok {
		return nil, fmt.Errorf("AT+CSIM error: %s", extractATErrorSummary(raw))
	}
	return parseCSIMResponse(raw)
}

func (t *SIMAPDUTransmitter) openLogicalLocked(ctx context.Context, aidHex string) (int, error) {
	raw, err := t.session.wire.ExecAT(ctx, fmt.Sprintf(`AT+CCHO="%s"`, aidHex), 5*time.Second)
	if err != nil {
		return 0, err
	}
	if done, ok := hasCompleteATFinalResponse(raw); !done || !ok {
		return 0, fmt.Errorf("AT+CCHO error: %s", extractATErrorSummary(raw))
	}
	ch, ok := esim.ParseChannelResponse(raw)
	if !ok {
		return 0, errors.New("missing +CCHO session id")
	}
	return ch, nil
}

func (t *SIMAPDUTransmitter) closeLogicalLocked(ctx context.Context) {
	if t.logicalCh <= 0 {
		return
	}
	ch := t.logicalCh
	_, _ = t.session.wire.ExecAT(ctx, fmt.Sprintf("AT+CCHC=%d", ch), 3*time.Second)
	t.logicalCh = 0
	t.session.clearReservedSIMChannel(ch)
}

func (t *SIMAPDUTransmitter) transmitCGLALocked(ctx context.Context, ch int, apduBytes []byte) ([]byte, error) {
	resp, err := t.execCGLAOnceLocked(ctx, ch, apduBytes)
	if err != nil {
		return nil, err
	}
	if len(apduBytes) == 5 && len(resp) == 2 && resp[0] == 0x6C {
		retry := append([]byte(nil), apduBytes...)
		retry[4] = resp[1]
		return t.execCGLAOnceLocked(ctx, ch, retry)
	}
	return resp, nil
}

func (t *SIMAPDUTransmitter) execCGLAOnceLocked(ctx context.Context, ch int, apduBytes []byte) ([]byte, error) {
	patched := append([]byte(nil), apduBytes...)
	patched[0] = esim.CLAForChannel(ch, patched[0])
	hexCmd := strings.ToUpper(hex.EncodeToString(patched))
	cmd := fmt.Sprintf(`AT+CGLA=%d,%d,"%s"`, ch, len(hexCmd), hexCmd)
	raw, err := t.session.wire.ExecAT(ctx, cmd, 10*time.Second)
	if err != nil {
		return nil, err
	}
	if done, ok := hasCompleteATFinalResponse(raw); !done || !ok {
		return nil, fmt.Errorf("AT+CGLA error: %s", extractATErrorSummary(raw))
	}
	return parseChannelAPDUResponse(raw, "+CGLA:")
}

func isSelectByAID(apdu []byte) bool {
	return len(apdu) >= 5 && (apdu[0]&0xFC) == 0x00 && apdu[1] == 0xA4 && apdu[2] == 0x04
}

func isSelectMasterFile(apdu []byte) bool {
	return len(apdu) >= 7 && (apdu[0]&0xFC) == 0x00 && apdu[1] == 0xA4 && apdu[2] == 0x00 && apdu[4] == 0x02 && apdu[5] == 0x3F && apdu[6] == 0x00
}

func parseCSIMResponse(raw string) ([]byte, error) {
	return parseChannelAPDUResponse(raw, "+CSIM:")
}

func parseChannelAPDUResponse(raw string, tag string) ([]byte, error) {
	idx := strings.Index(raw, tag)
	if idx < 0 {
		return nil, fmt.Errorf("missing %s response payload", tag)
	}
	rest := raw[idx+len(tag):]
	if nl := strings.IndexAny(rest, "\r\n"); nl >= 0 {
		rest = rest[:nl]
	}
	q1 := strings.IndexByte(rest, '"')
	if q1 >= 0 {
		q2 := strings.IndexByte(rest[q1+1:], '"')
		if q2 > 0 {
			return hex.DecodeString(strings.TrimSpace(rest[q1+1 : q1+1+q2]))
		}
	}
	parts := strings.Split(rest, ",")
	if len(parts) >= 2 {
		hexStr := strings.Trim(strings.TrimSpace(parts[1]), `"`)
		if _, err := strconv.Atoi(strings.TrimSpace(parts[0])); err == nil && len(hexStr) >= 4 {
			return hex.DecodeString(hexStr)
		}
	}
	return nil, fmt.Errorf("malformed %s response: %s", tag, strings.TrimSpace(rest))
}
