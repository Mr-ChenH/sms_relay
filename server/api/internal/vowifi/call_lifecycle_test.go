package vowifi

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	ims "github.com/damonto/ims-go"
	imsvoice "github.com/damonto/ims-go/ims/voice"

	"sms-forwarding/server/api/internal/model"
	"sms-forwarding/server/api/internal/modem"
	"sms-forwarding/server/api/internal/store"
)

func TestBuildIMSClientConfigSetsRingingAndRingbackTimeouts(t *testing.T) {
	cfg, err := buildIMSClientConfig(model.VoWiFiConfig{
		DeviceID: "dev-1",
		Enabled:  true,
	}, "353918111234560")
	if err != nil {
		t.Fatalf("buildIMSClientConfig: %v", err)
	}
	if cfg.IMS.Voice.RingingTimeout <= 0 {
		t.Fatalf("expected positive Voice.RingingTimeout, got %v", cfg.IMS.Voice.RingingTimeout)
	}
	if cfg.IMS.Voice.RingbackTimeout <= 0 {
		t.Fatalf("expected positive Voice.RingbackTimeout, got %v", cfg.IMS.Voice.RingbackTimeout)
	}
}

func TestCellularIncomingRingSilenceTransitionsToMissed(t *testing.T) {
	st, _, mgr, dev, _, _, _, _ := setupMultiProfileTestEnv(t)

	var clccHasCall atomic.Bool
	clccHasCall.Store(true)
	mgr.cellularRingSilenceDur = 50 * time.Millisecond
	mgr.incomingRingMaxDur = 2 * time.Second
	mgr.callWatchdogInterval = 20 * time.Millisecond
	mgr.cellularCallCheckHook = func(devRecID string) (bool, bool) {
		if devRecID != dev.ID {
			return false, false
		}
		return clccHasCall.Load(), true
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mgr.Start(ctx)

	// Simulate incoming cellular RING + CLIP at 10:00
	mgr.handleCellularCallEvent(modem.CellularCallEvent{
		DeviceID:     dev.DeviceID,
		State:        "ringing",
		Direction:    "incoming",
		RemoteNumber: "+8613800138000",
	})

	calls := st.CallRecords(dev.ID)
	if len(calls) != 1 || calls[0].State != "ringing" {
		t.Fatalf("expected 1 ringing call, got %+v", calls)
	}
	callID := calls[0].ID

	// While AT+CLCC still confirms stat=4 incoming call, call stays ringing past initial silence window
	time.Sleep(110 * time.Millisecond)
	cur := st.CallRecords(dev.ID)
	if len(cur) != 1 || cur[0].State != "ringing" {
		t.Fatalf("expected call to remain ringing while AT+CLCC reports active incoming call, got %+v", cur)
	}

	// Remote caller hangs up without modem emitting NO CARRIER: RING stops and AT+CLCC becomes empty
	clccHasCall.Store(false)

	waitUntil(t, 2*time.Second, "cellular unanswered call transitions to missed", func() bool {
		rows := st.CallRecords(dev.ID)
		return len(rows) == 1 && rows[0].ID == callID && rows[0].State == "missed" && rows[0].EndedAt != nil
	})

	final := st.CallRecords(dev.ID)[0]
	if final.Cause != "对方已挂断" {
		t.Fatalf("expected cause '对方已挂断', got %q", final.Cause)
	}
	if mgr.getActiveCall(callID) != nil {
		t.Fatalf("expected call %s to be evicted from activeCalls", callID)
	}
}

func TestVoWiFiIncomingRingTimeoutAndDisconnectTransitionToMissed(t *testing.T) {
	t.Run("ringing_timeout_becomes_missed", func(t *testing.T) {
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

		mgr.cellularRingSilenceDur = 40 * time.Millisecond
		mgr.incomingRingMaxDur = 90 * time.Millisecond
		mgr.callWatchdogInterval = 20 * time.Millisecond

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		mgr.Start(ctx)

		r := mgr.findLineRunner(dev.ID, iccidA)
		mgr.handleIncomingIMSCall(r, dev, ims.IncomingCall{
			FromNumber: "+64220001111",
			ReceivedAt: time.Now(),
		})

		calls := st.CallRecords(dev.ID)
		if len(calls) != 1 || calls[0].State != "ringing" {
			t.Fatalf("expected incoming VoWiFi call in ringing state, got %+v", calls)
		}
		callID := calls[0].ID

		waitUntil(t, 2*time.Second, "unanswered VoWiFi call transitions to missed on timeout", func() bool {
			rows := st.CallRecords(dev.ID)
			return len(rows) == 1 && rows[0].ID == callID && rows[0].State == "missed" && rows[0].EndedAt != nil
		})

		final := st.CallRecords(dev.ID)[0]
		if final.Cause != "超时未接听" {
			t.Fatalf("expected cause '超时未接听', got %q", final.Cause)
		}
		if mgr.getActiveCall(callID) != nil {
			t.Fatalf("expected call %s removed from activeCalls", callID)
		}
	})

	t.Run("tunnel_disconnect_or_failed_event_during_ringing_becomes_missed", func(t *testing.T) {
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

		r := mgr.findLineRunner(dev.ID, iccidA)

		// Case 1: VoWiFi runner disconnects while ringing -> must immediately become "missed"
		mgr.handleIncomingIMSCall(r, dev, ims.IncomingCall{
			FromNumber: "+447700900123",
			ReceivedAt: time.Now(),
		})
		call1ID := st.CallRecords(dev.ID)[0].ID
		if _, err := mgr.DisconnectLine(context.Background(), dev.ID, iccidA); err != nil {
			t.Fatalf("DisconnectLine: %v", err)
		}
		rec1 := st.CallRecords(dev.ID)[0]
		if rec1.ID != call1ID || rec1.State != "missed" || rec1.EndedAt == nil {
			t.Fatalf("expected ringing call to become missed on runner disconnect, got %+v", rec1)
		}
		if mgr.getActiveCall(call1ID) != nil {
			t.Fatalf("expected call1 removed from activeCalls")
		}

		// Case 2: CallStateFailed on an unanswered incoming call -> must also become "missed" (not "failed")
		if _, err := mgr.ConnectLine(context.Background(), dev.ID, iccidA); err != nil {
			t.Fatalf("ConnectLine reconnect: %v", err)
		}
		waitUntil(t, 2*time.Second, "line A re-registered", func() bool {
			return mgr.IsLineRegistered(dev.ID, iccidA)
		})
		mgr.handleIncomingIMSCall(r, dev, ims.IncomingCall{
			FromNumber: "+447700900456",
			ReceivedAt: time.Now(),
		})
		call2ID := st.CallRecords(dev.ID)[0].ID
		ac2 := mgr.getActiveCall(call2ID)
		if ac2 == nil {
			t.Fatalf("expected call2 in activeCalls")
		}
		ac2.mu.Lock()
		ac2.imsCallID = "sip-call-2"
		ac2.mu.Unlock()

		mgr.handleIMSCallEvent(r, dev, ims.CallEvent{
			CallID: "sip-call-2",
			State:  imsvoice.CallStateFailed,
			Cause:  "ringing timeout write 486 failed",
		})
		rec2 := st.CallRecords(dev.ID)[0]
		if rec2.ID != call2ID || rec2.State != "missed" || rec2.EndedAt == nil {
			t.Fatalf("expected unanswered CallStateFailed to map to missed, got %+v", rec2)
		}
	})
}

func TestAnswerAndHangupHealDeadOrOrphanedRingingCalls(t *testing.T) {
	st, _, mgr, dev, _, _, _, _ := setupMultiProfileTestEnv(t)

	// 1. Dead activeCall in activeCalls (e.g. session offline when user clicks Answer at 11:00)
	mgr.handleCellularCallEvent(modem.CellularCallEvent{
		DeviceID:     dev.DeviceID,
		State:        "ringing",
		Direction:    "incoming",
		RemoteNumber: "+8613900001111",
	})
	deadID := st.CallRecords(dev.ID)[0].ID
	if _, err := mgr.Answer(context.Background(), deadID); err == nil {
		t.Fatalf("expected Answer on offline cellular session to return error")
	}
	afterAnswer := st.CallRecords(dev.ID)[0]
	if afterAnswer.ID != deadID || afterAnswer.State != "missed" || afterAnswer.EndedAt == nil {
		t.Fatalf("expected dead call to transition to missed on Answer failure, got %+v", afterAnswer)
	}
	if mgr.getActiveCall(deadID) != nil {
		t.Fatalf("expected dead call evicted from activeCalls after Answer")
	}

	// 2. Orphaned "ringing" record in Store without an activeCalls entry: Hangup & Answer heal it
	orphan1 := st.SaveCallRecord(model.CallRecord{
		DeviceID:     dev.ID,
		DeviceName:   dev.Name,
		Channel:      "vowifi",
		Direction:    "incoming",
		RemoteNumber: "+12025550101",
		State:        "ringing",
		StartedAt:    time.Now().Add(-1 * time.Hour),
	})
	hungRec, err := mgr.Hangup(context.Background(), orphan1.ID)
	if err != nil {
		t.Fatalf("Hangup on orphaned ringing record failed: %v", err)
	}
	if hungRec.State != "missed" || hungRec.EndedAt == nil {
		t.Fatalf("expected Hangup on orphaned ringing record to return missed, got %+v", hungRec)
	}

	orphan2 := st.SaveCallRecord(model.CallRecord{
		DeviceID:     dev.ID,
		DeviceName:   dev.Name,
		Channel:      "cellular",
		Direction:    "incoming",
		RemoteNumber: "+12025550199",
		State:        "ringing",
		StartedAt:    time.Now().Add(-1 * time.Hour),
	})
	mgr.cellularRingSilenceDur = 20 * time.Millisecond
	mgr.sweepActiveCalls(time.Now())
	for _, item := range st.CallRecords(dev.ID) {
		if item.ID == orphan2.ID {
			if item.State != "missed" || item.EndedAt == nil {
				t.Fatalf("expected sweepActiveCalls to heal orphaned ringing record to missed, got %+v", item)
			}
		}
	}

	// 3. Explicit user Reject on live ringing call records cause "主动拒接" and state "missed"
	mgr.handleCellularCallEvent(modem.CellularCallEvent{
		DeviceID:     dev.DeviceID,
		State:        "ringing",
		Direction:    "incoming",
		RemoteNumber: "+8613900002222",
	})
	liveRejectID := st.CallRecords(dev.ID)[0].ID
	rejRec, err := mgr.Hangup(context.Background(), liveRejectID)
	if err != nil {
		t.Fatalf("Hangup reject failed: %v", err)
	}
	if rejRec.State != "missed" || rejRec.Cause != "主动拒接" || rejRec.EndedAt == nil {
		t.Fatalf("expected rejected incoming call to be missed with cause '主动拒接', got %+v", rejRec)
	}
}

func TestStoreRestartReconcilesUnansweredIncomingToMissed(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "restart-calls.db")
	st1, err := store.NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatalf("NewSQLiteStore: %v", err)
	}
	now := time.Now().Add(-30 * time.Minute)
	unanswered := st1.SaveCallRecord(model.CallRecord{
		DeviceID:     "dev-1",
		DeviceName:   "Slot 1",
		Channel:      "vowifi",
		Direction:    "incoming",
		RemoteNumber: "+8613000000001",
		State:        "ringing",
		StartedAt:    now,
	})
	ansAt := now.Add(5 * time.Second)
	answered := st1.SaveCallRecord(model.CallRecord{
		DeviceID:     "dev-1",
		DeviceName:   "Slot 1",
		Channel:      "vowifi",
		Direction:    "incoming",
		RemoteNumber: "+8613000000002",
		State:        "active",
		StartedAt:    now,
		AnsweredAt:   &ansAt,
	})
	_ = st1.Close()

	st2, err := store.NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatalf("reopen NewSQLiteStore: %v", err)
	}
	defer st2.Close()

	byID := make(map[string]model.CallRecord)
	for _, c := range st2.CallRecords("") {
		byID[c.ID] = c
	}
	if got := byID[unanswered.ID]; got.State != "missed" || got.EndedAt == nil {
		t.Fatalf("expected unanswered incoming call to normalize to missed across restart, got %+v", got)
	}
	if got := byID[answered.ID]; got.State != "ended" || got.EndedAt == nil {
		t.Fatalf("expected active answered call to normalize to ended across restart, got %+v", got)
	}
}
