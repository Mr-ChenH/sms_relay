package serialmux

import (
	"encoding/binary"
	"errors"
	"fmt"
)

const (
	Magic0     byte   = 0xA5
	Magic1     byte   = 0x5A
	ProtoVer   uint8  = 1
	MaxPayload uint16 = 1024
	UARTChunk  int    = 256
	maxFrame          = 6 + int(MaxPayload) + 2

	ChannelControl uint8 = 0x00
	ChannelSlot0   uint8 = 0x01
	ChannelSlot1   uint8 = 0x02

	TypeHello         uint8 = 0x01
	TypeHelloAck      uint8 = 0x81
	TypePing          uint8 = 0x02
	TypePong          uint8 = 0x82
	TypeSlotPower     uint8 = 0x03
	TypeSlotPowerAck  uint8 = 0x83
	TypeUARTConfig    uint8 = 0x04
	TypeUARTConfigAck uint8 = 0x84
	TypeUARTData      uint8 = 0x10
	TypeError         uint8 = 0xFF

	PowerOff   uint8 = 0
	PowerOn    uint8 = 1
	PowerReset uint8 = 2
	PowerPark  uint8 = 3

	PowerStatusOK      uint8 = 0
	PowerStatusInvalid uint8 = 1
	PowerStatusNoRail  uint8 = 2
	PowerStatusSlotOff uint8 = 3
	PowerStatusNVSFail uint8 = 4
)

// Frame is a single multiplexed frame exchanged over USB CDC.
type Frame struct {
	Channel uint8
	Type    uint8
	Payload []byte
}

// BridgeInfo is returned in TypeHelloAck payload JSON (or synthesized for direct USB modems).
type BridgeInfo struct {
	BridgeID            string `json:"bridgeId"`
	Proto               int    `json:"proto"`
	Firmware            string `json:"fw"`
	Slots               int    `json:"slots"`
	IdentitySource      string `json:"identitySource,omitempty"`      // "bridge" | "imei" | "usb_serial" | "provisional"
	IdentityProvisional bool   `json:"identityProvisional,omitempty"` // true when direct modem has neither IMEI nor reliable USB serial yet
	RailOK              *bool  `json:"railOk,omitempty"`
	SlotDesired         []bool `json:"slotDesired,omitempty"`
	UptimeMs            uint64 `json:"uptimeMs"`
	FreeHeap            uint64 `json:"freeHeap"`
}

// CRC16 computes CRC-16/CCITT-FALSE (poly=0x1021, init=0xFFFF).
func CRC16(crc uint16, data []byte) uint16 {
	for _, b := range data {
		crc ^= uint16(b) << 8
		for bit := 0; bit < 8; bit++ {
			if (crc & 0x8000) != 0 {
				crc = (crc << 1) ^ 0x1021
			} else {
				crc <<= 1
			}
		}
	}
	return crc
}

func isValidFrameHeader(channel, typ uint8, length uint16) bool {
	if length > MaxPayload {
		return false
	}
	switch channel {
	case ChannelControl:
		switch typ {
		case TypeHello, TypeHelloAck,
			TypePing, TypePong,
			TypeSlotPower, TypeSlotPowerAck,
			TypeUARTConfig, TypeUARTConfigAck,
			TypeError:
			return true
		default:
			return false
		}
	case ChannelSlot0, ChannelSlot1:
		return typ == TypeUARTData && length > 0
	default:
		return false
	}
}

// EncodeFrame serializes a Frame into wire format:
// [0xA5, 0x5A, Channel, Type, LenLE(2), Payload..., CRC16LE(2)].
func EncodeFrame(f Frame) ([]byte, error) {
	if len(f.Payload) > int(MaxPayload) {
		return nil, fmt.Errorf("mux payload too large: %d > %d", len(f.Payload), MaxPayload)
	}
	out := make([]byte, 6+len(f.Payload)+2)
	out[0] = Magic0
	out[1] = Magic1
	out[2] = f.Channel
	out[3] = f.Type
	binary.LittleEndian.PutUint16(out[4:6], uint16(len(f.Payload)))
	copy(out[6:], f.Payload)
	crc := CRC16(0xFFFF, out[2:6+len(f.Payload)])
	binary.LittleEndian.PutUint16(out[6+len(f.Payload):], crc)
	return out, nil
}

// Decoder incrementally parses raw serial bytes into validated Frames,
// using a lossless sliding window so embedded 0xA5 0x5A magic sequences
// inside line noise or corrupted frames are never dropped.
type Decoder struct {
	raw [maxFrame]byte
	pos int
}

// Feed processes incoming bytes and appends any complete valid Frames to dst.
func (d *Decoder) Feed(chunk []byte, dst []Frame) []Frame {
	for _, b := range chunk {
		dst = d.feedByte(b, dst)
	}
	return dst
}

func (d *Decoder) resync(dst []Frame) []Frame {
	if d.pos <= 1 {
		d.pos = 0
		return dst
	}
	var tail [maxFrame]byte
	n := d.pos - 1
	copy(tail[:n], d.raw[1:d.pos])
	d.pos = 0
	for i := 0; i < n; i++ {
		dst = d.feedByte(tail[i], dst)
	}
	return dst
}

func (d *Decoder) feedByte(b byte, dst []Frame) []Frame {
	switch d.pos {
	case 0:
		if b == Magic0 {
			d.raw[0] = b
			d.pos = 1
		}
		return dst

	case 1:
		switch b {
		case Magic1:
			d.raw[1] = b
			d.pos = 2
		case Magic0:
			d.pos = 1
		default:
			d.pos = 0
		}
		return dst
	}

	d.raw[d.pos] = b
	d.pos++

	if d.pos == 6 {
		payloadLen := binary.LittleEndian.Uint16(d.raw[4:6])
		if !isValidFrameHeader(d.raw[2], d.raw[3], payloadLen) {
			return d.resync(dst)
		}
		return dst
	}

	if d.pos > 6 {
		payloadLen := int(binary.LittleEndian.Uint16(d.raw[4:6]))
		expectedTotal := 6 + payloadLen + 2
		if d.pos >= expectedTotal {
			expectedCRC := binary.LittleEndian.Uint16(d.raw[6+payloadLen : 8+payloadLen])
			actualCRC := CRC16(0xFFFF, d.raw[2:6+payloadLen])
			if actualCRC == expectedCRC {
				var copied []byte
				if payloadLen > 0 {
					copied = make([]byte, payloadLen)
					copy(copied, d.raw[6:6+payloadLen])
				}
				f := Frame{
					Channel: d.raw[2],
					Type:    d.raw[3],
					Payload: copied,
				}
				d.pos = 0
				return append(dst, f)
			}
			return d.resync(dst)
		}
	}

	return dst
}

var (
	ErrClosed               = errors.New("serial mux bridge closed")
	ErrModemPowerOff        = errors.New("bridge modem 5V rail (J1) is unpowered")
	ErrSlotPoweredOff       = errors.New("bridge slot is manually powered off")
	ErrPowerNVSPersist      = errors.New("bridge executed slot power change, but NVS persistence failed")
	ErrDirectNoPowerControl = errors.New("direct USB modem has no hardware EN power control pin")
)
