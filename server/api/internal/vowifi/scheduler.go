package vowifi

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"sms-forwarding/server/api/internal/modem"
)

const (
	switchLimitWindow         = 15 * time.Minute
	maxAutoSwitchesPerLine15m = 3
	maxAutoSwitchesPerSlot15m = 10
	defaultAnchorRestoreDelay = 1200 * time.Millisecond
)

var errSwitchLimitExceeded = errors.New("检测到 15 分钟内频繁自动切卡鉴权（疑似运营商互踢或网络异常），已触发护卡熔断暂停自动切卡；已在线的号码不受影响，点击「连接」可手动解除")

type cardAuthLease struct {
	scheduler   *slotAuthScheduler
	devRecID    string
	targetICCID string
	session     *modem.SlotSession
	released    atomic.Bool
	once        sync.Once
}

func (l *cardAuthLease) IsReleased() bool {
	return l == nil || l.released.Load()
}

func (l *cardAuthLease) Release() {
	if l == nil {
		return
	}
	l.once.Do(func() {
		l.released.Store(true)
		if l.session != nil {
			l.session.ReleaseAuthCardHold()
		}
		if l.scheduler != nil {
			l.scheduler.onLeaseReleased(l)
		}
	})
}

type cardAuthWaiter struct {
	ctx         context.Context
	targetICCID string
	normICCID   string
	manual      bool
	grantCh     chan *cardAuthLease
	errCh       chan error
}

// slotAuthScheduler coordinates exclusive, time-shared eUICC card access for a single physical
// modem slot so multiple eSIM profiles can authenticate VoWiFi one by one without colliding,
// protects eUICC NVRAM with a 15-minute rolling switch circuit breaker, and automatically
// restores the user's cellular anchor profile once all pending VoWiFi authentications finish.
type slotAuthScheduler struct {
	mgr      *Manager
	devRecID string

	busyAtomic atomic.Bool
	stopCh     chan struct{}
	stopOnce   sync.Once

	mu                  sync.Mutex
	stopped             bool
	activeLease         *cardAuthLease
	switching           bool
	waiters             []*cardAuthWaiter
	borrowing           bool
	switchedAway        bool
	preBorrowICCID      string
	manualOverrideICCID string
	slotSwitchHistory   []time.Time
	lineSwitchHistory   map[string][]time.Time
	anchorTimer         *time.Timer
	anchorRestoreDelay  time.Duration
	wakeCh              chan struct{}
}

func newSlotAuthScheduler(mgr *Manager, devRecID string) *slotAuthScheduler {
	delay := defaultAnchorRestoreDelay
	if mgr != nil && mgr.anchorRestoreDelay > 0 {
		delay = mgr.anchorRestoreDelay
	}
	s := &slotAuthScheduler{
		mgr:                mgr,
		devRecID:           devRecID,
		stopCh:             make(chan struct{}),
		lineSwitchHistory:  make(map[string][]time.Time),
		anchorRestoreDelay: delay,
		wakeCh:             make(chan struct{}, 1),
	}
	go s.loop()
	return s
}

func (s *slotAuthScheduler) syncBusyFlagLocked() {
	s.busyAtomic.Store(!s.stopped && (s.borrowing || s.switching || s.activeLease != nil || len(s.waiters) > 0))
}

// IsBusy reports lock-freely whether this slot is currently borrowing, switching, or queued for VoWiFi card auth.
func (s *slotAuthScheduler) IsBusy() bool {
	if s == nil {
		return false
	}
	return s.busyAtomic.Load()
}

func (s *slotAuthScheduler) Stop() {
	if s == nil {
		return
	}
	s.stopOnce.Do(func() {
		s.mu.Lock()
		s.stopped = true
		if s.anchorTimer != nil {
			s.anchorTimer.Stop()
			s.anchorTimer = nil
		}
		waiters := s.waiters
		s.waiters = nil
		s.borrowing = false
		s.switchedAway = false
		s.preBorrowICCID = ""
		s.syncBusyFlagLocked()
		s.mu.Unlock()

		for _, w := range waiters {
			select {
			case w.errCh <- context.Canceled:
			default:
			}
		}
		close(s.stopCh)
	})
}

func (s *slotAuthScheduler) signal() {
	select {
	case s.wakeCh <- struct{}{}:
	default:
	}
}

func (s *slotAuthScheduler) ResetSwitchLimit(iccid string) {
	norm := normalizeVoWiFiICCID(iccid)
	s.mu.Lock()
	if norm != "" {
		delete(s.lineSwitchHistory, norm)
	}
	s.slotSwitchHistory = nil
	s.mu.Unlock()
}

func (s *slotAuthScheduler) ClearManualAnchorOverride() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.manualOverrideICCID = ""
	s.mu.Unlock()
}

// OnManualProfileSwitched notifies the scheduler that the user explicitly switched the physical eUICC profile,
// canceling any pending anchor-restore timer so the user's manual selection is never yanked back.
func (s *slotAuthScheduler) OnManualProfileSwitched(newICCID string) {
	if s == nil {
		return
	}
	clean := strings.TrimSpace(newICCID)
	s.mu.Lock()
	if s.anchorTimer != nil {
		s.anchorTimer.Stop()
		s.anchorTimer = nil
	}
	if clean != "" {
		s.manualOverrideICCID = clean
	}
	if !s.switching && s.activeLease == nil && len(s.waiters) == 0 {
		s.borrowing = false
		s.switchedAway = false
		s.preBorrowICCID = ""
	} else if clean != "" {
		s.preBorrowICCID = clean
	}
	s.syncBusyFlagLocked()
	s.mu.Unlock()
}

func (s *slotAuthScheduler) IsQueued(iccid string) bool {
	norm := normalizeVoWiFiICCID(iccid)
	if norm == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, w := range s.waiters {
		if w.normICCID == norm && w.ctx.Err() == nil {
			return true
		}
	}
	return false
}

func (s *slotAuthScheduler) Acquire(ctx context.Context, targetICCID string, manual bool) (*cardAuthLease, error) {
	norm := normalizeVoWiFiICCID(targetICCID)
	if norm == "" {
		return nil, errors.New("目标 SIM / eSIM ICCID 为空，无法申请鉴权")
	}
	if manual {
		s.ResetSwitchLimit(norm)
	}
	w := &cardAuthWaiter{
		ctx:         ctx,
		targetICCID: strings.TrimSpace(targetICCID),
		normICCID:   norm,
		manual:      manual,
		grantCh:     make(chan *cardAuthLease, 1),
		errCh:       make(chan error, 1),
	}
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return nil, context.Canceled
	}
	if s.anchorTimer != nil {
		s.anchorTimer.Stop()
		s.anchorTimer = nil
	}
	s.waiters = append(s.waiters, w)
	isQueuedBehindAnother := s.activeLease != nil || s.switching || len(s.waiters) > 1
	s.syncBusyFlagLocked()
	s.mu.Unlock()

	if isQueuedBehindAnother && s.mgr != nil {
		s.mgr.markLineAuthQueued(s.devRecID, targetICCID, true)
	}
	s.signal()

	select {
	case lease := <-w.grantCh:
		if s.mgr != nil {
			s.mgr.markLineAuthQueued(s.devRecID, targetICCID, false)
		}
		return lease, nil
	case err := <-w.errCh:
		if s.mgr != nil {
			s.mgr.markLineAuthQueued(s.devRecID, targetICCID, false)
		}
		return nil, err
	case <-ctx.Done():
		s.removeWaiter(w)
		if s.mgr != nil {
			s.mgr.markLineAuthQueued(s.devRecID, targetICCID, false)
		}
		return nil, ctx.Err()
	}
}

func (s *slotAuthScheduler) removeWaiter(target *cardAuthWaiter) {
	s.mu.Lock()
	for i, w := range s.waiters {
		if w == target {
			s.waiters = append(s.waiters[:i], s.waiters[i+1:]...)
			break
		}
	}
	empty := s.activeLease == nil && !s.switching && len(s.waiters) == 0
	needRestore := empty && s.borrowing
	s.syncBusyFlagLocked()
	s.mu.Unlock()
	if needRestore {
		s.scheduleAnchorRestore(0)
	}
}

func (s *slotAuthScheduler) onLeaseReleased(lease *cardAuthLease) {
	s.mu.Lock()
	if s.activeLease == lease {
		s.activeLease = nil
	}
	hasWaiters := len(s.waiters) > 0
	needRestore := !hasWaiters && !s.switching && s.borrowing
	s.syncBusyFlagLocked()
	s.mu.Unlock()

	if hasWaiters {
		s.signal()
	} else if needRestore {
		s.scheduleAnchorRestore(0)
	}
}

func (s *slotAuthScheduler) scheduleAnchorRestore(overrideDelay time.Duration) {
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return
	}
	if s.anchorTimer != nil {
		s.anchorTimer.Stop()
	}
	delay := s.anchorRestoreDelay
	if overrideDelay > 0 {
		delay = overrideDelay
	}
	s.anchorTimer = time.AfterFunc(delay, func() {
		s.tryRestoreAnchor()
	})
	s.mu.Unlock()
}

func (s *slotAuthScheduler) loop() {
	root := context.Background()
	if s.mgr != nil && s.mgr.root != nil {
		root = s.mgr.root
	}
	for {
		select {
		case <-root.Done():
			return
		case <-s.stopCh:
			return
		case <-s.wakeCh:
			s.dispatchNext()
		}
	}
}

func (s *slotAuthScheduler) dispatchNext() {
	for {
		// Query Store/Modem state OUTSIDE s.mu so s.mu never nests over Store.mu or r.mu.
		curPhysicalICCID := ""
		busyReason := ""
		if s.mgr != nil {
			curPhysicalICCID = s.mgr.currentSlotICCID(s.devRecID)
			busyReason = s.mgr.slotCardBusyReason(s.devRecID)
		}
		curNorm := normalizeVoWiFiICCID(curPhysicalICCID)

		s.mu.Lock()
		if s.stopped {
			s.mu.Unlock()
			return
		}
		// Prune canceled waiters first
		kept := s.waiters[:0]
		for _, w := range s.waiters {
			if w.ctx.Err() == nil {
				kept = append(kept, w)
			}
		}
		s.waiters = kept

		if s.activeLease != nil || s.switching || len(s.waiters) == 0 {
			needRestore := s.activeLease == nil && !s.switching && len(s.waiters) == 0 && s.borrowing
			s.syncBusyFlagLocked()
			s.mu.Unlock()
			if needRestore {
				s.scheduleAnchorRestore(0)
			}
			return
		}

		// Defer card borrowing if slot is temporarily busy with LPA eSIM download, keepalive run, or active cellular call
		if busyReason != "" {
			s.syncBusyFlagLocked()
			s.mu.Unlock()
			time.AfterFunc(2*time.Second, s.signal)
			return
		}

		// Pick best waiter:
		//   1. Manual user Connect request matching current physical ICCID
		//   2. Any waiter matching current physical ICCID (0 profile switches!)
		//   3. Manual user Connect request
		//   4. Earliest FIFO waiter
		bestIdx := 0
		bestScore := -1
		for idx, w := range s.waiters {
			score := 0
			if curNorm != "" && w.normICCID == curNorm {
				score += 2
			}
			if w.manual {
				score += 1
			}
			if score > bestScore {
				bestScore = score
				bestIdx = idx
			}
		}

		w := s.waiters[bestIdx]
		s.waiters = append(s.waiters[:bestIdx], s.waiters[bestIdx+1:]...)
		if !s.borrowing {
			s.borrowing = true
			s.switchedAway = false
			s.preBorrowICCID = curPhysicalICCID
		}
		needSwitch := curNorm == "" || w.normICCID != curNorm
		if needSwitch && !w.manual && !s.allowAutoSwitchLocked(w.normICCID, time.Now()) {
			s.syncBusyFlagLocked()
			s.mu.Unlock()
			w.errCh <- errSwitchLimitExceeded
			continue
		}
		s.switching = true
		s.syncBusyFlagLocked()
		s.mu.Unlock()

		var (
			sess         *modem.SlotSession
			holdAcquired bool
			switchErr    error
		)
		if s.mgr != nil {
			sess, holdAcquired, switchErr = s.mgr.acquireAndEnsureSlotForAuth(w.ctx, s.devRecID, w.targetICCID, needSwitch)
		}
		if switchErr == nil && s.mgr != nil && !s.mgr.hasCustomCardBackend() && (sess == nil || !sess.IsActive()) {
			if holdAcquired && sess != nil {
				sess.ReleaseAuthCardHold()
				holdAcquired = false
			}
			switchErr = errors.New("目标模组插槽当前离线，无法访问 SIM 卡进行 EAP-AKA 鉴权")
		}

		postErrNorm := ""
		if switchErr != nil && needSwitch && s.mgr != nil {
			postErrNorm = normalizeVoWiFiICCID(s.mgr.currentSlotICCID(s.devRecID))
		}

		s.mu.Lock()
		s.switching = false
		if switchErr != nil {
			if holdAcquired && sess != nil {
				sess.ReleaseAuthCardHold()
				holdAcquired = false
			}
			if needSwitch && postErrNorm != "" && postErrNorm != normalizeVoWiFiICCID(s.preBorrowICCID) {
				s.switchedAway = true
			}
			s.syncBusyFlagLocked()
			s.mu.Unlock()
			w.errCh <- switchErr
			continue
		}
		if needSwitch {
			s.switchedAway = true
			if !w.manual {
				s.recordAutoSwitchLocked(w.normICCID, time.Now())
			}
		}
		if w.ctx.Err() != nil {
			if holdAcquired && sess != nil {
				sess.ReleaseAuthCardHold()
				holdAcquired = false
			}
			s.syncBusyFlagLocked()
			s.mu.Unlock()
			continue
		}
		if sess != nil && !holdAcquired {
			sess.AcquireAuthCardHold()
		}
		lease := &cardAuthLease{
			scheduler:   s,
			devRecID:    s.devRecID,
			targetICCID: w.targetICCID,
			session:     sess,
		}
		s.activeLease = lease
		s.syncBusyFlagLocked()
		s.mu.Unlock()

		w.grantCh <- lease
		return
	}
}

func (s *slotAuthScheduler) allowAutoSwitchLocked(normICCID string, now time.Time) bool {
	cutoff := now.Add(-switchLimitWindow)
	s.slotSwitchHistory = pruneTimesAfter(s.slotSwitchHistory, cutoff)
	if len(s.slotSwitchHistory) >= maxAutoSwitchesPerSlot15m {
		return false
	}
	lineHist := pruneTimesAfter(s.lineSwitchHistory[normICCID], cutoff)
	s.lineSwitchHistory[normICCID] = lineHist
	return len(lineHist) < maxAutoSwitchesPerLine15m
}

func (s *slotAuthScheduler) recordAutoSwitchLocked(normICCID string, now time.Time) {
	cutoff := now.Add(-switchLimitWindow)
	s.slotSwitchHistory = append(pruneTimesAfter(s.slotSwitchHistory, cutoff), now)
	s.lineSwitchHistory[normICCID] = append(pruneTimesAfter(s.lineSwitchHistory[normICCID], cutoff), now)
}

func pruneTimesAfter(items []time.Time, cutoff time.Time) []time.Time {
	out := items[:0]
	for _, ts := range items {
		if !ts.Before(cutoff) {
			out = append(out, ts)
		}
	}
	return out
}

func (s *slotAuthScheduler) tryRestoreAnchor() {
	if s.mgr == nil {
		return
	}
	s.mu.Lock()
	if s.stopped || s.activeLease != nil || s.switching || len(s.waiters) > 0 || !s.borrowing {
		s.syncBusyFlagLocked()
		s.mu.Unlock()
		return
	}
	preBorrow := s.preBorrowICCID
	switchedAway := s.switchedAway
	manualOverride := s.manualOverrideICCID
	s.mu.Unlock()

	if busyReason := s.mgr.slotCardBusyReason(s.devRecID); busyReason != "" {
		s.scheduleAnchorRestore(2 * time.Second)
		return
	}
	targetAnchor := s.mgr.desiredCellularAnchorICCID(s.devRecID, preBorrow, manualOverride, switchedAway)
	curPhysical := s.mgr.currentSlotICCID(s.devRecID)
	needRestore := targetAnchor != "" && normalizeVoWiFiICCID(targetAnchor) != normalizeVoWiFiICCID(curPhysical)

	s.mu.Lock()
	if s.stopped || s.activeLease != nil || s.switching || len(s.waiters) > 0 || !s.borrowing {
		s.syncBusyFlagLocked()
		s.mu.Unlock()
		return
	}
	if !needRestore {
		s.borrowing = false
		s.switchedAway = false
		s.preBorrowICCID = ""
		s.syncBusyFlagLocked()
		s.mu.Unlock()
		return
	}
	s.switching = true
	s.syncBusyFlagLocked()
	s.mu.Unlock()

	ctx, cancel := context.WithTimeout(s.mgr.baseContext(), 90*time.Second)
	err := s.mgr.switchSlotToAnchorProfile(ctx, s.devRecID, targetAnchor)
	cancel()

	s.mu.Lock()
	s.switching = false
	hasWaiters := len(s.waiters) > 0
	retryRestore := false
	if err == nil {
		if !hasWaiters && s.activeLease == nil {
			s.borrowing = false
			s.switchedAway = false
			s.preBorrowICCID = ""
		}
	} else {
		// Keep preBorrowICCID intact on transient restore failure so the cellular anchor is never forgotten!
		if !hasWaiters && s.activeLease == nil && !s.stopped {
			retryRestore = true
		}
	}
	s.syncBusyFlagLocked()
	s.mu.Unlock()

	if err == nil {
		if dev, ok := s.mgr.store.FindDevice(s.devRecID); ok {
			label := s.mgr.profileDisplayLabel(dev.ID, targetAnchor)
			s.mgr.logDevice(dev.DeviceID, "info", fmt.Sprintf("VoWiFi 借卡鉴权队列已完成，实体 eSIM 已自动归位至蜂窝驻网主卡: %s", firstNonEmpty(label, targetAnchor)))
		}
	} else if dev, ok := s.mgr.store.FindDevice(s.devRecID); ok {
		s.mgr.logDevice(dev.DeviceID, "warn", fmt.Sprintf("自动归还蜂窝主卡 (%s) 暂未成功，稍后将自动重试: %v", targetAnchor, err))
	}

	if hasWaiters {
		s.signal()
	} else if retryRestore {
		s.scheduleAnchorRestore(5 * time.Second)
	}
}
