package store

import (
	"testing"
	"time"

	"sms-forwarding/server/api/internal/model"
)

func TestStoreTerminalSMSRepairsFutureSCTSTimestamp(t *testing.T) {
	origLocal := time.Local
	t.Cleanup(func() { time.Local = origLocal })
	shanghai := time.FixedZone("CST", 8*3600)
	time.Local = shanghai

	s := &Store{
		devices: []model.Device{{ID: "dev-1", DeviceID: "c3-slot1", Name: "插槽1"}},
	}

	nowLocal := time.Now().In(shanghai).Truncate(time.Second)
	// Simulate a buggy UTC+8 SMSC stamping local CST wall-clock with tzByte=0x00 (+00:00)
	buggySCTS := time.Date(
		nowLocal.Year(), nowLocal.Month(), nowLocal.Day(),
		nowLocal.Hour(), nowLocal.Minute(), nowLocal.Second(),
		0, time.FixedZone("SCTS", 0),
	)

	msg, inserted, err := s.StoreTerminalSMS(model.TerminalSMSRequest{
		DeviceID:          "c3-slot1",
		TerminalMessageID: "msg-buggy-scts",
		Sender:            "DITO",
		Body:              "Test timezone repair",
		Timestamp:         buggySCTS,
	})
	if err != nil || !inserted {
		t.Fatalf("StoreTerminalSMS failed: inserted=%v err=%v", inserted, err)
	}
	diff := msg.Timestamp.Sub(nowLocal)
	if diff < -5*time.Second || diff > 5*time.Second {
		t.Fatalf("expected repaired timestamp near %s, got %s (diff=%s)",
			nowLocal.Format(time.RFC3339), msg.Timestamp.Format(time.RFC3339), diff)
	}
}

func TestDashboardCountsTodaySMSInLocalTimezone(t *testing.T) {
	origLocal := time.Local
	t.Cleanup(func() { time.Local = origLocal })
	shanghai := time.FixedZone("CST", 8*3600)
	time.Local = shanghai

	nowLocal := time.Now().In(shanghai)
	// Same local calendar day at 00:30 CST, expressed in UTC (which is 16:30 of the previous UTC calendar day!)
	earlyMorningLocal := time.Date(nowLocal.Year(), nowLocal.Month(), nowLocal.Day(), 0, 30, 0, 0, shanghai)
	sameInstantInUTC := earlyMorningLocal.UTC()

	s := &Store{
		sms: []model.SMSMessage{
			{ID: "sms-uk", Sender: "giffgaff", Body: "Early morning UK SMS", Timestamp: sameInstantInUTC},
		},
	}

	dash := s.Dashboard()
	if dash.TodaySMS != 1 {
		t.Fatalf("TodaySMS = %d, want 1 (sms=%s, local today=%s)",
			dash.TodaySMS, sameInstantInUTC.Format(time.RFC3339), nowLocal.Format("2006-01-02"))
	}
}
