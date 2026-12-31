package vowifi

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sms-forwarding/server/api/internal/model"
	"sms-forwarding/server/api/internal/modem"
)

func TestConcurrentCallsStatesAndKeepaliveNoThreeWayDeadlock(t *testing.T) {
	st, _, mgr, dev, _, _, _, _ := setupMultiProfileTestEnv(t)
	const iccidA = "8944100000000000001"
	mgr.connectClientHook = func(_ context.Context, _ *deviceRunner, _ model.Device, _ *leasedUSIMReader) error {
		return nil
	}
	if _, err := st.UpsertVoWiFiConfig(model.VoWiFiConfig{
		DeviceID: dev.ID,
		ICCID:    iccidA,
		Enabled:  true,
		Resident: true,
	}); err != nil {
		t.Fatalf("UpsertVoWiFiConfig: %v", err)
	}
	if _, err := mgr.ConnectLine(context.Background(), dev.ID, iccidA); err != nil {
		t.Fatalf("ConnectLine: %v", err)
	}
	waitUntil(t, 2*time.Second, "line A registered", func() bool {
		return mgr.IsLineRegistered(dev.ID, iccidA)
	})

	done := make(chan struct{})
	var wg sync.WaitGroup

	// G1: Repeatedly create, update, mute, and finish incoming cellular calls (ac.persistMu / ac.mu -> Store.mu)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 60; i++ {
			mgr.handleCellularCallEvent(modem.CellularCallEvent{
				DeviceID:          dev.DeviceID,
				State:             "ringing",
				Direction:         "incoming",
				RemoteNumber:      "+8613800138000",
				AuthoritativeCLIP: true,
			})
			calls := mgr.Calls(dev.ID)
			if len(calls) > 0 {
				_, _ = mgr.SetMute(calls[0].ID, i%2 == 0)
			}
			mgr.handleCellularCallEvent(modem.CellularCallEvent{
				DeviceID: dev.DeviceID,
				State:    "ended",
				Cause:    "NO CARRIER",
			})
		}
	}()

	// G2: Hammer Manager.States() and Manager.Calls() (m.mu.Lock / m.mu.RLock + ac.mu.Lock)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-done:
				return
			default:
				_ = mgr.States()
				_ = mgr.Calls("")
				mgr.reconcileEnabledConfigs()
			}
		}
	}()

	// G3: Hammer Store subscription & keepalive hooks (Store.mu -> IsLineRegistered / IsCardBorrowing -> m.mu.RLock)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-done:
				return
			default:
				_ = st.ClaimDueEsimSubscriptions(time.Now())
				_ = st.AdvanceKeepaliveRuns()
			}
		}
	}()

	finishCh := make(chan struct{})
	go func() {
		// Wait for G1 to finish 60 iterations, then stop G2 & G3
		time.Sleep(350 * time.Millisecond)
		close(done)
		wg.Wait()
		close(finishCh)
	}()

	select {
	case <-finishCh:
	case <-time.After(8 * time.Second):
		t.Fatalf("DEADLOCK detected between Manager.mu, activeCall.mu, and Store.mu")
	}
}

func TestOutgoingCellularCallAnsweredWithoutCOLPStaysActivePastTimeout(t *testing.T) {
	st, _, mgr, dev, _, _, _, _ := setupMultiProfileTestEnv(t)

	var clccStat atomic.Int32
	clccStat.Store(3) // 3 = MO alerting (ringing), then 0 = active (answered without +COLP:), then -1 = ended

	mgr.cellularRingSilenceDur = 40 * time.Millisecond
	mgr.outgoingRingMaxDur = 110 * time.Millisecond
	mgr.callWatchdogInterval = 20 * time.Millisecond
	mgr.cellularCallsCLCCHook = func(devRecID string) ([]modem.CLCCCall, bool) {
		if devRecID != dev.ID {
			return nil, false
		}
		stVal := int(clccStat.Load())
		if stVal < 0 {
			return nil, true
		}
		return []modem.CLCCCall{{ID: 1, Dir: 0, Stat: stVal, Number: "10010"}}, true
	}

	now := time.Now()
	rec := model.CallRecord{
		ID:           st.NextCallID(),
		DeviceID:     dev.ID,
		DeviceName:   dev.Name,
		ICCID:        dev.ICCID,
		Channel:      "cellular",
		Direction:    "outgoing",
		RemoteNumber: "10010",
		State:        "ringing",
		StartedAt:    now,
	}
	ac := &activeCall{
		callID:      rec.ID,
		deviceRecID: dev.ID,
		channel:     "cellular",
		direction:   "outgoing",
		record:      rec,
		terminalID:  dev.DeviceID,
		createdAt:   now,
		lastRingAt:  now,
	}
	if _, ok := mgr.tryReserveDeviceCall(dev.ID, ac); !ok {
		t.Fatalf("tryReserveDeviceCall failed")
	}
	_, _ = mgr.updateActiveCall(ac, nil)

	// Callee answers on hardware modem without +COLP: -> AT+CLCC reports Stat=0
	clccStat.Store(0)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mgr.Start(ctx)

	// Wait well beyond outgoingRingMaxDur (110ms): call MUST promote to "active" instead of hanging up!
	waitUntil(t, 2*time.Second, "COLP-less outgoing call promoted to active via AT+CLCC", func() bool {
		rows := st.CallRecords(dev.ID)
		return len(rows) == 1 && rows[0].State == "active" && rows[0].AnsweredAt != nil
	})
	time.Sleep(140 * time.Millisecond)
	stillActive := st.CallRecords(dev.ID)[0]
	if stillActive.State != "active" || stillActive.EndedAt != nil {
		t.Fatalf("expected answered call to stay active past outgoingRingMaxDur, got %+v", stillActive)
	}

	// Remote hangs up while hangup URC was missed -> AT+CLCC returns empty -> watchdog finishes call cleanly
	clccStat.Store(-1)
	waitUntil(t, 2*time.Second, "active cellular call finishes when AT+CLCC becomes empty", func() bool {
		rows := st.CallRecords(dev.ID)
		return len(rows) == 1 && rows[0].State == "ended" && rows[0].EndedAt != nil
	})
	if mgr.getActiveCall(rec.ID) != nil {
		t.Fatalf("expected ended call evicted from activeCalls")
	}
}

func TestAuthoritativeCLIPOverwritesStaleCallerAndInPlaceUpdateConfigKeepsTunnel(t *testing.T) {
	st, _, mgr, dev, _, _, txOpenCnt, _ := setupMultiProfileTestEnv(t)
	const iccidA = "8944100000000000001"
	mgr.connectClientHook = func(_ context.Context, _ *deviceRunner, _ model.Device, _ *leasedUSIMReader) error {
		return nil
	}

	// 1. Initial RING carrying stale caller number, followed by authoritative +CLIP: with real Caller B
	mgr.handleCellularCallEvent(modem.CellularCallEvent{
		DeviceID:          dev.DeviceID,
		State:             "ringing",
		Direction:         "incoming",
		RemoteNumber:      "+8613800001111",
		AuthoritativeCLIP: false,
	})
	mgr.handleCellularCallEvent(modem.CellularCallEvent{
		DeviceID:          dev.DeviceID,
		State:             "ringing",
		Direction:         "incoming",
		RemoteNumber:      "+8613900002222",
		AuthoritativeCLIP: true,
	})
	rec := st.CallRecords(dev.ID)[0]
	if rec.RemoteNumber != "+8613900002222" {
		t.Fatalf("expected authoritative +CLIP: to overwrite stale RING caller ID, got %q", rec.RemoteNumber)
	}
	_, _ = mgr.Hangup(context.Background(), rec.ID)

	// 2. UpdateConfig toggling AutoSMSOverIMS on an active VoWiFi tunnel must NOT re-authenticate or drop tunnel
	if _, err := st.UpsertVoWiFiConfig(model.VoWiFiConfig{
		DeviceID:       dev.ID,
		ICCID:          iccidA,
		Enabled:        true,
		Resident:       true,
		AutoSMSOverIMS: true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.ConnectLine(context.Background(), dev.ID, iccidA); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 2*time.Second, "line A registered", func() bool {
		return mgr.IsLineRegistered(dev.ID, iccidA)
	})
	opensBefore := txOpenCnt.Load()

	_, snap, err := mgr.UpdateConfig(context.Background(), model.VoWiFiConfig{
		DeviceID:       dev.ID,
		ICCID:          iccidA,
		Enabled:        true,
		Resident:       true,
		AutoSMSOverIMS: false,
	})
	if err != nil {
		t.Fatalf("UpdateConfig: %v", err)
	}
	if !snap.Active || snap.Status != "registered" || txOpenCnt.Load() != opensBefore {
		t.Fatalf("expected in-place UpdateConfig to preserve registered tunnel without SIM re-auth: active=%v status=%s txOpens=%d->%d",
			snap.Active, snap.Status, opensBefore, txOpenCnt.Load())
	}

	// 3. desiredCellularAnchorICCID restores pre-borrow card even if that card ALSO has VoWiFi registered
	for _, p := range st.EsimProfiles() {
		if p.CellularAnchor {
			f := false
			_, _ = st.UpdateEsimProfile(p.ID, model.UpdateEsimProfileRequest{
				Country: p.Country, PhoneNumber: p.PhoneNumber, CellularAnchor: &f,
			})
		}
	}
	if got := mgr.desiredCellularAnchorICCID(dev.ID, iccidA, "", true); got != iccidA {
		t.Fatalf("expected pre-borrow card %s to be restored even when VoWiFi is registered, got %q", iccidA, got)
	}
}
