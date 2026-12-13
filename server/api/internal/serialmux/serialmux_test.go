package serialmux

import (
	"bytes"
	"context"
	"errors"
	"net"
	"sync"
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

func TestPowerOffRetentionAcrossJ1CycleAndNoRailResetFailure(t *testing.T) {
	hostSide, mcuSide := net.Pipe()
	defer hostSide.Close()
	defer mcuSide.Close()

	// Mirror v2.2.1-usb-bridge firmware state machine (desiredPowerOn + modemRailPresent)
	var mu sync.Mutex
	modemRailPresent := true
	desiredPowerOn := [2]bool{true, true}
	enLevelHigh := [2]bool{true, true}

	setRail := func(present bool) {
		mu.Lock()
		defer mu.Unlock()
		modemRailPresent = present
		if !present {
			enLevelHigh[0] = false
			enLevelHigh[1] = false
		} else {
			for i := 0; i < 2; i++ {
				enLevelHigh[i] = desiredPowerOn[i]
			}
		}
	}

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
					mu.Lock()
					railStr := "false"
					if modemRailPresent {
						railStr = "true"
					}
					d0, d1 := "false", "false"
					if desiredPowerOn[0] {
						d0 = "true"
					}
					if desiredPowerOn[1] {
						d1 = "true"
					}
					mu.Unlock()
					ack, _ := EncodeFrame(Frame{
						Channel: ChannelControl,
						Type:    TypeHelloAck,
						Payload: []byte(`{"bridgeId":"c3-v222","proto":1,"fw":"2.2.2-usb-bridge","slots":2,"railOk":` + railStr + `,"slotDesired":[` + d0 + `,` + d1 + `],"uptimeMs":2000,"freeHeap":260000}`),
					})
					_, _ = mcuSide.Write(ack)

				case f.Channel == ChannelControl && f.Type == TypeSlotPower:
					slotIdx := int(f.Payload[0]) - 1
					action := f.Payload[1]
					status := PowerStatusInvalid
					mu.Lock()
					if slotIdx >= 0 && slotIdx < 2 {
						switch action {
						case PowerOff:
							desiredPowerOn[slotIdx] = false
							enLevelHigh[slotIdx] = false
							status = PowerStatusOK
						case PowerPark:
							enLevelHigh[slotIdx] = false
							status = PowerStatusOK
						case PowerOn:
							if !modemRailPresent {
								enLevelHigh[slotIdx] = false
								status = PowerStatusNoRail
							} else {
								desiredPowerOn[slotIdx] = true
								enLevelHigh[slotIdx] = true
								status = PowerStatusOK
							}
						case PowerReset:
							if !modemRailPresent {
								enLevelHigh[slotIdx] = false
								status = PowerStatusNoRail
							} else if !desiredPowerOn[slotIdx] {
								enLevelHigh[slotIdx] = false
								status = PowerStatusSlotOff
							} else {
								enLevelHigh[slotIdx] = true
								status = PowerStatusOK
							}
						}
					}
					mu.Unlock()
					ack, _ := EncodeFrame(Frame{
						Channel: ChannelControl,
						Type:    TypeSlotPowerAck,
						Payload: []byte{f.Payload[0], action, status},
					})
					_, _ = mcuSide.Write(ack)
				}
			}
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	bridge, err := ConnectBridge(ctx, "COM88", hostSide)
	if err != nil {
		t.Fatalf("ConnectBridge failed: %v", err)
	}
	defer bridge.Close()

	// 1. Send PowerOff to Slot 2 while J1 is powered
	if err := bridge.Slot(ChannelSlot1).PowerOff(ctx); err != nil {
		t.Fatalf("Slot 2 PowerOff failed: %v", err)
	}

	// 2. Unplug J1 (MODEM_5V drops) -> verify PowerReset and PowerOn both fail with ErrModemPowerOff!
	setRail(false)
	if err := bridge.Slot(ChannelSlot0).PowerReset(ctx, 1200); !errors.Is(err, ErrModemPowerOff) {
		t.Fatalf("expected ErrModemPowerOff on PowerReset while J1 off, got %v", err)
	}
	if err := bridge.Slot(ChannelSlot1).PowerOn(ctx); !errors.Is(err, ErrModemPowerOff) {
		t.Fatalf("expected ErrModemPowerOff on PowerOn while J1 off, got %v", err)
	}

	// 3. Reconnect J1 -> Slot 1 recovers (EN=HIGH), while Slot 2 preserves PowerOff intent (EN=LOW)!
	setRail(true)
	mu.Lock()
	s1On, s2On := enLevelHigh[0], enLevelHigh[1]
	mu.Unlock()
	if !s1On || s2On {
		t.Fatalf("expected Slot 1 ON and Slot 2 still OFF after J1 restore, got slot1=%v slot2=%v", s1On, s2On)
	}

	// 4. Even with J1 powered, PowerReset on manually PowerOff'd Slot 2 is rejected with ErrSlotPoweredOff!
	if err := bridge.Slot(ChannelSlot1).PowerReset(ctx, 1200); !errors.Is(err, ErrSlotPoweredOff) {
		t.Fatalf("expected ErrSlotPoweredOff on PowerReset of manually disabled Slot 2, got %v", err)
	}
	if bridge.Slot(ChannelSlot1).IsDesiredPowerOn() {
		t.Fatalf("expected Slot 2 IsDesiredPowerOn()=false")
	}

	// 5. PowerPark on Slot 1 parks pins LOW without marking Slot 1 manually disabled
	if err := bridge.Slot(ChannelSlot0).PowerPark(ctx); err != nil {
		t.Fatalf("PowerPark failed: %v", err)
	}
	if !bridge.Slot(ChannelSlot0).IsDesiredPowerOn() {
		t.Fatalf("expected PowerPark to preserve IsDesiredPowerOn()=true")
	}
}

func TestLegacyPowerParkFallbackPropagatesAckAndTransportErrors(t *testing.T) {
	hostSide, mcuSide := net.Pipe()
	defer hostSide.Close()
	defer mcuSide.Close()

	var mu sync.Mutex
	// 0: accept fallback PowerOff; 1: reject fallback PowerOff; 2: drop USB link on fallback PowerOff
	fallbackMode := 0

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
						Payload: []byte(`{"bridgeId":"c3-legacy20","proto":1,"fw":"2.0.0-usb-bridge","slots":2,"uptimeMs":500,"freeHeap":260000}`),
					})
					_, _ = mcuSide.Write(ack)
				case f.Channel == ChannelControl && f.Type == TypeSlotPower:
					ch := f.Payload[0]
					act := f.Payload[1]
					if act == PowerPark {
						// Legacy < v2.2.2 firmware rejects unknown PowerPark with PowerStatusInvalid (1)
						ack, _ := EncodeFrame(Frame{
							Channel: ChannelControl,
							Type:    TypeSlotPowerAck,
							Payload: []byte{ch, act, PowerStatusInvalid},
						})
						_, _ = mcuSide.Write(ack)
						continue
					}
					if act == PowerOff {
						mu.Lock()
						mode := fallbackMode
						mu.Unlock()
						if mode == 2 {
							_ = mcuSide.Close()
							return
						}
						st := PowerStatusOK
						if mode == 1 {
							st = PowerStatusInvalid
						}
						ack, _ := EncodeFrame(Frame{
							Channel: ChannelControl,
							Type:    TypeSlotPowerAck,
							Payload: []byte{ch, act, st},
						})
						_, _ = mcuSide.Write(ack)
					}
				}
			}
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	bridge, err := ConnectBridge(ctx, "COM77", hostSide)
	if err != nil {
		t.Fatalf("ConnectBridge failed: %v", err)
	}
	defer bridge.Close()

	// Case 1: Legacy fallback succeeds and preserves IsDesiredPowerOn()=true
	if err := bridge.Slot(ChannelSlot0).PowerPark(ctx); err != nil {
		t.Fatalf("expected legacy PowerPark fallback success, got %v", err)
	}
	if !bridge.Slot(ChannelSlot0).IsDesiredPowerOn() {
		t.Fatalf("legacy PowerPark fallback must not mark slot desiredOff")
	}

	// Case 2: Legacy fallback receives rejected PowerOff ack -> must return error
	mu.Lock()
	fallbackMode = 1
	mu.Unlock()
	if err := bridge.Slot(ChannelSlot0).PowerPark(ctx); err == nil {
		t.Fatalf("expected error when legacy fallback PowerOff ack is rejected, got nil")
	}

	// Case 3: USB disconnected during legacy fallback -> must propagate transport/closed error
	mu.Lock()
	fallbackMode = 2
	mu.Unlock()
	if err := bridge.Slot(ChannelSlot0).PowerPark(ctx); err == nil {
		t.Fatalf("expected error when USB closes during legacy fallback PowerOff, got nil")
	}
}

func TestPowerOffNVSPersistFailureUpdatesRAMStateAndReturnsExplicitError(t *testing.T) {
	hostSide, mcuSide := net.Pipe()
	defer hostSide.Close()
	defer mcuSide.Close()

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
						Payload: []byte(`{"bridgeId":"c3-nvsfail","proto":1,"fw":"2.2.4-usb-bridge","slots":2,"railOk":true,"slotDesired":[true,true],"uptimeMs":500,"freeHeap":260000}`),
					})
					_, _ = mcuSide.Write(ack)
				case f.Channel == ChannelControl && f.Type == TypeSlotPower:
					// Simulate nvs_commit() failure during PowerOff: pins pulled LOW, ack = PowerStatusNVSFail (4)
					ack, _ := EncodeFrame(Frame{
						Channel: ChannelControl,
						Type:    TypeSlotPowerAck,
						Payload: []byte{f.Payload[0], f.Payload[1], PowerStatusNVSFail},
					})
					_, _ = mcuSide.Write(ack)
				}
			}
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	bridge, err := ConnectBridge(ctx, "COM78", hostSide)
	if err != nil {
		t.Fatalf("ConnectBridge failed: %v", err)
	}
	defer bridge.Close()

	listenerCalled := false
	bridge.Slot(ChannelSlot1).SetPowerOffListener(func() {
		listenerCalled = true
	})

	err = bridge.Slot(ChannelSlot1).PowerOff(ctx)
	if !errors.Is(err, ErrPowerNVSPersist) {
		t.Fatalf("expected ErrPowerNVSPersist when NVS commit fails, got %v", err)
	}
	if bridge.Slot(ChannelSlot1).IsDesiredPowerOn() || !listenerCalled {
		t.Fatalf("expected RAM desiredOff=true and PowerOff listener invoked even when NVS commit failed")
	}
}

func TestConnectDirectModemHandshakeAndRawIO(t *testing.T) {
	hostSide, modemSide := net.Pipe()
	defer hostSide.Close()
	defer modemSide.Close()

	go func() {
		buf := make([]byte, 256)
		var acc bytes.Buffer
		for {
			n, err := modemSide.Read(buf)
			if err != nil {
				return
			}
			acc.Write(buf[:n])
			for {
				s := acc.String()
				idx := bytes.IndexByte(acc.Bytes(), '\r')
				if idx < 0 {
					break
				}
				line := s[:idx]
				acc.Next(idx + 1)
				if acc.Len() > 0 && acc.Bytes()[0] == '\n' {
					acc.Next(1)
				}
				line = string(bytes.TrimSpace([]byte(line)))
				switch line {
				case "AT":
					_, _ = modemSide.Write([]byte("\r\nOK\r\n"))
				case "ATE0":
					_, _ = modemSide.Write([]byte("\r\nOK\r\n"))
				case "AT+CGSN=1":
					_, _ = modemSide.Write([]byte("\r\n+CGSN: \"860000000000123\"\r\n\r\nOK\r\n"))
				case "AT+CSQ":
					_, _ = modemSide.Write([]byte("\r\n+CSQ: 24,0\r\n\r\nOK\r\n"))
				}
			}
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	bridge, err := ConnectDirectModem(ctx, "/dev/ttyUSB2", hostSide)
	if err != nil {
		t.Fatalf("ConnectDirectModem failed: %v", err)
	}
	defer bridge.Close()

	if !bridge.IsDirect() {
		t.Fatalf("expected direct bridge")
	}
	info := bridge.Info()
	if info.BridgeID != "usb-860000000000123" || info.Slots != 1 || info.Firmware != DirectBridgeFirmware {
		t.Fatalf("unexpected direct bridge info: %+v", info)
	}
	if bridge.Slot(ChannelSlot1) != nil {
		t.Fatalf("expected no Slot1 on single-slot direct modem")
	}

	if err := bridge.Slot(ChannelSlot0).PowerOff(ctx); !errors.Is(err, ErrDirectNoPowerControl) {
		t.Fatalf("expected ErrDirectNoPowerControl from PowerOff, got %v", err)
	}

	if _, err := bridge.Slot(ChannelSlot0).Write([]byte("AT+CSQ\r\n")); err != nil {
		t.Fatalf("raw Write failed: %v", err)
	}
	select {
	case chunk := <-bridge.Slot(ChannelSlot0).RxChan():
		if !bytes.Contains(chunk, []byte("+CSQ: 24,0")) {
			t.Fatalf("unexpected direct RX chunk: %q", string(chunk))
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for direct AT+CSQ response")
	}
}

func TestClassifyUSBVendorAndInterfaceDesc(t *testing.T) {
	if classifyUSBVendorID("303a") != PortKindEspressif {
		t.Fatalf("expected 303a -> Espressif")
	}
	for _, vid := range []string{"2ecc", "2ECC", "2dee", "19d1", "05c6", "05C6", "257a"} {
		if classifyUSBVendorID(vid) != PortKindModemUSB {
			t.Fatalf("expected %s -> ModemUSB", vid)
		}
	}
	for _, desc := range []string{
		"ASR Mobile Diagnostics Port (COM4)",
		"Qualcomm HS-USB Diagnostics 9025 (COM7)",
		"Qualcomm HS-USB QDLoader 9008 (COM8)",
		"Qualcomm HS-USB NMEA 9025 (COM9)",
	} {
		if !isNonATInterfaceDesc(desc) {
			t.Fatalf("expected non-AT interface %q to be filtered", desc)
		}
	}
	for _, desc := range []string{
		"ASR Mobile AT Command Port (COM5)",
		"Mobile AT Interface",
		"Qualcomm HS-USB AT Port 9025 (COM10)",
		"Qualcomm HS-USB Modem 9025",
	} {
		if isNonATInterfaceDesc(desc) {
			t.Fatalf("expected AT/modem interface %q NOT to be filtered", desc)
		}
	}
	// Qualcomm 05c6:9025 (CLM920): 00=Diag, 01=NMEA, 04=QMI must be blocked; 02=AT, 03=Modem allowed
	for _, mi := range []string{"00", "01", "04"} {
		if !isNonATUSBInterface("05c6", "9025", mi) {
			t.Fatalf("expected 05c6:9025 interface %s to be blocked", mi)
		}
	}
	for _, mi := range []string{"02", "03"} {
		if isNonATUSBInterface("05c6", "9025", mi) {
			t.Fatalf("expected 05c6:9025 interface %s to be allowed", mi)
		}
	}
	// CMIOT 2ecc:3012 (ML307): 00/01=RNDIS, 04=Diag must be blocked; 02/03=AT allowed
	if !isNonATUSBInterface("2ecc", "3012", "04") || isNonATUSBInterface("2ecc", "3012", "02") {
		t.Fatalf("unexpected 2ecc:3012 interface filter behavior")
	}
	// Placeholder factory USB serials must be rejected; unique hardware serials accepted
	for _, bad := range []string{"", "1234", "0123456789ABCDEF", "200806006809080000", "00000000", "arom0123456789"} {
		if isReliableUSBSerial(bad) {
			t.Fatalf("expected placeholder USB serial %q to be rejected", bad)
		}
	}
	if !isReliableUSBSerial("B81F3F02F690") {
		t.Fatalf("expected unique USB serial to be accepted")
	}
}
