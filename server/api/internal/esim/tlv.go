package esim

import (
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"unicode"
)

type TLVNode struct {
	Tag        uint32
	Value      []byte
	NextOffset int
}

func ReadTLV(data []byte, offset int) (TLVNode, bool) {
	if offset < 0 || offset >= len(data) {
		return TLVNode{}, false
	}
	pos := offset
	tag := uint32(data[pos])
	pos++
	if (tag & 0x1F) == 0x1F {
		for {
			if pos >= len(data) {
				return TLVNode{}, false
			}
			b := data[pos]
			pos++
			tag = (tag << 8) | uint32(b)
			if (b & 0x80) == 0 {
				break
			}
		}
	}
	if pos >= len(data) {
		return TLVNode{}, false
	}
	lenByte := data[pos]
	pos++
	valLen := 0
	if (lenByte & 0x80) == 0 {
		valLen = int(lenByte)
	} else {
		nBytes := int(lenByte & 0x7F)
		if nBytes == 0 || nBytes > 4 || pos+nBytes > len(data) {
			return TLVNode{}, false
		}
		for i := 0; i < nBytes; i++ {
			valLen = (valLen << 8) | int(data[pos])
			pos++
		}
	}
	if valLen < 0 || pos+valLen > len(data) {
		return TLVNode{}, false
	}
	return TLVNode{
		Tag:        tag,
		Value:      data[pos : pos+valLen],
		NextOffset: pos + valLen,
	}, true
}

func FindChildTag(data []byte, targetTag uint32) (TLVNode, bool) {
	for offset := 0; offset < len(data); {
		node, ok := ReadTLV(data, offset)
		if !ok {
			return TLVNode{}, false
		}
		if node.Tag == targetTag {
			return node, true
		}
		offset = node.NextOffset
	}
	return TLVNode{}, false
}

func AppendTLV(dst []byte, tag uint32, value []byte) []byte {
	if tag > 0xFFFF {
		dst = append(dst, byte(tag>>16))
	}
	if tag > 0xFF {
		dst = append(dst, byte(tag>>8))
	}
	dst = append(dst, byte(tag))

	n := len(value)
	switch {
	case n < 0x80:
		dst = append(dst, byte(n))
	case n <= 0xFF:
		dst = append(dst, 0x81, byte(n))
	default:
		dst = append(dst, 0x82, byte(n>>8), byte(n))
	}
	return append(dst, value...)
}

func ParseUint32(value []byte) uint32 {
	var out uint32
	for _, b := range value {
		out = (out << 8) | uint32(b)
	}
	return out
}

func FormatVersion(value []byte) string {
	if len(value) != 3 {
		return ""
	}
	return fmt.Sprintf("%d.%d.%d", value[0], value[1], value[2])
}

func BCDToICCID(bcd []byte) string {
	var b strings.Builder
	b.Grow(len(bcd) * 2)
	for _, oct := range bcd {
		low := oct & 0x0F
		high := (oct >> 4) & 0x0F
		if low <= 9 {
			b.WriteByte('0' + low)
		}
		if high <= 9 {
			b.WriteByte('0' + high)
		}
	}
	return b.String()
}

func ICCIDToBCD(iccid string) ([]byte, error) {
	digits := strings.TrimSpace(iccid)
	if len(digits) == 0 || len(digits) > 20 {
		return nil, errors.New("invalid ICCID length")
	}
	for _, r := range digits {
		if !unicode.IsDigit(r) {
			return nil, errors.New("ICCID must contain digits only")
		}
	}
	out := make([]byte, 10)
	for i := range out {
		out[i] = 0xFF
	}
	for i := 0; i < len(digits); i += 2 {
		low := digits[i] - '0'
		high := byte(0x0F)
		if i+1 < len(digits) {
			high = digits[i+1] - '0'
		}
		out[i/2] = (high << 4) | low
	}
	return out, nil
}

func IsHexString(s string) bool {
	if len(s) == 0 || len(s)%2 != 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func CleanHexRun(input string) string {
	var best, cur strings.Builder
	flush := func() {
		s := cur.String()
		if len(s)%2 != 0 {
			s = s[:len(s)-1]
		}
		if len(s) > best.Len() {
			best.Reset()
			best.WriteString(s)
		}
		cur.Reset()
	}
	for i := 0; i < len(input); i++ {
		c := input[i]
		if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F') {
			cur.WriteByte(c)
		} else {
			flush()
		}
	}
	flush()
	return strings.ToUpper(best.String())
}

func BytesToHex(b []byte) string {
	return strings.ToUpper(hex.EncodeToString(b))
}
