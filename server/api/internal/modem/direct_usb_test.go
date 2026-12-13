package modem_test

import (
	"bytes"
	"context"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sms-forwarding/server/api/internal/modem"
	"sms-forwarding/server/api/internal/serialmux"
	"sms-forwarding/server/api/internal/store"
)

func startFakeDirectML307(conn net.Conn, imei string) {
	go func() {
		buf := make([]byte, 512)
		var acc bytes.Buffer
		for {
			n, err := conn.Read(buf)
			if err != nil {
				return
			}
			acc.Write(buf[:n])
			for {
				idx := bytes.IndexByte(acc.Bytes(), '\r')
				if idx < 0 {
					break
				}
				raw := acc.Next(idx + 1)
				if acc.Len() > 0 && acc.Bytes()[0] == '\n' {
					acc.Next(1)
				}
				cmd := strings.TrimSpace(strings.TrimPrefix(string(raw), "\x1b"))
				switch {
				case cmd == "" || cmd == "AT" || cmd == "ATE0" || strings.HasPrefix(cmd, "AT+CMEE=") ||
					strings.HasPrefix(cmd, "AT+CLIP=") || strings.HasPrefix(cmd, "AT+CMGF=") ||
					strings.HasPrefix(cmd, "AT+CNMI=") || strings.HasPrefix(cmd, "AT+CSCS="):
					_, _ = conn.Write([]byte("\r\nOK\r\n"))
				case cmd == "ATI":
					_, _ = conn.Write([]byte("\r\nCMIOT\r\nML307R-DC\r\nRevision: ML307R-DC-1.0\r\n\r\nOK\r\n"))
				case cmd == "AT+CGSN=1" || cmd == "AT+CGSN":
					_, _ = conn.Write([]byte("\r\n+CGSN: \"" + imei + "\"\r\n\r\nOK\r\n"))
				case cmd == "AT+CCID" || cmd == "AT+ICCID":
					_, _ = conn.Write([]byte("\r\n+ICCID: 89860000000000000001\r\n\r\nOK\r\n"))
				case cmd == "AT+CIMI":
					_, _ = conn.Write([]byte("\r\n460000000000001\r\n\r\nOK\r\n"))
				case cmd == "AT+COPS?":
					_, _ = conn.Write([]byte("\r\n+COPS: 0,0,\"TEST-CARRIER\",7\r\n\r\nOK\r\n"))
				case cmd == "AT+CSQ":
					_, _ = conn.Write([]byte("\r\n+CSQ: 22,0\r\n\r\nOK\r\n"))
				case cmd == "AT+CMGL=4":
					_, _ = conn.Write([]byte("\r\nOK\r\n"))
				default:
					_, _ = conn.Write([]byte("\r\nERROR\r\n"))
				}
			}
		}
	}()
}

// TestDirectUSBML307AttachAndIMEIDeduplication verifies:
//  1. A direct USB ML307R modem registers as a single-slot bridge/device without ESP32-C3.
//  2. If the same ML307R exposes a second AT-capable composite interface returning the same IMEI,
//     Manager deduplicates it so only one active bridge/session exists.
func TestDirectUSBML307AttachAndIMEIDeduplication(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "smshub-direct.db")
	st, err := store.NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	mgr := modem.NewManager(st, modem.Config{SerialPorts: "none"})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	host1, modem1 := net.Pipe()
	defer host1.Close()
	defer modem1.Close()
	startFakeDirectML307(modem1, "860000000000789")

	if err := mgr.AttachDirectReadWriteCloser(ctx, "/dev/ttyUSB2", host1); err != nil {
		t.Fatalf("AttachDirectReadWriteCloser primary port failed: %v", err)
	}

	bridges := mgr.Bridges()
	if len(bridges) != 1 {
		t.Fatalf("expected 1 direct bridge, got %d", len(bridges))
	}
	if bridges[0].BridgeID != "usb-860000000000789" || bridges[0].Slots != 1 || bridges[0].Firmware != serialmux.DirectBridgeFirmware {
		t.Fatalf("unexpected direct bridge status: %+v", bridges[0])
	}
	if len(bridges[0].SlotStates) != 1 || !bridges[0].SlotStates[0].Active {
		t.Fatalf("expected exactly 1 active slot state, got %+v", bridges[0].SlotStates)
	}

	devs := st.Devices()
	if len(devs) != 1 || devs[0].Status != "online" || devs[0].DeviceID != "usb-860000000000789-slot1" {
		t.Fatalf("unexpected registered direct device: %+v", devs)
	}
	if !strings.Contains(devs[0].Name, "ML307R-DC") || !strings.Contains(devs[0].HardwareModel, "ML307R-DC") {
		t.Fatalf("expected modem model in name and hardwareModel, got name=%q hw=%q", devs[0].Name, devs[0].HardwareModel)
	}

	// Second composite USB interface from the same physical ML307R (same IMEI) MUST be deduplicated
	host2, modem2 := net.Pipe()
	defer host2.Close()
	defer modem2.Close()
	startFakeDirectML307(modem2, "860000000000789")

	if err := mgr.AttachDirectReadWriteCloser(ctx, "/dev/ttyUSB1", host2); err == nil {
		t.Fatalf("expected duplicate IMEI direct USB port to be rejected")
	}
	if len(mgr.Bridges()) != 1 {
		t.Fatalf("expected bridge count to stay 1 after duplicate port rejection, got %d", len(mgr.Bridges()))
	}

	// PowerSlot off must fail cleanly with friendly message (no EN pin)
	if _, err := mgr.PowerSlot(ctx, "usb-860000000000789", 1, false); err == nil {
		t.Fatalf("expected PowerSlot(off) on direct USB modem to fail")
	}

	// Closing modem side simulates unplugging USB and must mark device offline
	_ = modem1.Close()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if len(mgr.Bridges()) == 0 {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if len(mgr.Bridges()) != 0 {
		t.Fatalf("expected direct bridge cleanup after USB disconnect, got %d", len(mgr.Bridges()))
	}
}

func TestDirectUSBCLM920ModelPrefixParsing(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "smshub-clm920.db")
	st, err := store.NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	mgr := modem.NewManager(st, modem.Config{SerialPorts: "none"})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	host, mod := net.Pipe()
	defer host.Close()
	defer mod.Close()

	go func() {
		buf := make([]byte, 512)
		var acc bytes.Buffer
		for {
			n, err := mod.Read(buf)
			if err != nil {
				return
			}
			acc.Write(buf[:n])
			for {
				idx := bytes.IndexByte(acc.Bytes(), '\r')
				if idx < 0 {
					break
				}
				raw := acc.Next(idx + 1)
				if acc.Len() > 0 && acc.Bytes()[0] == '\n' {
					acc.Next(1)
				}
				cmd := strings.TrimSpace(strings.TrimPrefix(string(raw), "\x1b"))
				switch {
				case cmd == "" || cmd == "AT" || cmd == "ATE0" || strings.HasPrefix(cmd, "AT+CMEE=") ||
					strings.HasPrefix(cmd, "AT+CLIP=") || strings.HasPrefix(cmd, "AT+CMGF=") ||
					strings.HasPrefix(cmd, "AT+CNMI=") || strings.HasPrefix(cmd, "AT+CSCS="):
					_, _ = mod.Write([]byte("\r\nOK\r\n"))
				case cmd == "ATI":
					_, _ = mod.Write([]byte("\r\nManufacturer: YUGA\r\nModel: CLM920_NC3\r\nRevision: 1.0\r\n\r\nOK\r\n"))
				case cmd == "AT+CGSN=1" || cmd == "AT+CGSN":
					_, _ = mod.Write([]byte("\r\n860000000011338\r\n\r\nOK\r\n"))
				case cmd == "AT+CCID":
					_, _ = mod.Write([]byte("\r\n+CCID: 89440000000000000001\r\n\r\nOK\r\n"))
				case cmd == "AT+CPIN?":
					_, _ = mod.Write([]byte("\r\n+CPIN: READY\r\n\r\nOK\r\n"))
				case cmd == "AT+CSQ":
					_, _ = mod.Write([]byte("\r\n+CSQ: 16,0\r\n\r\nOK\r\n"))
				case cmd == "AT+CMGL=4":
					_, _ = mod.Write([]byte("\r\nOK\r\n"))
				default:
					_, _ = mod.Write([]byte("\r\nERROR\r\n"))
				}
			}
		}
	}()

	if err := mgr.AttachDirectReadWriteCloser(ctx, "/dev/ttyUSB5", host); err != nil {
		t.Fatalf("AttachDirectReadWriteCloser CLM920 failed: %v", err)
	}
	devs := st.Devices()
	if len(devs) != 1 {
		t.Fatalf("expected 1 device, got %d", len(devs))
	}
	if !strings.HasPrefix(devs[0].HardwareModel, "CLM920_NC3 ·") {
		t.Fatalf("expected clean CLM920_NC3 hardwareModel prefix, got %q", devs[0].HardwareModel)
	}
	if devs[0].Name != "CLM920_NC3-011338" {
		t.Fatalf("expected default name CLM920_NC3-011338, got %q", devs[0].Name)
	}
}
