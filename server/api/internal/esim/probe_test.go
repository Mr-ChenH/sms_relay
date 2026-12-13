package esim

import (
	"context"
	"errors"
	"testing"
	"time"
)

type stubProbeAT struct {
	resp string
	err  error
}

func (s stubProbeAT) ExecAT(_ context.Context, _ string, _ time.Duration) (string, error) {
	return s.resp, s.err
}

func TestProbeCMEErrorClassificationAllowlist(t *testing.T) {
	nonUnsupportedCases := []struct {
		name string
		resp string
		err  error
	}{
		{name: "CME 3 operation not allowed", resp: "\r\n+CME ERROR: 3\r\n"},
		{name: "CME 10 SIM not inserted", resp: "\r\n+CME ERROR: 10\r\n"},
		{name: "CME 14 SIM busy", resp: "\r\n+CME ERROR: 14\r\n"},
		{name: "CME 30 no network service", resp: "\r\n+CME ERROR: 30\r\n"},
		{name: "CME 40 must not prefix-match 4", resp: "\r\n+CME ERROR: 40\r\n"},
		{name: "CME unknown text", resp: "\r\n+CME ERROR: unknown\r\n"},
		{name: "CME operation not allowed text", resp: "\r\n+CME ERROR: operation not allowed\r\n"},
		{name: "context deadline exceeded", err: context.DeadlineExceeded},
	}
	for _, tc := range nonUnsupportedCases {
		client := NewClient(stubProbeAT{resp: tc.resp, err: tc.err})
		err := client.Probe(context.Background())
		if err == nil {
			t.Fatalf("%s: expected probe error, got nil", tc.name)
		}
		if errors.Is(err, ErrAPDUUnsupported) {
			t.Fatalf("%s: MUST NOT be classified as ErrAPDUUnsupported, got %v", tc.name, err)
		}
	}

	unsupportedCases := []struct {
		name string
		resp string
	}{
		{name: "CME 4 operation not supported", resp: "\r\n+CME ERROR: 4\r\n"},
		{name: "CME operation not supported text", resp: "\r\n+CME ERROR: operation not supported\r\n"},
		{name: "bare V.250 ERROR", resp: "\r\nERROR\r\n"},
	}
	for _, tc := range unsupportedCases {
		client := NewClient(stubProbeAT{resp: tc.resp})
		err := client.Probe(context.Background())
		if !errors.Is(err, ErrAPDUUnsupported) {
			t.Fatalf("%s: expected ErrAPDUUnsupported, got %v", tc.name, err)
		}
	}
}
