package pdu

import (
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf16"

	"sms-forwarding/server/api/internal/smsc"
)

// ConcatInfo holds multipart UDH concatenation metadata.
type ConcatInfo struct {
	Ref   int
	Part  int
	Total int
}

// DeliveredSMS represents a decoded incoming SMS-DELIVER PDU.
type DeliveredSMS struct {
	Sender             string
	Body               string
	Timestamp          time.Time
	Concat             ConcatInfo
	TrailingGSM7Escape bool
	HasLeadingGSM7Byte bool
	LeadingGSM7Septet  byte
}

// SubmitSegment represents one encoded SMS-SUBMIT PDU ready for AT+CMGS=<TPDULength>.
type SubmitSegment struct {
	PDUHex     string // Uppercase hex of SCA + TPDU (without trailing 0x1A)
	TPDULength int    // Octet length of TPDU (excluding SCA), passed to AT+CMGS=<length>
	Part       int
	Total      int
}

var gsm7BasicToRune = [128]rune{
	'@', '£', '$', '¥', 'è', 'é', 'ù', 'ì', 'ò', 'Ç', '\n', 'Ø', 'ø', '\r', 'Å', 'å',
	'Δ', '_', 'Φ', 'Γ', 'Λ', 'Ω', 'Π', 'Ψ', 'Σ', 'Θ', 'Ξ', 0x1B, 'Æ', 'æ', 'ß', 'É',
	' ', '!', '"', '#', '¤', '%', '&', '\'', '(', ')', '*', '+', ',', '-', '.', '/',
	'0', '1', '2', '3', '4', '5', '6', '7', '8', '9', ':', ';', '<', '=', '>', '?',
	'¡', 'A', 'B', 'C', 'D', 'E', 'F', 'G', 'H', 'I', 'J', 'K', 'L', 'M', 'N', 'O',
	'P', 'Q', 'R', 'S', 'T', 'U', 'V', 'W', 'X', 'Y', 'Z', 'Ä', 'Ö', 'Ñ', 'Ü', '§',
	'¿', 'a', 'b', 'c', 'd', 'e', 'f', 'g', 'h', 'i', 'j', 'k', 'l', 'm', 'n', 'o',
	'p', 'q', 'r', 's', 't', 'u', 'v', 'w', 'x', 'y', 'z', 'ä', 'ö', 'ñ', 'ü', 'à',
}

var gsm7ExtToRune = map[byte]rune{
	0x0A: '\f',
	0x14: '^',
	0x28: '{',
	0x29: '}',
	0x2F: '\\',
	0x3C: '[',
	0x3D: '~',
	0x3E: ']',
	0x40: '|',
	0x65: '€',
}

var (
	runeToGSM7Basic map[rune]byte
	runeToGSM7Ext   map[rune]byte
)

func init() {
	runeToGSM7Basic = make(map[rune]byte, 128)
	for code, r := range gsm7BasicToRune {
		if code != 0x1B {
			runeToGSM7Basic[r] = byte(code)
		}
	}
	runeToGSM7Ext = make(map[rune]byte, len(gsm7ExtToRune))
	for code, r := range gsm7ExtToRune {
		runeToGSM7Ext[r] = code
	}
}

// DecodeDeliver decodes a hexadecimal GSM 03.40 SMS-DELIVER PDU string.
func DecodeDeliver(rawHex string) (DeliveredSMS, error) {
	cleaned := strings.TrimSpace(rawHex)
	if cleaned == "" || len(cleaned)%2 != 0 {
		return DeliveredSMS{}, errors.New("invalid PDU hex length")
	}
	raw, err := hex.DecodeString(cleaned)
	if err != nil {
		return DeliveredSMS{}, fmt.Errorf("invalid PDU hex: %w", err)
	}
	if len(raw) < 8 {
		return DeliveredSMS{}, errors.New("PDU too short")
	}

	pos := 0
	scaLen := int(raw[pos])
	pos++
	if pos+scaLen >= len(raw) {
		return DeliveredSMS{}, errors.New("PDU truncated in SCA")
	}
	pos += scaLen

	firstOctet := raw[pos]
	pos++
	mti := firstOctet & 0x03
	if mti != 0x00 {
		return DeliveredSMS{}, fmt.Errorf("unsupported PDU MTI=%d (not SMS-DELIVER)", mti)
	}
	udhi := (firstOctet & 0x40) != 0

	if pos+2 > len(raw) {
		return DeliveredSMS{}, errors.New("PDU truncated before sender")
	}
	oaDigits := int(raw[pos])
	oaType := raw[pos+1]
	pos += 2
	oaBytes := (oaDigits + 1) / 2
	if pos+oaBytes > len(raw) {
		return DeliveredSMS{}, errors.New("PDU truncated in sender address")
	}
	sender := decodeAddress(raw[pos:pos+oaBytes], oaDigits, oaType)
	pos += oaBytes

	// TP-PID (1) + TP-DCS (1) + TP-SCTS (7) + TP-UDL (1) = 10 bytes minimum
	if pos+10 > len(raw) {
		return DeliveredSMS{}, errors.New("PDU truncated in header/SCTS")
	}
	_ = raw[pos] // TP-PID
	dcs := raw[pos+1]
	pos += 2

	ts := decodeSCTS(raw[pos : pos+7])
	pos += 7

	udl := int(raw[pos])
	pos++
	ud := raw[pos:]

	concat := ConcatInfo{Part: 1, Total: 1}
	udhBytes := 0
	if udhi && len(ud) > 0 {
		udhLen := int(ud[0])
		if 1+udhLen > len(ud) {
			return DeliveredSMS{}, errors.New("PDU truncated in UDH")
		}
		udhBytes = 1 + udhLen
		concat = parseConcatUDH(ud[1:udhBytes])
	}

	body, trailingEsc, hasFirstSeptet, firstSeptet := decodeUserData(ud, udl, udhBytes, dcs)
	return DeliveredSMS{
		Sender:             sender,
		Body:               body,
		Timestamp:          ts,
		Concat:             concat,
		TrailingGSM7Escape: trailingEsc,
		HasLeadingGSM7Byte: hasFirstSeptet,
		LeadingGSM7Septet:  firstSeptet,
	}, nil
}

// StitchMultipartBodies concatenates ordered DeliveredSMS segments, repairing 2-septet
// GSM-7 extension characters (0x1B <ext>) if a remote SMSC split them across segments.
func StitchMultipartBodies(parts []DeliveredSMS) string {
	var b strings.Builder
	prevDanglingEscape := false
	for _, p := range parts {
		text := p.Body
		if prevDanglingEscape && p.HasLeadingGSM7Byte {
			if extRune, ok := gsm7ExtToRune[p.LeadingGSM7Septet]; ok {
				runes := []rune(text)
				if len(runes) > 0 {
					b.WriteRune(extRune)
					text = string(runes[1:])
				}
			}
		}
		b.WriteString(text)
		prevDanglingEscape = p.TrailingGSM7Escape
	}
	return b.String()
}

// EncodeSubmit encodes an outgoing message into one or more SMS-SUBMIT PDU segments.
// If sca is empty, the PDU starts with 0x00 (relying on modem's default +CSCA);
// otherwise sca is encoded directly into the PDU SCA header.
func EncodeSubmit(phone, message, sca string, concatRef uint8) ([]SubmitSegment, error) {
	cleanDest, err := smsc.CleanPhone(phone)
	if err != nil {
		return nil, fmt.Errorf("invalid destination phone: %w", err)
	}
	if message == "" {
		return nil, errors.New("message body is empty")
	}

	scaBytes, err := encodeSCA(sca)
	if err != nil {
		return nil, err
	}
	daBytes := encodeDestinationAddress(cleanDest)

	if septets, ok := encodeGSM7Septets(message); ok {
		return buildGSM7Segments(scaBytes, daBytes, septets, concatRef)
	}
	return buildUCS2Segments(scaBytes, daBytes, message, concatRef)
}

func encodeSCA(sca string) ([]byte, error) {
	if strings.TrimSpace(sca) == "" {
		return []byte{0x00}, nil
	}
	cleaned, err := smsc.CleanPhone(sca)
	if err != nil {
		return nil, fmt.Errorf("invalid SMSC number: %w", err)
	}
	toa := byte(0x81)
	digits := cleaned
	if strings.HasPrefix(cleaned, "+") {
		toa = 0x91
		digits = cleaned[1:]
	}
	bcd := packSemiOctets(digits)
	out := make([]byte, 0, 2+len(bcd))
	out = append(out, byte(1+len(bcd)), toa)
	out = append(out, bcd...)
	return out, nil
}

func encodeDestinationAddress(cleaned string) []byte {
	toa := byte(0x81)
	digits := cleaned
	if strings.HasPrefix(cleaned, "+") {
		toa = 0x91
		digits = cleaned[1:]
	}
	bcd := packSemiOctets(digits)
	out := make([]byte, 0, 2+len(bcd))
	out = append(out, byte(len(digits)), toa)
	out = append(out, bcd...)
	return out
}

func encodeGSM7Septets(text string) ([]byte, bool) {
	out := make([]byte, 0, len(text))
	for _, r := range text {
		if code, ok := runeToGSM7Basic[r]; ok {
			out = append(out, code)
			continue
		}
		if ext, ok := runeToGSM7Ext[r]; ok {
			out = append(out, 0x1B, ext)
			continue
		}
		return nil, false
	}
	return out, true
}

func buildGSM7Segments(scaBytes, daBytes, septets []byte, concatRef uint8) ([]SubmitSegment, error) {
	if len(septets) <= 160 {
		packed := pack7Bit(septets, 0)
		tpdu := buildSubmitTPDU(false, 0x00, daBytes, byte(len(septets)), packed)
		return []SubmitSegment{finalizeSegment(scaBytes, tpdu, 1, 1)}, nil
	}

	// Multipart GSM-7: 6-byte UDH = 48 bits -> 7 septets (49 bits, 1 fill bit). Max user septets per part = 153.
	var chunks [][]byte
	for start := 0; start < len(septets); {
		limit := start + 153
		if limit >= len(septets) {
			chunks = append(chunks, septets[start:])
			break
		}
		// Never split an 0x1B extension escape sequence across segment boundary.
		if septets[limit-1] == 0x1B {
			limit--
		}
		chunks = append(chunks, septets[start:limit])
		start = limit
	}
	if len(chunks) > 255 {
		return nil, errors.New("message exceeds maximum multipart SMS segments (255)")
	}

	total := len(chunks)
	segments := make([]SubmitSegment, 0, total)
	for i, chunk := range chunks {
		part := i + 1
		udh := []byte{0x05, 0x00, 0x03, concatRef, byte(total), byte(part)}
		packedText := pack7Bit(chunk, 1) // 1 fill bit after 48-bit UDH aligns to 7*7=49 bits
		ud := make([]byte, 0, len(udh)+len(packedText))
		ud = append(ud, udh...)
		ud = append(ud, packedText...)
		udl := byte(7 + len(chunk))
		tpdu := buildSubmitTPDU(true, 0x00, daBytes, udl, ud)
		segments = append(segments, finalizeSegment(scaBytes, tpdu, part, total))
	}
	return segments, nil
}

func buildUCS2Segments(scaBytes, daBytes []byte, text string, concatRef uint8) ([]SubmitSegment, error) {
	units := utf16.Encode([]rune(text))
	if len(units) <= 70 {
		ud := uint16SliceToBE(units)
		tpdu := buildSubmitTPDU(false, 0x08, daBytes, byte(len(ud)), ud)
		return []SubmitSegment{finalizeSegment(scaBytes, tpdu, 1, 1)}, nil
	}

	// Multipart UCS-2: 6-byte UDH leaves 134 bytes = 67 UTF-16 code units per part.
	var chunks [][]uint16
	for start := 0; start < len(units); {
		limit := start + 67
		if limit >= len(units) {
			chunks = append(chunks, units[start:])
			break
		}
		// Do not split surrogate pairs (high surrogate 0xD800..0xDBFF).
		if units[limit-1] >= 0xD800 && units[limit-1] <= 0xDBFF {
			limit--
		}
		chunks = append(chunks, units[start:limit])
		start = limit
	}
	if len(chunks) > 255 {
		return nil, errors.New("message exceeds maximum multipart SMS segments (255)")
	}

	total := len(chunks)
	segments := make([]SubmitSegment, 0, total)
	for i, chunk := range chunks {
		part := i + 1
		udh := []byte{0x05, 0x00, 0x03, concatRef, byte(total), byte(part)}
		payload := uint16SliceToBE(chunk)
		ud := make([]byte, 0, len(udh)+len(payload))
		ud = append(ud, udh...)
		ud = append(ud, payload...)
		tpdu := buildSubmitTPDU(true, 0x08, daBytes, byte(len(ud)), ud)
		segments = append(segments, finalizeSegment(scaBytes, tpdu, part, total))
	}
	return segments, nil
}

func buildSubmitTPDU(hasUDH bool, dcs byte, daBytes []byte, udl byte, ud []byte) []byte {
	// First Octet: MTI=01 (SMS-SUBMIT), VPF=10 (relative validity period = 0x10) -> 0x11; + UDHI (0x40) -> 0x51
	firstOctet := byte(0x11)
	if hasUDH {
		firstOctet |= 0x40
	}
	tpdu := make([]byte, 0, 2+len(daBytes)+3+1+len(ud))
	tpdu = append(tpdu, firstOctet, 0x00) // TP-MR = 0x00 (modem assigns message reference)
	tpdu = append(tpdu, daBytes...)
	tpdu = append(tpdu, 0x00, dcs, 0xAA) // TP-PID=0x00, TP-DCS, TP-VP=0xAA (4 days)
	tpdu = append(tpdu, udl)
	tpdu = append(tpdu, ud...)
	return tpdu
}

func finalizeSegment(scaBytes, tpdu []byte, part, total int) SubmitSegment {
	full := make([]byte, 0, len(scaBytes)+len(tpdu))
	full = append(full, scaBytes...)
	full = append(full, tpdu...)
	return SubmitSegment{
		PDUHex:     strings.ToUpper(hex.EncodeToString(full)),
		TPDULength: len(tpdu),
		Part:       part,
		Total:      total,
	}
}

func uint16SliceToBE(units []uint16) []byte {
	out := make([]byte, len(units)*2)
	for i, u := range units {
		out[i*2] = byte(u >> 8)
		out[i*2+1] = byte(u)
	}
	return out
}

func packSemiOctets(digits string) []byte {
	out := make([]byte, (len(digits)+1)/2)
	for i := 0; i < len(digits); i += 2 {
		low := digits[i] - '0'
		high := byte(0x0F)
		if i+1 < len(digits) {
			high = digits[i+1] - '0'
		}
		out[i/2] = (high << 4) | low
	}
	return out
}

func decodeAddress(data []byte, digitCount int, toa byte) string {
	ton := (toa >> 4) & 0x07
	if ton == 0x05 {
		// Alphanumeric GSM 7-bit sender ID (e.g. "DITO", "giffgaff", "Google")
		septetCount := (digitCount * 4) / 7
		septets := unpack7Bit(data, septetCount, 0)
		return strings.TrimRight(decodeGSM7Septets(septets), "@ ")
	}
	return decodeSemiOctets(data, digitCount, toa)
}

func decodeSemiOctets(data []byte, maxDigits int, toa byte) string {
	var b strings.Builder
	if ((toa >> 4) & 0x07) == 0x01 {
		b.WriteByte('+')
	}
	read := 0
	for _, oct := range data {
		low := oct & 0x0F
		high := (oct >> 4) & 0x0F
		if low <= 9 && read < maxDigits {
			b.WriteByte('0' + low)
			read++
		}
		if high <= 9 && read < maxDigits {
			b.WriteByte('0' + high)
			read++
		}
	}
	return b.String()
}

const (
	sctsMaxFutureSkew = 5 * time.Minute
	sctsMaxRepairAge  = 30 * 24 * time.Hour
)

func decodeSCTS(scts []byte) time.Time {
	if len(scts) < 7 {
		return time.Time{}
	}
	bcdVal := func(b byte) (int, bool) {
		tens := int(b & 0x0F)
		units := int((b >> 4) & 0x0F)
		if tens > 9 || units > 9 {
			return 0, false
		}
		return tens*10 + units, true
	}
	yy, okY := bcdVal(scts[0])
	month, okMo := bcdVal(scts[1])
	day, okD := bcdVal(scts[2])
	hour, okH := bcdVal(scts[3])
	minute, okMi := bcdVal(scts[4])
	second, okS := bcdVal(scts[5])
	if !okY || !okMo || !okD || !okH || !okMi || !okS {
		return time.Time{}
	}
	if month < 1 || month > 12 || day < 1 || day > 31 || hour > 23 || minute > 59 || second > 59 {
		return time.Time{}
	}
	year := 2000 + yy

	tzByte := scts[6]
	negative := (tzByte & 0x08) != 0
	tzTens := int(tzByte & 0x07)
	tzUnits := int((tzByte >> 4) & 0x0F)
	quarters := tzTens*10 + tzUnits

	loc := time.Local
	if loc == nil {
		loc = time.UTC
	}
	validTZ := tzUnits <= 9 && ((!negative && quarters <= 56) || (negative && quarters <= 48))
	if validTZ {
		offsetSeconds := quarters * 15 * 60
		if negative {
			offsetSeconds = -offsetSeconds
		}
		loc = time.FixedZone("SCTS", offsetSeconds)
	}

	ts := time.Date(year, time.Month(month), day, hour, minute, second, 0, loc)
	if ts.Year() != year || int(ts.Month()) != month || ts.Day() != day {
		return time.Time{}
	}
	return ts
}

// NormalizeSCTSTimestamp sanitizes an incoming SMS PDU timestamp against the server's
// receive clock. Many carrier SMSCs (e.g. DITO / roaming gateways) stamp local wall-clock
// time while leaving TP-SCTS timezone at 0x00 (+00:00), or stamp UTC time with a negative
// timezone offset, producing timestamps hours in the future (e.g. +8h in Asia/Shanghai).
// Valid timestamps are preserved at their exact instant and converted into localLoc.
func NormalizeSCTSTimestamp(rawTS time.Time, receivedAt time.Time, localLoc *time.Location) (time.Time, bool) {
	if localLoc == nil {
		localLoc = time.Local
		if localLoc == nil {
			localLoc = time.UTC
		}
	}
	if receivedAt.IsZero() {
		receivedAt = time.Now()
	}
	receivedLocal := receivedAt.In(localLoc)
	if rawTS.IsZero() || rawTS.Year() < 2010 {
		return receivedLocal, true
	}

	maxAllowed := receivedAt.Add(sctsMaxFutureSkew)
	if !rawTS.After(maxAllowed) {
		return rawTS.In(localLoc), false
	}

	y, mo, d := rawTS.Date()
	h, mi, sec := rawTS.Clock()
	nsec := rawTS.Nanosecond()

	candidates := []time.Time{
		time.Date(y, mo, d, h, mi, sec, nsec, localLoc),
		time.Date(y, mo, d, h, mi, sec, nsec, time.UTC),
	}

	var best time.Time
	var bestDist time.Duration
	found := false
	for _, cand := range candidates {
		if cand.After(maxAllowed) {
			continue
		}
		if receivedAt.Sub(cand) > sctsMaxRepairAge {
			continue
		}
		dist := receivedAt.Sub(cand)
		if dist < 0 {
			dist = -dist
		}
		if !found || dist < bestDist {
			best = cand
			bestDist = dist
			found = true
		}
	}
	if found {
		return best.In(localLoc), true
	}
	return receivedLocal, true
}

func parseConcatUDH(udh []byte) ConcatInfo {
	for pos := 0; pos+2 <= len(udh); {
		iei := udh[pos]
		ieLen := int(udh[pos+1])
		pos += 2
		if pos+ieLen > len(udh) {
			break
		}
		ie := udh[pos : pos+ieLen]
		pos += ieLen
		if iei == 0x00 && len(ie) == 3 && ie[1] > 0 && ie[2] > 0 {
			return ConcatInfo{Ref: int(ie[0]), Total: int(ie[1]), Part: int(ie[2])}
		}
		if iei == 0x08 && len(ie) == 4 && ie[2] > 0 && ie[3] > 0 {
			return ConcatInfo{Ref: (int(ie[0]) << 8) | int(ie[1]), Total: int(ie[2]), Part: int(ie[3])}
		}
	}
	return ConcatInfo{Part: 1, Total: 1}
}

func dcsAlphabet(dcs byte) string {
	switch {
	// 3GPP TS 23.038 §4: General Data Coding (00xx xxxx, including 0x40..0x5F uncompressed with Message Class / Auto-Deletion)
	case (dcs&0x80) == 0x00 && (dcs&0x20) == 0x00:
		switch (dcs >> 2) & 0x03 {
		case 1:
			return "8bit"
		case 2:
			return "ucs2"
		default:
			return "gsm7"
		}
	case (dcs & 0xF0) == 0xE0:
		return "ucs2"
	case (dcs & 0xF0) == 0xF0:
		if (dcs & 0x04) != 0 {
			return "8bit"
		}
		return "gsm7"
	default:
		return "gsm7"
	}
}

func decodeUserData(ud []byte, udl int, udhBytes int, dcs byte) (body string, trailingEsc bool, hasFirstSeptet bool, firstSeptet byte) {
	switch dcsAlphabet(dcs) {
	case "ucs2":
		end := udl
		if end > len(ud) || end <= 0 {
			end = len(ud)
		}
		if udhBytes >= end {
			return "", false, false, 0
		}
		payload := ud[udhBytes:end]
		units := make([]uint16, len(payload)/2)
		for i := range units {
			units[i] = (uint16(payload[i*2]) << 8) | uint16(payload[i*2+1])
		}
		return string(utf16.Decode(units)), false, false, 0

	case "8bit":
		end := udl
		if end > len(ud) || end <= 0 {
			end = len(ud)
		}
		if udhBytes >= end {
			return "", false, false, 0
		}
		return string(ud[udhBytes:end]), false, false, 0

	default: // gsm7
		if udl <= 0 {
			return "", false, false, 0
		}
		var septets []byte
		if udhBytes > 0 {
			udhBits := udhBytes * 8
			udhSeptets := (udhBits + 6) / 7
			fillBits := udhSeptets*7 - udhBits
			textSeptets := udl - udhSeptets
			if textSeptets <= 0 || udhBytes >= len(ud) {
				return "", false, false, 0
			}
			septets = unpack7Bit(ud[udhBytes:], textSeptets, fillBits)
		} else {
			septets = unpack7Bit(ud, udl, 0)
		}
		if len(septets) > 0 {
			hasFirstSeptet = true
			firstSeptet = septets[0]
		}
		text, dangling := decodeGSM7SeptetsWithState(septets)
		return text, dangling, hasFirstSeptet, firstSeptet
	}
}

func pack7Bit(septets []byte, fillBits int) []byte {
	totalBits := fillBits + len(septets)*7
	out := make([]byte, (totalBits+7)/8)
	bitPos := fillBits
	for _, s := range septets {
		val := s & 0x7F
		for b := 0; b < 7; b++ {
			if (val & (1 << b)) != 0 {
				out[bitPos/8] |= 1 << (bitPos % 8)
			}
			bitPos++
		}
	}
	// 3GPP TS 23.038 §6.1.2.1.1: when exactly 7 spare bits remain in the final octet
	// (totalBits % 8 == 1), pad them with CR (0x0D) instead of 0x00 ('@').
	if len(septets) > 0 && totalBits%8 == 1 {
		out[len(out)-1] |= 0x0D << 1
	}
	return out
}

func unpack7Bit(packed []byte, septetCount int, skipFillBits int) []byte {
	out := make([]byte, 0, septetCount)
	bitPos := skipFillBits
	totalBits := len(packed) * 8
	for i := 0; i < septetCount; i++ {
		if bitPos+7 > totalBits {
			break
		}
		var val byte
		for b := 0; b < 7; b++ {
			if (packed[bitPos/8] & (1 << (bitPos % 8))) != 0 {
				val |= 1 << b
			}
			bitPos++
		}
		out = append(out, val)
	}
	return out
}

func decodeGSM7Septets(septets []byte) string {
	text, _ := decodeGSM7SeptetsWithState(septets)
	return text
}

func decodeGSM7SeptetsWithState(septets []byte) (string, bool) {
	var b strings.Builder
	b.Grow(len(septets))
	escaped := false
	for _, s := range septets {
		if escaped {
			escaped = false
			if r, ok := gsm7ExtToRune[s]; ok {
				b.WriteRune(r)
			} else if int(s) < len(gsm7BasicToRune) {
				b.WriteRune(gsm7BasicToRune[s])
			}
			continue
		}
		if s == 0x1B {
			escaped = true
			continue
		}
		if int(s) < len(gsm7BasicToRune) {
			b.WriteRune(gsm7BasicToRune[s])
		}
	}
	return b.String(), escaped
}
