package modem

import (
	"strconv"
	"strings"
	"unicode"

	"sms-forwarding/server/api/internal/esim"
)

type cmglEntry struct {
	Index int
	Stat  int
	PDU   string
}

func isATFinalLine(line string) (done bool, ok bool) {
	trimmed := strings.TrimSpace(line)
	switch {
	case trimmed == "OK":
		return true, true
	case trimmed == "ERROR" || trimmed == "NO CARRIER":
		return true, false
	case strings.HasPrefix(trimmed, "+CME ERROR:") || strings.HasPrefix(trimmed, "+CMS ERROR:"):
		return true, false
	default:
		return false, false
	}
}

func hasCompleteATFinalResponse(resp string) (done bool, ok bool) {
	norm := strings.ReplaceAll(resp, "\r\n", "\n")
	norm = strings.ReplaceAll(norm, "\r", "\n")
	lines := strings.Split(norm, "\n")
	// Check completed lines (ending with \n) first; for final line without \n, only accept exact OK/ERROR
	for i := len(lines) - 1; i >= 0; i-- {
		l := strings.TrimSpace(lines[i])
		if l == "" {
			continue
		}
		isTrailingIncomplete := (i == len(lines)-1) && !strings.HasSuffix(norm, "\n")
		if isTrailingIncomplete {
			if l == "OK" {
				return true, true
			}
			if l == "ERROR" {
				return true, false
			}
			// Wait for the rest of "+CMS ERROR: ..." line before declaring done
			return false, false
		}
		return isATFinalLine(l)
	}
	return false, false
}

func extractATErrorSummary(resp string) string {
	for _, rawLine := range strings.Split(strings.ReplaceAll(resp, "\r", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		if strings.HasPrefix(line, "+CMS ERROR:") || strings.HasPrefix(line, "+CME ERROR:") || line == "ERROR" {
			return line
		}
	}
	compact := strings.Join(strings.Fields(resp), " ")
	if compact == "" {
		return "modem timed out (no response)"
	}
	if len(compact) > 200 {
		return compact[:200] + "..."
	}
	return compact
}

func parseQuotedField(text string, prefix string, quotePairIndex int) string {
	idx := strings.Index(text, prefix)
	if idx < 0 {
		return ""
	}
	rest := text[idx+len(prefix):]
	if nl := strings.IndexAny(rest, "\r\n"); nl >= 0 {
		rest = rest[:nl]
	}
	pair := 0
	for {
		start := strings.IndexByte(rest, '"')
		if start < 0 {
			return ""
		}
		end := strings.IndexByte(rest[start+1:], '"')
		if end < 0 {
			return ""
		}
		val := rest[start+1 : start+1+end]
		if pair == quotePairIndex {
			return strings.TrimSpace(val)
		}
		pair++
		rest = rest[start+1+end+1:]
	}
}

func parseOperator(resp string) string {
	return parseQuotedField(resp, "+COPS:", 0)
}

func normalizeCNUMNumber(num string) string {
	num = strings.TrimSpace(num)
	// O2 / giffgaff UK SIMs store voicemail routing prefix "19" before "447xxxxxxxxx" in EF_MSISDN (+19447xxxxxxxxx, 15 chars)
	if strings.HasPrefix(num, "+19447") && len(num) == 15 {
		return "+" + num[3:]
	}
	return num
}

func parseCNUM(resp string) string {
	// +CNUM: "alpha","+1234567890",145
	if num := parseQuotedField(resp, "+CNUM:", 1); num != "" {
		return normalizeCNUMNumber(num)
	}
	// Fallback for single-quoted CNUM variants: +CNUM: ,"+1234567890",145
	return normalizeCNUMNumber(parseQuotedField(resp, "+CNUM:", 0))
}

func parseCSCA(resp string) string {
	return parseQuotedField(resp, "+CSCA:", 0)
}

func parseICCID(resp string) string {
	for _, prefix := range []string{"+MCCID:", "+ICCID:", "+CCID:", "+QCCID:"} {
		if idx := strings.Index(resp, prefix); idx >= 0 {
			rest := resp[idx+len(prefix):]
			if nl := strings.IndexAny(rest, "\r\n"); nl >= 0 {
				rest = rest[:nl]
			}
			rest = strings.TrimRight(strings.Trim(strings.TrimSpace(rest), `"`), "Ff")
			if len(rest) >= 15 {
				return rest
			}
		}
	}
	return ""
}

func parseIMSI(resp string) string {
	for _, rawLine := range strings.Split(strings.ReplaceAll(resp, "\r", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		if len(line) < 14 || len(line) > 16 {
			continue
		}
		allDigits := true
		for _, r := range line {
			if !unicode.IsDigit(r) {
				allDigits = false
				break
			}
		}
		if allDigits {
			return line
		}
	}
	return ""
}

func parseIMEI(resp string) string {
	for _, rawLine := range strings.Split(strings.ReplaceAll(resp, "\r", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		if after, ok := strings.CutPrefix(line, "+CGSN:"); ok {
			line = strings.Trim(strings.TrimSpace(after), `"`)
		}
		if len(line) < 14 || len(line) > 16 {
			continue
		}
		allDigits := true
		for _, r := range line {
			if !unicode.IsDigit(r) {
				allDigits = false
				break
			}
		}
		if allDigits {
			return line
		}
	}
	return ""
}

func parseCLIPNumber(line string) string {
	num := parseQuotedField(line, "+CLIP:", 0)
	if num != "" {
		return num
	}
	return "未知来电"
}

func parseCUSDPayload(resp string) (text string, status int, ok bool) {
	idx := strings.Index(resp, "+CUSD:")
	if idx < 0 {
		return "", 0, false
	}
	rest := strings.TrimSpace(resp[idx+6:])
	if len(rest) == 0 {
		return "", 0, false
	}
	status = 0
	if rest[0] >= '0' && rest[0] <= '9' {
		status = int(rest[0] - '0')
	}
	msg := parseQuotedField(resp, "+CUSD:", 0)
	return msg, status, true
}

func parseCSQ(resp string) int {
	idx := strings.Index(resp, "+CSQ:")
	if idx < 0 {
		return 99
	}
	rest := strings.TrimSpace(resp[idx+5:])
	var digits strings.Builder
	for i := 0; i < len(rest); i++ {
		if rest[i] >= '0' && rest[i] <= '9' {
			digits.WriteByte(rest[i])
		} else {
			break
		}
	}
	val, err := strconv.Atoi(digits.String())
	if err != nil || val < 0 || val > 31 {
		return 99
	}
	return val
}

func parseRegStat(resp string, prefix string) int {
	idx := strings.Index(resp, prefix)
	if idx < 0 {
		return -1
	}
	rest := resp[idx+len(prefix):]
	if nl := strings.IndexAny(rest, "\r\n"); nl >= 0 {
		rest = rest[:nl]
	}
	parts := strings.Split(rest, ",")
	target := strings.TrimSpace(parts[0])
	if len(parts) >= 2 {
		target = strings.TrimSpace(parts[1])
	}
	var digits strings.Builder
	for i := 0; i < len(target); i++ {
		if target[i] >= '0' && target[i] <= '9' {
			digits.WriteByte(target[i])
		} else {
			break
		}
	}
	if digits.Len() == 0 {
		return -1
	}
	val, err := strconv.Atoi(digits.String())
	if err != nil {
		return -1
	}
	return val
}

func isRegisteredStat(stat int) bool {
	return stat == 1 || stat == 5
}

func isSIMAbsentResponse(resp string) bool {
	lower := strings.ToLower(resp)
	return strings.Contains(lower, "sim not inserted") ||
		strings.Contains(lower, "sim not present") ||
		strings.Contains(lower, "+cme error: 10") ||
		strings.Contains(lower, "+cme error: 13")
}

func isValidPingHost(host string) bool {
	host = strings.TrimSpace(host)
	if len(host) == 0 || len(host) > 253 {
		return false
	}
	for _, r := range host {
		switch {
		case r >= 'a' && r <= 'z',
			r >= 'A' && r <= 'Z',
			r >= '0' && r <= '9',
			r == '.', r == '-', r == ':':
		default:
			return false
		}
	}
	return true
}

func parseATIModel(resp string) string {
	var dataLines []string
	for _, rawLine := range strings.Split(strings.ReplaceAll(resp, "\r", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || line == "ATI" || line == "AT+CGMM" || line == "OK" || strings.HasPrefix(line, "ERROR") || strings.HasPrefix(line, "+CME ERROR") {
			continue
		}
		upper := strings.ToUpper(line)
		if strings.HasPrefix(upper, "MODEL:") {
			if cleaned := strings.TrimSpace(line[6:]); cleaned != "" {
				return cleaned
			}
		}
		dataLines = append(dataLines, line)
	}
	for _, line := range dataLines {
		upper := strings.ToUpper(line)
		if strings.HasPrefix(upper, "MANUFACTURER:") || strings.HasPrefix(upper, "REVISION:") || strings.HasPrefix(upper, "IMEI:") || strings.HasPrefix(upper, "SVN:") {
			continue
		}
		// Prefer a second non-manufacturer line when classic 3-line format (Vendor / Model / Revision) is returned.
		if len(dataLines) >= 2 && line == dataLines[0] {
			continue
		}
		return line
	}
	if len(dataLines) >= 2 {
		return dataLines[1]
	}
	if len(dataLines) == 1 {
		return dataLines[0]
	}
	return "Cellular Modem"
}

func parseCMGL(resp string) []cmglEntry {
	lines := strings.Split(strings.ReplaceAll(resp, "\r", "\n"), "\n")
	var entries []cmglEntry
	pendingIdx := -1
	pendingStat := -1
	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "+CMGL:") {
			rest := strings.TrimSpace(line[6:])
			parts := strings.Split(rest, ",")
			if len(parts) >= 2 {
				idx, err1 := strconv.Atoi(strings.TrimSpace(parts[0]))
				stat, err2 := strconv.Atoi(strings.TrimSpace(parts[1]))
				if err1 == nil && err2 == nil {
					pendingIdx = idx
					pendingStat = stat
					continue
				}
			}
			pendingIdx = -1
			continue
		}
		if pendingIdx >= 0 && esim.IsHexString(line) && len(line) >= 16 {
			entries = append(entries, cmglEntry{
				Index: pendingIdx,
				Stat:  pendingStat,
				PDU:   strings.ToUpper(line),
			})
			pendingIdx = -1
		}
	}
	return entries
}

type cpmsSlotInfo struct {
	Storage string
	Used    int
	Total   int
}

type cpmsReadStatus struct {
	Mem1    cpmsSlotInfo
	Mem2    cpmsSlotInfo
	Mem3    cpmsSlotInfo
	HasLine bool
}

// parseCPMSReadStatus parses 3GPP TS 27.005 §3.2.2 AT+CPMS? read responses such as:
//
//	+CPMS: "ME",0,255,"ME",0,255,"SM",4,50
func parseCPMSReadStatus(resp string) cpmsReadStatus {
	for _, rawLine := range strings.Split(strings.ReplaceAll(resp, "\r", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		if !strings.HasPrefix(strings.ToUpper(line), "+CPMS:") {
			continue
		}
		rest := strings.TrimSpace(line[6:])
		if rest == "" || strings.Contains(rest, "(") {
			continue
		}
		parts := strings.Split(rest, ",")
		var slots []cpmsSlotInfo
		for i := 0; i < len(parts) && len(slots) < 3; {
			tok := strings.Trim(strings.TrimSpace(parts[i]), `"`)
			if tok == "" {
				i++
				continue
			}
			if _, err := strconv.Atoi(tok); err == nil {
				// Numeric-only +CPMS write response (+CPMS: 0,50,0,50,0,50), not a named AT+CPMS? read status.
				break
			}
			slot := cpmsSlotInfo{
				Storage: strings.ToUpper(tok),
				Used:    -1,
				Total:   -1,
			}
			i++
			if i < len(parts) {
				if u, err := strconv.Atoi(strings.TrimSpace(parts[i])); err == nil {
					slot.Used = u
					i++
					if i < len(parts) {
						if tot, err2 := strconv.Atoi(strings.TrimSpace(parts[i])); err2 == nil {
							slot.Total = tot
							i++
						}
					}
				}
			}
			slots = append(slots, slot)
		}
		if len(slots) == 0 {
			continue
		}
		out := cpmsReadStatus{
			Mem1:    slots[0],
			Mem2:    cpmsSlotInfo{Used: -1, Total: -1},
			Mem3:    cpmsSlotInfo{Used: -1, Total: -1},
			HasLine: true,
		}
		if len(slots) >= 2 {
			out.Mem2 = slots[1]
		}
		if len(slots) >= 3 {
			out.Mem3 = slots[2]
		}
		return out
	}
	return cpmsReadStatus{
		Mem1: cpmsSlotInfo{Used: -1, Total: -1},
		Mem2: cpmsSlotInfo{Used: -1, Total: -1},
		Mem3: cpmsSlotInfo{Used: -1, Total: -1},
	}
}

// parseCPMSWriteCounts parses AT+CPMS=<mem1>[,...] set responses such as:
//
//	+CPMS: 4,50,0,255,4,50
func parseCPMSWriteCounts(resp string) (used1 int, total1 int, hasLine bool) {
	for _, rawLine := range strings.Split(strings.ReplaceAll(resp, "\r", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		if !strings.HasPrefix(strings.ToUpper(line), "+CPMS:") {
			continue
		}
		rest := strings.TrimSpace(line[6:])
		if rest == "" || strings.Contains(rest, "(") {
			continue
		}
		parts := strings.Split(rest, ",")
		idx := 0
		if idx < len(parts) {
			first := strings.Trim(strings.TrimSpace(parts[idx]), `"`)
			if _, err := strconv.Atoi(first); err != nil && first != "" {
				idx++
			}
		}
		u1, t1 := -1, -1
		if idx < len(parts) {
			if v, err := strconv.Atoi(strings.TrimSpace(parts[idx])); err == nil {
				u1 = v
			}
		}
		if idx+1 < len(parts) {
			if v, err := strconv.Atoi(strings.TrimSpace(parts[idx+1])); err == nil {
				t1 = v
			}
		}
		return u1, t1, true
	}
	return -1, -1, false
}

// extractPhysicalCPMSStorages extracts advertised physical SMS storages ("ME", "SM")
// from an AT+CPMS=? capability response; returns nil when none were explicitly quoted.
func extractPhysicalCPMSStorages(resp string) []string {
	upper := strings.ToUpper(resp)
	var found []string
	for _, st := range []string{"ME", "SM"} {
		if strings.Contains(upper, `"`+st+`"`) {
			found = append(found, st)
		}
	}
	return found
}

// parseCMTIStorage extracts the storage name (e.g. "SM" or "ME") from a +CMTI: "<mem>",<index> URC.
func parseCMTIStorage(line string) string {
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(strings.ToUpper(trimmed), "+CMTI:") {
		return ""
	}
	rest := strings.TrimSpace(trimmed[6:])
	parts := strings.SplitN(rest, ",", 2)
	if len(parts) == 0 {
		return ""
	}
	return strings.ToUpper(strings.Trim(strings.TrimSpace(parts[0]), `"`))
}

func parseCMSNumericError(raw string) (int, bool) {
	msg := strings.TrimSpace(raw)
	lower := strings.ToLower(msg)
	idx := strings.Index(lower, "+cms error:")
	if idx < 0 {
		return 0, false
	}
	codePart := strings.TrimSpace(msg[idx+len("+cms error:"):])
	fields := strings.Fields(codePart)
	if len(fields) == 0 {
		return 0, false
	}
	code, err := strconv.Atoi(strings.TrimRight(fields[0], ",;"))
	if err != nil {
		return 0, false
	}
	return code, true
}

// isExplicitSMSCRejection returns true only for whitelisted 3GPP TS 24.011 / 27.005 +CMS ERROR
// codes where the SMSC/network explicitly rejected submission prior to acceptance.
// Ambiguous / unknown-outcome errors (such as 332 Network timeout, 38/41/42 transient network
// failures, 500 unknown error, or plain ERROR/NO CARRIER) return false to prevent duplicate sends.
func isExplicitSMSCRejection(errSummary string) (int, bool) {
	code, ok := parseCMSNumericError(errSummary)
	if !ok {
		return 0, false
	}
	switch code {
	case 21, // Short message transfer rejected
		28,                 // Unidentified subscriber
		29,                 // Facility rejected
		30,                 // Unknown subscriber
		50,                 // Requested facility not subscribed
		69,                 // Requested facility not implemented
		95, 96, 97, 98, 99, // Invalid message / protocol error
		111, // Protocol error, unspecified
		127, // Interworking, unspecified
		330: // SMSC address unknown
		return code, true
	default:
		return code, false
	}
}

// explainCMSError enriches raw +CMS ERROR / +CME ERROR codes (both numeric AT+CMEE=1 and verbose AT+CMEE=2)
// with 3GPP TS 24.011 / 27.005 cause descriptions and carrier-specific roaming billing guidance.
func explainCMSError(rawErr, imsi, providerHint string) string {
	msg := strings.TrimSpace(rawErr)
	lower := strings.ToLower(msg)

	var detail string
	if code, ok := parseCMSNumericError(msg); ok {
		detail = cmsNumericMeaning(code)
	} else if strings.Contains(lower, "+cms error:") && strings.Contains(lower, "unknown error") {
		detail = "网络侧 RP-ERROR 拒绝或未知原因（常见于漫游话费 Credit 余额不足、未开通国际外发短信或 SMSC 地址不匹配）"
	}

	out := msg
	if detail != "" {
		out = msg + " — " + detail
	}

	hintLower := strings.ToLower(providerHint)
	if strings.HasPrefix(strings.TrimSpace(imsi), "23410") || strings.Contains(hintLower, "giffgaff") {
		out += "（提示：giffgaff 在中国漫游发短信不走套餐，每条需扣 £0.30 现金余额 Credit；请确认账户 Credit ≥ £0.30 且未设置 £0 漫游消费上限）"
	}
	return out
}

func cmsNumericMeaning(code int) string {
	switch code {
	case 8:
		return "运营商限制呼出/发信 (Operator determined barring，常见于欠费或禁发国际短信)"
	case 10:
		return "短信外发被呼出限制拦截 (Call barred)"
	case 21:
		return "短信中心拒收该消息 (Short message transfer rejected，常见于漫游 Credit 余额不足或目标号码受限)"
	case 28:
		return "网络未识别该用户 (Unidentified subscriber)"
	case 29:
		return "运营商拒绝该短信业务请求 (Facility rejected)"
	case 38:
		return "运营商短信网络故障 (Network out of order)"
	case 41, 42:
		return "信令链路临时拥塞或失败 (Temporary failure / congestion)"
	case 50:
		return "该卡未订购国际/漫游短信发信服务 (Requested facility not subscribed)"
	case 69:
		return "当前漫游网络不支持该短信特性 (Requested facility not implemented)"
	case 95, 96, 97, 98, 99:
		return "短信协议报文参数被短信中心拒绝 (Invalid message / protocol error)"
	case 111:
		return "协议错误，未指明原因 (Protocol error, unspecified)"
	case 127:
		return "跨网漫游互通失败 (Interworking, unspecified)"
	case 302, 303:
		return "模组当前状态不允许该短信操作"
	case 304:
		return "无效的 PDU 参数格式 (Invalid PDU mode parameter)"
	case 310:
		return "未检测到 SIM/eSIM 卡"
	case 330:
		return "短信中心 (SMSC) 号码未知或无效"
	case 331:
		return "无蜂窝网络服务"
	case 332:
		return "等待网络响应超时"
	case 500:
		return "运营商短信中心拒绝或返回未分类错误 (常见于漫游话费 Credit 余额不足、Spending Cap 拦截或 SMSC 不匹配)"
	default:
		return ""
	}
}
