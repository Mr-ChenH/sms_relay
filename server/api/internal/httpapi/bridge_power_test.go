package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"sms-forwarding/server/api/internal/model"
	"sms-forwarding/server/api/internal/modem"
	"sms-forwarding/server/api/internal/notify"
	"sms-forwarding/server/api/internal/serialmux"
	"sms-forwarding/server/api/internal/store"
)

func TestEmptyDBNewBridgeDefaultOffThenExplicitSingleSlotPowerOn(t *testing.T) {
	st, err := store.NewSQLiteStore(filepath.Join(t.TempDir(), "empty-newboard.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	runCtx, cancelRun := context.WithCancel(context.Background())
	defer cancelRun()

	mgr := modem.NewManager(st, modem.Config{SerialPorts: "none"})
	st.SetCommandCreatedHook(mgr.DispatchCommand)
	srv := New(st, notify.NewClient())
	defer srv.Close()
	srv.SetBridgeController(mgr)
	handler := srv.Handler()

	hostSide, mcuSide := net.Pipe()
	defer hostSide.Close()
	defer mcuSide.Close()

	var slotMu sync.Mutex
	slotPower := map[uint8]bool{
		serialmux.ChannelSlot0: false,
		serialmux.ChannelSlot1: false,
	}
	powerOffStatus := map[uint8]uint8{
		serialmux.ChannelSlot0: serialmux.PowerStatusOK,
		serialmux.ChannelSlot1: serialmux.PowerStatusOK,
	}

	go func() {
		var dec serialmux.Decoder
		buf := make([]byte, 2048)
		var frames []serialmux.Frame
		rxBuf := map[uint8]*bytes.Buffer{
			serialmux.ChannelSlot0: {},
			serialmux.ChannelSlot1: {},
		}

		sendAT := func(ch uint8, text string) {
			wire, _ := serialmux.EncodeFrame(serialmux.Frame{
				Channel: ch,
				Type:    serialmux.TypeUARTData,
				Payload: []byte(text),
			})
			_, _ = mcuSide.Write(wire)
		}

		for {
			n, readErr := mcuSide.Read(buf)
			if readErr != nil {
				return
			}
			frames = dec.Feed(buf[:n], frames[:0])
			for _, f := range frames {
				switch {
				case f.Channel == serialmux.ChannelControl && f.Type == serialmux.TypeHello:
					slotMu.Lock()
					p0 := slotPower[serialmux.ChannelSlot0]
					p1 := slotPower[serialmux.ChannelSlot1]
					slotMu.Unlock()
					payload, _ := json.Marshal(map[string]interface{}{
						"bridgeId":    "c3-newboard",
						"proto":       1,
						"fw":          "2.0.0-usb-bridge",
						"slots":       2,
						"railOk":      true,
						"slotDesired": []bool{p0, p1},
						"uptimeMs":    1000,
						"freeHeap":    200000,
					})
					ack, _ := serialmux.EncodeFrame(serialmux.Frame{
						Channel: serialmux.ChannelControl,
						Type:    serialmux.TypeHelloAck,
						Payload: payload,
					})
					_, _ = mcuSide.Write(ack)
				case f.Channel == serialmux.ChannelControl && f.Type == serialmux.TypePing:
					ack, _ := serialmux.EncodeFrame(serialmux.Frame{
						Channel: serialmux.ChannelControl,
						Type:    serialmux.TypePong,
						Payload: f.Payload,
					})
					_, _ = mcuSide.Write(ack)
				case f.Channel == serialmux.ChannelControl && f.Type == serialmux.TypeSlotPower && len(f.Payload) >= 2:
					ch := f.Payload[0]
					act := f.Payload[1]
					respStatus := serialmux.PowerStatusOK
					slotMu.Lock()
					if act == serialmux.PowerOn {
						slotPower[ch] = true
					} else if act == serialmux.PowerOff {
						respStatus = powerOffStatus[ch]
						if respStatus == serialmux.PowerStatusOK || respStatus == serialmux.PowerStatusNVSFail {
							slotPower[ch] = false
						}
					}
					slotMu.Unlock()
					ack, _ := serialmux.EncodeFrame(serialmux.Frame{
						Channel: serialmux.ChannelControl,
						Type:    serialmux.TypeSlotPowerAck,
						Payload: []byte{ch, act, respStatus},
					})
					_, _ = mcuSide.Write(ack)
				case (f.Channel == serialmux.ChannelSlot0 || f.Channel == serialmux.ChannelSlot1) && f.Type == serialmux.TypeUARTData:
					slotMu.Lock()
					on := slotPower[f.Channel]
					slotMu.Unlock()
					if !on {
						continue
					}
					b := rxBuf[f.Channel]
					b.Write(f.Payload)
					for {
						data := b.Bytes()
						cr := bytes.IndexByte(data, '\r')
						if cr < 0 {
							break
						}
						cmd := strings.TrimSpace(string(data[:cr]))
						b.Next(cr + 1)
						switch cmd {
						case "":
							continue
						case "ATI":
							sendAT(f.Channel, "\r\nCMIOT\r\nML307R\r\nOK\r\n")
						case "AT+CGSN":
							if f.Channel == serialmux.ChannelSlot0 {
								sendAT(f.Channel, "\r\n860000000000001\r\nOK\r\n")
							} else {
								sendAT(f.Channel, "\r\n860000000000002\r\nOK\r\n")
							}
						case "AT+CPIN?":
							sendAT(f.Channel, "\r\n+CPIN: READY\r\nOK\r\n")
						case "AT+CMGL=4":
							sendAT(f.Channel, "\r\nOK\r\n")
						default:
							sendAT(f.Channel, "\r\nOK\r\n")
						}
					}
				}
			}
		}
	}()

	// Step 1: Connect brand-new board to empty SQLite store; firmware reports both slots OFF.
	if err := mgr.AttachReadWriteCloser(runCtx, "pipe-newboard", hostSide); err != nil {
		t.Fatalf("AttachReadWriteCloser failed: %v", err)
	}

	// Verify both slots remain OFF and 0 devices are registered.
	if devs := st.Devices(); len(devs) != 0 {
		t.Fatalf("expected 0 devices when both slots default OFF on new board, got %d: %+v", len(devs), devs)
	}
	bridgesReq := httptest.NewRequest(http.MethodGet, "/api/admin/bridges", nil)
	bridgesRes := httptest.NewRecorder()
	handler.ServeHTTP(bridgesRes, bridgesReq)
	if bridgesRes.Code != http.StatusOK {
		t.Fatalf("GET /api/admin/bridges failed: %d %s", bridgesRes.Code, bridgesRes.Body.String())
	}
	var bridgesPayload struct {
		Success bool                 `json:"success"`
		Data    []model.BridgeStatus `json:"data"`
	}
	if err := json.Unmarshal(bridgesRes.Body.Bytes(), &bridgesPayload); err != nil {
		t.Fatal(err)
	}
	if len(bridgesPayload.Data) != 1 || bridgesPayload.Data[0].ActiveSlots != 0 || len(bridgesPayload.Data[0].SlotStates) != 2 {
		t.Fatalf("expected 1 bridge with 0 active slots and 2 reported slotStates, got %+v", bridgesPayload.Data)
	}
	for _, ss := range bridgesPayload.Data[0].SlotStates {
		if ss.Active || ss.PowerOn {
			t.Fatalf("expected initial slot %d to be powered off and inactive, got %+v", ss.Slot, ss)
		}
	}

	// Step 2: Explicitly power on ONLY Slot 1 via /api/admin/bridges/{bridgeId}/slots/1/power.
	powerReq := httptest.NewRequest(http.MethodPost, "/api/admin/bridges/c3-newboard/slots/1/power", strings.NewReader(`{"powerOn":true}`))
	powerReq.Header.Set("Content-Type", "application/json")
	powerRes := httptest.NewRecorder()
	handler.ServeHTTP(powerRes, powerReq)
	if powerRes.Code != http.StatusOK {
		t.Fatalf("POST power slot 1 failed: %d %s", powerRes.Code, powerRes.Body.String())
	}

	// Verify Slot 1 is registered & online while Slot 2 remains powered OFF and unregistered!
	devs := st.Devices()
	if len(devs) != 1 || devs[0].DeviceID != "c3-newboard-slot1" || devs[0].Status != "online" {
		t.Fatalf("expected exactly 1 online device c3-newboard-slot1 after enabling slot 1 only, got %+v", devs)
	}
	slotMu.Lock()
	s0On := slotPower[serialmux.ChannelSlot0]
	s1On := slotPower[serialmux.ChannelSlot1]
	slotMu.Unlock()
	if !s0On || s1On {
		t.Fatalf("expected hardware slot0=true slot1=false, got slot0=%v slot1=%v", s0On, s1On)
	}

	// Step 3: Verify POST /api/admin/commands with modem_poweron for unregistered Slot 2 ALSO succeeds
	// AND persists a traceable command record retrievable from GET /api/admin/commands.
	cmdReq := httptest.NewRequest(http.MethodPost, "/api/admin/commands", strings.NewReader(`{"deviceId":"c3-newboard-slot2","type":"modem_poweron"}`))
	cmdReq.Header.Set("Content-Type", "application/json")
	cmdRes := httptest.NewRecorder()
	handler.ServeHTTP(cmdRes, cmdReq)
	if cmdRes.Code != http.StatusCreated {
		t.Fatalf("POST /api/admin/commands modem_poweron for unregistered slot 2 failed: %d %s", cmdRes.Code, cmdRes.Body.String())
	}
	var cmdCreated struct {
		Success bool                `json:"success"`
		Data    model.DeviceCommand `json:"data"`
	}
	if err := json.Unmarshal(cmdRes.Body.Bytes(), &cmdCreated); err != nil || cmdCreated.Data.ID == "" {
		t.Fatalf("expected persisted command ID from compat poweron, got %s err=%v", cmdRes.Body.String(), err)
	}
	listCmdReq := httptest.NewRequest(http.MethodGet, "/api/admin/commands", nil)
	listCmdRes := httptest.NewRecorder()
	handler.ServeHTTP(listCmdRes, listCmdReq)
	if listCmdRes.Code != http.StatusOK || !strings.Contains(listCmdRes.Body.String(), cmdCreated.Data.ID) {
		t.Fatalf("expected command ID %q in GET /api/admin/commands, got %d %s", cmdCreated.Data.ID, listCmdRes.Code, listCmdRes.Body.String())
	}
	devs = st.Devices()
	if len(devs) != 2 {
		t.Fatalf("expected both slots registered after explicit slot 2 modem_poweron, got %+v", devs)
	}

	// Step 4: Rejecting PowerOff on online Slot 1 must return 502 AND preserve FindSession so commands still dispatch.
	slotMu.Lock()
	powerOffStatus[serialmux.ChannelSlot0] = serialmux.PowerStatusInvalid
	slotMu.Unlock()

	rejectOffReq := httptest.NewRequest(http.MethodPost, "/api/admin/bridges/c3-newboard/slots/1/power", strings.NewReader(`{"powerOn":false}`))
	rejectOffReq.Header.Set("Content-Type", "application/json")
	rejectOffRes := httptest.NewRecorder()
	handler.ServeHTTP(rejectOffRes, rejectOffReq)
	if rejectOffRes.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 when bridge rejects PowerOff, got %d %s", rejectOffRes.Code, rejectOffRes.Body.String())
	}
	if sess := mgr.FindSession("c3-newboard-slot1"); sess == nil || !sess.IsActive() {
		t.Fatalf("expected FindSession to remain active after rejected PowerOff, got %v", sess)
	}

	// Step 5: Hardware PowerOff succeeding with NVS persistence warning (PowerStatusNVSFail) must still stop & clean up session.
	slotMu.Lock()
	powerOffStatus[serialmux.ChannelSlot0] = serialmux.PowerStatusNVSFail
	slotMu.Unlock()

	nvsFailOffReq := httptest.NewRequest(http.MethodPost, "/api/admin/bridges/c3-newboard/slots/1/power", strings.NewReader(`{"powerOn":false}`))
	nvsFailOffReq.Header.Set("Content-Type", "application/json")
	nvsFailOffRes := httptest.NewRecorder()
	handler.ServeHTTP(nvsFailOffRes, nvsFailOffReq)
	if nvsFailOffRes.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 surface warning on PowerStatusNVSFail, got %d %s", nvsFailOffRes.Code, nvsFailOffRes.Body.String())
	}
	if sess := mgr.FindSession("c3-newboard-slot1"); sess != nil {
		t.Fatalf("expected session removed from active index when hardware powered off with NVS fail, got %v", sess)
	}
}
