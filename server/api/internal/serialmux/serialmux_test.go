package serialmux

import (
	"bytes"
	"context"
	"net"
	"testing"
	"time"
)

func TestFrameEncodeDecodeWithNoiseAndEmbeddedMagicResync(t *testing.T) {
	f1, err := EncodeFrame(Frame{Channel: ChannelSlot0, Type: TypeUARTData, Payload: []byte("AT+CSCA?\r")})
	if err != nil {
		t.Fatal(err)
	}
	f2, err := EncodeFrame(Frame{Channel: ChannelSlot1, Type: TypeUARTData, Payload: []byte("\r\n> ")})
	if err != nil {
		t.Fatal(err)
	}
	f3, err := EncodeFrame(Frame{Channel: ChannelControl, Type: TypeHelloAck, Payload: []byte(`{"bridgeId":"c3-test","proto":1}`)})
	if err != nil {
		t.Fatal(err)
	}

	var stream bytes.Buffer
	// Case 1: False Magic0/Magic1 followed by invalid header whose last 2 bytes are the REAL f1 Magic0/Magic1!
	stream.Write([]byte{0x00, 0xFF, Magic0, Magic1, 0xFF, 0xFF})
	stream.Write(f1)
	// Case 2: False Magic0/Magic1 with valid-looking header (Slot0, UARTData, len=10),
	// immediately followed by f2 (so f2 sits inside the bogus payload window and must be recovered on CRC fail!)
	stream.Write([]byte{Magic0, Magic1, ChannelSlot0, TypeUARTData, 0x0A, 0x00, 0x11, 0x22})
	stream.Write(f2)
	// Case 3: Plain ASCII boot noise before f3
	stream.Write([]byte("boot noise"))
	stream.Write(f3)

	var dec Decoder
	var got []Frame
	for _, b := range stream.Bytes() {
		got = dec.Feed([]byte{b}, got)
	}
	if len(got) != 3 {
		t.Fatalf("expected 3 decoded frames with lossless sliding resync, got %d", len(got))
	}
	if got[0].Channel != ChannelSlot0 || string(got[0].Payload) != "AT+CSCA?\r" {
		t.Fatalf("unexpected frame 0: %+v", got[0])
	}
	if got[1].Channel != ChannelSlot1 || string(got[1].Payload) != "\r\n> " {
		t.Fatalf("unexpected frame 1: %+v", got[1])
	}
	if got[2].Channel != ChannelControl || got[2].Type != TypeHelloAck {
		t.Fatalf("unexpected frame 2: %+v", got[2])
	}
}

func TestBridgeHandshakeAndDualSlotData(t *testing.T) {
	hostSide, mcuSide := net.Pipe()
	defer hostSide.Close()
	defer mcuSide.Close()

	// Simulate ESP32-C3 bridge firmware
	go func() {
		var dec Decoder
		buf := make([]byte, 512)
		var frames []Frame
		for {
			n, err := mcuSide.Read(buf)
			if err != nil {
				return
			}
			frames = dec.Feed(buf[:n], frames[:0])
			for _, f := range frames {
				switch {
				case f.Channel == ChannelControl && f.Type == TypeHello:
					ack, _ := EncodeFrame(Frame{
						Channel: ChannelControl,
						Type:    TypeHelloAck,
						Payload: []byte(`{"bridgeId":"c3-aabbccddeeff","proto":1,"fw":"2.0.0-usb-bridge","slots":2,"uptimeMs":1000,"freeHeap":260000}`),
					})
					_, _ = mcuSide.Write(ack)
				case f.Channel == ChannelControl && f.Type == TypePing:
					// Emit a stale mismatched PONG first, then the real matching PONG
					stale, _ := EncodeFrame(Frame{Channel: ChannelControl, Type: TypePong, Payload: []byte{0xDE, 0xAD, 0xBE, 0xEF}})
					_, _ = mcuSide.Write(stale)
					ack, _ := EncodeFrame(Frame{Channel: ChannelControl, Type: TypePong, Payload: f.Payload})
					_, _ = mcuSide.Write(ack)
				case f.Channel == ChannelControl && f.Type == TypeSlotPower:
					ack, _ := EncodeFrame(Frame{
						Channel: ChannelControl,
						Type:    TypeSlotPowerAck,
						Payload: []byte{f.Payload[0], f.Payload[1], 0},
					})
					_, _ = mcuSide.Write(ack)
				case f.Channel == ChannelSlot0 && f.Type == TypeUARTData:
					reply, _ := EncodeFrame(Frame{Channel: ChannelSlot0, Type: TypeUARTData, Payload: []byte("SLOT0:" + string(f.Payload))})
					_, _ = mcuSide.Write(reply)
				case f.Channel == ChannelSlot1 && f.Type == TypeUARTData:
					reply, _ := EncodeFrame(Frame{Channel: ChannelSlot1, Type: TypeUARTData, Payload: []byte("SLOT1:" + string(f.Payload))})
					_, _ = mcuSide.Write(reply)
				}
			}
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	bridge, err := ConnectBridge(ctx, "COM99", hostSide)
	if err != nil {
		t.Fatalf("ConnectBridge failed: %v", err)
	}
	defer bridge.Close()

	if bridge.Info().BridgeID != "c3-aabbccddeeff" {
		t.Fatalf("unexpected bridge info: %+v", bridge.Info())
	}

	if err := bridge.Slot(ChannelSlot0).PowerReset(ctx, 500); err != nil {
		t.Fatalf("PowerReset failed: %v", err)
	}

	_, _ = bridge.Slot(ChannelSlot0).Write([]byte("AT\r"))
	_, _ = bridge.Slot(ChannelSlot1).Write([]byte("ATI\r"))

	got0 := <-bridge.Slot(ChannelSlot0).RxChan()
	got1 := <-bridge.Slot(ChannelSlot1).RxChan()
	if string(got0) != "SLOT0:AT\r" || string(got1) != "SLOT1:ATI\r" {
		t.Fatalf("unexpected slot replies: %q / %q", string(got0), string(got1))
	}
}
