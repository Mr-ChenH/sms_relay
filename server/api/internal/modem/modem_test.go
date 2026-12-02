package modem_test

import (
	"bytes"
	"context"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"sms-forwarding/server/api/internal/model"
	"sms-forwarding/server/api/internal/modem"
	"sms-forwarding/server/api/internal/serialmux"
	"sms-forwarding/server/api/internal/store"
)

// TestUSBBridgeEndToEndSendSMSWithBlankCSCA reproduces the exact real-world scenario:
// ESP32-C3 USB Dual-UART Bridge -> Slot 1 has an ML307A modem with a US roaming eSIM
// whose AT+CSCA? returns `+CSCA: "",128` (empty SMSC) and IMSI `310260123456789` (T-Mobile US),
// while Slot 2 is unpopulated. Verifies:
//  1. Only Slot 1 registers as an online device (Slot 2 produces no ghost device).
//  2. Outbound SMS (+18289199111, "保号短信") auto-resolves SMSC +12063130004 via IMSI,
//     sends AT+CMGS=<len>\r (without \n), waits for '>', sends HEX PDU + single 0x1A, and succeeds!
func TestUSBBridgeEndToEndSendSMSWithBlankCSCA(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "smshub.db")
	st, err := store.NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	mgr := modem.NewManager(st, modem.Config{SerialPorts: "none"})
	st.SetCommandCreatedHook(mgr.DispatchCommand)

	hostSide, mcuSide := net.Pipe()
	defer hostSide.Close()
	defer mcuSide.Close()

	var mu sync.Mutex
	var capturedCMGSCmd string
	var capturedPDUPayload []byte

	// Simulated ESP32-C3 Bridge + Slot 1 ML307A Modem (Slot 2 empty)
	go func() {
		var dec serialmux.Decoder
		buf := make([]byte, 1024)
		var frames []serialmux.Frame
		var slot0Buf bytes.Buffer
		waitingPDU := false

		sendSlot0 := func(text string) {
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
						Payload: []byte(`{"bridgeId":"c3-5sim0001","proto":1,"fw":"2.0.0-usb-bridge","slots":2,"uptimeMs":5000,"freeHeap":265000}`),
					})
					_, _ = mcuSide.Write(ack)

				case f.Channel == serialmux.ChannelControl && f.Type == serialmux.TypePing:
					ack, _ := serialmux.EncodeFrame(serialmux.Frame{
						Channel: serialmux.ChannelControl,
						Type:    serialmux.TypePong,
						Payload: f.Payload,
					})
					_, _ = mcuSide.Write(ack)

				case f.Channel == serialmux.ChannelControl && f.Type == serialmux.TypeSlotPower:
					ack, _ := serialmux.EncodeFrame(serialmux.Frame{
						Channel: serialmux.ChannelControl,
						Type:    serialmux.TypeSlotPowerAck,
						Payload: []byte{f.Payload[0], f.Payload[1], 0},
					})
					_, _ = mcuSide.Write(ack)

				case f.Channel == serialmux.ChannelControl && f.Type == serialmux.TypeUARTConfig:
					ack, _ := serialmux.EncodeFrame(serialmux.Frame{
						Channel: serialmux.ChannelControl,
						Type:    serialmux.TypeUARTConfigAck,
						Payload: []byte{f.Payload[0], 0},
					})
					_, _ = mcuSide.Write(ack)

				case f.Channel == serialmux.ChannelSlot0 && f.Type == serialmux.TypeUARTData:
					slot0Buf.Write(f.Payload)
					if waitingPDU {
						data := slot0Buf.Bytes()
						if idx := bytes.IndexByte(data, 0x1A); idx >= 0 {
							mu.Lock()
							capturedPDUPayload = append([]byte(nil), data[:idx+1]...)
							rest := append([]byte(nil), data[idx+1:]...)
							mu.Unlock()
							slot0Buf.Reset()
							slot0Buf.Write(rest)
							waitingPDU = false
							// Reject if leading '\n' or duplicate 0x1A crept in
							if len(capturedPDUPayload) > 0 && capturedPDUPayload[0] == '\n' {
								sendSlot0("\r\n+CMS ERROR: Invalid PDU mode parameter\r\n")
							} else {
								sendSlot0("\r\n+CMGS: 42\r\n\r\nOK\r\n")
							}
						}
						continue
					}

					for {
						data := slot0Buf.Bytes()
						cr := bytes.IndexByte(data, '\r')
						if cr < 0 {
							break
						}
						cmd := string(data[:cr])
						slot0Buf.Next(cr + 1)

						switch {
						case cmd == "AT" || cmd == "ATE0" || cmd == "AT+CMEE=2" || cmd == "AT+CMGF=0" || strings.HasPrefix(cmd, "AT+CPMS=") || strings.HasPrefix(cmd, "AT+CNMI="):
							sendSlot0("\r\nOK\r\n")
						case cmd == "ATI":
							sendSlot0("\r\nCMIOT\r\nML307A-DSLN\r\nOK\r\n")
						case cmd == "AT+MCCID":
							sendSlot0("\r\n+MCCID: 8901260000000000001F\r\nOK\r\n")
						case cmd == "AT+CIMI":
							sendSlot0("\r\n310260123456789\r\nOK\r\n")
						case cmd == "AT+COPS?":
							sendSlot0("\r\n+COPS: 0,0,\"CHINA MOBILE\",7\r\nOK\r\n")
						case cmd == "AT+CNUM":
							sendSlot0("\r\n+CNUM: \"\",\"+19447927461388\",145\r\nOK\r\n")
						case cmd == "AT+CSCA?":
							sendSlot0("\r\n+CSCA: \"\",128\r\nOK\r\n")
						case cmd == "AT+CSQ":
							sendSlot0("\r\n+CSQ: 22,99\r\nOK\r\n")
						case cmd == "AT+CEREG?":
							sendSlot0("\r\n+CEREG: 0,5\r\nOK\r\n")
						case cmd == "AT+CMGL=4":
							sendSlot0("\r\nOK\r\n")
						case strings.HasPrefix(cmd, "AT+CCHO=?"):
							sendSlot0("\r\nERROR\r\n")
						case strings.HasPrefix(cmd, "AT+CMGS="):
							mu.Lock()
							capturedCMGSCmd = cmd
							mu.Unlock()
							waitingPDU = true
							sendSlot0("\r\n> ")
						default:
							sendSlot0("\r\nOK\r\n")
						}
					}
				}
			}
		}
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Note: Slot 2 probe will time out cleanly (no modem attached on ChannelSlot1)
	if err := mgr.AttachReadWriteCloser(ctx, "COM4", hostSide); err != nil {
		t.Fatalf("AttachReadWriteCloser failed: %v", err)
	}

	devices := st.Devices()
	if len(devices) != 1 {
		t.Fatalf("expected exactly 1 populated slot device, got %d: %+v", len(devices), devices)
	}
	dev := devices[0]
	if dev.DeviceID != "c3-5sim0001-slot1" || dev.Status != "online" {
		t.Fatalf("unexpected device: %+v", dev)
	}
	if dev.ICCID != "8901260000000000001" {
		t.Fatalf("expected BCD filler F stripped from ICCID, got %q", dev.ICCID)
	}
	if dev.PhoneNumber != "+447927461388" {
		t.Fatalf("expected giffgaff +19447 prefix normalized to +447927461388, got %q", dev.PhoneNumber)
	}

	// Trigger the exact failing SMS task from the user's bug report
	res, err := st.CreateSendSMSTask(model.SendSMSRequest{
		DeviceID: dev.ID,
		Phone:    "+18289199111",
		Body:     "保号短信",
	})
	if err != nil {
		t.Fatalf("CreateSendSMSTask failed: %v", err)
	}

	// Poll until command completes
	deadline := time.Now().Add(5 * time.Second)
	var finalCmd model.DeviceCommand
	for time.Now().Before(deadline) {
		for _, c := range st.Commands() {
			if c.ID == res.CommandID && (c.Status == "succeeded" || c.Status == "failed") {
				finalCmd = c
				break
			}
		}
		if finalCmd.ID != "" {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}

	if finalCmd.Status != "succeeded" {
		t.Fatalf("expected send_sms succeeded, got status=%q result=%q", finalCmd.Status, finalCmd.Result)
	}
	if !strings.Contains(finalCmd.Result, "+12063130004") {
		t.Fatalf("expected T-Mobile SMSC auto-resolved in result, got %q", finalCmd.Result)
	}

	mu.Lock()
	pduSent := string(capturedPDUPayload)
	cmgs := capturedCMGSCmd
	mu.Unlock()

	if cmgs == "" || !strings.HasPrefix(pduSent, "07912160130300F4") {
		t.Fatalf("PDU did not start with encoded T-Mobile SMSC: cmgs=%q pdu=%q", cmgs, pduSent)
	}
	if strings.Count(pduSent, "\x1a") != 1 {
		t.Fatalf("expected exactly 1 Ctrl+Z (0x1A), got %d", strings.Count(pduSent, "\x1a"))
	}
}

func TestHardResetFailsImmediatelyWhenModemRailUnpowered(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "smshub_rail.db")
	st, err := store.NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	mgr := modem.NewManager(st, modem.Config{SerialPorts: "none"})
	st.SetCommandCreatedHook(mgr.DispatchCommand)

	hostSide, mcuSide := net.Pipe()
	defer hostSide.Close()
	defer mcuSide.Close()

	var mu sync.Mutex
	railPresent := true
	powerOffCountSlot0 := 0

	go func() {
		var dec serialmux.Decoder
		buf := make([]byte, 1024)
		var frames []serialmux.Frame
		var slot0Buf bytes.Buffer

		sendSlot0 := func(text string) {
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
						Payload: []byte(`{"bridgeId":"c3-rail01","proto":1,"fw":"2.2.1-usb-bridge","slots":2,"uptimeMs":1000,"freeHeap":260000}`),
					})
					_, _ = mcuSide.Write(ack)
				case f.Channel == serialmux.ChannelControl && f.Type == serialmux.TypePing:
					ack, _ := serialmux.EncodeFrame(serialmux.Frame{Channel: serialmux.ChannelControl, Type: serialmux.TypePong, Payload: f.Payload})
					_, _ = mcuSide.Write(ack)
				case f.Channel == serialmux.ChannelControl && f.Type == serialmux.TypeUARTConfig:
					ack, _ := serialmux.EncodeFrame(serialmux.Frame{Channel: serialmux.ChannelControl, Type: serialmux.TypeUARTConfigAck, Payload: []byte{f.Payload[0], 0}})
					_, _ = mcuSide.Write(ack)
				case f.Channel == serialmux.ChannelControl && f.Type == serialmux.TypeSlotPower:
					ch := f.Payload[0]
					act := f.Payload[1]
					status := serialmux.PowerStatusOK
					mu.Lock()
					if act == serialmux.PowerOff && ch == serialmux.ChannelSlot0 {
						powerOffCountSlot0++
					}
					if (act == serialmux.PowerReset || act == serialmux.PowerOn) && !railPresent {
						status = serialmux.PowerStatusNoRail
					}
					mu.Unlock()
					ack, _ := serialmux.EncodeFrame(serialmux.Frame{
						Channel: serialmux.ChannelControl,
						Type:    serialmux.TypeSlotPowerAck,
						Payload: []byte{ch, act, status},
					})
					_, _ = mcuSide.Write(ack)
				case f.Channel == serialmux.ChannelSlot0 && f.Type == serialmux.TypeUARTData:
					mu.Lock()
					online := railPresent
					mu.Unlock()
					if !online {
						continue
					}
					slot0Buf.Write(f.Payload)
					for {
						data := slot0Buf.Bytes()
						cr := bytes.IndexByte(data, '\r')
						if cr < 0 {
							break
						}
						cmd := string(data[:cr])
						slot0Buf.Next(cr + 1)
						if cmd == "ATI" {
							sendSlot0("\r\nML307R-DC\r\nOK\r\n")
						} else if strings.HasPrefix(cmd, "AT+CCHO=?") {
							sendSlot0("\r\nERROR\r\n")
						} else {
							sendSlot0("\r\nOK\r\n")
						}
					}
				}
			}
		}
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := mgr.AttachReadWriteCloser(ctx, "COM9", hostSide); err != nil {
		t.Fatalf("AttachReadWriteCloser failed: %v", err)
	}

	dev := st.Devices()[0]
	// Disconnect J1 external 5V rail, then issue modem_hardreset
	mu.Lock()
	railPresent = false
	mu.Unlock()

	start := time.Now()
	cmd, err := st.CreateDeviceCommand(model.CreateDeviceCommandRequest{
		DeviceID: dev.ID,
		Type:     "modem_hardreset",
	})
	if err != nil {
		t.Fatalf("CreateDeviceCommand failed: %v", err)
	}

	var finalCmd model.DeviceCommand
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		for _, c := range st.Commands() {
			if c.ID == cmd.ID && (c.Status == "succeeded" || c.Status == "failed") {
				finalCmd = c
				break
			}
		}
		if finalCmd.ID != "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	if finalCmd.Status != "failed" || !strings.Contains(finalCmd.Result, "J1 MODEM_5V") {
		t.Fatalf("expected modem_hardreset to fail due to unpowered J1 MODEM_5V, got status=%q result=%q", finalCmd.Status, finalCmd.Result)
	}
	if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
		t.Fatalf("expected immediate failure without 6.7s reset wait, took %v", elapsed)
	}
	mu.Lock()
	s0Offs := powerOffCountSlot0
	mu.Unlock()
	if s0Offs != 0 {
		t.Fatalf("expected Slot 0 desiredPowerOn preserved (0 PowerOff calls when rail is unpowered), got %d", s0Offs)
	}
}

// TestManualSlotPowerOffSurvivesServiceRestartAndBlocksAutoReset verifies the exact reviewer scenario:
//  1. USB & J1 remain powered; both Slot 1 and Slot 2 are online.
//  2. Slot 2 is manually turned off via modem_poweroff (and also tests bridge-only slotDesired=false).
//  3. Restart Linux SMS Hub Manager against the same bridge + SQLite DB -> Slot 1 comes online,
//     while Slot 2 receives ZERO PowerReset pulses and remains OFF (desiredPowerOn=false, EN=LOW).
//  4. Explicit modem_poweron wakes Slot 2 back up cleanly.
func TestManualSlotPowerOffSurvivesServiceRestartAndBlocksAutoReset(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "smshub_restart.db")
	st, err := store.NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Persistent simulated ESP32-C3 v2.2.2-usb-bridge state (keeps running while Linux smshub restarts!)
	var mu sync.Mutex
	desiredPowerOn := [2]bool{true, true}
	enLevelHigh := [2]bool{true, true}
	slot1ResetCount := 0

	serveBridge := func(mcuSide net.Conn) {
		var dec serialmux.Decoder
		buf := make([]byte, 1024)
		var frames []serialmux.Frame
		var slotBuf [2]bytes.Buffer

		sendSlot := func(ch uint8, text string) {
			wire, _ := serialmux.EncodeFrame(serialmux.Frame{
				Channel: ch,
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
					mu.Lock()
					d0, d1 := "false", "false"
					if desiredPowerOn[0] {
						d0 = "true"
					}
					if desiredPowerOn[1] {
						d1 = "true"
					}
					mu.Unlock()
					payload := `{"bridgeId":"c3-dual99","proto":1,"fw":"2.2.2-usb-bridge","slots":2,"railOk":true,"slotDesired":[` + d0 + `,` + d1 + `],"uptimeMs":9000,"freeHeap":260000}`
					ack, _ := serialmux.EncodeFrame(serialmux.Frame{Channel: serialmux.ChannelControl, Type: serialmux.TypeHelloAck, Payload: []byte(payload)})
					_, _ = mcuSide.Write(ack)

				case f.Channel == serialmux.ChannelControl && f.Type == serialmux.TypePing:
					ack, _ := serialmux.EncodeFrame(serialmux.Frame{Channel: serialmux.ChannelControl, Type: serialmux.TypePong, Payload: f.Payload})
					_, _ = mcuSide.Write(ack)

				case f.Channel == serialmux.ChannelControl && f.Type == serialmux.TypeUARTConfig:
					ack, _ := serialmux.EncodeFrame(serialmux.Frame{Channel: serialmux.ChannelControl, Type: serialmux.TypeUARTConfigAck, Payload: []byte{f.Payload[0], 0}})
					_, _ = mcuSide.Write(ack)

				case f.Channel == serialmux.ChannelControl && f.Type == serialmux.TypeSlotPower:
					ch := f.Payload[0]
					act := f.Payload[1]
					idx := int(ch) - 1
					status := serialmux.PowerStatusInvalid
					mu.Lock()
					if idx >= 0 && idx < 2 {
						switch act {
						case serialmux.PowerOff:
							desiredPowerOn[idx] = false
							enLevelHigh[idx] = false
							status = serialmux.PowerStatusOK
						case serialmux.PowerPark:
							enLevelHigh[idx] = false
							status = serialmux.PowerStatusOK
						case serialmux.PowerOn:
							desiredPowerOn[idx] = true
							enLevelHigh[idx] = true
							status = serialmux.PowerStatusOK
						case serialmux.PowerReset:
							if idx == 1 {
								slot1ResetCount++
							}
							if !desiredPowerOn[idx] {
								status = serialmux.PowerStatusSlotOff
							} else {
								enLevelHigh[idx] = true
								status = serialmux.PowerStatusOK
							}
						}
					}
					mu.Unlock()
					ack, _ := serialmux.EncodeFrame(serialmux.Frame{
						Channel: serialmux.ChannelControl,
						Type:    serialmux.TypeSlotPowerAck,
						Payload: []byte{ch, act, status},
					})
					_, _ = mcuSide.Write(ack)

				case (f.Channel == serialmux.ChannelSlot0 || f.Channel == serialmux.ChannelSlot1) && f.Type == serialmux.TypeUARTData:
					idx := int(f.Channel) - 1
					mu.Lock()
					powered := enLevelHigh[idx]
					mu.Unlock()
					if !powered {
						continue
					}
					slotBuf[idx].Write(f.Payload)
					for {
						data := slotBuf[idx].Bytes()
						cr := bytes.IndexByte(data, '\r')
						if cr < 0 {
							break
						}
						cmd := string(data[:cr])
						slotBuf[idx].Next(cr + 1)
						if cmd == "ATI" {
							sendSlot(f.Channel, "\r\nML307R-DC\r\nOK\r\n")
						} else if strings.HasPrefix(cmd, "AT+CCHO=?") {
							sendSlot(f.Channel, "\r\nERROR\r\n")
						} else {
							sendSlot(f.Channel, "\r\nOK\r\n")
						}
					}
				}
			}
		}
	}

	// --- Run #1 of Linux SMS Hub service ---
	mgr1 := modem.NewManager(st, modem.Config{SerialPorts: "none"})
	st.SetCommandCreatedHook(mgr1.DispatchCommand)
	ctx1, cancel1 := context.WithCancel(context.Background())
	host1, mcu1 := net.Pipe()
	go serveBridge(mcu1)

	if err := mgr1.AttachReadWriteCloser(ctx1, "COM6", host1); err != nil {
		t.Fatalf("mgr1 AttachReadWriteCloser failed: %v", err)
	}
	if len(st.Devices()) != 2 {
		t.Fatalf("expected 2 online devices initially, got %d", len(st.Devices()))
	}

	var slot2Dev model.Device
	for _, d := range st.Devices() {
		if d.DeviceID == "c3-dual99-slot2" {
			slot2Dev = d
		}
	}

	// Manually turn off Slot 2 via modem_poweroff
	offCmd, err := st.CreateDeviceCommand(model.CreateDeviceCommandRequest{
		DeviceID: slot2Dev.ID,
		Type:     "modem_poweroff",
	})
	if err != nil {
		t.Fatalf("CreateDeviceCommand modem_poweroff failed: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		var done bool
		for _, c := range st.Commands() {
			if c.ID == offCmd.ID && c.Status == "succeeded" {
				done = true
				break
			}
		}
		if done {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	mu.Lock()
	if desiredPowerOn[1] || enLevelHigh[1] {
		mu.Unlock()
		t.Fatalf("expected bridge Slot 2 desiredPowerOn=false & enLevelHigh=false after modem_poweroff")
	}
	mu.Unlock()

	// Shut down Run #1 (simulating `systemctl restart smshub` while USB & J1 stay powered!)
	cancel1()
	_ = host1.Close()
	_ = mcu1.Close()
	time.Sleep(50 * time.Millisecond)

	// --- Run #2 of Linux SMS Hub service reconnecting to the live bridge ---
	mgr2 := modem.NewManager(st, modem.Config{SerialPorts: "none"})
	st.SetCommandCreatedHook(mgr2.DispatchCommand)
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	host2, mcu2 := net.Pipe()
	defer host2.Close()
	defer mcu2.Close()
	go serveBridge(mcu2)

	if err := mgr2.AttachReadWriteCloser(ctx2, "COM6", host2); err != nil {
		t.Fatalf("mgr2 AttachReadWriteCloser failed: %v", err)
	}

	mu.Lock()
	resetsOnSlot2 := slot1ResetCount
	stillOff := !desiredPowerOn[1] && !enLevelHigh[1]
	slot1StillOn := desiredPowerOn[0] && enLevelHigh[0]
	mu.Unlock()

	if resetsOnSlot2 != 0 || !stillOff || !slot1StillOn {
		t.Fatalf("service restart woke up manually disabled Slot 2! resetsOnSlot2=%d stillOff=%v slot1On=%v", resetsOnSlot2, stillOff, slot1StillOn)
	}

	for _, d := range st.Devices() {
		if d.DeviceID == "c3-dual99-slot2" && (d.Status != "offline" || !d.AdminDisabled) {
			t.Fatalf("expected Slot 2 offline & AdminDisabled=true after service restart, got %+v", d)
		}
	}

	// --- Now explicitly turn Slot 2 back ON via modem_poweron ---
	onCmd, err := st.CreateDeviceCommand(model.CreateDeviceCommandRequest{
		DeviceID: slot2Dev.ID,
		Type:     "modem_poweron",
	})
	if err != nil {
		t.Fatalf("CreateDeviceCommand modem_poweron failed: %v", err)
	}
	deadline = time.Now().Add(5 * time.Second)
	var finalOn model.DeviceCommand
	for time.Now().Before(deadline) {
		for _, c := range st.Commands() {
			if c.ID == onCmd.ID && (c.Status == "succeeded" || c.Status == "failed") {
				finalOn = c
				break
			}
		}
		if finalOn.ID != "" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if finalOn.Status != "succeeded" {
		t.Fatalf("expected modem_poweron to succeed and re-enable Slot 2, got status=%q result=%q", finalOn.Status, finalOn.Result)
	}
	for _, d := range st.Devices() {
		if d.DeviceID == "c3-dual99-slot2" && (d.Status != "online" || d.AdminDisabled) {
			t.Fatalf("expected Slot 2 online & AdminDisabled=false after modem_poweron, got %+v", d)
		}
	}

	// --- Run #3: Fresh SQLite DB (no AdminDisabled in DB), but bridge itself has slotDesired=[true,false] ---
	mu.Lock()
	desiredPowerOn[1] = false
	enLevelHigh[1] = false
	slot1ResetCount = 0
	mu.Unlock()

	freshDB := filepath.Join(t.TempDir(), "fresh.db")
	stFresh, err := store.NewSQLiteStore(freshDB)
	if err != nil {
		t.Fatal(err)
	}
	defer stFresh.Close()

	mgr3 := modem.NewManager(stFresh, modem.Config{SerialPorts: "none"})
	ctx3, cancel3 := context.WithCancel(context.Background())
	defer cancel3()
	host3, mcu3 := net.Pipe()
	defer host3.Close()
	defer mcu3.Close()
	go serveBridge(mcu3)

	t0 := time.Now()
	if err := mgr3.AttachReadWriteCloser(ctx3, "COM6", host3); err != nil {
		t.Fatalf("mgr3 AttachReadWriteCloser failed: %v", err)
	}
	if elapsed := time.Since(t0); elapsed > 2*time.Second {
		t.Fatalf("expected bridge slotDesired=[true,false] to skip Slot 2 startup probe immediately, took %v", elapsed)
	}
	mu.Lock()
	rCount := slot1ResetCount
	stillOff3 := !desiredPowerOn[1] && !enLevelHigh[1]
	mu.Unlock()
	if rCount != 0 || !stillOff3 || len(stFresh.Devices()) != 1 {
		t.Fatalf("expected bridge slotDesired=false alone to block startup PowerReset: resets=%d stillOff=%v devs=%d", rCount, stillOff3, len(stFresh.Devices()))
	}
}

// TestPowerOnFailureWhileJ1OffPreservesAdminDisabledAcrossSQLiteReopen verifies:
//  1. Manually power off Slot 2 (AdminDisabled=true in SQLite, desiredPowerOn=false in bridge NVS).
//  2. Unplug J1 (MODEM_5V offline), then trigger modem_poweron on Slot 2 -> bridge returns PowerStatusNoRail.
//  3. Close and reopen SQLite from disk -> AdminDisabled MUST still be true (not cleared prematurely before ack!).
func TestPowerOnFailureWhileJ1OffPreservesAdminDisabledAcrossSQLiteReopen(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "smshub_nvs_j1.db")
	st, err := store.NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	railPresent := true
	nvsDesired := [2]bool{true, true}
	enHigh := [2]bool{true, true}

	serveBridge := func(mcuSide net.Conn) {
		var dec serialmux.Decoder
		buf := make([]byte, 1024)
		var frames []serialmux.Frame
		var slotBuf [2]bytes.Buffer

		sendSlot := func(ch uint8, text string) {
			wire, _ := serialmux.EncodeFrame(serialmux.Frame{Channel: ch, Type: serialmux.TypeUARTData, Payload: []byte(text)})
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
					mu.Lock()
					rStr, d0, d1 := "false", "false", "false"
					if railPresent {
						rStr = "true"
					}
					if nvsDesired[0] {
						d0 = "true"
					}
					if nvsDesired[1] {
						d1 = "true"
					}
					mu.Unlock()
					payload := `{"bridgeId":"c3-nvs01","proto":1,"fw":"2.2.3-usb-bridge","slots":2,"railOk":` + rStr + `,"slotDesired":[` + d0 + `,` + d1 + `],"uptimeMs":1200,"freeHeap":260000}`
					ack, _ := serialmux.EncodeFrame(serialmux.Frame{Channel: serialmux.ChannelControl, Type: serialmux.TypeHelloAck, Payload: []byte(payload)})
					_, _ = mcuSide.Write(ack)

				case f.Channel == serialmux.ChannelControl && f.Type == serialmux.TypePing:
					ack, _ := serialmux.EncodeFrame(serialmux.Frame{Channel: serialmux.ChannelControl, Type: serialmux.TypePong, Payload: f.Payload})
					_, _ = mcuSide.Write(ack)

				case f.Channel == serialmux.ChannelControl && f.Type == serialmux.TypeUARTConfig:
					ack, _ := serialmux.EncodeFrame(serialmux.Frame{Channel: serialmux.ChannelControl, Type: serialmux.TypeUARTConfigAck, Payload: []byte{f.Payload[0], 0}})
					_, _ = mcuSide.Write(ack)

				case f.Channel == serialmux.ChannelControl && f.Type == serialmux.TypeSlotPower:
					ch, act := f.Payload[0], f.Payload[1]
					idx := int(ch) - 1
					status := serialmux.PowerStatusInvalid
					mu.Lock()
					if idx >= 0 && idx < 2 {
						switch act {
						case serialmux.PowerOff:
							nvsDesired[idx] = false
							enHigh[idx] = false
							status = serialmux.PowerStatusOK
						case serialmux.PowerOn:
							if !railPresent {
								enHigh[idx] = false
								status = serialmux.PowerStatusNoRail
							} else {
								nvsDesired[idx] = true
								enHigh[idx] = true
								status = serialmux.PowerStatusOK
							}
						case serialmux.PowerReset:
							if !railPresent {
								status = serialmux.PowerStatusNoRail
							} else if !nvsDesired[idx] {
								status = serialmux.PowerStatusSlotOff
							} else {
								enHigh[idx] = true
								status = serialmux.PowerStatusOK
							}
						}
					}
					mu.Unlock()
					ack, _ := serialmux.EncodeFrame(serialmux.Frame{Channel: serialmux.ChannelControl, Type: serialmux.TypeSlotPowerAck, Payload: []byte{ch, act, status}})
					_, _ = mcuSide.Write(ack)

				case (f.Channel == serialmux.ChannelSlot0 || f.Channel == serialmux.ChannelSlot1) && f.Type == serialmux.TypeUARTData:
					idx := int(f.Channel) - 1
					mu.Lock()
					on := railPresent && enHigh[idx]
					mu.Unlock()
					if !on {
						continue
					}
					slotBuf[idx].Write(f.Payload)
					for {
						data := slotBuf[idx].Bytes()
						cr := bytes.IndexByte(data, '\r')
						if cr < 0 {
							break
						}
						cmd := string(data[:cr])
						slotBuf[idx].Next(cr + 1)
						if cmd == "ATI" {
							sendSlot(f.Channel, "\r\nML307R-DC\r\nOK\r\n")
						} else if strings.HasPrefix(cmd, "AT+CCHO=?") {
							sendSlot(f.Channel, "\r\nERROR\r\n")
						} else {
							sendSlot(f.Channel, "\r\nOK\r\n")
						}
					}
				}
			}
		}
	}

	mgr := modem.NewManager(st, modem.Config{SerialPorts: "none"})
	st.SetCommandCreatedHook(mgr.DispatchCommand)
	ctx, cancel := context.WithCancel(context.Background())
	hostSide, mcuSide := net.Pipe()
	go serveBridge(mcuSide)

	if err := mgr.AttachReadWriteCloser(ctx, "COM11", hostSide); err != nil {
		t.Fatalf("AttachReadWriteCloser failed: %v", err)
	}

	var slot2 model.Device
	for _, d := range st.Devices() {
		if d.DeviceID == "c3-nvs01-slot2" {
			slot2 = d
		}
	}

	// 1. Manually power off Slot 2
	offCmd, err := st.CreateDeviceCommand(model.CreateDeviceCommandRequest{DeviceID: slot2.ID, Type: "modem_poweroff"})
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		done := false
		for _, c := range st.Commands() {
			if c.ID == offCmd.ID && c.Status == "succeeded" {
				done = true
			}
		}
		if done {
			break
		}
	}

	// 2. Unplug J1 (railPresent=false), then click "槽位上电开机" (modem_poweron) -> must fail with NO_RAIL!
	mu.Lock()
	railPresent = false
	enHigh[0] = false
	enHigh[1] = false
	mu.Unlock()

	onCmd, err := st.CreateDeviceCommand(model.CreateDeviceCommandRequest{DeviceID: slot2.ID, Type: "modem_poweron"})
	if err != nil {
		t.Fatal(err)
	}
	var finalOn model.DeviceCommand
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		for _, c := range st.Commands() {
			if c.ID == onCmd.ID && (c.Status == "succeeded" || c.Status == "failed") {
				finalOn = c
			}
		}
		if finalOn.ID != "" {
			break
		}
	}
	if finalOn.Status != "failed" || !strings.Contains(finalOn.Result, "J1 MODEM_5V") {
		t.Fatalf("expected modem_poweron to fail when J1 is unpowered, got status=%q result=%q", finalOn.Status, finalOn.Result)
	}

	// 3. Close everything and reopen SQLite from disk -> AdminDisabled MUST still be true!
	cancel()
	_ = hostSide.Close()
	_ = mcuSide.Close()
	if err := st.Close(); err != nil {
		t.Fatalf("st.Close failed: %v", err)
	}

	stReopened, err := store.NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatalf("reopen SQLite failed: %v", err)
	}
	defer stReopened.Close()

	if !stReopened.IsTerminalAdminDisabled("c3-nvs01-slot2") {
		t.Fatalf("AdminDisabled was prematurely cleared in SQLite despite failed PowerOn while J1 was off!")
	}
	for _, d := range stReopened.Devices() {
		if d.DeviceID == "c3-nvs01-slot2" && (!d.AdminDisabled || d.Status != "offline") {
			t.Fatalf("expected reopened Slot 2 device to have AdminDisabled=true & Status=offline, got %+v", d)
		}
	}
}

// TestPowerOffNVSCommitFailureStopsSlotAndReportsSaveFailure verifies:
//  1. When nvs_commit() fails during modem_poweroff, EN/TX are immediately driven LOW and SlotSession stops,
//     while the command status is "failed" with explicit message "已关机 ... 但跨重启保存失败".
//  2. Retrying modem_poweroff once NVS recovers re-commits to NVS and succeeds.
func TestPowerOffNVSCommitFailureStopsSlotAndReportsSaveFailure(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "smshub_nvs_commit_fail.db")
	st, err := store.NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	var mu sync.Mutex
	nvsCommitFail := true
	ramDesired := [2]bool{true, true}
	flashSaved := [2]bool{true, true}
	enHigh := [2]bool{true, true}

	hostSide, mcuSide := net.Pipe()
	defer hostSide.Close()
	defer mcuSide.Close()

	go func() {
		var dec serialmux.Decoder
		buf := make([]byte, 1024)
		var frames []serialmux.Frame
		var slotBuf [2]bytes.Buffer

		sendSlot := func(ch uint8, text string) {
			wire, _ := serialmux.EncodeFrame(serialmux.Frame{Channel: ch, Type: serialmux.TypeUARTData, Payload: []byte(text)})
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
					mu.Lock()
					d0, d1 := "false", "false"
					if ramDesired[0] {
						d0 = "true"
					}
					if ramDesired[1] {
						d1 = "true"
					}
					mu.Unlock()
					payload := `{"bridgeId":"c3-nvs02","proto":1,"fw":"2.2.4-usb-bridge","slots":2,"railOk":true,"slotDesired":[` + d0 + `,` + d1 + `],"uptimeMs":1000,"freeHeap":260000}`
					ack, _ := serialmux.EncodeFrame(serialmux.Frame{Channel: serialmux.ChannelControl, Type: serialmux.TypeHelloAck, Payload: []byte(payload)})
					_, _ = mcuSide.Write(ack)

				case f.Channel == serialmux.ChannelControl && f.Type == serialmux.TypePing:
					ack, _ := serialmux.EncodeFrame(serialmux.Frame{Channel: serialmux.ChannelControl, Type: serialmux.TypePong, Payload: f.Payload})
					_, _ = mcuSide.Write(ack)

				case f.Channel == serialmux.ChannelControl && f.Type == serialmux.TypeUARTConfig:
					ack, _ := serialmux.EncodeFrame(serialmux.Frame{Channel: serialmux.ChannelControl, Type: serialmux.TypeUARTConfigAck, Payload: []byte{f.Payload[0], 0}})
					_, _ = mcuSide.Write(ack)

				case f.Channel == serialmux.ChannelControl && f.Type == serialmux.TypeSlotPower:
					ch, act := f.Payload[0], f.Payload[1]
					idx := int(ch) - 1
					status := serialmux.PowerStatusInvalid
					mu.Lock()
					if idx >= 0 && idx < 2 && act == serialmux.PowerOff {
						// Mirror v2.2.4-usb-bridge: immediately drive EN/TX LOW, then check NVS commit!
						ramDesired[idx] = false
						enHigh[idx] = false
						if flashSaved == ramDesired {
							status = serialmux.PowerStatusOK
						} else if nvsCommitFail {
							status = serialmux.PowerStatusNVSFail
						} else {
							flashSaved = ramDesired
							status = serialmux.PowerStatusOK
						}
					}
					mu.Unlock()
					ack, _ := serialmux.EncodeFrame(serialmux.Frame{Channel: serialmux.ChannelControl, Type: serialmux.TypeSlotPowerAck, Payload: []byte{ch, act, status}})
					_, _ = mcuSide.Write(ack)

				case (f.Channel == serialmux.ChannelSlot0 || f.Channel == serialmux.ChannelSlot1) && f.Type == serialmux.TypeUARTData:
					idx := int(f.Channel) - 1
					mu.Lock()
					on := enHigh[idx]
					mu.Unlock()
					if !on {
						continue
					}
					slotBuf[idx].Write(f.Payload)
					for {
						data := slotBuf[idx].Bytes()
						cr := bytes.IndexByte(data, '\r')
						if cr < 0 {
							break
						}
						cmd := string(data[:cr])
						slotBuf[idx].Next(cr + 1)
						if cmd == "ATI" {
							sendSlot(f.Channel, "\r\nML307R-DC\r\nOK\r\n")
						} else if strings.HasPrefix(cmd, "AT+CCHO=?") {
							sendSlot(f.Channel, "\r\nERROR\r\n")
						} else {
							sendSlot(f.Channel, "\r\nOK\r\n")
						}
					}
				}
			}
		}
	}()

	mgr := modem.NewManager(st, modem.Config{SerialPorts: "none"})
	st.SetCommandCreatedHook(mgr.DispatchCommand)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := mgr.AttachReadWriteCloser(ctx, "COM12", hostSide); err != nil {
		t.Fatalf("AttachReadWriteCloser failed: %v", err)
	}

	var slot2 model.Device
	for _, d := range st.Devices() {
		if d.DeviceID == "c3-nvs02-slot2" {
			slot2 = d
		}
	}

	// 1. Trigger modem_poweroff while nvs_commit() fails
	cmd1, err := st.CreateDeviceCommand(model.CreateDeviceCommandRequest{DeviceID: slot2.ID, Type: "modem_poweroff"})
	if err != nil {
		t.Fatal(err)
	}
	var res1 model.DeviceCommand
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		for _, c := range st.Commands() {
			if c.ID == cmd1.ID && (c.Status == "succeeded" || c.Status == "failed") {
				res1 = c
			}
		}
		if res1.ID != "" {
			break
		}
	}

	mu.Lock()
	physicallyOff := !enHigh[1]
	flashStillOld := flashSaved[1]
	mu.Unlock()
	if !physicallyOff || !flashStillOld {
		t.Fatalf("expected physical EN2=LOW while flash remained old on commit fail: off=%v flashOld=%v", physicallyOff, flashStillOld)
	}
	if res1.Status != "failed" || !strings.Contains(res1.Result, "已关机") || !strings.Contains(res1.Result, "跨重启保存失败") {
		t.Fatalf("expected explicit partial-failure message, got status=%q result=%q", res1.Status, res1.Result)
	}
	for _, d := range st.Devices() {
		if d.DeviceID == "c3-nvs02-slot2" && d.Status != "offline" {
			t.Fatalf("expected Slot 2 session stopped and offline immediately, got %+v", d)
		}
	}

	// 2. NVS recovers -> retry modem_poweroff on the now-offline slot -> must re-commit to flash and succeed!
	mu.Lock()
	nvsCommitFail = false
	mu.Unlock()

	cmd2, err := st.CreateDeviceCommand(model.CreateDeviceCommandRequest{DeviceID: slot2.ID, Type: "modem_poweroff"})
	if err != nil {
		t.Fatal(err)
	}
	var res2 model.DeviceCommand
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		for _, c := range st.Commands() {
			if c.ID == cmd2.ID && (c.Status == "succeeded" || c.Status == "failed") {
				res2 = c
			}
		}
		if res2.ID != "" {
			break
		}
	}
	mu.Lock()
	flashNowUpdated := !flashSaved[1]
	mu.Unlock()
	if res2.Status != "succeeded" || !flashNowUpdated {
		t.Fatalf("expected retry modem_poweroff to commit to NVS and succeed: status=%q result=%q flashUpdated=%v", res2.Status, res2.Result, flashNowUpdated)
	}
}
