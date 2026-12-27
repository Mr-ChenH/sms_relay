package modem_test

import (
	"bytes"
	"context"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sms-forwarding/server/api/internal/model"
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

func waitCommandFinished(t *testing.T, st *store.Store, cmdID string, timeout time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		for _, c := range st.Commands() {
			if c.ID == cmdID && (c.Status == "succeeded" || c.Status == "failed" || c.Status == "submitted_unconfirmed") {
				return c.Status + "|" + c.Result
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for command %s to finish", cmdID)
	return ""
}

// TestDirectUSBMissingIMEIDoesNotReuseHistoricalDeviceIdentity reproduces P1 #1:
// Two distinct modems plugged into the same OS port (COM93) when IMEI fails MUST NOT
// share a port-name-based DeviceID or inherit each other's persistent device record.
func TestDirectUSBMissingIMEIDoesNotReuseHistoricalDeviceIdentity(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "smshub-p1-id.db")
	st, err := store.NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	mgr := modem.NewManager(st, modem.Config{SerialPorts: "none"})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	runNoIMEI := func(modelLine string) (net.Conn, net.Conn) {
		h, m := net.Pipe()
		go func() {
			buf := make([]byte, 512)
			var acc bytes.Buffer
			for {
				n, err := m.Read(buf)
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
						strings.HasPrefix(cmd, "AT+CPMS=") || strings.HasPrefix(cmd, "AT+CNMI="):
						_, _ = m.Write([]byte("\r\nOK\r\n"))
					case cmd == "ATI":
						_, _ = m.Write([]byte("\r\nVendor\r\n" + modelLine + "\r\n\r\nOK\r\n"))
					default:
						_, _ = m.Write([]byte("\r\nERROR\r\n"))
					}
				}
			}
		}()
		return h, m
	}

	h1, m1 := runNoIMEI("ML307R-DC")
	if err := mgr.AttachDirectReadWriteCloser(ctx, "COM93", h1); err != nil {
		t.Fatalf("attach first no-IMEI modem failed: %v", err)
	}
	b1 := mgr.Bridges()
	if len(b1) != 1 || !b1[0].IdentityProvisional {
		t.Fatalf("expected provisional bridge visible in Bridges(), got %+v", b1)
	}
	if len(st.Devices()) != 0 {
		t.Fatalf("provisional no-IMEI modem must NOT create/reuse persistent device record, got %+v", st.Devices())
	}
	id1 := b1[0].BridgeID
	_ = m1.Close()
	_ = h1.Close()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && len(mgr.Bridges()) > 0 {
		time.Sleep(20 * time.Millisecond)
	}

	h2, m2 := runNoIMEI("CLM920_NC3")
	defer h2.Close()
	defer m2.Close()
	if err := mgr.AttachDirectReadWriteCloser(ctx, "COM93", h2); err != nil {
		t.Fatalf("attach second no-IMEI modem failed: %v", err)
	}
	b2 := mgr.Bridges()
	if len(b2) != 1 || !b2[0].IdentityProvisional {
		t.Fatalf("expected second provisional bridge, got %+v", b2)
	}
	if b2[0].BridgeID == id1 {
		t.Fatalf("two distinct no-IMEI modems on COM93 collided on bridgeId=%q", id1)
	}
	if len(st.Devices()) != 0 {
		t.Fatalf("second provisional modem must NOT reuse historical device record, got %+v", st.Devices())
	}
}

// TestCellularAmbiguousCMS332DoesNotRetryOverIMS reproduces P1 #2:
// When cellular AT+CMGS fails with ambiguous +CMS ERROR: 332 (network timeout),
// SMS MUST NOT be automatically resent over IMS (preventing duplicate SMS / double billing).
func TestCellularAmbiguousCMS332DoesNotRetryOverIMS(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "smshub-p1-sms.db")
	st, err := store.NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	mgr := modem.NewManager(st, modem.Config{SerialPorts: "none"})
	st.SetCommandCreatedHook(mgr.DispatchCommand)

	imsCalls := 0
	mgr.SetIMSSMSSender(func(_ context.Context, _, _, _ string, preferIMS bool) (string, bool, error) {
		if preferIMS {
			return "", false, nil
		}
		imsCalls++
		return "IMS sent", true, nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	host, mod := net.Pipe()
	defer host.Close()
	defer mod.Close()

	cellularSubmits := 0
	go func() {
		buf := make([]byte, 1024)
		var acc bytes.Buffer
		waitingPDU := false
		for {
			n, err := mod.Read(buf)
			if err != nil {
				return
			}
			acc.Write(buf[:n])
			if waitingPDU {
				if idx := bytes.IndexByte(acc.Bytes(), 0x1A); idx >= 0 {
					acc.Next(idx + 1)
					waitingPDU = false
					cellularSubmits++
					_, _ = mod.Write([]byte("\r\n+CMS ERROR: 332\r\n"))
				}
				continue
			}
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
					strings.HasPrefix(cmd, "AT+CPMS=") || strings.HasPrefix(cmd, "AT+CNMI=") ||
					strings.HasPrefix(cmd, "AT+CSCA="):
					_, _ = mod.Write([]byte("\r\nOK\r\n"))
				case cmd == "ATI":
					_, _ = mod.Write([]byte("\r\nCMIOT\r\nML307R-DC\r\n\r\nOK\r\n"))
				case cmd == "AT+CGSN=1" || cmd == "AT+CGSN":
					_, _ = mod.Write([]byte("\r\n860000000022222\r\n\r\nOK\r\n"))
				case cmd == "AT+CPIN?":
					_, _ = mod.Write([]byte("\r\n+CPIN: READY\r\n\r\nOK\r\n"))
				case cmd == "AT+MCCID":
					_, _ = mod.Write([]byte("\r\n+MCCID: 89440000000000000022\r\n\r\nOK\r\n"))
				case cmd == "AT+CIMI":
					_, _ = mod.Write([]byte("\r\n234100000000022\r\n\r\nOK\r\n"))
				case cmd == "AT+CSCA?":
					_, _ = mod.Write([]byte("\r\n+CSCA: \"+447802002606\",145\r\n\r\nOK\r\n"))
				case cmd == "AT+CEREG?":
					_, _ = mod.Write([]byte("\r\n+CEREG: 0,5\r\n\r\nOK\r\n"))
				case cmd == "AT+CSQ":
					_, _ = mod.Write([]byte("\r\n+CSQ: 20,0\r\n\r\nOK\r\n"))
				case cmd == "AT+CMGL=4":
					_, _ = mod.Write([]byte("\r\nOK\r\n"))
				case strings.HasPrefix(cmd, "AT+CMGS="):
					waitingPDU = true
					_, _ = mod.Write([]byte("\r\n> "))
				default:
					_, _ = mod.Write([]byte("\r\nERROR\r\n"))
				}
			}
		}
	}()

	if err := mgr.AttachDirectReadWriteCloser(ctx, "/dev/ttyUSB2", host); err != nil {
		t.Fatalf("attach modem failed: %v", err)
	}
	dev := st.Devices()[0]
	cmd, err := st.CreateDeviceCommand(model.CreateDeviceCommandRequest{
		DeviceID: dev.ID,
		Type:     "send_sms",
		Payload:  map[string]interface{}{"phone": "+447700900123", "body": "hello"},
	})
	if err != nil {
		t.Fatalf("create send_sms failed: %v", err)
	}
	res := waitCommandFinished(t, st, cmd.ID, 6*time.Second)
	if !strings.HasPrefix(res, "submitted_unconfirmed|") {
		t.Fatalf("expected send_sms to finish as submitted_unconfirmed on ambiguous CMS 332 without IMS retry, got %q", res)
	}
	if cellularSubmits != 1 || imsCalls != 0 {
		t.Fatalf("expected cellularSubmits=1 and imsCalls=0, got cellular=%d ims=%d", cellularSubmits, imsCalls)
	}
}

// TestDirectUSBCLM920SoftResetErrorQuerySIMAndPingGating reproduces P2 #3, P2 #4, P2 #5, and P3 #8:
//  1. Soft reset returning ERROR must report failed (not succeeded).
//  2. query_sim on CLM920 (AT+CCID only, AT+MCCID -> ERROR) must succeed with ICCID.
//  3. CPMS storage fallback from unsupported ME to SM is recorded in Capabilities.SMSStorage.
//  4. Ping on unadapted CLM920 fails cleanly without sending ML307-only AT+MPING.
func TestDirectUSBCLM920SoftResetErrorQuerySIMAndPingGating(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "smshub-p2-clm920.db")
	st, err := store.NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	mgr := modem.NewManager(st, modem.Config{SerialPorts: "none"})
	st.SetCommandCreatedHook(mgr.DispatchCommand)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	host, mod := net.Pipe()
	defer host.Close()
	defer mod.Close()

	sawMPING := false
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
					strings.HasPrefix(cmd, "AT+CNMI="):
					_, _ = mod.Write([]byte("\r\nOK\r\n"))
				case cmd == "AT+CPMS=?":
					_, _ = mod.Write([]byte("\r\n+CPMS: (\"SM\"),(\"SM\"),(\"SM\")\r\n\r\nOK\r\n"))
				case cmd == `AT+CPMS="SM","SM","SM"`:
					_, _ = mod.Write([]byte("\r\n+CPMS: 0,20,0,20,0,20\r\n\r\nOK\r\n"))
				case cmd == "AT+CPMS?":
					_, _ = mod.Write([]byte("\r\n+CPMS: \"SM\",0,20,\"SM\",0,20,\"SM\",0,20\r\n\r\nOK\r\n"))
				case cmd == "ATI":
					_, _ = mod.Write([]byte("\r\nManufacturer: YUGA\r\nModel: CLM920_NC3\r\n\r\nOK\r\n"))
				case cmd == "AT+CGSN=1" || cmd == "AT+CGSN":
					_, _ = mod.Write([]byte("\r\n860000000033333\r\n\r\nOK\r\n"))
				case cmd == "AT+CPIN?":
					_, _ = mod.Write([]byte("\r\n+CPIN: READY\r\n\r\nOK\r\n"))
				case cmd == "AT+CCID":
					_, _ = mod.Write([]byte("\r\n+CCID: 89440000000000000033\r\n\r\nOK\r\n"))
				case cmd == "AT+CIMI":
					_, _ = mod.Write([]byte("\r\n234100000000033\r\n\r\nOK\r\n"))
				case cmd == "AT+CSCA?":
					_, _ = mod.Write([]byte("\r\n+CSCA: \"+447802002606\",145\r\n\r\nOK\r\n"))
				case cmd == "AT+CSQ":
					_, _ = mod.Write([]byte("\r\n+CSQ: 18,0\r\n\r\nOK\r\n"))
				case cmd == "AT+CMGL=4":
					_, _ = mod.Write([]byte("\r\nOK\r\n"))
				case strings.HasPrefix(cmd, "AT+MPING"):
					sawMPING = true
					_, _ = mod.Write([]byte("\r\nERROR\r\n"))
				default:
					// Reject AT+MCCID, AT+MREBOOT, AT+CFUN=1,1
					_, _ = mod.Write([]byte("\r\nERROR\r\n"))
				}
			}
		}
	}()

	if err := mgr.AttachDirectReadWriteCloser(ctx, "/dev/ttyUSB5", host); err != nil {
		t.Fatalf("attach CLM920 failed: %v", err)
	}
	dev := st.Devices()[0]
	if dev.Capabilities == nil {
		t.Fatalf("expected Capabilities to be populated on device")
	}
	if dev.Capabilities.Driver != "clm920" || dev.Capabilities.HardwarePower || dev.Capabilities.DataPing || dev.Capabilities.DataPingState != model.CapabilityUnsupported {
		t.Fatalf("unexpected CLM920 capabilities: %+v", dev.Capabilities)
	}
	if dev.Capabilities.CellularVoiceState != model.CapabilityUnknown || dev.Capabilities.SIMAPDUState != model.CapabilityUnsupported || dev.Capabilities.ESIMState != model.CapabilityUnsupported {
		t.Fatalf("expected tri-state capabilities on CLM920 (voice=unknown, simApdu=unsupported, esim=unsupported), got %+v", dev.Capabilities)
	}
	if dev.Capabilities.SMSStorage != "SM" || !dev.Capabilities.SMSReceive || !dev.Capabilities.SMSSend {
		t.Fatalf("expected SMSStorage=SM ready capabilities, got %+v", dev.Capabilities)
	}

	// P2 #3: Soft reset returning ERROR MUST report failed
	resetCmd, _ := st.CreateDeviceCommand(model.CreateDeviceCommandRequest{DeviceID: dev.ID, Type: "modem_hardreset"})
	resetRes := waitCommandFinished(t, st, resetCmd.ID, 5*time.Second)
	if !strings.HasPrefix(resetRes, "failed|") {
		t.Fatalf("expected failed soft reset when AT+CFUN=1,1 returns ERROR, got %q", resetRes)
	}

	// P2 #4: query_sim MUST use AT+CCID and succeed with ICCID
	simCmd, _ := st.CreateDeviceCommand(model.CreateDeviceCommandRequest{DeviceID: dev.ID, Type: "query_sim"})
	simRes := waitCommandFinished(t, st, simCmd.ID, 5*time.Second)
	if !strings.HasPrefix(simRes, "succeeded|") || !strings.Contains(simRes, "89440000000000000033") {
		t.Fatalf("expected query_sim to succeed with CCID, got %q", simRes)
	}

	// P2 #5: ping on CLM920 MUST fail fast without sending AT+MPING
	pingCmd, _ := st.CreateDeviceCommand(model.CreateDeviceCommandRequest{
		DeviceID: dev.ID,
		Type:     "ping",
		Payload:  map[string]interface{}{"host": "8.8.8.8"},
	})
	pingRes := waitCommandFinished(t, st, pingCmd.ID, 5*time.Second)
	if !strings.HasPrefix(pingRes, "failed|") || sawMPING {
		t.Fatalf("expected ping to fail cleanly without AT+MPING (sawMPING=%v), got %q", sawMPING, pingRes)
	}
}

func TestSelectDriverVoiceAndICCIDMatrix(t *testing.T) {
	dc := modem.SelectDriver("ML307R-DC")
	if dc.SupportsCellularVoice("ML307R-DC") {
		t.Fatalf("ML307R-DC should be marked data-only")
	}
	if !dc.SupportsCellularVoice("ML307R-DL") {
		t.Fatalf("ML307R-DL should support cellular voice")
	}
	q := modem.SelectDriver("EC20-CE")
	if q.Name() != "quectel" || q.ICCIDCommands()[0] != "AT+QCCID" {
		t.Fatalf("unexpected Quectel driver: %s %v", q.Name(), q.ICCIDCommands())
	}
	if dc.CellularVoiceState("ML307R-DC") != model.CapabilityUnsupported || dc.CellularVoiceState("ML307R-DL") != model.CapabilitySupported {
		t.Fatalf("unexpected ML307 tri-state voice matrix")
	}
	if q.CellularVoiceState("EC20-CE") != model.CapabilityUnknown ||
		q.CellularVoiceState("EC20CEFAG") != model.CapabilitySupported ||
		q.CellularVoiceState("EC20CFD") != model.CapabilityUnsupported {
		t.Fatalf("unexpected Quectel tri-state voice matrix")
	}
	gen := modem.SelectDriver("UnknownModemX")
	if gen.CellularVoiceState("Air780E") != model.CapabilityUnsupported ||
		gen.CellularVoiceState("Air780EHV") != model.CapabilitySupported ||
		gen.CellularVoiceState("ME906E") != model.CapabilityUnsupported {
		t.Fatalf("unexpected generic known-model voice matrix")
	}
	caps := modem.BuildModemCapabilities(gen, "UnknownModemX", true, true, true, "SM", "", "", "")
	if caps.Driver != "generic" || caps.CellularVoice || caps.CellularVoiceState != model.CapabilityUnknown ||
		caps.USSD || caps.USSDState != model.CapabilityUnknown ||
		caps.DataPing || caps.DataPingState != model.CapabilityUnsupported ||
		caps.SIMAPDU || caps.SIMAPDUState != model.CapabilityUnknown ||
		caps.VoWiFi || caps.VoWiFiState != model.CapabilityUnknown {
		t.Fatalf("generic driver must be conservative with tri-state unknowns, got %+v", caps)
	}
}

// TestProvisionalIMEIPromotionRejectsDuplicateSiblingSession reproduces Round-2 P1 #1:
// Interface A connects with IMEI X and goes online. Interface B initially fails IMEI during
// handshake (provisional), then reads the SAME IMEI X during slot probe. Promotion MUST be
// atomically rejected so Interface A stays active/indexed and Interface B is closed cleanly.
func TestProvisionalIMEIPromotionRejectsDuplicateSiblingSession(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "smshub-p1-dup-promote.db")
	st, err := store.NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	mgr := modem.NewManager(st, modem.Config{SerialPorts: "none"})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const sharedIMEI = "860000000044444"
	hostA, modA := net.Pipe()
	defer hostA.Close()
	defer modA.Close()
	startFakeDirectML307(modA, sharedIMEI)

	if err := mgr.AttachDirectReadWriteCloser(ctx, "/dev/ttyUSB5", hostA); err != nil {
		t.Fatalf("attach Interface A failed: %v", err)
	}
	origSession := mgr.FindSession("usb-" + sharedIMEI + "-slot1")
	if origSession == nil || !origSession.IsActive() {
		t.Fatalf("expected active Interface A session")
	}

	// Interface B fails the first 6 IMEI queries (both rounds of ConnectDirectModem handshake -> provisional),
	// then returns sharedIMEI on query #7 inside SlotSession.Start -> triggers atomic Manager.promoteProvisionalSession.
	hostB, modB := net.Pipe()
	defer hostB.Close()
	defer modB.Close()
	go func() {
		buf := make([]byte, 512)
		var acc bytes.Buffer
		imeiQueries := 0
		for {
			n, err := modB.Read(buf)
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
					strings.HasPrefix(cmd, "AT+CNMI="):
					_, _ = modB.Write([]byte("\r\nOK\r\n"))
				case cmd == "ATI":
					_, _ = modB.Write([]byte("\r\nCMIOT\r\nML307R-DC\r\n\r\nOK\r\n"))
				case cmd == "AT+CGSN=1" || cmd == "AT+CGSN" || cmd == "AT+GSN":
					imeiQueries++
					if imeiQueries <= 6 {
						_, _ = modB.Write([]byte("\r\nERROR\r\n"))
					} else {
						_, _ = modB.Write([]byte("\r\n+CGSN: \"" + sharedIMEI + "\"\r\n\r\nOK\r\n"))
					}
				default:
					_, _ = modB.Write([]byte("\r\nERROR\r\n"))
				}
			}
		}
	}()

	if err := mgr.AttachDirectReadWriteCloser(ctx, "/dev/ttyUSB6", hostB); err != nil {
		t.Fatalf("expected provisional Interface B to attach before deferred promotion conflict, got err=%v", err)
	}

	// Wait briefly for rejected Interface B cleanup goroutine to finish
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && len(mgr.Bridges()) > 1 {
		time.Sleep(20 * time.Millisecond)
	}
	bridges := mgr.Bridges()
	if len(bridges) != 1 || bridges[0].Port != "/dev/ttyUSB5" || bridges[0].BridgeID != "usb-"+sharedIMEI {
		t.Fatalf("expected only original Interface A bridge to remain, got %+v", bridges)
	}
	afterSession := mgr.FindSession("usb-" + sharedIMEI + "-slot1")
	if afterSession != origSession || !afterSession.IsActive() {
		t.Fatalf("original Interface A session was clobbered or lost after duplicate promotion rejection")
	}
}

// TestPDUInitFailureBlocksCellularSubmitAndAllowsIMSFallback reproduces Round-2 P2 #3:
// When a modem rejects AT+CMGF=0 (PDU mode), smsSend must be false, ZERO AT+CMGS submissions
// may be sent, and eligible IMS fallback must be allowed to succeed.
func TestPDUInitFailureBlocksCellularSubmitAndAllowsIMSFallback(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "smshub-p2-pdu-gate.db")
	st, err := store.NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	mgr := modem.NewManager(st, modem.Config{SerialPorts: "none"})
	st.SetCommandCreatedHook(mgr.DispatchCommand)

	imsFallbackCalls := 0
	mgr.SetIMSSMSSender(func(_ context.Context, _, _, _ string, preferIMS bool) (string, bool, error) {
		if preferIMS {
			return "", false, nil
		}
		imsFallbackCalls++
		return "IMS fallback OK", true, nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	host, mod := net.Pipe()
	defer host.Close()
	defer mod.Close()

	cmgsAttempts := 0
	cmglAttempts := 0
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
				case cmd == "" || cmd == "AT" || cmd == "ATE0" || strings.HasPrefix(cmd, "AT+CMEE=") || strings.HasPrefix(cmd, "AT+CLIP="):
					_, _ = mod.Write([]byte("\r\nOK\r\n"))
				case cmd == "ATI":
					_, _ = mod.Write([]byte("\r\nVendor\r\nCLM920_NC3\r\n\r\nOK\r\n"))
				case cmd == "AT+CGSN=1" || cmd == "AT+CGSN":
					_, _ = mod.Write([]byte("\r\n860000000055555\r\n\r\nOK\r\n"))
				case cmd == "AT+CPIN?":
					_, _ = mod.Write([]byte("\r\n+CPIN: READY\r\n\r\nOK\r\n"))
				case cmd == "AT+CCID":
					_, _ = mod.Write([]byte("\r\n+CCID: 89440000000000000055\r\n\r\nOK\r\n"))
				case cmd == "AT+CEREG?":
					_, _ = mod.Write([]byte("\r\n+CEREG: 0,1\r\n\r\nOK\r\n"))
				case cmd == "AT+CMGF=0":
					_, _ = mod.Write([]byte("\r\nERROR\r\n"))
				case strings.HasPrefix(cmd, "AT+CMGS="):
					cmgsAttempts++
					_, _ = mod.Write([]byte("\r\nERROR\r\n"))
				case strings.HasPrefix(cmd, "AT+CMGL="):
					cmglAttempts++
					_, _ = mod.Write([]byte("\r\nERROR\r\n"))
				default:
					_, _ = mod.Write([]byte("\r\nERROR\r\n"))
				}
			}
		}
	}()

	if err := mgr.AttachDirectReadWriteCloser(ctx, "/dev/ttyUSB5", host); err != nil {
		t.Fatalf("attach modem failed: %v", err)
	}
	dev := st.Devices()[0]
	if dev.Capabilities == nil || dev.Capabilities.SMSSend || dev.Capabilities.SMSReceive {
		t.Fatalf("expected SMSSend=false and SMSReceive=false when AT+CMGF=0 fails, got %+v", dev.Capabilities)
	}
	if cmglAttempts != 0 {
		t.Fatalf("expected ZERO AT+CMGL attempts when PDU mode fails, got %d", cmglAttempts)
	}

	cmd, err := st.CreateDeviceCommand(model.CreateDeviceCommandRequest{
		DeviceID: dev.ID,
		Type:     "send_sms",
		Payload:  map[string]interface{}{"phone": "+447700900123", "body": "hello"},
	})
	if err != nil {
		t.Fatalf("create send_sms failed: %v", err)
	}
	res := waitCommandFinished(t, st, cmd.ID, 5*time.Second)
	if !strings.HasPrefix(res, "succeeded|IMS fallback OK") {
		t.Fatalf("expected IMS fallback to succeed when PDU init failed cleanly, got %q", res)
	}
	if cmgsAttempts != 0 || imsFallbackCalls != 1 {
		t.Fatalf("expected cmgsAttempts=0 and imsFallbackCalls=1, got cmgs=%d ims=%d", cmgsAttempts, imsFallbackCalls)
	}
}

// TestTransientAPDUProbeTimeoutMarksUnknownNotUnsupported reproduces Round-3 P2 #2:
// A transient AT timeout (or SIM-busy error) during AT+CCHO=? probe MUST keep
// SIMAPDU / ESIM / VoWiFi as "unknown", never falsely downgrading them to "unsupported".
func TestTransientAPDUProbeTimeoutMarksUnknownNotUnsupported(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "smshub-p2-probe-timeout.db")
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
					strings.HasPrefix(cmd, "AT+CNMI="):
					_, _ = mod.Write([]byte("\r\nOK\r\n"))
				case cmd == "ATI":
					_, _ = mod.Write([]byte("\r\nVendor\r\nCLM920_NC3\r\n\r\nOK\r\n"))
				case cmd == "AT+CGSN=1" || cmd == "AT+CGSN":
					_, _ = mod.Write([]byte("\r\n860000000066666\r\n\r\nOK\r\n"))
				case cmd == "AT+CPIN?":
					_, _ = mod.Write([]byte("\r\n+CPIN: READY\r\n\r\nOK\r\n"))
				case cmd == "AT+CCID":
					_, _ = mod.Write([]byte("\r\n+CCID: 89440000000000000066\r\n\r\nOK\r\n"))
				case cmd == "AT+CMGL=4":
					_, _ = mod.Write([]byte("\r\nOK\r\n"))
				case cmd == "AT+CCHO=?":
					// Simulate transient AT timeout by not writing any response (Probe waits 3s and times out)
					continue
				default:
					_, _ = mod.Write([]byte("\r\nERROR\r\n"))
				}
			}
		}
	}()

	if err := mgr.AttachDirectReadWriteCloser(ctx, "/dev/ttyUSB5", host); err != nil {
		t.Fatalf("attach modem failed: %v", err)
	}
	dev := st.Devices()[0]
	if dev.Capabilities == nil {
		t.Fatalf("expected Capabilities to be populated")
	}
	if dev.Capabilities.SIMAPDUState != model.CapabilityUnknown {
		t.Fatalf("transient AT+CCHO=? timeout must keep SIMAPDUState=unknown, got %q", dev.Capabilities.SIMAPDUState)
	}
	if dev.Capabilities.ESIMState != model.CapabilityUnknown {
		t.Fatalf("transient AT+CCHO=? timeout must keep ESIMState=unknown, got %q", dev.Capabilities.ESIMState)
	}
	if dev.Capabilities.VoWiFiState != model.CapabilityUnknown {
		t.Fatalf("transient AT+CCHO=? timeout must keep VoWiFiState=unknown, got %q", dev.Capabilities.VoWiFiState)
	}
}

type stubUnconfirmedIMSError struct{ msg string }

func (e stubUnconfirmedIMSError) Error() string                 { return e.msg }
func (e stubUnconfirmedIMSError) AllowSMSChannelFallback() bool { return false }
func (e stubUnconfirmedIMSError) IsSMSOutcomeUnconfirmed() bool { return true }

type stubDefiniteFailIMSError struct{ msg string }

func (e stubDefiniteFailIMSError) Error() string                 { return e.msg }
func (e stubDefiniteFailIMSError) AllowSMSChannelFallback() bool { return false }
func (e stubDefiniteFailIMSError) IsSMSOutcomeUnconfirmed() bool { return false }

// TestCellularFailurePreservesIMSFallbackUnconfirmedOutcome reproduces Round-5 & Round-6 P2:
//  1. Cellular PDU init fails -> IMS fallback returns unconfirmed -> status MUST be submitted_unconfirmed
//     with combined cellular + IMS errors and do-not-resend warning.
//  2. Cellular PDU init fails -> IMS fallback returns definite delivery failure (allowFallback=false,
//     unconfirmed=false) -> status MUST be failed (NOT submitted_unconfirmed) with combined error text.
func TestCellularFailurePreservesIMSFallbackUnconfirmedOutcome(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "smshub-p2-ims-fallback-outcome.db")
	st, err := store.NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	mgr := modem.NewManager(st, modem.Config{SerialPorts: "none"})
	st.SetCommandCreatedHook(mgr.DispatchCommand)

	var nextIMSErr error = stubUnconfirmedIMSError{msg: "IMS 短信提交结果未知 (submit_unknown)"}
	imsAttempts := 0
	mgr.SetIMSSMSSender(func(_ context.Context, _, _, _ string, preferIMS bool) (string, bool, error) {
		if preferIMS {
			return "", false, nil
		}
		imsAttempts++
		return "", true, nextIMSErr
	})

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
				case cmd == "" || cmd == "AT" || cmd == "ATE0" || strings.HasPrefix(cmd, "AT+CMEE=") || strings.HasPrefix(cmd, "AT+CLIP="):
					_, _ = mod.Write([]byte("\r\nOK\r\n"))
				case cmd == "ATI":
					_, _ = mod.Write([]byte("\r\nVendor\r\nCLM920_NC3\r\n\r\nOK\r\n"))
				case cmd == "AT+CGSN=1" || cmd == "AT+CGSN":
					_, _ = mod.Write([]byte("\r\n860000000077777\r\n\r\nOK\r\n"))
				case cmd == "AT+CPIN?":
					_, _ = mod.Write([]byte("\r\n+CPIN: READY\r\n\r\nOK\r\n"))
				case cmd == "AT+CCID":
					_, _ = mod.Write([]byte("\r\n+CCID: 89440000000000000077\r\n\r\nOK\r\n"))
				default:
					_, _ = mod.Write([]byte("\r\nERROR\r\n"))
				}
			}
		}
	}()

	if err := mgr.AttachDirectReadWriteCloser(ctx, "/dev/ttyUSB5", host); err != nil {
		t.Fatalf("attach modem failed: %v", err)
	}
	dev := st.Devices()[0]

	// Case 1: unconfirmed IMS fallback -> submitted_unconfirmed
	cmd1, err := st.CreateDeviceCommand(model.CreateDeviceCommandRequest{
		DeviceID: dev.ID,
		Type:     "send_sms",
		Payload:  map[string]interface{}{"phone": "+447700900123", "body": "hello"},
	})
	if err != nil {
		t.Fatalf("create send_sms #1 failed: %v", err)
	}
	res1 := waitCommandFinished(t, st, cmd1.ID, 5*time.Second)
	if !strings.HasPrefix(res1, "submitted_unconfirmed|") {
		t.Fatalf("expected submitted_unconfirmed status, got %q", res1)
	}
	if !strings.Contains(res1, "蜂窝发送失败") || !strings.Contains(res1, "IMS 回退结果") || !strings.Contains(res1, "请勿立即重复发送") {
		t.Fatalf("expected combined cellular + IMS unconfirmed outcome, got %q", res1)
	}

	// Case 2: definite IMS delivery failure (allowFallback=false, unconfirmed=false) -> failed (not submitted_unconfirmed)
	nextIMSErr = stubDefiniteFailIMSError{msg: "IMS 短信投递失败 (RP-Cause=41)"}
	cmd2, err := st.CreateDeviceCommand(model.CreateDeviceCommandRequest{
		DeviceID: dev.ID,
		Type:     "send_sms",
		Payload:  map[string]interface{}{"phone": "+447700900123", "body": "hello2"},
	})
	if err != nil {
		t.Fatalf("create send_sms #2 failed: %v", err)
	}
	res2 := waitCommandFinished(t, st, cmd2.ID, 5*time.Second)
	if !strings.HasPrefix(res2, "failed|") {
		t.Fatalf("expected failed status for definite IMS delivery failure, got %q", res2)
	}
	if !strings.Contains(res2, "蜂窝发送失败") || !strings.Contains(res2, "IMS 短信投递失败") || strings.Contains(res2, "未收到运营商确认") {
		t.Fatalf("expected clean combined failure without contradictory unconfirmed notice, got %q", res2)
	}
	if imsAttempts != 2 {
		t.Fatalf("expected imsAttempts=2, got %d", imsAttempts)
	}
}
