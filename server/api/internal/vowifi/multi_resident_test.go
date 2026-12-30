package vowifi

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	ims "github.com/damonto/ims-go"
	usim "github.com/damonto/wwan-go/sim"
	usimcard "github.com/damonto/wwan-go/sim/card"

	"sms-forwarding/server/api/internal/model"
	"sms-forwarding/server/api/internal/modem"
	"sms-forwarding/server/api/internal/store"
)

type fakeAPDUTransmitter struct {
	iccid    string
	closed   atomic.Bool
	openCnt  *atomic.Int32
	closeCnt *atomic.Int32
}

func (f *fakeAPDUTransmitter) Transmit(_ context.Context, _ []byte) ([]byte, error) {
	if f.closed.Load() {
		return nil, errors.New("logical channel already closed")
	}
	// Return standard ISO 7816-4 SW1SW2 = 90 00 OK
	return []byte{0x90, 0x00}, nil
}

func (f *fakeAPDUTransmitter) Close() error {
	if f.closed.CompareAndSwap(false, true) && f.closeCnt != nil {
		f.closeCnt.Add(1)
	}
	return nil
}

func waitUntil(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for %s", timeout, desc)
}

func setupMultiProfileTestEnv(t *testing.T) (
	st *store.Store,
	modems *modem.Manager,
	mgr *Manager,
	dev model.Device,
	getPhysicalICCID func() string,
	getSwitchHistory func() []string,
	txOpenCount *atomic.Int32,
	txCloseCount *atomic.Int32,
) {
	t.Helper()
	st, err := store.NewSQLiteStore(filepath.Join(t.TempDir(), "smshub.db"))
	if err != nil {
		t.Fatalf("store.NewSQLiteStore: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	const (
		iccidA = "8944100000000000001" // UK giffgaff (VoWiFi resident #1)
		iccidB = "8964020000000000002" // NZ 2degrees (VoWiFi resident #2)
		iccidC = "8986012600000000003" // CN Unicom (4G cellular anchor)
		iccidD = "8901260000000000004" // US T-Mobile (standby, VoWiFi off)
	)

	dev, err = st.RegisterTerminal(model.TerminalRegisterRequest{
		DeviceID:        "c3-multi-slot1",
		Name:            "多号常驻测试槽",
		SerialPort:      "COM88",
		Slot:            1,
		FirmwareVersion: "esp32-bridge-1.0",
		HardwareModel:   "CLM920_NC3",
	})
	if err != nil {
		t.Fatalf("RegisterTerminal: %v", err)
	}
	dev, err = st.Heartbeat(model.TerminalHeartbeatRequest{
		DeviceID: dev.DeviceID,
		IMEI:     "860461045113381",
		IMSI:     "460010000000003",
		ICCID:    iccidC,
		Operator: "CHN-UNICOM",
	})
	if err != nil {
		t.Fatalf("Heartbeat: %v", err)
	}

	_, err = st.ReplaceTerminalEsimProfiles(model.TerminalEsimProfilesRequest{
		DeviceID: dev.DeviceID,
		Profiles: []model.TerminalEsimProfileInput{
			{ProfileName: "giffgaff", Nickname: "英国卡", Provider: "giffgaff", ICCID: iccidA, State: "disabled"},
			{ProfileName: "2degrees", Nickname: "新西兰卡", Provider: "2degrees", ICCID: iccidB, State: "disabled"},
			{ProfileName: "CHN-UNICOM", Nickname: "联通主卡", Provider: "China Unicom", ICCID: iccidC, State: "enabled"},
			{ProfileName: "T-Mobile", Nickname: "美卡待机", Provider: "T-Mobile", ICCID: iccidD, State: "disabled"},
		},
	})
	if err != nil {
		t.Fatalf("ReplaceTerminalEsimProfiles: %v", err)
	}

	// Mark China Unicom (iccidC) as explicit Cellular Anchor and populate phone numbers.
	anchorTrue := true
	for _, p := range st.EsimProfiles() {
		switch p.ICCID {
		case iccidA:
			_, _ = st.UpdateEsimProfile(p.ID, model.UpdateEsimProfileRequest{Country: "GB", PhoneNumber: "+447700900001"})
		case iccidB:
			_, _ = st.UpdateEsimProfile(p.ID, model.UpdateEsimProfileRequest{Country: "NZ", PhoneNumber: "+64220000002"})
		case iccidC:
			_, _ = st.UpdateEsimProfile(p.ID, model.UpdateEsimProfileRequest{Country: "CN", PhoneNumber: "+8618600000003", CellularAnchor: &anchorTrue})
		case iccidD:
			_, _ = st.UpdateEsimProfile(p.ID, model.UpdateEsimProfileRequest{Country: "US", PhoneNumber: "+12065550004"})
		}
	}

	var slotMu sync.Mutex
	physicalICCID := iccidC
	var switchHistory []string

	txOpenCount = &atomic.Int32{}
	txCloseCount = &atomic.Int32{}

	modems = modem.NewManager(st, modem.Config{SerialPorts: "none"})
	st.SetCommandCreatedHook(modems.DispatchCommand)
	mgr = NewManager(st, modems)
	mgr.anchorRestoreDelay = 35 * time.Millisecond
	t.Cleanup(func() { mgr.stopAll() })

	mgr.slotICCIDHook = func(_ string) string {
		slotMu.Lock()
		defer slotMu.Unlock()
		return physicalICCID
	}
	mgr.switchProfileHook = func(_ context.Context, _ string, targetICCID string) error {
		slotMu.Lock()
		physicalICCID = targetICCID
		switchHistory = append(switchHistory, targetICCID)
		slotMu.Unlock()

		// Mirror real SlotSession behavior: update device ICCID & profile enabled state in Store
		_, _ = st.Heartbeat(model.TerminalHeartbeatRequest{
			DeviceID: dev.DeviceID,
			ICCID:    targetICCID,
			Operator: "TEST",
		})
		var items []model.TerminalEsimProfileInput
		for _, p := range st.EsimProfiles() {
			state := "disabled"
			if normalizeVoWiFiICCID(p.ICCID) == normalizeVoWiFiICCID(targetICCID) {
				state = "enabled"
			}
			items = append(items, model.TerminalEsimProfileInput{
				ProfileName: p.ProfileName,
				Nickname:    p.Nickname,
				Provider:    p.Provider,
				ICCID:       p.ICCID,
				State:       state,
			})
		}
		_, _ = st.ReplaceTerminalEsimProfiles(model.TerminalEsimProfilesRequest{
			DeviceID: dev.DeviceID,
			Profiles: items,
		})
		mgr.handleProfileSwitchedEx(dev.DeviceID, targetICCID, false)
		return nil
	}
	mgr.simTxFactory = func(_, targetICCID string, _ *modem.SlotSession) (usimcard.Transmitter, error) {
		txOpenCount.Add(1)
		return &fakeAPDUTransmitter{
			iccid:    targetICCID,
			openCnt:  txOpenCount,
			closeCnt: txCloseCount,
		}, nil
	}

	getPhysicalICCID = func() string {
		slotMu.Lock()
		defer slotMu.Unlock()
		return physicalICCID
	}
	getSwitchHistory = func() []string {
		slotMu.Lock()
		defer slotMu.Unlock()
		return append([]string(nil), switchHistory...)
	}
	return st, modems, mgr, dev, getPhysicalICCID, getSwitchHistory, txOpenCount, txCloseCount
}

func TestMultiProfileResidentVoWiFiSchedulerAndAnchorRestore(t *testing.T) {
	st, _, mgr, dev, getPhysicalICCID, getSwitchHistory, txOpenCnt, txCloseCnt := setupMultiProfileTestEnv(t)

	const (
		iccidA = "8944100000000000001"
		iccidB = "8964020000000000002"
		iccidC = "8986012600000000003"
	)

	mgr.connectClientHook = func(ctx context.Context, r *deviceRunner, _ model.Device, simReader *leasedUSIMReader) error {
		// While inside initial Connect/AKA authentication, the physical card MUST be switched to r.authICCID
		// and the logical APDU transmitter MUST be open (not detached yet).
		gotPhysical := getPhysicalICCID()
		if normalizeVoWiFiICCID(gotPhysical) != normalizeVoWiFiICCID(r.authICCID) {
			return fmt.Errorf("expected physical card on %s during AKA auth, got %s", r.authICCID, gotPhysical)
		}
		if simReader.IsDetached() {
			return errors.New("expected SIM logical channel attached during initial AKA auth")
		}
		return simReader.withReader(ctx, func(_ *usim.Reader) error {
			time.Sleep(15 * time.Millisecond)
			return nil
		})
	}

	// Enable resident VoWiFi on both standby profiles A and B while C remains the 4G cellular anchor.
	if _, err := st.UpsertVoWiFiConfig(model.VoWiFiConfig{
		DeviceID:       dev.ID,
		ICCID:          iccidA,
		Enabled:        true,
		Resident:       true,
		AutoSMSOverIMS: true,
	}); err != nil {
		t.Fatalf("UpsertVoWiFiConfig A: %v", err)
	}
	if _, err := st.UpsertVoWiFiConfig(model.VoWiFiConfig{
		DeviceID:       dev.ID,
		ICCID:          iccidB,
		Enabled:        true,
		Resident:       true,
		AutoSMSOverIMS: true,
	}); err != nil {
		t.Fatalf("UpsertVoWiFiConfig B: %v", err)
	}

	mgr.reconcileEnabledConfigs()

	// Wait for both VoWiFi lines to register AND for the scheduler to automatically return the physical eUICC to Anchor C!
	waitUntil(t, 4*time.Second, "both resident VoWiFi tunnels registered and physical card returned to anchor C", func() bool {
		return mgr.IsLineRegistered(dev.ID, iccidA) &&
			mgr.IsLineRegistered(dev.ID, iccidB) &&
			normalizeVoWiFiICCID(getPhysicalICCID()) == normalizeVoWiFiICCID(iccidC)
	})

	// Verify every open AT+CCHC logical channel was released right after registration!
	if txOpenCnt.Load() < 2 || txCloseCnt.Load() != txOpenCnt.Load() {
		t.Fatalf("expected all APDU logical channels detached after registration, open=%d close=%d", txOpenCnt.Load(), txCloseCnt.Load())
	}

	states := mgr.States()
	stateByICCID := make(map[string]model.VoWiFiStateSnapshot)
	for _, s := range states {
		stateByICCID[s.ICCID] = s
	}
	stA, okA := stateByICCID[iccidA]
	stB, okB := stateByICCID[iccidB]
	stC, okC := stateByICCID[iccidC]
	if !okA || !okB || !okC {
		t.Fatalf("expected state snapshots for A, B, C; got %+v", states)
	}
	if !stA.Active || !stA.DetachedCard || stA.CardActive {
		t.Fatalf("unexpected state A: %+v", stA)
	}
	if !stB.Active || !stB.DetachedCard || stB.CardActive {
		t.Fatalf("unexpected state B: %+v", stB)
	}
	if stC.Active || !stC.CardActive {
		t.Fatalf("expected anchor C to hold physical cellular slot without VoWiFi, got %+v", stC)
	}
	if stA.IMEI == "" || stB.IMEI == "" || stA.IMEI == stB.IMEI {
		t.Fatalf("expected distinct Luhn-valid IMEIs per resident profile, got A=%q B=%q", stA.IMEI, stB.IMEI)
	}

	// Simulate an on-demand mid-session SIP 401 re-REGISTER challenge on detached Profile A:
	// leasedUSIMReader must transparently borrow the card, switch C -> A, run the challenge,
	// and after ReleaseCardNow() automatically return the card back to C while B stays online!
	runnerA := mgr.findLineRunner(dev.ID, iccidA)
	if runnerA == nil || runnerA.simReader == nil {
		t.Fatal("expected active runnerA with leasedUSIMReader")
	}
	var seenDuringReauth string
	err := runnerA.simReader.withReader(context.Background(), func(_ *usim.Reader) error {
		seenDuringReauth = getPhysicalICCID()
		return nil
	})
	if err != nil {
		t.Fatalf("on-demand re-auth borrow failed: %v", err)
	}
	if normalizeVoWiFiICCID(seenDuringReauth) != normalizeVoWiFiICCID(iccidA) {
		t.Fatalf("expected physical card switched to %s during on-demand re-auth, got %s", iccidA, seenDuringReauth)
	}
	if !mgr.IsLineRegistered(dev.ID, iccidB) {
		t.Fatal("expected sibling resident VoWiFi line B to stay online during A's re-auth borrow")
	}
	runnerA.simReader.ReleaseCardNow()

	waitUntil(t, 2*time.Second, "physical card restored to anchor C after on-demand re-auth", func() bool {
		return normalizeVoWiFiICCID(getPhysicalICCID()) == normalizeVoWiFiICCID(iccidC)
	})
	if len(getSwitchHistory()) < 4 {
		t.Fatalf("expected full borrow & restore switch sequence, got %v", getSwitchHistory())
	}
}

func TestMultiLineOutboundSMSRoutingZeroSwitchKeepaliveAndIsolation(t *testing.T) {
	st, _, mgr, dev, getPhysicalICCID, getSwitchHistory, _, _ := setupMultiProfileTestEnv(t)

	const (
		iccidA = "8944100000000000001" // VoWiFi online
		iccidB = "8964020000000000002" // VoWiFi online
		iccidC = "8986012600000000003" // 4G cellular active (no VoWiFi)
		iccidD = "8901260000000000004" // Standby offline (neither cellular nor VoWiFi)
	)

	mgr.connectClientHook = func(_ context.Context, _ *deviceRunner, _ model.Device, _ *leasedUSIMReader) error {
		return nil
	}

	var sentMu sync.Mutex
	var sentRecords []string
	mgr.sendIMSSMSHook = func(_ context.Context, r *deviceRunner, phone, body string) (string, error) {
		sentMu.Lock()
		sentRecords = append(sentRecords, fmt.Sprintf("%s->%s:%s", r.authICCID, phone, body))
		sentMu.Unlock()
		return fmt.Sprintf("IMS OK via %s", r.authICCID), nil
	}

	if _, err := mgr.ConnectLine(context.Background(), dev.ID, iccidA); err != nil {
		t.Fatalf("ConnectLine A: %v", err)
	}
	if _, err := mgr.ConnectLine(context.Background(), dev.ID, iccidB); err != nil {
		t.Fatalf("ConnectLine B: %v", err)
	}
	waitUntil(t, 4*time.Second, "A and B registered and anchor C restored", func() bool {
		return mgr.IsLineRegistered(dev.ID, iccidA) &&
			mgr.IsLineRegistered(dev.ID, iccidB) &&
			normalizeVoWiFiICCID(getPhysicalICCID()) == normalizeVoWiFiICCID(iccidC)
	})

	// 1. Outbound SMS explicitly targeting standby Profile A must execute immediately via A's VoWiFi tunnel
	// even though no UART SlotSession is attached in modems!
	cmdResA, err := st.CreateSendSMSTask(model.SendSMSRequest{
		DeviceID: dev.ID,
		ICCID:    iccidA,
		Phone:    "+447700900999",
		Body:     "Hello from UK line",
	})
	if err != nil {
		t.Fatalf("CreateSendSMSTask A: %v", err)
	}

	waitUntil(t, 2*time.Second, "cmdA succeeded over VoWiFi line A", func() bool {
		for _, c := range st.Commands() {
			if c.ID == cmdResA.CommandID && c.Status == "succeeded" {
				return true
			}
		}
		return false
	})

	// 2. Outbound SMS targeting unconnected standby Profile D must NEVER leak onto Profile A, B, or C,
	// and creating an outbound SMS task for standby Profile D must immediately fail closed!
	_, usedD, _ := mgr.sendSMSViaIMSLine(context.Background(), dev.DeviceID, iccidD, "+12065559999", "Should not leak", true)
	if usedD {
		t.Fatalf("expected standby unconnected line D never to use sibling IMS tunnels, got used=%v", usedD)
	}
	cmdResD, err := st.CreateSendSMSTask(model.SendSMSRequest{
		DeviceID: dev.ID,
		ICCID:    iccidD,
		Phone:    "+12065559999",
		Body:     "Should fail closed",
	})
	if err != nil {
		t.Fatalf("CreateSendSMSTask D: %v", err)
	}
	waitUntil(t, 2*time.Second, "cmdD failed closed without leaking onto A/B/C", func() bool {
		for _, c := range st.Commands() {
			if c.ID == cmdResD.CommandID && c.Status == "failed" {
				return true
			}
		}
		return false
	})

	// 3. Zero-switch SMS keepalive over active resident VoWiFi tunnel (Profile B):
	// Start a keepalive run on standby Profile B while physical card remains on Profile C.
	switchesBeforeKeepalive := len(getSwitchHistory())
	var profileBID string
	for _, p := range st.EsimProfiles() {
		if p.ICCID == iccidB {
			profileBID = p.ID
			break
		}
	}
	runB, err := st.StartKeepaliveRun(model.EsimSubscription{
		ID:               "sub-nz-keepalive",
		DeviceID:         dev.ID,
		ProfileID:        profileBID,
		ICCID:            iccidB,
		Enabled:          true,
		Type:             "sms_keepalive",
		IntervalDays:     30,
		KeepaliveNumber:  "+64220009999",
		KeepaliveMessage: "NZ Keepalive Ping",
	})
	if err != nil {
		t.Fatalf("StartKeepaliveRun: %v", err)
	}

	// First AdvanceKeepaliveRuns must shortcut directly to send_sms (0 esim_enable_profile commands!)
	// because mgr.IsLineRegistered(dev.ID, iccidB) is true, and SetCommandCreatedHook dispatches it over VoWiFi B!
	_ = st.AdvanceKeepaliveRuns()

	for _, c := range st.Commands() {
		if c.Type == "esim_enable_profile" {
			t.Fatalf("expected ZERO esim_enable_profile commands during resident VoWiFi keepalive, found %+v", c)
		}
	}

	waitUntil(t, 2*time.Second, "keepalive run completed via resident VoWiFi B", func() bool {
		completed := st.AdvanceKeepaliveRuns()
		for _, r := range completed {
			if r.ID == runB.ID && r.Stage == "completed" && r.Error == "" {
				return true
			}
		}
		return false
	})
	if len(getSwitchHistory()) != switchesBeforeKeepalive {
		t.Fatalf("expected ZERO physical eUICC switches for resident VoWiFi keepalive, before=%d after=%d",
			switchesBeforeKeepalive, len(getSwitchHistory()))
	}

	sentMu.Lock()
	gotSent := append([]string(nil), sentRecords...)
	sentMu.Unlock()
	if len(gotSent) != 2 ||
		gotSent[0] != iccidA+"->+447700900999:Hello from UK line" ||
		gotSent[1] != iccidB+"->+64220009999:NZ Keepalive Ping" {
		t.Fatalf("unexpected IMS SMS routing log: %v", gotSent)
	}

	// 4. Verify SMS inbox ICCID thread filtering isolates messages on the same slot & sender
	_, _, _ = st.StoreTerminalSMS(model.TerminalSMSRequest{
		DeviceID: dev.DeviceID, Sender: "Google", Recipient: "+447700900001", Body: "Code for UK", ICCID: iccidA,
	})
	_, _, _ = st.StoreTerminalSMS(model.TerminalSMSRequest{
		DeviceID: dev.DeviceID, Sender: "Google", Recipient: "+64220000002", Body: "Code for NZ", ICCID: iccidB,
	})
	listA := st.SMSFilteredWithSenderAndICCID("", dev.ID, iccidA, "", "Google", 1, 20)
	listB := st.SMSFilteredWithSenderAndICCID("", dev.ID, iccidB, "", "Google", 1, 20)
	if listA.Total != 1 || listA.Items[0].Body != "Code for UK" {
		t.Fatalf("expected isolated thread for iccidA, got %+v", listA)
	}
	if listB.Total != 1 || listB.Items[0].Body != "Code for NZ" {
		t.Fatalf("expected isolated thread for iccidB, got %+v", listB)
	}
}

func TestAntiWearSwitchCircuitBreakerProtectsCardAndKeepsSiblingsOnline(t *testing.T) {
	st, _, mgr, dev, getPhysicalICCID, _, _, _ := setupMultiProfileTestEnv(t)

	const (
		iccidA = "8944100000000000001"
		iccidB = "8964020000000000002"
		iccidC = "8986012600000000003"
	)

	var failA atomic.Bool
	failA.Store(true)

	mgr.connectClientHook = func(_ context.Context, r *deviceRunner, _ model.Device, _ *leasedUSIMReader) error {
		if normalizeVoWiFiICCID(r.authICCID) == normalizeVoWiFiICCID(iccidA) && failA.Load() {
			return errors.New("simulated carrier IKEv2 timeout")
		}
		return nil
	}

	if _, err := st.UpsertVoWiFiConfig(model.VoWiFiConfig{
		DeviceID: dev.ID,
		ICCID:    iccidA,
		Enabled:  true,
		Resident: true,
	}); err != nil {
		t.Fatalf("UpsertVoWiFiConfig A: %v", err)
	}

	// Register line B first and wait for card to return to anchor C
	if _, err := mgr.ConnectLine(context.Background(), dev.ID, iccidB); err != nil {
		t.Fatalf("ConnectLine B: %v", err)
	}
	waitUntil(t, 3*time.Second, "B registered and card restored to C", func() bool {
		return mgr.IsLineRegistered(dev.ID, iccidB) &&
			normalizeVoWiFiICCID(getPhysicalICCID()) == normalizeVoWiFiICCID(iccidC)
	})

	// Trigger automatic reconnect attempts on line A (manual=false) across switches from C -> A:
	// First maxAutoSwitchesPerLine15m (3) automatic switches are permitted, and the 4th MUST trip switch_limited!
	for attempt := 1; attempt <= maxAutoSwitchesPerLine15m; attempt++ {
		_, _ = mgr.connectLineInternal(context.Background(), dev.ID, iccidA, false)
		waitUntil(t, 2*time.Second, "anchor C restored after failed auto attempt", func() bool {
			return normalizeVoWiFiICCID(getPhysicalICCID()) == normalizeVoWiFiICCID(iccidC)
		})
	}

	snapLimited, errLimited := mgr.connectLineInternal(context.Background(), dev.ID, iccidA, false)
	if !errors.Is(errLimited, errSwitchLimitExceeded) {
		t.Fatalf("expected errSwitchLimitExceeded on 4th auto switch in 15m, got %v", errLimited)
	}
	if snapLimited.Status != "switch_limited" || !snapLimited.SwitchLimited {
		t.Fatalf("expected switch_limited state snapshot, got %+v", snapLimited)
	}
	if !mgr.IsLineRegistered(dev.ID, iccidB) {
		t.Fatal("expected sibling resident line B to remain registered when line A hits switch_limited")
	}

	// Manual user ConnectLine resets the circuit breaker and brings line A online!
	failA.Store(false)
	if _, err := mgr.ConnectLine(context.Background(), dev.ID, iccidA); err != nil {
		t.Fatalf("manual ConnectLine A: %v", err)
	}
	waitUntil(t, 3*time.Second, "manual ConnectLine clears switch_limited and registers line A", func() bool {
		return mgr.IsLineRegistered(dev.ID, iccidA) &&
			mgr.IsLineRegistered(dev.ID, iccidB) &&
			normalizeVoWiFiICCID(getPhysicalICCID()) == normalizeVoWiFiICCID(iccidC)
	})
}

func TestConcurrentStatesAndAdvanceKeepaliveNoABBADeadlock(t *testing.T) {
	st, _, mgr, dev, _, _, _, _ := setupMultiProfileTestEnv(t)
	const (
		iccidA = "8944100000000000001"
		iccidB = "8964020000000000002"
	)
	mgr.connectClientHook = func(_ context.Context, _ *deviceRunner, _ model.Device, _ *leasedUSIMReader) error {
		return nil
	}
	_, _ = mgr.ConnectLine(context.Background(), dev.ID, iccidA)
	_, _ = mgr.ConnectLine(context.Background(), dev.ID, iccidB)
	waitUntil(t, 3*time.Second, "A and B registered", func() bool {
		return mgr.IsLineRegistered(dev.ID, iccidA) && mgr.IsLineRegistered(dev.ID, iccidB)
	})

	done := make(chan struct{})
	var wg sync.WaitGroup
	// Goroutine 1: repeatedly acquire r.mu + enrich snapshots via mgr.States()
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 300; i++ {
			_ = mgr.States()
		}
	}()
	// Goroutine 2: repeatedly acquire Store.mu -> IsLineRegistered & IsCardBorrowing
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 300; i++ {
			_ = st.AdvanceKeepaliveRuns()
			_ = st.ClaimDueEsimSubscriptions(time.Now())
		}
	}()
	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("detected AB-BA deadlock between Store.mu and VoWiFi deviceRunner.mu")
	}
}

func TestDisconnectCancelsQueuedConnectAndNeverResurrects(t *testing.T) {
	_, _, mgr, dev, getPhysicalICCID, getSwitchHistory, _, _ := setupMultiProfileTestEnv(t)
	const (
		iccidA = "8944100000000000001"
		iccidB = "8964020000000000002"
		iccidC = "8986012600000000003"
	)

	holdACh := make(chan struct{})
	enteredACh := make(chan struct{}, 1)
	mgr.connectClientHook = func(_ context.Context, r *deviceRunner, _ model.Device, _ *leasedUSIMReader) error {
		if normalizeVoWiFiICCID(r.authICCID) == normalizeVoWiFiICCID(iccidA) {
			select {
			case enteredACh <- struct{}{}:
			default:
			}
			<-holdACh
		}
		return nil
	}

	if _, err := mgr.ConnectLine(context.Background(), dev.ID, iccidA); err != nil {
		t.Fatalf("ConnectLine A: %v", err)
	}
	select {
	case <-enteredACh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for A to acquire card lease")
	}

	// Queue line B behind A's active lease, then immediately Disconnect line B while queued!
	if _, err := mgr.ConnectLine(context.Background(), dev.ID, iccidB); err != nil {
		t.Fatalf("ConnectLine B: %v", err)
	}
	waitUntil(t, 2*time.Second, "B enters authQueued", func() bool {
		return mgr.getSlotScheduler(dev.ID).IsQueued(iccidB)
	})
	snapDisc, err := mgr.DisconnectLine(context.Background(), dev.ID, iccidB)
	if err != nil {
		t.Fatalf("DisconnectLine B: %v", err)
	}
	if snapDisc.Status != "idle" || snapDisc.Enabled || snapDisc.Active {
		t.Fatalf("expected disconnected idle snapshot for B, got %+v", snapDisc)
	}

	// Release A and wait for A to finish & anchor C to restore
	close(holdACh)
	waitUntil(t, 3*time.Second, "A registered and anchor C restored", func() bool {
		return mgr.IsLineRegistered(dev.ID, iccidA) &&
			normalizeVoWiFiICCID(getPhysicalICCID()) == normalizeVoWiFiICCID(iccidC)
	})

	if mgr.IsLineRegistered(dev.ID, iccidB) {
		t.Fatal("expected canceled line B never to register after DisconnectLine")
	}
	for _, sw := range getSwitchHistory() {
		if normalizeVoWiFiICCID(sw) == normalizeVoWiFiICCID(iccidB) {
			t.Fatalf("expected canceled line B never to switch physical eUICC, switchHistory=%v", getSwitchHistory())
		}
	}

	// Reconcile loop must NOT resurrect disabled line B
	mgr.reconcileEnabledConfigs()
	time.Sleep(80 * time.Millisecond)
	if mgr.IsLineRegistered(dev.ID, iccidB) {
		t.Fatal("expected reconcileEnabledConfigs never to resurrect disconnected line B")
	}
}

func TestKeepaliveAndLPADeferDuringCardBorrowAndPreserveTrueAnchor(t *testing.T) {
	st, _, mgr, dev, getPhysicalICCID, _, _, _ := setupMultiProfileTestEnv(t)
	const (
		iccidA = "8944100000000000001"
		iccidC = "8986012600000000003"
		iccidD = "8901260000000000004"
	)

	var profileDID string
	for _, p := range st.EsimProfiles() {
		if p.ICCID == iccidD {
			profileDID = p.ID
			break
		}
	}
	svcList := st.AppriseServices()
	if len(svcList) == 0 {
		svc, err := st.CreateAppriseService(model.CreateAppriseServiceRequest{
			Name:    "Local Apprise",
			BaseURL: "http://127.0.0.1:9",
			Enabled: true,
		})
		if err != nil {
			t.Fatalf("CreateAppriseService: %v", err)
		}
		svcList = []model.AppriseService{svc}
	}
	tgt, err := st.CreateAppriseTarget(model.CreateAppriseTargetRequest{
		ServiceID: svcList[0].ID,
		Name:      "Keepalive Target",
		ConfigKey: "keepalive-route",
		Enabled:   true,
	})
	if err != nil {
		t.Fatalf("CreateAppriseTarget: %v", err)
	}
	_, err = st.CreateEsimSubscription(model.CreateEsimSubscriptionRequest{
		ProfileID:        profileDID,
		Enabled:          true,
		Type:             "sms_keepalive",
		IntervalDays:     30,
		StartAt:          time.Now().Add(-40 * 24 * time.Hour),
		KeepaliveNumber:  "+12065550199",
		KeepaliveMessage: "US Keepalive",
		TargetIDs:        []string{tgt.ID},
	})
	if err != nil {
		t.Fatalf("CreateEsimSubscription: %v", err)
	}

	holdACh := make(chan struct{})
	enteredACh := make(chan struct{}, 1)
	mgr.connectClientHook = func(_ context.Context, _ *deviceRunner, _ model.Device, _ *leasedUSIMReader) error {
		select {
		case enteredACh <- struct{}{}:
		default:
		}
		<-holdACh
		return nil
	}

	if _, err := mgr.ConnectLine(context.Background(), dev.ID, iccidA); err != nil {
		t.Fatalf("ConnectLine A: %v", err)
	}
	<-enteredACh

	// Physical card is temporarily on A (borrowed!). Keepalive claim for D MUST defer, and LPA download MUST return conflict!
	if dueDuringBorrow := st.ClaimDueEsimSubscriptions(time.Now().Add(45 * 24 * time.Hour)); len(dueDuringBorrow) != 0 {
		t.Fatalf("expected due keepalive for D to defer while VoWiFi borrow is active, got %+v", dueDuringBorrow)
	}
	if _, lpaErr := st.CreateEsimTask(model.CreateEsimTaskRequest{
		DeviceID:       dev.ID,
		ActivationCode: "LPA:1$rsp.example.com$MATCHING-ID",
	}); !errors.Is(lpaErr, store.ErrConflict) {
		t.Fatalf("expected CreateEsimTask to reject with ErrConflict during VoWiFi card borrow, got %v", lpaErr)
	}

	// Finish borrow and wait for restoration to true anchor C
	close(holdACh)
	waitUntil(t, 3*time.Second, "A registered and anchor C restored", func() bool {
		return mgr.IsLineRegistered(dev.ID, iccidA) &&
			normalizeVoWiFiICCID(getPhysicalICCID()) == normalizeVoWiFiICCID(iccidC) &&
			!mgr.IsCardBorrowing(dev.ID)
	})

	// Now ClaimDueEsimSubscriptions + StartKeepaliveRun must snapshot OriginalICCID == iccidC (NOT borrowed iccidA!)
	dueAfter := st.ClaimDueEsimSubscriptions(time.Now().Add(45 * 24 * time.Hour))
	if len(dueAfter) != 1 {
		t.Fatalf("expected 1 due subscription after borrow completed, got %d", len(dueAfter))
	}
	runD, err := st.StartKeepaliveRun(dueAfter[0])
	if err != nil {
		t.Fatalf("StartKeepaliveRun D: %v", err)
	}
	if normalizeVoWiFiICCID(runD.OriginalICCID) != normalizeVoWiFiICCID(iccidC) {
		t.Fatalf("expected OriginalICCID=%s (true cellular anchor), got %s", iccidC, runD.OriginalICCID)
	}
}

func TestIncomingVoWiFiSMSRecipientIsolationAndIMSIFiltering(t *testing.T) {
	st, _, mgr, dev, _, _, _, _ := setupMultiProfileTestEnv(t)
	const (
		iccidA = "8944100000000000001" // PhoneNumber = +447700900001
		iccidC = "8986012600000000003" // PhoneNumber = +8618600000003 (active cellular anchor)
		iccidD = "8901260000000000004" // Clear phone number to test empty fallback isolation
	)

	// Set device.PhoneNumber to China Unicom C (+8618600000003) and clear D's manual phone number
	dev, _ = st.Heartbeat(model.TerminalHeartbeatRequest{
		DeviceID:    dev.DeviceID,
		ICCID:       iccidC,
		PhoneNumber: "+8618600000003",
	})
	for _, p := range st.EsimProfiles() {
		if p.ICCID == iccidD {
			_, _ = st.UpdateEsimProfile(p.ID, model.UpdateEsimProfileRequest{Country: "US", PhoneNumber: ""})
		}
	}

	rA := mgr.ensureLineRunner(dev, model.VoWiFiConfig{DeviceID: dev.ID, ICCID: iccidA, Resident: true}, iccidA)
	rA.mu.Lock()
	rA.authICCID = iccidA
	rA.state.IMSI = "234100123456789"
	rA.mu.Unlock()

	// Case 1: Carrier SIP MESSAGE To-header contains 15-digit IMSI temporary IMPU ("234100123456789")
	mgr.handleIncomingIMSSMS(rA, dev, ims.SMS{
		CallID: "sip-msg-1",
		From:   "+447911123456",
		To:     "234100123456789",
		Text:   "Your giffgaff code is 882910",
	})

	// Case 2: Standby profile D (no phone number configured) receives VoWiFi SMS with empty To
	rD := mgr.ensureLineRunner(dev, model.VoWiFiConfig{DeviceID: dev.ID, ICCID: iccidD, Resident: true}, iccidD)
	rD.mu.Lock()
	rD.authICCID = iccidD
	rD.mu.Unlock()
	mgr.handleIncomingIMSSMS(rD, dev, ims.SMS{
		CallID: "sip-msg-2",
		From:   "Bank",
		To:     "",
		Text:   "Standby card alert",
	})

	smsA := st.SMSFilteredWithSenderAndICCID("", dev.ID, iccidA, "", "", 1, 10)
	if smsA.Total != 1 || smsA.Items[0].Recipient != "+447700900001" {
		t.Fatalf("expected Line A SMS recipient=+447700900001 (not raw IMSI), got %+v", smsA.Items)
	}
	smsD := st.SMSFilteredWithSenderAndICCID("", dev.ID, iccidD, "", "", 1, 10)
	if smsD.Total != 1 || smsD.Items[0].Recipient != "" {
		t.Fatalf("expected Line D SMS recipient to remain empty (NEVER polluted with Anchor C's +8618600000003!), got %q", smsD.Items[0].Recipient)
	}
}

func TestLeasedReaderInFlightProtectionAndAnchorRestoreRetry(t *testing.T) {
	_, _, mgr, dev, getPhysicalICCID, _, _, txCloseCnt := setupMultiProfileTestEnv(t)
	const (
		iccidA = "8944100000000000001"
		iccidC = "8986012600000000003"
	)

	// 1. Verify ReleaseCardNow() called while an APDU is in-flight defers closing AT+CCHC until fn returns
	lease, err := mgr.acquireCardAuthLease(context.Background(), dev.ID, iccidA, true)
	if err != nil {
		t.Fatalf("acquireCardAuthLease: %v", err)
	}
	reader, err := newLeasedUSIMReader(mgr, dev.ID, iccidA, lease, mgr.simTxFactory, nil, nil)
	if err != nil {
		t.Fatalf("newLeasedUSIMReader: %v", err)
	}

	inAPDU := make(chan struct{})
	releaseAPDU := make(chan struct{})
	apduDone := make(chan error, 1)
	go func() {
		apduDone <- reader.withReader(context.Background(), func(_ *usim.Reader) error {
			close(inAPDU)
			<-releaseAPDU
			return nil
		})
	}()
	<-inAPDU

	// Simulate transient failure on first anchor restore attempt to C, succeeding on retry!
	origSwitch := mgr.switchProfileHook
	var failNextRestoreToC atomic.Bool
	failNextRestoreToC.Store(true)
	mgr.switchProfileHook = func(ctx context.Context, devRecID, targetICCID string) error {
		if normalizeVoWiFiICCID(targetICCID) == normalizeVoWiFiICCID(iccidC) && failNextRestoreToC.CompareAndSwap(true, false) {
			return errors.New("simulated transient modem busy during anchor restore")
		}
		return origSwitch(ctx, devRecID, targetICCID)
	}

	// Call ReleaseCardNow while withReader is still inside fn!
	reader.ReleaseCardNow()
	if txCloseCnt.Load() != 0 || reader.IsDetached() {
		t.Fatalf("expected transmitter to stay open while APDU is in-flight, closeCnt=%d detached=%v", txCloseCnt.Load(), reader.IsDetached())
	}

	// Finish in-flight APDU: ReleaseCardNow must now execute immediately!
	close(releaseAPDU)
	if err := <-apduDone; err != nil {
		t.Fatalf("withReader: %v", err)
	}
	if txCloseCnt.Load() != 1 || !reader.IsDetached() {
		t.Fatalf("expected transmitter closed immediately upon in-flight completion, closeCnt=%d detached=%v", txCloseCnt.Load(), reader.IsDetached())
	}

	// Verify tryRestoreAnchor kept preBorrowICCID after first transient failure and restored C on retry!
	waitUntil(t, 7*time.Second, "anchor C restored after transient failure retry", func() bool {
		return normalizeVoWiFiICCID(getPhysicalICCID()) == normalizeVoWiFiICCID(iccidC)
	})
}
