package store

import (
	"testing"
	"time"

	"sms-forwarding/server/api/internal/model"
)

func TestStoreTerminalSMSSnapshotsRecipient(t *testing.T) {
	s := &Store{devices: []model.Device{{ID: "dev-1", DeviceID: "terminal-1", Name: "terminal", PhoneNumber: "+8613800138000"}}}

	message, inserted, err := s.StoreTerminalSMS(model.TerminalSMSRequest{
		DeviceID:          "dev-1",
		TerminalMessageID: "message-1",
		Sender:            "10086",
		Body:              "test",
		Timestamp:         time.Now(),
	})
	if err != nil {
		t.Fatalf("StoreTerminalSMS() error = %v", err)
	}
	if !inserted || message.Recipient != "+8613800138000" {
		t.Fatalf("StoreTerminalSMS() = %#v, inserted=%v", message, inserted)
	}

	s.devices[0].PhoneNumber = "+8613900139000"
	list := s.SMS("", 1, 10)
	if len(list.Items) != 1 || list.Items[0].Recipient != "+8613800138000" {
		t.Fatalf("SMS() recipient changed after device update: %#v", list.Items)
	}
}

func TestSMSPopulatesLegacyRecipientAndSearchesIt(t *testing.T) {
	s := &Store{
		devices: []model.Device{{ID: "dev-1", Name: "terminal", PhoneNumber: "+8613800138000"}},
		sms:     []model.SMSMessage{{ID: "sms-1", DeviceID: "dev-1", DeviceName: "terminal", Sender: "10086", Body: "test", Timestamp: time.Now()}},
	}

	list := s.SMS("13800138000", 1, 10)
	if list.Total != 1 || len(list.Items) != 1 || list.Items[0].Recipient != "+8613800138000" {
		t.Fatalf("SMS() legacy recipient search = %#v", list)
	}
	if s.sms[0].Recipient != "" {
		t.Fatalf("SMS() mutated persisted legacy message: %#v", s.sms[0])
	}
}

func TestMultiProfileEsimIsolatesSMSRecipientByICCID(t *testing.T) {
	s := &Store{
		devices: []model.Device{{
			ID:       "dev-1",
			DeviceID: "terminal-1",
			Name:     "eSIM Slot 1",
			ICCID:    "8901000000000000001",
		}},
		esimProfiles: []model.EsimProfile{
			{
				ID:          "prof-1",
				DeviceID:    "dev-1",
				ICCID:       "8901000000000000001",
				PhoneNumber: "+447700900001",
				State:       "enabled",
				Available:   true,
			},
			{
				ID:          "prof-2",
				DeviceID:    "dev-1",
				ICCID:       "8901000000000000002",
				PhoneNumber: "+64220000002",
				State:       "disabled",
				Available:   true,
			},
		},
		sms: []model.SMSMessage{
			{
				ID:         "sms-legacy-no-iccid",
				DeviceID:   "dev-1",
				DeviceName: "eSIM Slot 1",
				Sender:     "Carrier",
				Body:       "legacy message before iccid column",
				Timestamp:  time.Now().Add(-time.Hour),
			},
		},
	}

	msg1, inserted, err := s.StoreTerminalSMS(model.TerminalSMSRequest{
		DeviceID:          "terminal-1",
		TerminalMessageID: "m-prof-1",
		Sender:            "giffgaff",
		Body:              "Welcome to UK",
		Timestamp:         time.Now(),
	})
	if err != nil || !inserted {
		t.Fatalf("StoreTerminalSMS failed: inserted=%v err=%v", inserted, err)
	}
	if msg1.ICCID != "8901000000000000001" || msg1.Recipient != "+447700900001" {
		t.Fatalf("expected active profile ICCID and phone stamped on ingest, got %+v", msg1)
	}

	// Switch active eSIM profile to prof-2.
	s.devices[0].ICCID = "8901000000000000002"
	s.devices[0].PhoneNumber = "+64220000002"
	s.esimProfiles[0].State = "disabled"
	s.esimProfiles[1].State = "enabled"

	list := s.SMS("", 1, 10)
	if len(list.Items) != 2 {
		t.Fatalf("expected 2 messages, got %d", len(list.Items))
	}
	for _, item := range list.Items {
		switch item.ID {
		case msg1.ID:
			if item.Recipient != "+447700900001" {
				t.Fatalf("prof-1 SMS recipient changed after switching to prof-2: %+v", item)
			}
		case "sms-legacy-no-iccid":
			if item.Recipient != "" {
				t.Fatalf("multi-profile legacy SMS without ICCID falsely inherited prof-2 phone: %+v", item)
			}
		}
	}
}
