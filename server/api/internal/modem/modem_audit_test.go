package modem

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"sms-forwarding/server/api/internal/model"
	"sms-forwarding/server/api/internal/pdu"
	"sms-forwarding/server/api/internal/serialmux"
)

type stubStoreBackend struct {
	mu          sync.Mutex
	storeSMSErr error
	storedSMS   []model.TerminalSMSRequest
	activeSMSC  string
	logs        []model.TerminalLogRequest
}

func (s *stubStoreBackend) RegisterTerminal(req model.TerminalRegisterRequest) (model.Device, error) {
	return model.Device{ID: "dev-1", DeviceID: req.DeviceID, Name: req.Name}, nil
}
func (s *stubStoreBackend) Heartbeat(model.TerminalHeartbeatRequest) (model.Device, error) {
	return model.Device{ID: "dev-1"}, nil
}
func (s *stubStoreBackend) MarkTerminalOffline(string) error { return nil }
func (s *stubStoreBackend) StoreTerminalSMS(req model.TerminalSMSRequest) (model.SMSMessage, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.storeSMSErr != nil {
		return model.SMSMessage{}, false, s.storeSMSErr
	}
	s.storedSMS = append(s.storedSMS, req)
	return model.SMSMessage{ID: fmt.Sprintf("sms-%d", len(s.storedSMS)), Sender: req.Sender, Body: req.Body}, true, nil
}
func (s *stubStoreBackend) StoreTerminalLogs(req model.TerminalLogRequest) error {
	s.mu.Lock()
	s.logs = append(s.logs, req)
	s.mu.Unlock()
	return nil
}
func (s *stubStoreBackend) UpdateCommandStatus(string, model.TerminalCommandResultRequest) (model.DeviceCommand, error) {
	return model.DeviceCommand{}, nil
}
func (s *stubStoreBackend) CompleteCommand(string, model.TerminalCommandResultRequest) (model.DeviceCommand, error) {
	return model.DeviceCommand{}, nil
}
func (s *stubStoreBackend) ReplaceTerminalEsimProfiles(model.TerminalEsimProfilesRequest) ([]model.EsimProfile, error) {
	return nil, nil
}
func (s *stubStoreBackend) ActiveProfileSMSC(string, string) string { return s.activeSMSC }

func startTestBridgeSession(t *testing.T, st StoreBackend, atResponder func(cmd string, waitingPDU bool, pduLine string) (reply string, expectPDU bool)) (*SlotSession, func()) {
	t.Helper()
	hostSide, mcuSide := net.Pipe()

	go func() {
		var dec serialmux.Decoder
		buf := make([]byte, 2048)
		var frames []serialmux.Frame
		var rxBuf bytes.Buffer
		waitingPDU := false

		sendSlot0 := func(text string) {
			if text == "" {
				return
			}
			wire, _ := serialmux.EncodeFrame(serialmux.Frame{
				Channel: serialmux.ChannelSlot0,
				Type:    serialmux.TypeUARTData,
				Payload: []byte(text),
			})
			_, _ = mcuSide.Write(wire)
		}

		for {
			n, err := mcuSide.Read(buf)
			if err != nil {
				return
			}
			frames = dec.Feed(buf[:n], frames[:0])
			for _, f := range frames {
				switch {
				case f.Channel == serialmux.ChannelControl && f.Type == serialmux.TypeHello:
					ack, _ := serialmux.EncodeFrame(serialmux.Frame{
						Channel: serialmux.ChannelControl,
						Type:    serialmux.TypeHelloAck,
						Payload: []byte(`{"bridgeId":"c3-audit001","proto":1,"fw":"2.0.0-usb-bridge","slots":2,"uptimeMs":1000,"freeHeap":200000}`),
					})
					_, _ = mcuSide.Write(ack)
				case f.Channel == serialmux.ChannelControl && f.Type == serialmux.TypePing:
					ack, _ := serialmux.EncodeFrame(serialmux.Frame{
						Channel: serialmux.ChannelControl,
						Type:    serialmux.TypePong,
						Payload: f.Payload,
					})
					_, _ = mcuSide.Write(ack)
				case f.Channel == serialmux.ChannelSlot0 && f.Type == serialmux.TypeUARTData:
					rxBuf.Write(f.Payload)
					for {
						data := rxBuf.Bytes()
						if waitingPDU {
							idx := bytes.IndexByte(data, 0x1A)
							if idx < 0 {
								if esc := bytes.IndexByte(data, 0x1B); esc >= 0 {
									rxBuf.Next(esc + 1)
									waitingPDU = false
									continue
								}
								break
							}
							pduHex := string(data[:idx])
							rxBuf.Next(idx + 1)
							waitingPDU = false
							reply, _ := atResponder("", true, pduHex)
							sendSlot0(reply)
							continue
						}
						cr := bytes.IndexByte(data, '\r')
						if cr < 0 {
							break
						}
						cmd := strings.TrimSpace(string(data[:cr]))
						rxBuf.Next(cr + 1)
						if cmd == "" {
							continue
						}
						reply, nextPDU := atResponder(cmd, false, "")
						waitingPDU = nextPDU
						sendSlot0(reply)
					}
				}
			}
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	bridge, err := serialmux.ConnectBridge(ctx, "pipe-test", hostSide)
	if err != nil {
		t.Fatalf("ConnectBridge failed: %v", err)
	}
	sess := NewSlotSession(bridge, bridge.Slot(serialmux.ChannelSlot0), 1, st)
	cleanup := func() {
		sess.Stop()
		_ = bridge.Close()
		_ = hostSide.Close()
		_ = mcuSide.Close()
	}
	return sess, cleanup
}

// buildDeliverPDU converts a single SMS-SUBMIT segment into a valid SMS-DELIVER PDU hex string
// with the specified sender and 7-byte SCTS.
func buildDeliverPDU(t *testing.T, submitHex string, senderDigits string, scts []byte) string {
	t.Helper()
	raw, err := hex.DecodeString(submitHex)
	if err != nil {
		t.Fatal(err)
	}
	scaLen := int(raw[0])
	sca := raw[:1+scaLen]
	tpdu := raw[1+scaLen:]
	hasUDH := (tpdu[0] & 0x40) != 0
	daDigits := int(tpdu[2])
	daBytesLen := 2 + (daDigits+1)/2
	pid := tpdu[2+daBytesLen]
	dcs := tpdu[2+daBytesLen+1]
	udlAndUD := tpdu[2+daBytesLen+3:]

	firstDeliver := byte(0x04)
	if hasUDH {
		firstDeliver |= 0x40
	}
	// Encode OA as international (+digits)
	digits := strings.TrimPrefix(senderDigits, "+")
	oa := []byte{byte(len(digits)), 0x91}
	for i := 0; i < len(digits); i += 2 {
		lo := digits[i] - '0'
		hi := byte(0x0F)
		if i+1 < len(digits) {
			hi = digits[i+1] - '0'
		}
		oa = append(oa, (hi<<4)|lo)
	}

	out := make([]byte, 0, len(raw)+8)
	out = append(out, sca...)
	out = append(out, firstDeliver)
	out = append(out, oa...)
	out = append(out, pid, dcs)
	out = append(out, scts...)
	out = append(out, udlAndUD...)
	return strings.ToUpper(hex.EncodeToString(out))
}

func TestScanStoredSMSDoesNotDeleteModemSMSWhenStoreFails(t *testing.T) {
	st := &stubStoreBackend{storeSMSErr: errors.New("disk full")}
	segs, err := pdu.EncodeSubmit("+8613800138000", "Critical OTP 998877", "", 1)
	if err != nil {
		t.Fatal(err)
	}
	// SCTS: 2026-12-04 09:50:00 +08:00
	scts := []byte{0x62, 0x21, 0x40, 0x90, 0x05, 0x00, 0x23}
	deliverHex := buildDeliverPDU(t, segs[0].PDUHex, "+8610086", scts)

	var mu sync.Mutex
	var cmgdCalls []string
	sess, cleanup := startTestBridgeSession(t, st, func(cmd string, _ bool, _ string) (string, bool) {
		switch {
		case cmd == "AT+CMGL=4":
			return fmt.Sprintf("\r\n+CMGL: 7,0,,%d\r\n%s\r\nOK\r\n", len(deliverHex)/2-1, deliverHex), false
		case strings.HasPrefix(cmd, "AT+CMGD="):
			mu.Lock()
			cmgdCalls = append(cmgdCalls, cmd)
			mu.Unlock()
			return "\r\nOK\r\n", false
		default:
			return "\r\nOK\r\n", false
		}
	})
	defer cleanup()

	sess.scanStoredSMSLocked(context.Background())

	mu.Lock()
	defer mu.Unlock()
	if len(cmgdCalls) != 0 {
		t.Fatalf("expected ZERO AT+CMGD commands when StoreTerminalSMS fails, got %v", cmgdCalls)
	}
}

func TestScanStoredSMSPreservesAmbiguousInterleavedMultipartSegments(t *testing.T) {
	st := &stubStoreBackend{}
	bodyA := strings.Repeat("A", 160) + "TAIL_ALPHA_END"
	bodyB := strings.Repeat("B", 160) + "TAIL_BETA_END"

	// Exact counterexample: same sender, concat ref=0x2A, total=2, identical second, interleaved order A1, B1, B2, A2!
	segsA, err := pdu.EncodeSubmit("+8613800138000", bodyA, "", 0x2A)
	if err != nil || len(segsA) != 2 {
		t.Fatalf("EncodeSubmit A failed: len=%d err=%v", len(segsA), err)
	}
	segsB, err := pdu.EncodeSubmit("+8613800138000", bodyB, "", 0x2A)
	if err != nil || len(segsB) != 2 {
		t.Fatalf("EncodeSubmit B failed: len=%d err=%v", len(segsB), err)
	}

	scts := []byte{0x62, 0x21, 0x40, 0x90, 0x55, 0x00, 0x23} // identical second
	pduA1 := buildDeliverPDU(t, segsA[0].PDUHex, "+8610086", scts)
	pduB1 := buildDeliverPDU(t, segsB[0].PDUHex, "+8610086", scts)
	pduB2 := buildDeliverPDU(t, segsB[1].PDUHex, "+8610086", scts)
	pduA2 := buildDeliverPDU(t, segsA[1].PDUHex, "+8610086", scts)

	var mu sync.Mutex
	var cmgdCalls []string
	sess, cleanup := startTestBridgeSession(t, st, func(cmd string, _ bool, _ string) (string, bool) {
		switch {
		case cmd == "AT+CMGL=4":
			return fmt.Sprintf(
				"\r\n+CMGL: 1,0,,%d\r\n%s\r\n+CMGL: 2,0,,%d\r\n%s\r\n+CMGL: 3,0,,%d\r\n%s\r\n+CMGL: 4,0,,%d\r\n%s\r\nOK\r\n",
				len(pduA1)/2-1, pduA1,
				len(pduB1)/2-1, pduB1,
				len(pduB2)/2-1, pduB2,
				len(pduA2)/2-1, pduA2,
			), false
		case strings.HasPrefix(cmd, "AT+CMGD="):
			mu.Lock()
			cmgdCalls = append(cmgdCalls, cmd)
			mu.Unlock()
			return "\r\nOK\r\n", false
		default:
			return "\r\nOK\r\n", false
		}
	})
	defer cleanup()

	sess.scanStoredSMSLocked(context.Background())

	st.mu.Lock()
	got := append([]model.TerminalSMSRequest(nil), st.storedSMS...)
	logs := append([]model.TerminalLogRequest(nil), st.logs...)
	st.mu.Unlock()
	if len(got) != 0 {
		t.Fatalf("expected 0 guessed/stitched SMS for ambiguous interleaved segments, got %d: %+v", len(got), got)
	}
	mu.Lock()
	deletedCount := len(cmgdCalls)
	mu.Unlock()
	if deletedCount != 0 {
		t.Fatalf("expected 0 AT+CMGD deletions for ambiguous interleaved segments, got %v", cmgdCalls)
	}
	foundWarn := false
	for _, entry := range logs {
		for _, item := range entry.Logs {
			if item.Level == "warn" && strings.Contains(item.Message, "歧义") {
				foundWarn = true
			}
		}
	}
	if !foundWarn {
		t.Fatalf("expected ambiguity warning log, got logs=%+v", logs)
	}
}

func TestScanStoredSMSReassemblesDisjointTimeWindowSameRefMultipartMessages(t *testing.T) {
	st := &stubStoreBackend{}
	bodyA := strings.Repeat("A", 160) + "TAIL_ALPHA_END"
	bodyB := strings.Repeat("B", 160) + "TAIL_BETA_END"

	segsA, err := pdu.EncodeSubmit("+8613800138000", bodyA, "", 0x2A)
	if err != nil || len(segsA) != 2 {
		t.Fatalf("EncodeSubmit A failed: len=%d err=%v", len(segsA), err)
	}
	segsB, err := pdu.EncodeSubmit("+8613800138000", bodyB, "", 0x2A)
	if err != nil || len(segsB) != 2 {
		t.Fatalf("EncodeSubmit B failed: len=%d err=%v", len(segsB), err)
	}

	// Separated by 2 hours (> 30m multipartClusterMaxSpan): uniquely pairable with zero ambiguity
	sctsA := []byte{0x62, 0x21, 0x40, 0x90, 0x00, 0x00, 0x23} // 2026-12-04 09:00:00 +08:00
	sctsB := []byte{0x62, 0x21, 0x40, 0x11, 0x00, 0x00, 0x23} // 2026-12-04 11:00:00 +08:00
	pduA1 := buildDeliverPDU(t, segsA[0].PDUHex, "+8610086", sctsA)
	pduA2 := buildDeliverPDU(t, segsA[1].PDUHex, "+8610086", sctsA)
	pduB1 := buildDeliverPDU(t, segsB[0].PDUHex, "+8610086", sctsB)
	pduB2 := buildDeliverPDU(t, segsB[1].PDUHex, "+8610086", sctsB)

	var mu sync.Mutex
	var cmgdCalls []string
	sess, cleanup := startTestBridgeSession(t, st, func(cmd string, _ bool, _ string) (string, bool) {
		switch {
		case cmd == "AT+CMGL=4":
			return fmt.Sprintf(
				"\r\n+CMGL: 1,0,,%d\r\n%s\r\n+CMGL: 2,0,,%d\r\n%s\r\n+CMGL: 3,0,,%d\r\n%s\r\n+CMGL: 4,0,,%d\r\n%s\r\nOK\r\n",
				len(pduA1)/2-1, pduA1,
				len(pduB1)/2-1, pduB1,
				len(pduA2)/2-1, pduA2,
				len(pduB2)/2-1, pduB2,
			), false
		case strings.HasPrefix(cmd, "AT+CMGD="):
			mu.Lock()
			cmgdCalls = append(cmgdCalls, cmd)
			mu.Unlock()
			return "\r\nOK\r\n", false
		default:
			return "\r\nOK\r\n", false
		}
	})
	defer cleanup()

	sess.scanStoredSMSLocked(context.Background())

	st.mu.Lock()
	got := append([]model.TerminalSMSRequest(nil), st.storedSMS...)
	st.mu.Unlock()
	if len(got) != 2 {
		t.Fatalf("expected 2 separate reassembled multipart SMS across disjoint windows, got %d: %+v", len(got), got)
	}
	bodies := map[string]bool{got[0].Body: true, got[1].Body: true}
	if !bodies[bodyA] || !bodies[bodyB] {
		t.Fatalf("expected both distinct bodies preserved, got %q and %q", got[0].Body, got[1].Body)
	}
	mu.Lock()
	deletedCount := len(cmgdCalls)
	mu.Unlock()
	if deletedCount != 4 {
		t.Fatalf("expected all 4 segment indexes deleted individually, got %v", cmgdCalls)
	}
}

func TestScanStoredSMSWaitsForRemainingPartsOfDelayedHistoricalMultipartSMS(t *testing.T) {
	st := &stubStoreBackend{}
	fullBody := "Hey traveler, welcome to China. Make sure your account is in credit to use roaming services here. " +
		"Calls cost 1.0/min, texts 30p, data 20p/MB. For more info on using your phone abroad, setting spending caps, " +
		"and the fair use policy, check out your account dashboard online. " +
		"You can see your plan allowance, monitor usage, manage spending, switch notifications on/off or turn roaming off. " +
		"Cheers and safe travels across all four concatenated GSM-7 segments!"

	segs, err := pdu.EncodeSubmit("+447700900123", fullBody, "", 0x5B)
	if err != nil || len(segs) < 3 {
		t.Fatalf("EncodeSubmit failed: len=%d err=%v", len(segs), err)
	}

	// Historical SCTS > 2 days in the past (2026-12-02 20:50:50 +08:00), simulating queued roaming SMS arriving after reconnect.
	oldSCTS := []byte{0x62, 0x21, 0x20, 0x02, 0x05, 0x05, 0x23}
	pdus := make([]string, len(segs))
	for i, seg := range segs {
		pdus[i] = buildDeliverPDU(t, seg.PDUHex, "+447700900999", oldSCTS)
	}

	var mu sync.Mutex
	stage := 1 // Stage 1: only first 2 segments have arrived on the modem; Stage 2: all segments present
	var cmgdCalls []string
	sess, cleanup := startTestBridgeSession(t, st, func(cmd string, _ bool, _ string) (string, bool) {
		switch {
		case cmd == "AT+CMGL=4":
			mu.Lock()
			curStage := stage
			mu.Unlock()
			var sb strings.Builder
			sb.WriteString("\r\n")
			limit := 2
			if curStage >= 2 {
				limit = len(pdus)
			}
			for i := 0; i < limit; i++ {
				sb.WriteString(fmt.Sprintf("+CMGL: %d,0,,%d\r\n%s\r\n", i+1, len(pdus[i])/2-1, pdus[i]))
			}
			sb.WriteString("OK\r\n")
			return sb.String(), false
		case strings.HasPrefix(cmd, "AT+CMGD="):
			mu.Lock()
			cmgdCalls = append(cmgdCalls, cmd)
			mu.Unlock()
			return "\r\nOK\r\n", false
		default:
			return "\r\nOK\r\n", false
		}
	})
	defer cleanup()

	// First scan: only parts 1..2 arrived; even though SCTS is days old, must WAIT and NOT flush/delete prematurely!
	sess.scanStoredSMSLocked(context.Background())

	st.mu.Lock()
	afterStage1 := len(st.storedSMS)
	st.mu.Unlock()
	mu.Lock()
	deletedStage1 := len(cmgdCalls)
	stage = 2
	mu.Unlock()
	if afterStage1 != 0 || deletedStage1 != 0 {
		t.Fatalf("delayed multipart SMS flushed prematurely on partial arrival: stored=%d deleted=%d", afterStage1, deletedStage1)
	}

	// Second scan: remaining parts arrived -> must stitch into ONE complete message and delete all segment indexes.
	sess.scanStoredSMSLocked(context.Background())

	st.mu.Lock()
	got := append([]model.TerminalSMSRequest(nil), st.storedSMS...)
	st.mu.Unlock()
	if len(got) != 1 {
		t.Fatalf("expected 1 complete stitched SMS after all parts arrived, got %d: %+v", len(got), got)
	}
	if got[0].Body != fullBody {
		t.Fatalf("stitched body mismatch:\ngot:  %q\nwant: %q", got[0].Body, fullBody)
	}
	if got[0].ConcatInfo != fmt.Sprintf("%d/%d", len(segs), len(segs)) {
		t.Fatalf("expected ConcatInfo %d/%d, got %q", len(segs), len(segs), got[0].ConcatInfo)
	}
	mu.Lock()
	deletedStage2 := len(cmgdCalls)
	mu.Unlock()
	if deletedStage2 != len(segs) {
		t.Fatalf("expected %d AT+CMGD deletions after complete stitch, got %d (%v)", len(segs), deletedStage2, cmgdCalls)
	}
}

func TestSendSMSDoesNotFallbackSMSCOnCMS332NetworkTimeout(t *testing.T) {
	st := &stubStoreBackend{}
	var mu sync.Mutex
	cmgsAttempts := 0
	var cscaWrites []string

	sess, cleanup := startTestBridgeSession(t, st, func(cmd string, waitingPDU bool, _ string) (string, bool) {
		if waitingPDU {
			mu.Lock()
			cmgsAttempts++
			mu.Unlock()
			// +CMS ERROR: 332 = Network timeout (outcome unknown!) -> MUST NOT retry on alternate SMSC
			return "\r\n+CMS ERROR: 332\r\n", false
		}
		switch {
		case cmd == "AT+CEREG?":
			return "\r\n+CEREG: 0,1\r\nOK\r\n", false
		case cmd == "AT+CPIN?":
			return "\r\n+CPIN: READY\r\nOK\r\n", false
		case cmd == "AT+CIMI":
			return "\r\n234101234567890\r\nOK\r\n", false
		case cmd == "AT+CSCA?":
			return "\r\n+CSCA: \"\",128\r\nOK\r\n", false
		case strings.HasPrefix(cmd, "AT+CSCA="):
			mu.Lock()
			cscaWrites = append(cscaWrites, cmd)
			mu.Unlock()
			return "\r\nOK\r\n", false
		case strings.HasPrefix(cmd, "AT+CMGS="):
			return "\r\n> ", true
		default:
			return "\r\nOK\r\n", false
		}
	})
	defer cleanup()

	_, err := sess.sendSMSLocked(context.Background(), "+447700900123", "Hello single SMS", "")
	if err == nil {
		t.Fatal("expected error on +CMS ERROR: 332")
	}
	if !strings.Contains(err.Error(), "结果未知") {
		t.Fatalf("expected unknown-outcome explanation on CMS 332, got: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if cmgsAttempts != 1 {
		t.Fatalf("expected exactly 1 CMGS attempt on +CMS ERROR: 332 (must NOT fallback to alternate SMSC), got %d (cscaWrites=%v)", cmgsAttempts, cscaWrites)
	}
}

func TestSendSMSFallbacksSMSCOnExplicitFirstSegmentRejection(t *testing.T) {
	st := &stubStoreBackend{}
	var mu sync.Mutex
	cmgsAttempts := 0

	sess, cleanup := startTestBridgeSession(t, st, func(cmd string, waitingPDU bool, _ string) (string, bool) {
		if waitingPDU {
			mu.Lock()
			cmgsAttempts++
			attempt := cmgsAttempts
			mu.Unlock()
			if attempt == 1 {
				// +CMS ERROR: 330 = SMSC address unknown (whitelisted explicit rejection before acceptance)
				return "\r\n+CMS ERROR: 330\r\n", false
			}
			return "\r\n+CMGS: 22\r\nOK\r\n", false
		}
		switch {
		case cmd == "AT+CEREG?":
			return "\r\n+CEREG: 0,1\r\nOK\r\n", false
		case cmd == "AT+CPIN?":
			return "\r\n+CPIN: READY\r\nOK\r\n", false
		case cmd == "AT+CIMI":
			return "\r\n234101234567890\r\nOK\r\n", false
		case cmd == "AT+CSCA?":
			return "\r\n+CSCA: \"\",128\r\nOK\r\n", false
		case strings.HasPrefix(cmd, "AT+CMGS="):
			return "\r\n> ", true
		default:
			return "\r\nOK\r\n", false
		}
	})
	defer cleanup()

	summary, err := sess.sendSMSLocked(context.Background(), "+447700900123", "Hello fallback SMS", "")
	if err != nil {
		t.Fatalf("expected backup SMSC fallback to succeed on +CMS ERROR: 330, got err=%v", err)
	}
	if !strings.Contains(summary, "_alt") {
		t.Fatalf("expected summary to indicate alternate SMSC source, got %q", summary)
	}
	mu.Lock()
	defer mu.Unlock()
	if cmgsAttempts != 2 {
		t.Fatalf("expected 2 CMGS attempts (primary 330 -> alt OK), got %d", cmgsAttempts)
	}
}

func TestSendSMSDoesNotFallbackSMSCAfterPartialSegmentSuccess(t *testing.T) {
	st := &stubStoreBackend{}
	var mu sync.Mutex
	cmgsAttempts := 0
	var cscaWrites []string

	sess, cleanup := startTestBridgeSession(t, st, func(cmd string, waitingPDU bool, _ string) (string, bool) {
		if waitingPDU {
			mu.Lock()
			cmgsAttempts++
			attempt := cmgsAttempts
			mu.Unlock()
			if attempt == 1 {
				return "\r\n+CMGS: 11\r\nOK\r\n", false
			}
			// Reject segment 2 explicitly -> must NOT switch to alternate SMSC and re-send segment 1
			return "\r\n+CMS ERROR: 500\r\n", false
		}
		switch {
		case cmd == "AT+CEREG?":
			return "\r\n+CEREG: 0,1\r\nOK\r\n", false
		case cmd == "AT+CPIN?":
			return "\r\n+CPIN: READY\r\nOK\r\n", false
		case cmd == "AT+CIMI":
			// 23410 = O2 UK / giffgaff (has alternate SMSC in built-in smsc dict!)
			return "\r\n234101234567890\r\nOK\r\n", false
		case cmd == "AT+CSCA?":
			return "\r\n+CSCA: \"\",128\r\nOK\r\n", false
		case strings.HasPrefix(cmd, "AT+CSCA="):
			mu.Lock()
			cscaWrites = append(cscaWrites, cmd)
			mu.Unlock()
			return "\r\nOK\r\n", false
		case strings.HasPrefix(cmd, "AT+CMGS="):
			return "\r\n> ", true
		default:
			return "\r\nOK\r\n", false
		}
	})
	defer cleanup()

	longBody := strings.Repeat("Hello multipart SMS test! ", 8) // 208 GSM-7 chars -> 2 segments
	_, err := sess.sendSMSLocked(context.Background(), "+447700900123", longBody, "")
	if err == nil {
		t.Fatal("expected partial multipart failure error")
	}
	if !strings.Contains(err.Error(), "已确认发送 1/2 段") {
		t.Fatalf("expected error to report 1/2 confirmed segments, got: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if cmgsAttempts != 2 {
		t.Fatalf("expected exactly 2 CMGS attempts (no backup SMSC re-send from part 1), got %d (cscaWrites=%v)", cmgsAttempts, cscaWrites)
	}
}

func TestSwapRemovableEuiccToPhysicalSIMAcceptsNewICCIDAndClearsEsimSupport(t *testing.T) {
	st := &stubStoreBackend{}
	var mu sync.Mutex
	isEuiccInserted := true
	activeICCID := "8944110000000000001"
	var switchedEvents []string

	sess, cleanup := startTestBridgeSession(t, st, func(cmd string, _ bool, _ string) (string, bool) {
		mu.Lock()
		euicc := isEuiccInserted
		iccid := activeICCID
		mu.Unlock()

		switch {
		case cmd == "AT+CPIN?":
			return "\r\n+CPIN: READY\r\nOK\r\n", false
		case cmd == "AT+ICCID" || cmd == "AT+CCID" || cmd == "AT+QCCID" || cmd == "AT+MCCID":
			return fmt.Sprintf("\r\n+ICCID: %s\r\nOK\r\n", iccid), false
		case strings.HasPrefix(cmd, "AT+CCHO="):
			if cmd == "AT+CCHO=?" {
				return "\r\nOK\r\n", false
			}
			if euicc {
				return "\r\n+CCHO: 1\r\nOK\r\n", false
			}
			// Regular physical SIM does not have an ISD-R applet -> 3GPP TS 27.007 +CME ERROR: 22 (not found)
			return "\r\n+CME ERROR: 22\r\n", false
		case strings.HasPrefix(cmd, "AT+CCHC="):
			return "\r\nOK\r\n", false
		default:
			return "\r\nOK\r\n", false
		}
	})
	defer cleanup()

	sess.onProfileSwitched = func(_ string, newICCID string) {
		mu.Lock()
		switchedEvents = append(switchedEvents, newICCID)
		mu.Unlock()
	}

	// Simulate initial removable eUICC ("小白卡") active with Profile 1.
	sess.stateMu.Lock()
	sess.esimSupported = true
	sess.esimState = model.CapabilitySupported
	sess.eid = "89086030000000000000000000000001"
	sess.iccid = "8944110000000000001"
	sess.stateMu.Unlock()

	// User swaps out removable eUICC for a regular physical SIM card.
	mu.Lock()
	isEuiccInserted = false
	activeICCID = "8986009999999999999"
	mu.Unlock()

	if !sess.refreshIdentityLocked(context.Background()) {
		t.Fatalf("refreshIdentityLocked returned false")
	}

	sess.stateMu.RLock()
	stillEsim := sess.esimSupported
	eidAfter := sess.eid
	sess.stateMu.RUnlock()
	if stillEsim {
		t.Fatalf("expected esimSupported to downgrade to false after swapping removable eUICC for physical SIM")
	}
	if eidAfter != "" {
		t.Fatalf("expected eUICC EID cleared after swapping for physical SIM, got eid=%q", eidAfter)
	}
	if got := sess.ICCID(); got != "8986009999999999999" {
		t.Fatalf("expected physical SIM ICCID to be accepted, got %q", got)
	}
	mu.Lock()
	evCopy := append([]string(nil), switchedEvents...)
	mu.Unlock()
	if len(evCopy) == 0 || evCopy[len(evCopy)-1] != "8986009999999999999" {
		t.Fatalf("expected synchronous onProfileSwitched notification for physical SIM ICCID, got %v", evCopy)
	}
}
