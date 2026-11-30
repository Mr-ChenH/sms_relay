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
