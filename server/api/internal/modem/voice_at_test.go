package modem

import "testing"

func TestParseCLCCActiveOrIncoming(t *testing.T) {
	cases := []struct {
		name string
		resp string
		want bool
	}{
		{
			name: "empty_ok_means_no_call",
			resp: "\r\nOK\r\n",
			want: false,
		},
		{
			name: "incoming_mt_ringing_stat_4",
			resp: "+CLCC: 1,1,4,0,0,\"+8613800138000\",145\r\n\r\nOK\r\n",
			want: true,
		},
		{
			name: "waiting_mt_call_stat_5",
			resp: "+CLCC: 2,1,5,0,0,\"10010\",129\r\nOK\r\n",
			want: true,
		},
		{
			name: "active_call_stat_0",
			resp: "+CLCC: 1,0,0,0,0,\"10086\",129\r\nOK\r\n",
			want: true,
		},
		{
			name: "disconnecting_stat_6_means_ended",
			resp: "+CLCC: 1,1,6,0,0,\"+8613800138000\",145\r\nOK\r\n",
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseCLCCActiveOrIncoming(tc.resp); got != tc.want {
				t.Fatalf("parseCLCCActiveOrIncoming(%q) = %v, want %v", tc.resp, got, tc.want)
			}
		})
	}

	parsed := parseCLCCCalls("+CLCC: 1,0,0,0,0,\"+8610086\",145\r\nOK\r\n")
	if len(parsed) != 1 || parsed[0].Stat != 0 || parsed[0].Dir != 0 || parsed[0].Number != "+8610086" {
		t.Fatalf("unexpected parseCLCCCalls result: %+v", parsed)
	}
}

func TestIsCellularCallConnectEndAndAsyncURCs(t *testing.T) {
	connectPositive := []string{
		"+COLP: \"10086\",129",
		"VOICE CALL: BEGIN",
		"+MCALL: 1",
		"^CONN:1,0",
		`+CIEV: "call",1`,
		"+CIEV: call,1",
	}
	for _, line := range connectPositive {
		if !isCellularCallConnectURC(line) {
			t.Fatalf("expected %q to be recognized as cellular call-connect URC", line)
		}
		if !isAsyncURCLine(line) {
			t.Fatalf("expected %q to be intercepted by isAsyncURCLine during AT polling", line)
		}
	}

	endPositive := []string{
		"NO CARRIER",
		"BUSY",
		"NO ANSWER",
		"NO DIALTONE",
		"VOICE CALL: END",
		"VOICE CALL: END: 000012",
		"^CEND:1,0,104,16",
		"MISSED_CALL: 01025 +8613800138000",
		"+MCALL: 0",
		`+CIEV: "call",0`,
		"+CIEV: call,0",
	}
	for _, line := range endPositive {
		if !isCellularCallEndURC(line) {
			t.Fatalf("expected %q to be recognized as cellular call-end URC", line)
		}
		if !isAsyncURCLine(line) {
			t.Fatalf("expected %q to be intercepted by isAsyncURCLine during AT polling", line)
		}
	}

	negative := []string{
		"RING",
		`+CLIP: "+8613800138000",145`,
		"+CMTI: \"ME\",1",
	}
	for _, line := range negative {
		if isCellularCallEndURC(line) || isCellularCallConnectURC(line) {
			t.Fatalf("expected %q NOT to match connect/end URC", line)
		}
	}
}
