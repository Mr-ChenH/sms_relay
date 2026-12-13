package vowifi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"syscall"
	"testing"
	"time"

	ims "github.com/damonto/ims-go"
	imssip "github.com/damonto/ims-go/ims/sip"
	imssms "github.com/damonto/ims-go/ims/sms"
)

func checkFallbackAllowed(err error) bool {
	var checker interface{ AllowSMSChannelFallback() bool }
	if errors.As(err, &checker) {
		return checker.AllowSMSChannelFallback()
	}
	return false
}

func TestIMSPartialSubmissionForbidsCellularFallback(t *testing.T) {
	ctx := context.Background()
	partialErr := &imssms.PartialSubmissionError{
		Err: errors.New("segment 3 SIP 503"),
	}
	sub := ims.SMSSubmission{
		ID:           "sub-partial-1",
		SegmentCount: 3,
		Segments:     []ims.SMSSubmissionSegment{{Index: 0}, {Index: 1}},
	}

	_, handled, err := evaluateIMSSMSSubmission(ctx, sub, partialErr, 50*time.Millisecond)
	if !handled || err == nil {
		t.Fatalf("expected handled error on PartialSubmissionError, got handled=%v err=%v", handled, err)
	}
	if checkFallbackAllowed(err) {
		t.Fatalf("PartialSubmissionError MUST forbid cellular fallback, err=%v", err)
	}

	// Ambiguous transport/IO/unknown errors MUST all fail closed (forbid cellular fallback)
	forbidCases := []struct {
		name string
		err  error
	}{
		{name: "context deadline exceeded", err: context.DeadlineExceeded},
		{name: "unexpected EOF", err: fmt.Errorf("sip exchange: %w", io.ErrUnexpectedEOF)},
		{name: "EOF", err: io.EOF},
		{name: "connection reset by peer", err: fmt.Errorf("read tcp: %w", syscall.ECONNRESET)},
		{name: "connection reset text", err: errors.New("read tcp 10.0.0.1: connection reset by peer")},
		{name: "SIP 408 timeout", err: &imssip.ResponseError{StatusCode: 408, ReasonPhrase: "Request Timeout"}},
		{name: "SIP 504 timeout", err: &imssip.ResponseError{StatusCode: 504, ReasonPhrase: "Server Time-out"}},
		{name: "SMSC response decode failure", err: errors.New("failed decoding SMSC response")},
		{name: "service center response parse error", err: errors.New("invalid service center submit report")},
		{name: "response encoding mismatch", err: errors.New("unexpected response encoding")},
		{name: "substring trap containing not registered", err: errors.New("carrier replied: not registered after submit")},
		{name: "unclassified unknown error", err: errors.New("unexpected tunnel error")},
	}
	for _, tc := range forbidCases {
		_, _, gotErr := evaluateIMSSMSSubmission(ctx, ims.SMSSubmission{}, tc.err, 50*time.Millisecond)
		if gotErr == nil || checkFallbackAllowed(gotErr) {
			t.Fatalf("%s MUST forbid cellular fallback, err=%v", tc.name, gotErr)
		}
	}

	// Explicit pre-submit allowlist errors with zero segments submitted may safely fall back to cellular
	allowCases := []struct {
		name string
		err  error
	}{
		{name: "not registered", err: errors.New("not registered")},
		{name: "endpoint closed", err: errors.New("sending SMS: endpoint is closed")},
		{name: "SIP 403 rejected", err: &imssip.ResponseError{StatusCode: 403, ReasonPhrase: "Forbidden"}},
		{name: "RP error rejected", err: &imssms.RPError{Cause: 21}},
	}
	for _, tc := range allowCases {
		_, _, gotErr := evaluateIMSSMSSubmission(ctx, ims.SMSSubmission{}, tc.err, 50*time.Millisecond)
		if gotErr == nil || !checkFallbackAllowed(gotErr) {
			t.Fatalf("%s should allow cellular fallback, err=%v", tc.name, gotErr)
		}
	}
}

func TestIMSMultipartAcceptanceDeduplicatesSegmentIndex(t *testing.T) {
	ctx := context.Background()
	updates := make(chan ims.SMSSubmissionUpdate, 8)
	// Segment 0 transitions through 3 states; segment 1 fails!
	updates <- ims.SMSSubmissionUpdate{SegmentIndex: 0, SegmentCount: 2, State: ims.SMSAcceptedBySMSC}
	updates <- ims.SMSSubmissionUpdate{SegmentIndex: 0, SegmentCount: 2, State: ims.SMSDelivered}
	updates <- ims.SMSSubmissionUpdate{SegmentIndex: 0, SegmentCount: 2, State: ims.SMSDeliveryCompleted}
	updates <- ims.SMSSubmissionUpdate{SegmentIndex: 1, SegmentCount: 2, State: ims.SMSRejectedBySMSC, RPCause: 38}
	close(updates)

	sub := ims.SMSSubmission{
		ID:           "sub-multipart-1",
		SegmentCount: 2,
		Updates:      updates,
	}
	summary, handled, err := evaluateIMSSMSSubmission(ctx, sub, nil, 200*time.Millisecond)
	if !handled || err == nil {
		t.Fatalf("expected error when segment 1 is rejected even after 3 updates for segment 0; got summary=%q err=%v", summary, err)
	}
	if checkFallbackAllowed(err) {
		t.Fatalf("multipart rejection after segment 0 accepted MUST forbid cellular fallback")
	}

	// Now verify all distinct segments accepted -> succeeds with 2/2
	updatesOK := make(chan ims.SMSSubmissionUpdate, 4)
	updatesOK <- ims.SMSSubmissionUpdate{SegmentIndex: 0, SegmentCount: 2, State: ims.SMSAcceptedBySMSC}
	updatesOK <- ims.SMSSubmissionUpdate{SegmentIndex: 0, SegmentCount: 2, State: ims.SMSDelivered}
	updatesOK <- ims.SMSSubmissionUpdate{SegmentIndex: 1, SegmentCount: 2, State: ims.SMSAcceptedBySMSC}
	close(updatesOK)

	summaryOK, handledOK, errOK := evaluateIMSSMSSubmission(ctx, ims.SMSSubmission{
		ID:           "sub-multipart-ok",
		SegmentCount: 2,
		Updates:      updatesOK,
	}, nil, 200*time.Millisecond)
	if !handledOK || errOK != nil || !strings.Contains(summaryOK, "2/2") {
		t.Fatalf("expected 2/2 success after both distinct segments accepted, got summary=%q err=%v", summaryOK, errOK)
	}
}

func TestIMSUnknownAndUnconfirmedStatesNeverReportSuccess(t *testing.T) {
	ctx := context.Background()

	// 1. SMSSubmitUnknown followed by channel close MUST NOT report success and MUST forbid fallback
	u1 := make(chan ims.SMSSubmissionUpdate, 2)
	u1 <- ims.SMSSubmissionUpdate{SegmentIndex: 0, SegmentCount: 1, State: ims.SMSSubmitUnknown}
	close(u1)
	if summary, handled, err := evaluateIMSSMSSubmission(ctx, ims.SMSSubmission{ID: "sub-unk-1", SegmentCount: 1, Updates: u1}, nil, 100*time.Millisecond); !handled || err == nil || checkFallbackAllowed(err) {
		t.Fatalf("SMSSubmitUnknown must return non-fallback error, got summary=%q handled=%v err=%v fallback=%v", summary, handled, err, checkFallbackAllowed(err))
	}

	// 2. SMSSubmittedToIMS followed by channel close without SMSC acceptance MUST NOT report success
	u2 := make(chan ims.SMSSubmissionUpdate, 2)
	u2 <- ims.SMSSubmissionUpdate{SegmentIndex: 0, SegmentCount: 1, State: ims.SMSSubmittedToIMS}
	close(u2)
	if summary, handled, err := evaluateIMSSMSSubmission(ctx, ims.SMSSubmission{ID: "sub-unk-2", SegmentCount: 1, Updates: u2}, nil, 100*time.Millisecond); !handled || err == nil || checkFallbackAllowed(err) {
		t.Fatalf("unconfirmed channel close must return non-fallback error, got summary=%q handled=%v err=%v fallback=%v", summary, handled, err, checkFallbackAllowed(err))
	}

	// 3. SMSDeliveryFailed MUST NOT allow blind cellular resend
	u3 := make(chan ims.SMSSubmissionUpdate, 2)
	u3 <- ims.SMSSubmissionUpdate{SegmentIndex: 0, SegmentCount: 1, State: ims.SMSDeliveryFailed, RPCause: 41}
	close(u3)
	if summary, handled, err := evaluateIMSSMSSubmission(ctx, ims.SMSSubmission{ID: "sub-fail-3", SegmentCount: 1, Updates: u3}, nil, 100*time.Millisecond); !handled || err == nil || checkFallbackAllowed(err) {
		t.Fatalf("SMSDeliveryFailed must return non-fallback error, got summary=%q handled=%v err=%v fallback=%v", summary, handled, err, checkFallbackAllowed(err))
	}

	// 4. Receipt wait timeout without confirmation MUST NOT report success and MUST forbid fallback
	u4 := make(chan ims.SMSSubmissionUpdate)
	if summary, handled, err := evaluateIMSSMSSubmission(ctx, ims.SMSSubmission{ID: "sub-timeout-4", SegmentCount: 1, Updates: u4}, nil, 25*time.Millisecond); !handled || err == nil || checkFallbackAllowed(err) {
		t.Fatalf("receipt wait timeout must return non-fallback error, got summary=%q handled=%v err=%v fallback=%v", summary, handled, err, checkFallbackAllowed(err))
	}
}
