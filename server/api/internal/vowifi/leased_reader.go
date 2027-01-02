package vowifi

import (
	"context"
	"errors"
	"sync"
	"time"

	usim "github.com/damonto/wwan-go/sim"
	usimcard "github.com/damonto/wwan-go/sim/card"

	"sms-forwarding/server/api/internal/modem"
)

const onDemandLeaseIdleHold = 12 * time.Second

// simTransmitterFactory abstracts SIMAPDUTransmitter creation so unit tests can inject
// an in-memory APDU responder without physical serial hardware.
type simTransmitterFactory func(devRecID, targetICCID string, session *modem.SlotSession) (usimcard.Transmitter, error)

// leasedUSIMReader implements github.com/damonto/wwan-go/sim/card.Reader with
// detachable, reference-counted SIM card leasing:
//   - During initial Connect(ctx), it uses the pre-acquired cardAuthLease to read EF files
//     and complete the IKEv2 EAP-AKA + IMS SIP AKA challenges.
//   - Immediately after IMS registration succeeds (StatusRegistered), ReleaseCardNow() closes
//     the modem's AT+CCHC logical channel and releases the slot lease once in-flight APDUs complete,
//     so the physical eUICC can switch to other profiles while this IMS tunnel stays resident in memory.
//   - If the carrier later challenges a SIP re-REGISTER (401) or IKEv2 re-auth, Authenticate3G
//     transparently borrows the card on demand through slotAuthScheduler and arms the 12s idle timer
//     ONLY after the in-flight APDU operation finishes.
type leasedUSIMReader struct {
	mgr             *Manager
	devRecID        string
	targetICCID     string
	txFactory       simTransmitterFactory
	onDetached      func(detached bool)
	onSwitchLimited func(err error)

	mu             sync.Mutex
	closed         bool
	inFlight       int
	releasePending bool
	armIdleOnDone  bool
	lease          *cardAuthLease
	tx             usimcard.Transmitter
	inner          *usim.Reader
	idleTimer      *time.Timer
}

func newLeasedUSIMReader(
	mgr *Manager,
	devRecID string,
	targetICCID string,
	initialLease *cardAuthLease,
	txFactory simTransmitterFactory,
	onDetached func(detached bool),
	onSwitchLimited func(err error),
) (*leasedUSIMReader, error) {
	if txFactory == nil {
		txFactory = defaultSIMTransmitterFactory
	}
	l := &leasedUSIMReader{
		mgr:             mgr,
		devRecID:        devRecID,
		targetICCID:     targetICCID,
		txFactory:       txFactory,
		onDetached:      onDetached,
		onSwitchLimited: onSwitchLimited,
	}
	if initialLease != nil {
		l.mu.Lock()
		err := l.attachLeaseLocked(initialLease, false)
		l.mu.Unlock()
		if err != nil {
			initialLease.Release()
			return nil, err
		}
	}
	return l, nil
}

func defaultSIMTransmitterFactory(_, _ string, session *modem.SlotSession) (usimcard.Transmitter, error) {
	if session == nil || !session.IsActive() {
		return nil, errors.New("目标模组插槽当前离线，无法访问 SIM 卡进行 EAP-AKA 鉴权")
	}
	return session.NewSIMAPDUTransmitter(), nil
}

func (l *leasedUSIMReader) attachLeaseLocked(lease *cardAuthLease, armIdleAfterCall bool) error {
	tx, err := l.txFactory(l.devRecID, l.targetICCID, lease.session)
	if err != nil {
		return err
	}
	inner, err := usim.NewReader(tx)
	if err != nil {
		_ = tx.Close()
		return err
	}
	if l.idleTimer != nil {
		l.idleTimer.Stop()
		l.idleTimer = nil
	}
	l.lease = lease
	l.tx = tx
	l.inner = inner
	l.releasePending = false
	l.armIdleOnDone = armIdleAfterCall
	if l.onDetached != nil {
		go l.onDetached(false)
	}
	return nil
}

func (l *leasedUSIMReader) armIdleTimerLocked() {
	if l.idleTimer != nil {
		l.idleTimer.Stop()
	}
	l.idleTimer = time.AfterFunc(onDemandLeaseIdleHold, func() {
		l.ReleaseCardNow()
	})
}

func (l *leasedUSIMReader) finishInFlightCall() {
	l.mu.Lock()
	if l.inFlight > 0 {
		l.inFlight--
	}
	if l.inFlight > 0 {
		l.mu.Unlock()
		return
	}
	shouldRelease := l.releasePending || l.closed
	shouldArmIdle := !shouldRelease && l.armIdleOnDone && l.lease != nil && !l.lease.IsReleased()
	if shouldArmIdle {
		l.armIdleTimerLocked()
	}
	l.mu.Unlock()

	if shouldRelease {
		l.ReleaseCardNow()
	}
}

func (l *leasedUSIMReader) withReader(ctx context.Context, fn func(r *usim.Reader) error) error {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return errors.New("USIM reader is closed")
	}
	if l.inner != nil && l.lease != nil && !l.lease.IsReleased() {
		if l.idleTimer != nil {
			l.idleTimer.Stop()
			l.idleTimer = nil
		}
		l.inFlight++
		r := l.inner
		l.mu.Unlock()
		defer l.finishInFlightCall()
		return fn(r)
	}
	l.mu.Unlock()

	if l.mgr == nil {
		return errors.New("VoWiFi card scheduler unavailable")
	}
	lease, err := l.mgr.acquireCardAuthLease(ctx, l.devRecID, l.targetICCID, false)
	if err != nil {
		if errors.Is(err, errSwitchLimitExceeded) && l.onSwitchLimited != nil {
			go l.onSwitchLimited(err)
		}
		return err
	}

	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		lease.Release()
		return errors.New("USIM reader is closed")
	}
	if l.inner != nil && l.lease != nil && !l.lease.IsReleased() {
		// Another concurrent call already attached a fresh lease.
		lease.Release()
		if l.idleTimer != nil {
			l.idleTimer.Stop()
			l.idleTimer = nil
		}
		l.inFlight++
		r := l.inner
		l.mu.Unlock()
		defer l.finishInFlightCall()
		return fn(r)
	}
	if err := l.attachLeaseLocked(lease, true); err != nil {
		l.mu.Unlock()
		lease.Release()
		return err
	}
	l.inFlight++
	r := l.inner
	l.mu.Unlock()
	defer l.finishInFlightCall()
	return fn(r)
}

// ReleaseCardNow closes the logical APDU channel on the modem and releases the slot scheduler lease
// once any in-flight APDU call finishes, leaving the established IPSec/SIP VoWiFi session running in memory.
func (l *leasedUSIMReader) ReleaseCardNow() {
	l.mu.Lock()
	if l.idleTimer != nil {
		l.idleTimer.Stop()
		l.idleTimer = nil
	}
	if l.inFlight > 0 {
		// Defer physical channel close until the active APDU exchange finishes.
		l.releasePending = true
		l.mu.Unlock()
		return
	}
	l.releasePending = false
	l.armIdleOnDone = false
	tx := l.tx
	lease := l.lease
	l.tx = nil
	l.inner = nil
	l.lease = nil
	wasAttached := tx != nil || lease != nil
	onDetached := l.onDetached
	isClosed := l.closed
	l.mu.Unlock()

	if tx != nil {
		_ = tx.Close()
	}
	if lease != nil {
		lease.Release()
	}
	if wasAttached && !isClosed && onDetached != nil {
		onDetached(true)
	}
}

func (l *leasedUSIMReader) IsDetached() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.lease == nil && !l.closed
}

func (l *leasedUSIMReader) ListApplications(ctx context.Context) ([]usimcard.Application, error) {
	var out []usimcard.Application
	err := l.withReader(ctx, func(r *usim.Reader) error {
		var e error
		out, e = r.ListApplications(ctx)
		return e
	})
	return out, err
}

func (l *leasedUSIMReader) FileAttributes(ctx context.Context, file usimcard.FileRef) (usimcard.FileAttributes, error) {
	var out usimcard.FileAttributes
	err := l.withReader(ctx, func(r *usim.Reader) error {
		var e error
		out, e = r.FileAttributes(ctx, file)
		return e
	})
	return out, err
}

func (l *leasedUSIMReader) ReadTransparent(ctx context.Context, req usimcard.TransparentRead) ([]byte, error) {
	var out []byte
	err := l.withReader(ctx, func(r *usim.Reader) error {
		var e error
		out, e = r.ReadTransparent(ctx, req)
		return e
	})
	return out, err
}

func (l *leasedUSIMReader) ReadRecord(ctx context.Context, req usimcard.RecordRead) ([]byte, error) {
	var out []byte
	err := l.withReader(ctx, func(r *usim.Reader) error {
		var e error
		out, e = r.ReadRecord(ctx, req)
		return e
	})
	return out, err
}

func (l *leasedUSIMReader) Authenticate3G(ctx context.Context, req usimcard.AuthenticateRequest) ([]byte, error) {
	var out []byte
	err := l.withReader(ctx, func(r *usim.Reader) error {
		var e error
		out, e = r.Authenticate3G(ctx, req)
		return e
	})
	return out, err
}

func (l *leasedUSIMReader) SMSPPDownload(ctx context.Context, req usimcard.SMSPPDownloadRequest) (usimcard.SMSPPDownloadResponse, error) {
	var out usimcard.SMSPPDownloadResponse
	err := l.withReader(ctx, func(r *usim.Reader) error {
		var e error
		out, e = r.SMSPPDownload(ctx, req)
		return e
	})
	return out, err
}

func (l *leasedUSIMReader) Close() error {
	l.mu.Lock()
	l.closed = true
	l.mu.Unlock()
	l.ReleaseCardNow()
	return nil
}

// nonClosingUSIMReader delegates USIM APDU operations to the underlying Reader while
// keeping Close() a no-op so Manager retains exclusive lifecycle ownership of leasedUSIMReader.
type nonClosingUSIMReader struct {
	usimcard.Reader
}

func (nonClosingUSIMReader) Close() error { return nil }

