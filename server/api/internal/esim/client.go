package esim

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"

	"sms-forwarding/server/api/internal/lpa"
)

const ISDRAID = "A0000005591010FFFFFFFF8900000100"

var (
	// ErrAPDUUnsupported indicates the modem firmware explicitly rejected AT+CCHO/CCHC/CGLA test commands
	// (distinct from transient AT timeouts, USB disconnects, or SIM-busy states).
	ErrAPDUUnsupported = errors.New("modem does not support SIM APDU AT commands")
	// ErrEUICCNotPresent indicates the modem supports SIM APDU, SIM is ready, and ISD-R selection was explicitly rejected.
	ErrEUICCNotPresent = errors.New("active SIM card does not expose eUICC ISD-R")
)

// parseCMEErrorDetail extracts the numeric code or textual detail from a "+CME ERROR:" line.
func parseCMEErrorDetail(line string) (code int, hasCode bool, text string, ok bool) {
	upper := strings.ToUpper(strings.TrimSpace(line))
	const prefix = "+CME ERROR:"
	idx := strings.Index(upper, prefix)
	if idx < 0 {
		return 0, false, "", false
	}
	rest := strings.TrimSpace(upper[idx+len(prefix):])
	if rest == "" {
		return 0, false, "", true
	}
	if n, err := strconv.Atoi(rest); err == nil {
		return n, true, rest, true
	}
	return 0, false, rest, true
}

// isExplicitATUnsupportedResponse uses a strict allowlist to identify responses that
// definitively prove an AT command is unsupported by firmware:
//   - "+CME ERROR: 4" (3GPP TS 27.007: operation not supported)
//   - "+CME ERROR: operation not supported" / "not supported"
//   - A bare V.250 "ERROR" line with no "+CME ERROR:" / "+CMS ERROR:" context
//
// Generic or transient CME errors such as "+CME ERROR: 3" (operation not allowed),
// "+CME ERROR: 10..15" (SIM state), "+CME ERROR: 30" (no network service), or
// "+CME ERROR: unknown" return false so callers treat capability as unknown rather than unsupported.
func isExplicitATUnsupportedResponse(resp string) bool {
	if strings.TrimSpace(resp) == "" {
		return false
	}
	hasCMEOrCMS := false
	hasBareError := false
	for _, rawLine := range strings.Split(strings.ReplaceAll(resp, "\r", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		upper := strings.ToUpper(line)
		if code, hasCode, text, isCME := parseCMEErrorDetail(upper); isCME {
			hasCMEOrCMS = true
			if hasCode {
				// Only 3GPP TS 27.007 CME error 4 means "operation not supported".
				if code == 4 {
					return true
				}
				continue
			}
			if text == "OPERATION NOT SUPPORTED" || text == "NOT SUPPORTED" || text == "COMMAND NOT SUPPORTED" {
				return true
			}
			continue
		}
		if strings.Contains(upper, "+CMS ERROR:") {
			hasCMEOrCMS = true
			continue
		}
		if upper == "ERROR" {
			hasBareError = true
		}
	}
	if hasCMEOrCMS {
		return false
	}
	return hasBareError
}

// isISDRNotPresentResponse checks whether an AT+CCHO="<ISDR_AID>" failure response
// definitively indicates the inserted SIM card lacks an eUICC ISD-R applet (e.g. a regular physical SIM).
func isISDRNotPresentResponse(resp string) bool {
	if isExplicitATUnsupportedResponse(resp) {
		return true
	}
	for _, rawLine := range strings.Split(strings.ReplaceAll(resp, "\r", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		if code, hasCode, text, isCME := parseCMEErrorDetail(line); isCME {
			if hasCode {
				// 3GPP TS 27.007 §8.45 / §9.2: 21 = invalid index, 22 = not found / 6A82, 50 = incorrect parameters
				if code == 21 || code == 22 || code == 50 {
					return true
				}
				continue
			}
			if strings.Contains(text, "NOT FOUND") ||
				strings.Contains(text, "NO SUCH ELEMENT") ||
				strings.Contains(text, "INCORRECT PARAMETERS") {
				return true
			}
		}
	}
	return false
}

// ModemAT abstracts serialized AT command execution on a single modem slot.
type ModemAT interface {
	ExecAT(ctx context.Context, cmd string, timeout time.Duration) (string, error)
}

type EUICCInfo struct {
	ProfileVersion         string
	SVN                    string
	FirmwareVersion        string
	GlobalPlatformVersion  string
	Category               string
	SASAccreditationNumber string
	InstalledApplications  uint32
	FreeNonVolatileMemory  uint32
	FreeVolatileMemory     uint32
}

type ProfileInfo struct {
	ICCID               string
	AID                 string
	Nickname            string
	ServiceProviderName string
	ProfileName         string
	State               string // "enabled" | "disabled" | "unknown"
}

type Client struct {
	at                ModemAT
	isReservedChannel func(int) bool
}

func NewClient(at ModemAT) *Client {
	return &Client{at: at}
}

// SetReservedChannelCheck registers a predicate identifying logical channels owned by
// another subsystem (such as VoWiFi USIM/ISIM EAP-AKA) that openChannel must never close.
func (c *Client) SetReservedChannelCheck(fn func(int) bool) {
	c.isReservedChannel = fn
}

func (c *Client) Probe(ctx context.Context) error {
	for _, cmd := range []string{"AT+CCHO=?", "AT+CCHC=?", "AT+CGLA=?"} {
		resp, err := c.at.ExecAT(ctx, cmd, 3*time.Second)
		if err != nil {
			return fmt.Errorf("%s failed: %w", cmd, err)
		}
		if !strings.Contains(resp, "OK") {
			if isExplicitATUnsupportedResponse(resp) {
				return fmt.Errorf("%w (%s: %s)", ErrAPDUUnsupported, cmd, CompactAT(resp))
			}
			return fmt.Errorf("modem temporarily rejected %s: %s", cmd, CompactAT(resp))
		}
	}
	return nil
}

func (c *Client) GetEID(ctx context.Context) (string, error) {
	resp, err := c.es10Command(ctx, []byte{0xBF, 0x3E, 0x03, 0x5C, 0x01, 0x5A})
	if err != nil {
		return "", err
	}
	top, ok := ReadTLV(resp, 0)
	if !ok || top.Tag != 0xBF3E {
		return "", errors.New("invalid BF3E EID response")
	}
	eidNode, ok := FindChildTag(top.Value, 0x5A)
	if !ok || len(eidNode.Value) == 0 {
		return "", errors.New("EID tag 5A missing in BF3E response")
	}
	return BytesToHex(eidNode.Value), nil
}

func (c *Client) GetInfo(ctx context.Context) (EUICCInfo, error) {
	resp, err := c.es10Command(ctx, []byte{0xBF, 0x22, 0x00})
	if err != nil {
		return EUICCInfo{}, err
	}
	top, ok := ReadTLV(resp, 0)
	if !ok || top.Tag != 0xBF22 {
		return EUICCInfo{}, errors.New("invalid BF22 EUICCInfo2 response")
	}

	var info EUICCInfo
	for offset := 0; offset < len(top.Value); {
		node, ok := ReadTLV(top.Value, offset)
		if !ok {
			break
		}
		offset = node.NextOffset
		switch node.Tag {
		case 0x81:
			info.ProfileVersion = FormatVersion(node.Value)
		case 0x82:
			info.SVN = FormatVersion(node.Value)
		case 0x83:
			info.FirmwareVersion = FormatVersion(node.Value)
		case 0x84:
			for rOff := 0; rOff < len(node.Value); {
				res, rOK := ReadTLV(node.Value, rOff)
				if !rOK {
					break
				}
				rOff = res.NextOffset
				switch res.Tag {
				case 0x81:
					info.InstalledApplications = ParseUint32(res.Value)
				case 0x82:
					info.FreeNonVolatileMemory = ParseUint32(res.Value)
				case 0x83:
					info.FreeVolatileMemory = ParseUint32(res.Value)
				}
			}
		case 0x87:
			info.GlobalPlatformVersion = FormatVersion(node.Value)
		case 0xAB:
			switch ParseUint32(node.Value) {
			case 1:
				info.Category = "basic"
			case 2:
				info.Category = "medium"
			case 3:
				info.Category = "contactless"
			default:
				info.Category = "other"
			}
		case 0x0C:
			info.SASAccreditationNumber = strings.TrimSpace(string(node.Value))
		}
	}
	return info, nil
}

func (c *Client) ListProfiles(ctx context.Context) ([]ProfileInfo, error) {
	req := []byte{0xBF, 0x2D, 0x09, 0x5C, 0x07, 0x5A, 0x4F, 0x9F, 0x70, 0x90, 0x91, 0x92}
	resp, err := c.es10Command(ctx, req)
	if err != nil {
		return nil, err
	}
	top, ok := ReadTLV(resp, 0)
	if !ok || top.Tag != 0xBF2D {
		return nil, errors.New("invalid BF2D GetProfilesInfo response")
	}
	listNode, ok := FindChildTag(top.Value, 0xA0)
	if !ok {
		return nil, errors.New("profile list tag A0 missing in BF2D")
	}

	var profiles []ProfileInfo
	for offset := 0; offset < len(listNode.Value); {
		pNode, ok := ReadTLV(listNode.Value, offset)
		if !ok {
			break
		}
		offset = pNode.NextOffset
		if pNode.Tag != 0xE3 && pNode.Tag != 0xBF25 {
			continue
		}
		p := ProfileInfo{State: "unknown"}
		for cOff := 0; cOff < len(pNode.Value); {
			child, cOK := ReadTLV(pNode.Value, cOff)
			if !cOK {
				break
			}
			cOff = child.NextOffset
			switch child.Tag {
			case 0x5A:
				p.ICCID = BCDToICCID(child.Value)
			case 0x4F:
				p.AID = BytesToHex(child.Value)
			case 0x9F70:
				switch ParseUint32(child.Value) {
				case 1:
					p.State = "enabled"
				case 0:
					p.State = "disabled"
				default:
					p.State = "unknown"
				}
			case 0x90:
				p.Nickname = strings.TrimSpace(string(child.Value))
			case 0x91:
				p.ServiceProviderName = strings.TrimSpace(string(child.Value))
			case 0x92:
				p.ProfileName = strings.TrimSpace(string(child.Value))
			}
		}
		if p.ICCID != "" || p.AID != "" {
			profiles = append(profiles, p)
		}
	}
	return profiles, nil
}

// SwitchProfile enables the specified ICCID or AID, retrying without UICC refresh
// when the modem reports CAT busy (status=5), Returns needsModemReset=true if a
// non-refresh fallback was used.
func (c *Client) SwitchProfile(ctx context.Context, id string) (needsModemReset bool, err error) {
	code, err := c.profileOp(ctx, 0xBF31, id, true, true, false)
	if err == nil {
		return false, nil
	}
	if code == 5 {
		if _, err2 := c.profileOp(ctx, 0xBF31, id, false, true, false); err2 == nil {
			return true, nil
		}
		if _, err3 := c.profileOp(ctx, 0xBF31, id, false, true, true); err3 == nil {
			return true, nil
		}
	}
	return false, err
}

// DisableProfile disables the specified ICCID or AID (SGP.22 ES10c DisableProfile 0xBF32).
func (c *Client) DisableProfile(ctx context.Context, id string) (needsModemReset bool, err error) {
	code, err := c.profileOp(ctx, 0xBF32, id, true, false, false)
	if err == nil {
		return false, nil
	}
	if code == 5 {
		if _, err2 := c.profileOp(ctx, 0xBF32, id, false, false, false); err2 == nil {
			return true, nil
		}
		if _, err3 := c.profileOp(ctx, 0xBF32, id, false, false, true); err3 == nil {
			return true, nil
		}
	}
	return false, err
}

func (c *Client) DeleteProfile(ctx context.Context, id string) error {
	code, err := c.profileOp(ctx, 0xBF33, id, false, true, false)
	if err == nil {
		return nil
	}
	// SGP.22 forbids deleting an enabled profile (result=2: profileNotInDisabledState);
	// automatically disable it first and retry deletion.
	if code == 2 {
		if _, disErr := c.DisableProfile(ctx, id); disErr == nil {
			time.Sleep(800 * time.Millisecond)
			_, err = c.profileOp(ctx, 0xBF33, id, false, true, false)
		}
	}
	return err
}

func (c *Client) profileOp(ctx context.Context, outerTag uint32, id string, refresh bool, enableReason bool, refreshInChoice bool) (int, error) {
	ident, err := buildProfileIdentifier(id)
	if err != nil {
		return -1, err
	}
	var req []byte
	if outerTag == 0xBF33 {
		req = AppendTLV(req, outerTag, ident)
	} else {
		refreshByte := byte(0x00)
		if refresh {
			refreshByte = 0xFF
		}
		var body []byte
		if refreshInChoice {
			var choice []byte
			choice = append(choice, ident...)
			choice = AppendTLV(choice, 0x81, []byte{refreshByte})
			body = AppendTLV(body, 0xA0, choice)
		} else {
			body = AppendTLV(body, 0xA0, ident)
			body = AppendTLV(body, 0x81, []byte{refreshByte})
		}
		req = AppendTLV(req, outerTag, body)
	}

	resp, err := c.es10Command(ctx, req)
	if err != nil {
		return -1, err
	}
	top, ok := ReadTLV(resp, 0)
	if !ok || top.Tag != outerTag {
		return -1, errors.New("unexpected profile operation response tag")
	}
	resNode, ok := FindChildTag(top.Value, 0x80)
	if !ok {
		return -1, errors.New("missing result tag 80 in profile operation response")
	}
	code := int(ParseUint32(resNode.Value))
	if code != 0 {
		return code, errors.New(profileOpReason(code, enableReason))
	}
	return 0, nil
}

func buildProfileIdentifier(raw string) ([]byte, error) {
	id := strings.TrimSpace(raw)
	if id == "" {
		return nil, errors.New("ICCID or AID is required")
	}
	if len(id) == 32 && IsHexString(id) {
		aidBytes, err := hex.DecodeString(id)
		if err != nil {
			return nil, err
		}
		return AppendTLV(nil, 0x4F, aidBytes), nil
	}
	bcd, err := ICCIDToBCD(id)
	if err != nil {
		return nil, err
	}
	return AppendTLV(nil, 0x5A, bcd), nil
}

func profileOpReason(code int, enable bool) string {
	switch code {
	case 1:
		return "ICCID 或 AID 未找到"
	case 2:
		if enable {
			return "profile 不是禁用状态"
		}
		return "profile 不是启用状态"
	case 3:
		return "被 profile 策略禁止"
	case 4:
		return "错误的 profile 重新启用操作"
	case 5:
		return "CAT busy/终端忙"
	default:
		return fmt.Sprintf("eUICC 返回错误码 %d", code)
	}
}

func (c *Client) es10Command(ctx context.Context, request []byte) ([]byte, error) {
	if len(request) > 255 {
		return nil, errors.New("ES10 request exceeds 255-byte short APDU limit")
	}
	ch, err := c.openChannel(ctx, ISDRAID)
	if err != nil {
		return nil, err
	}
	defer c.closeChannel(context.Background(), ch)

	cla := CLAForChannel(ch, 0x80)
	apdu := make([]byte, 5+len(request))
	apdu[0] = cla
	apdu[1] = 0xE2
	apdu[2] = 0x91
	apdu[3] = 0x00
	apdu[4] = byte(len(request))
	copy(apdu[5:], request)

	var full []byte
	for round := 0; round < 32; round++ {
		rx, err := c.transmitBytes(ctx, ch, apdu)
		if err != nil {
			return nil, err
		}
		if len(rx) < 2 {
			return nil, errors.New("APDU response shorter than 2 status bytes")
		}
		sw1, sw2 := rx[len(rx)-2], rx[len(rx)-1]
		full = append(full, rx[:len(rx)-2]...)
		if sw1 == 0x61 {
			apdu = []byte{cla, 0xC0, 0x00, 0x00, sw2}
			continue
		}
		if (sw1 & 0xF0) == 0x90 {
			return full, nil
		}
		return nil, fmt.Errorf("APDU 状态字错误: %02X%02X", sw1, sw2)
	}
	return nil, errors.New("APDU GET RESPONSE exceeded 32 rounds")
}

// CLAForChannel encodes an ISO 7816-4 logical channel (0..19) onto baseCLA (e.g. 0x00 or 0x80).
func CLAForChannel(ch int, baseCLA byte) byte {
	if ch <= 0 || ch > 19 {
		return baseCLA
	}
	if ch < 4 {
		return (baseCLA & 0xFC) | byte(ch)
	}
	return (baseCLA & 0xB0) | 0x40 | byte(ch-4)
}

func (c *Client) openChannel(ctx context.Context, aid string) (int, error) {
	var lastResp string
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		resp, err := c.at.ExecAT(ctx, fmt.Sprintf(`AT+CCHO="%s"`, aid), 10*time.Second)
		lastResp = resp
		lastErr = err
		if err == nil {
			if ch, ok := ParseChannelResponse(resp); ok {
				return ch, nil
			}
		}
		if attempt == 0 {
			for id := 1; id <= 4; id++ {
				if c.isReservedChannel != nil && c.isReservedChannel(id) {
					continue
				}
				_, _ = c.at.ExecAT(ctx, fmt.Sprintf("AT+CCHC=%d", id), 2*time.Second)
			}
		}
	}
	if lastErr != nil {
		return 0, fmt.Errorf("打开 eUICC 通道超时或通信异常: %w", lastErr)
	}
	if aid == ISDRAID && isISDRNotPresentResponse(lastResp) {
		return 0, fmt.Errorf("%w: %s", ErrEUICCNotPresent, CompactAT(lastResp))
	}
	return 0, fmt.Errorf("打开 eUICC 通道失败: %s", CompactAT(lastResp))
}

func (c *Client) closeChannel(ctx context.Context, ch int) {
	if ch > 0 {
		_, _ = c.at.ExecAT(ctx, fmt.Sprintf("AT+CCHC=%d", ch), 5*time.Second)
	}
}

func (c *Client) transmitBytes(ctx context.Context, ch int, tx []byte) ([]byte, error) {
	txHex := BytesToHex(tx)
	cmd := fmt.Sprintf(`AT+CGLA=%d,%d,"%s"`, ch, len(txHex), txHex)
	resp, err := c.at.ExecAT(ctx, cmd, 30*time.Second)
	if err != nil {
		return nil, err
	}
	rxHex, ok := ParseCGLAHexPayload(resp)
	if !ok {
		return nil, fmt.Errorf("APDU 传输失败: %s", CompactAT(resp))
	}
	return hex.DecodeString(rxHex)
}

// APDUSession bridges lpac's stdio APDU requests directly onto a ModemAT session.
type APDUSession struct {
	client    *Client
	connected bool
	channel   int
}

func NewAPDUSession(at ModemAT) *APDUSession {
	return &APDUSession{client: NewClient(at)}
}

func (s *APDUSession) SetReservedChannelCheck(fn func(int) bool) {
	if s != nil && s.client != nil {
		s.client.SetReservedChannelCheck(fn)
	}
}

// ForceClose closes any open logical channel on the eUICC after an aborted LPA session.
func (s *APDUSession) ForceClose(ctx context.Context) {
	if s.channel > 0 {
		s.client.closeChannel(ctx, s.channel)
		s.channel = 0
	}
	s.connected = false
}

func (s *APDUSession) Exchange(ctx context.Context, req lpa.APDURequest) (lpa.APDUResponse, error) {
	switch req.Func {
	case "connect":
		if s.channel > 0 {
			s.client.closeChannel(ctx, s.channel)
			s.channel = 0
		}
		if err := s.client.Probe(ctx); err != nil {
			return lpa.APDUResponse{ECode: -1, Error: err.Error()}, err
		}
		s.connected = true
		return lpa.APDUResponse{ECode: 0}, nil

	case "disconnect":
		if s.channel > 0 {
			s.client.closeChannel(ctx, s.channel)
			s.channel = 0
		}
		s.connected = false
		return lpa.APDUResponse{ECode: 0}, nil

	case "logic_channel_open":
		if !s.connected {
			return lpa.APDUResponse{ECode: -1, Error: "APDU session not connected"}, errors.New("APDU session not connected")
		}
		aid := strings.TrimSpace(req.Param)
		if !IsHexString(aid) || len(aid) > 64 {
			return lpa.APDUResponse{ECode: -1, Error: "invalid AID"}, errors.New("invalid AID")
		}
		ch, err := s.client.openChannel(ctx, aid)
		if err != nil {
			return lpa.APDUResponse{ECode: -1, Error: err.Error()}, err
		}
		s.channel = ch
		return lpa.APDUResponse{ECode: ch}, nil

	case "logic_channel_close":
		ch64, err := strconv.ParseInt(strings.TrimSpace(req.Param), 16, 32)
		if err != nil {
			return lpa.APDUResponse{ECode: -1, Error: "invalid logical channel"}, err
		}
		s.client.closeChannel(ctx, int(ch64))
		if int(ch64) == s.channel {
			s.channel = 0
		}
		return lpa.APDUResponse{ECode: 0}, nil

	case "transmit":
		if s.channel <= 0 {
			return lpa.APDUResponse{ECode: -1, Error: "logical channel is not open"}, errors.New("logical channel is not open")
		}
		param := strings.ToUpper(strings.TrimSpace(req.Param))
		if !IsHexString(param) || len(param) < 8 || len(param) > 600 {
			return lpa.APDUResponse{ECode: -1, Error: "invalid or oversized APDU"}, errors.New("invalid or oversized APDU")
		}
		cmd := fmt.Sprintf(`AT+CGLA=%d,%d,"%s"`, s.channel, len(param), param)
		resp, err := s.client.at.ExecAT(ctx, cmd, 30*time.Second)
		if err != nil {
			return lpa.APDUResponse{ECode: -1, Error: err.Error()}, err
		}
		rxHex, ok := ParseCGLAHexPayload(resp)
		if !ok {
			msg := CompactAT(resp)
			return lpa.APDUResponse{ECode: -1, Error: msg}, errors.New(msg)
		}
		return lpa.APDUResponse{ECode: 0, Data: rxHex}, nil

	default:
		return lpa.APDUResponse{ECode: -1, Error: "unsupported APDU function"}, errors.New("unsupported APDU function")
	}
}

func ParseChannelResponse(resp string) (int, bool) {
	if idx := strings.Index(resp, "+CCHO:"); idx >= 0 {
		rest := resp[idx+6:]
		if nl := strings.IndexByte(rest, '\n'); nl >= 0 {
			rest = rest[:nl]
		}
		if ch, ok := parseChannelToken(rest); ok {
			return ch, true
		}
	}
	// ML307 firmware variants may return a bare channel number line ("1\r\nOK")
	for _, line := range strings.Split(resp, "\n") {
		if ch, ok := parseChannelToken(line); ok {
			return ch, true
		}
	}
	return 0, false
}

func parseChannelToken(s string) (int, bool) {
	s = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(s), "OK"))
	s = strings.Trim(s, `"`)
	if s == "" {
		return 0, false
	}
	for _, r := range s {
		if !unicode.IsDigit(r) {
			return 0, false
		}
	}
	ch, err := strconv.Atoi(s)
	if err != nil || ch <= 0 || ch > 19 {
		return 0, false
	}
	return ch, true
}

func ParseCGLAHexPayload(resp string) (string, bool) {
	if idx := strings.Index(resp, "+CGLA:"); idx >= 0 {
		pos := idx + 6
		for pos < len(resp) && unicode.IsSpace(rune(resp[pos])) {
			pos++
		}
		expected := 0
		for pos < len(resp) && resp[pos] >= '0' && resp[pos] <= '9' {
			expected = expected*10 + int(resp[pos]-'0')
			pos++
		}
		if comma := strings.IndexByte(resp[pos:], ','); comma >= 0 {
			pos += comma + 1
			for pos < len(resp) && unicode.IsSpace(rune(resp[pos])) {
				pos++
			}
			if pos < len(resp) && resp[pos] == '"' {
				pos++
			}
			var collected strings.Builder
			for ; pos < len(resp); pos++ {
				c := resp[pos]
				if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F') {
					collected.WriteByte(c)
					if expected > 0 && collected.Len() >= expected {
						break
					}
				} else if c == '"' && expected == 0 {
					break
				}
			}
			hexStr := strings.ToUpper(collected.String())
			if IsHexString(hexStr) && len(hexStr) >= 4 {
				return hexStr, true
			}
		}
	}
	best := CleanHexRun(resp)
	if IsHexString(best) && len(best) >= 4 {
		return best, true
	}
	return "", false
}

func CompactAT(resp string) string {
	fields := strings.Fields(resp)
	out := strings.Join(fields, " ")
	if len(out) > 360 {
		return out[:360] + "..."
	}
	if out == "" {
		return "(no response)"
	}
	return out
}
