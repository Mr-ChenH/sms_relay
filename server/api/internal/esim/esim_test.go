package esim

import (
	"context"
	"strings"
	"testing"
	"time"
)

type fakeModemAT struct {
	handler func(cmd string) string
}

func (f *fakeModemAT) ExecAT(_ context.Context, cmd string, _ time.Duration) (string, error) {
	return f.handler(cmd), nil
}

func TestGetEIDAndListProfiles(t *testing.T) {
	at := &fakeModemAT{
		handler: func(cmd string) string {
			switch {
			case strings.HasPrefix(cmd, "AT+CCHO="):
				return "2\r\nOK\r\n" // Test bare numeric channel response quirk on ML307
			case strings.HasPrefix(cmd, "AT+CCHC="):
				return "OK\r\n"
			case strings.Contains(cmd, "BF3E035C015A"):
				// BF3E 12 5A 10 89086030202200000023000178093010 + SW 9000
				payload := "BF3E125A10890860302022000000230001780930109000"
				return `+CGLA: ` + "46" + `,"` + payload + `"` + "\r\nOK\r\n"
			case strings.Contains(cmd, "BF2D095C07"):
				// Build 1 enabled profile: ICCID 89636626000100558682 -> BCD 98366662001000556828
				var entry []byte
				iccidBCD, _ := ICCIDToBCD("89636626000100558682")
				entry = AppendTLV(entry, 0x5A, iccidBCD)
				entry = AppendTLV(entry, 0x9F70, []byte{0x01})
				entry = AppendTLV(entry, 0x90, []byte("US PayGo"))
				entry = AppendTLV(entry, 0x91, []byte("T-Mobile"))
				entry = AppendTLV(entry, 0x92, []byte("Ultra"))
				e3 := AppendTLV(nil, 0xE3, entry)
				a0 := AppendTLV(nil, 0xA0, e3)
				bf2d := AppendTLV(nil, 0xBF2D, a0)
				bf2d = append(bf2d, 0x90, 0x00)
				hexStr := BytesToHex(bf2d)
				return `+CGLA: 0,"` + hexStr + `"` + "\r\nOK\r\n"
			default:
				return "OK\r\n"
			}
		},
	}

	client := NewClient(at)
	eid, err := client.GetEID(context.Background())
	if err != nil || eid != "89086030202200000023000178093010" {
		t.Fatalf("unexpected EID: %q, err=%v", eid, err)
	}

	profiles, err := client.ListProfiles(context.Background())
	if err != nil || len(profiles) != 1 {
		t.Fatalf("unexpected profiles: %+v, err=%v", profiles, err)
	}
	p := profiles[0]
	if p.ICCID != "89636626000100558682" || p.State != "enabled" || p.Nickname != "US PayGo" || p.ServiceProviderName != "T-Mobile" {
		t.Fatalf("unexpected parsed profile: %+v", p)
	}
}
