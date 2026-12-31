package modem

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"sms-forwarding/server/api/internal/model"
)

// CellularCallEvent notifies listeners of AT cellular voice call state changes.
type CellularCallEvent struct {
	DeviceID          string
	State             string // "ringing", "dialing", "active", "ended", "failed"
	Direction         string // "incoming", "outgoing"
	RemoteNumber      string
	Cause             string
	AuthoritativeCLIP bool
}

// CLCCCall represents a single active/held/dialing/alerting/incoming/waiting call entry from 3GPP AT+CLCC.
type CLCCCall struct {
	ID     int
	Dir    int // 0=MO outgoing, 1=MT incoming
	Stat   int // 0=active, 1=held, 2=dialing, 3=alerting, 4=incoming, 5=waiting
	Number string
}

func (s *SlotSession) DialCellular(ctx context.Context, number string) error {
	clean := cleanDialString(number)
	if clean == "" {
		return errors.New("号码不能为空")
	}
	if !s.IsActive() {
		return errors.New("模组插槽当前离线")
	}

	s.clearLastCLIP()
	s.opMu.Lock()
	defer s.opMu.Unlock()

	_, _ = s.wire.ExecAT(ctx, "AT+CLIP=1", 1500*time.Millisecond)
	_, _ = s.wire.ExecAT(ctx, "AT+COLP=1", 1500*time.Millisecond)

	resp, err := s.wire.ExecAT(ctx, fmt.Sprintf("ATD%s;", clean), 15*time.Second)
	if err != nil {
		return fmt.Errorf("蜂窝拨号失败: %w", err)
	}
	upper := strings.ToUpper(resp)
	switch {
	case strings.Contains(upper, "BUSY"):
		return errors.New("对方忙线 (BUSY)")
	case strings.Contains(upper, "NO ANSWER"):
		return errors.New("无人接听 (NO ANSWER)")
	case strings.Contains(upper, "NO CARRIER"):
		return errors.New("呼叫被拒绝或模组不支持蜂窝语音 (NO CARRIER)")
	}
	if done, ok := hasCompleteATFinalResponse(resp); !done || !ok {
		summary := extractATErrorSummary(resp)
		if !s.CurrentDriver().SupportsCellularVoice(s.ModemModel()) {
			return fmt.Errorf("当前 %s 数传模组不支持蜂窝基站语音 (%s)，请切换使用「Wi-Fi Calling」通道拨打", s.ModemModel(), summary)
		}
		return fmt.Errorf("蜂窝拨号被模组拒绝: %s", summary)
	}
	return nil
}

func (s *SlotSession) AnswerCellular(ctx context.Context) error {
	if !s.IsActive() {
		return errors.New("模组插槽当前离线")
	}
	voiceState := s.CurrentDriver().CellularVoiceState(s.ModemModel())
	if voiceState == model.CapabilityUnsupported {
		return fmt.Errorf("当前 %s 数传模组不支持蜂窝语音接听，仅支持来电提醒与拒接", s.ModemModel())
	}
	s.opMu.Lock()
	defer s.opMu.Unlock()
	defer s.clearLastCLIP()
	resp, err := s.wire.ExecAT(ctx, "ATA", 6*time.Second)
	if err != nil {
		return err
	}
	if done, ok := hasCompleteATFinalResponse(resp); !done || !ok {
		summary := extractATErrorSummary(resp)
		if voiceState != model.CapabilitySupported {
			return fmt.Errorf("接听失败: %s（对方可能已挂断，或当前 %s 模组不支持蜂窝语音接听）", summary, s.ModemModel())
		}
		return fmt.Errorf("接听失败: %s", summary)
	}
	return nil
}

func (s *SlotSession) HangupCellular(ctx context.Context) error {
	s.clearLastCLIP()
	if !s.IsActive() {
		return nil
	}
	s.opMu.Lock()
	defer s.opMu.Unlock()
	defer s.clearLastCLIP()
	if resp, err := s.wire.ExecAT(ctx, "AT+CHUP", 4*time.Second); err == nil {
		if done, ok := hasCompleteATFinalResponse(resp); done && ok {
			return nil
		}
	}
	_, err := s.wire.ExecAT(ctx, "ATH", 4*time.Second)
	return err
}

// QueryCellularCallsCLCC queries 3GPP AT+CLCC and returns all live calls (stat 0..5).
// When AT+CLCC succeeds with OK and zero live calls exist, supported=true and len(calls)==0.
func (s *SlotSession) QueryCellularCallsCLCC(ctx context.Context) (calls []CLCCCall, supported bool) {
	if s == nil || !s.IsActive() || s.IsAPDUExclusive() {
		return nil, false
	}
	s.opMu.Lock()
	defer s.opMu.Unlock()
	if !s.IsActive() || s.IsAPDUExclusive() {
		return nil, false
	}
	resp, err := s.wire.ExecAT(ctx, "AT+CLCC", 2500*time.Millisecond)
	if err != nil {
		return nil, false
	}
	done, ok := hasCompleteATFinalResponse(resp)
	if !done || !ok {
		return nil, false
	}
	parsed := parseCLCCCalls(resp)
	if len(parsed) == 0 {
		s.clearLastCLIP()
	}
	return parsed, true
}

// HasIncomingOrActiveCellularCall queries 3GPP AT+CLCC to determine whether any live cellular
// voice call (active/held/dialing/alerting/incoming/waiting, stat 0..5) still exists on the modem.
func (s *SlotSession) HasIncomingOrActiveCellularCall(ctx context.Context) (hasCall bool, supported bool) {
	calls, ok := s.QueryCellularCallsCLCC(ctx)
	return len(calls) > 0, ok
}

func parseCLCCCalls(resp string) []CLCCCall {
	var out []CLCCCall
	for _, rawLine := range strings.Split(resp, "\n") {
		line := strings.TrimSpace(rawLine)
		if len(line) < 6 || !strings.HasPrefix(strings.ToUpper(line), "+CLCC:") {
			continue
		}
		rest := strings.TrimSpace(line[len("+CLCC:"):])
		parts := strings.Split(rest, ",")
		if len(parts) < 3 {
			continue
		}
		stat, err := strconv.Atoi(strings.TrimSpace(parts[2]))
		if err != nil || stat < 0 || stat > 5 {
			continue
		}
		id, _ := strconv.Atoi(strings.TrimSpace(parts[0]))
		dir, _ := strconv.Atoi(strings.TrimSpace(parts[1]))
		num := ""
		if len(parts) >= 6 {
			num = strings.Trim(strings.TrimSpace(parts[5]), `"`)
		}
		out = append(out, CLCCCall{
			ID:     id,
			Dir:    dir,
			Stat:   stat,
			Number: num,
		})
	}
	return out
}

func parseCLCCActiveOrIncoming(resp string) bool {
	return len(parseCLCCCalls(resp)) > 0
}

func isCellularCallConnectURC(trimmed string) bool {
	upper := strings.ToUpper(trimmed)
	switch {
	case strings.HasPrefix(upper, "+COLP:"):
		return true
	case strings.HasPrefix(upper, "VOICE CALL: BEGIN"):
		return true
	case strings.HasPrefix(upper, "+MCALL: 1"):
		return true
	case strings.HasPrefix(upper, "^CONN"):
		return true
	case upper == `+CIEV: "CALL",1` || upper == "+CIEV: CALL,1":
		return true
	default:
		return false
	}
}

func isCellularCallEndURC(trimmed string) bool {
	switch trimmed {
	case "NO CARRIER", "BUSY", "NO ANSWER", "NO DIALTONE":
		return true
	}
	upper := strings.ToUpper(trimmed)
	switch {
	case strings.HasPrefix(upper, "VOICE CALL: END"):
		return true
	case strings.HasPrefix(upper, "^CEND"):
		return true
	case strings.HasPrefix(upper, "MISSED_CALL"):
		return true
	case strings.HasPrefix(upper, "+MCALL: 0"):
		return true
	case upper == `+CIEV: "CALL",0` || upper == "+CIEV: CALL,0":
		return true
	default:
		return false
	}
}

func (s *SlotSession) SendDTMFCellular(ctx context.Context, digits string) error {
	if !s.IsActive() {
		return errors.New("模组插槽当前离线")
	}
	s.opMu.Lock()
	defer s.opMu.Unlock()
	for i := 0; i < len(digits); i++ {
		ch := digits[i]
		if !isValidDTMFChar(ch) {
			continue
		}
		resp, err := s.wire.ExecAT(ctx, fmt.Sprintf(`AT+VTS="%c"`, ch), 3*time.Second)
		if err != nil {
			return err
		}
		if done, ok := hasCompleteATFinalResponse(resp); !done || !ok {
			return fmt.Errorf("DTMF 发送失败: %s", extractATErrorSummary(resp))
		}
	}
	return nil
}

func (s *SlotSession) SendUSSDCellular(ctx context.Context, code string, cancel bool) (text string, waitingReply bool, err error) {
	if !s.IsActive() {
		return "", false, errors.New("模组插槽当前离线")
	}
	s.opMu.Lock()
	defer s.opMu.Unlock()

	if cancel {
		_, _ = s.wire.ExecAT(ctx, "AT+CUSD=2", 4*time.Second)
		return "USSD 会话已结束", false, nil
	}

	code = strings.TrimSpace(code)
	if code == "" {
		return "", false, errors.New("USSD 指令不能为空")
	}
	if len(code) > 160 {
		return "", false, errors.New("USSD 指令过长")
	}
	for _, r := range code {
		if r < 0x20 || r == 0x7F || r == '"' || r == '\'' {
			return "", false, errors.New("USSD 指令包含非法控制字符或引号")
		}
	}

	// Drain any stale USSD URC
	select {
	case <-s.ussdCh:
	default:
	}

	cmd := fmt.Sprintf(`AT+CUSD=1,"%s",15`, code)
	resp, execErr := s.wire.ExecAT(ctx, cmd, 8*time.Second)
	if execErr != nil {
		return "", false, execErr
	}
	if done, ok := hasCompleteATFinalResponse(resp); !done || !ok {
		return "", false, fmt.Errorf("蜂窝 USSD 不受当前模组或网络支持 (%s)，建议开启 Wi-Fi Calling 后通过 IMS USSD 查询", extractATErrorSummary(resp))
	}

	// Check if +CUSD already arrived inline before OK
	if msg, st, ok := parseCUSDPayload(resp); ok {
		return msg, st == 1, nil
	}

	// Otherwise wait up to 20s for async +CUSD URC
	timer := time.NewTimer(20 * time.Second)
	defer timer.Stop()
	doneCh := s.sessionDone()
	select {
	case line := <-s.ussdCh:
		msg, st, _ := parseCUSDPayload(line)
		if msg == "" {
			msg = line
		}
		return msg, st == 1, nil
	case <-s.bridge.Done():
		return "", false, errors.New("USB 桥接器已断开")
	case <-doneCh:
		return "", false, errors.New("模组会话已停止")
	case <-ctx.Done():
		return "", false, ctx.Err()
	case <-timer.C:
		return "", false, errors.New("等待运营商返回 +CUSD 响应超时")
	}
}

func cleanDialString(raw string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(raw) {
		if (r >= '0' && r <= '9') || r == '+' || r == '*' || r == '#' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func isValidDTMFChar(c byte) bool {
	return (c >= '0' && c <= '9') || c == '*' || c == '#' || (c >= 'A' && c <= 'D') || (c >= 'a' && c <= 'd')
}
