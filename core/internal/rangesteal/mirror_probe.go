package rangesteal

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/ports"
)

const maxProbeStragglerGrace = 250 * time.Millisecond

var errProbeStragglerCut = errors.New("rangesteal: probe straggler grace cutoff")

func probeStragglerGrace(connectTimeout time.Duration) time.Duration {
	if connectTimeout <= 0 {
		return maxProbeStragglerGrace
	}
	quarter := connectTimeout / 4
	if quarter <= 0 {
		return connectTimeout
	}
	return min(maxProbeStragglerGrace, quarter)
}

func (s *Session) waitProbeTimeoutOrStragglerGrace(
	timerCtx context.Context,
	connectTimeout time.Duration,
	graceDur time.Duration,
	firstHealthyCh <-chan struct{},
	probeCancel context.CancelCauseFunc,
) {
	var (
		timeoutTimer ports.Timer
		timeoutC     <-chan time.Time
	)
	if connectTimeout > 0 {
		timeoutTimer = s.engine.clock.NewTimer(connectTimeout)
		defer timeoutTimer.Stop()
		timeoutC = timeoutTimer.C()
	}

	select {
	case <-timerCtx.Done():
		return
	case <-timeoutC:
		probeCancel(context.DeadlineExceeded)
		return
	case <-firstHealthyCh:
	}

	graceTimer := s.engine.clock.NewTimer(graceDur)
	defer graceTimer.Stop()
	select {
	case <-timerCtx.Done():
		return
	case <-timeoutC:
		probeCancel(context.DeadlineExceeded)
	case <-graceTimer.C():
		probeCancel(errProbeStragglerCut)
	}
}

func (s *Session) probeMirrorBounded(
	ctx context.Context,
	idx int,
	uri string,
	fetchOpts ports.FetchOptions,
	timeout time.Duration,
) mirrorProbeOutcome {
	if timeout <= 0 {
		return s.probeSingleMirror(ctx, idx, uri, fetchOpts)
	}
	probeCtx, probeCancel := context.WithCancelCause(ctx)
	defer probeCancel(nil)

	timerCtx, timerCancel := context.WithCancel(ctx)
	defer timerCancel()

	var out mirrorProbeOutcome
	_ = conc.RunWait(ctx, func(_ context.Context, n *conc.Nursery) error {
		_ = n.Go(func(_ context.Context) error {
			if err := s.engine.clock.Sleep(timerCtx, timeout); err == nil {
				probeCancel(context.DeadlineExceeded)
			}
			return nil
		})
		_ = n.Go(func(_ context.Context) error {
			defer timerCancel()
			out = s.probeSingleMirror(probeCtx, idx, uri, fetchOpts)
			if out.err != nil && errors.Is(context.Cause(probeCtx), context.DeadlineExceeded) && ctx.Err() == nil {
				out.err = context.DeadlineExceeded
			}
			return nil
		})
		return nil
	})
	return out
}

func (s *Session) maybeProbeReadyMirrors(now time.Time) {
	if s.phase != phaseTransferring || s.workerNursery == nil || !s.hasRemainingWork() {
		return
	}
	targets := s.mirrors.claimUnprobedReady(now, s.opts.MaxTries)
	for _, target := range targets {
		s.launchMirrorProbe(target)
	}
}

func (s *Session) launchMirrorProbe(target unprobedMirror) {
	probeCtx := s.ensureMirrorProbeCtx()
	fetchOpts := buildFetchOptions(s.opts, "", "", 0)
	timeout := s.opts.ConnectTimeout.Std()
	s.mirrorProbesInFlight++
	if err := s.workerNursery.Go(func(_ context.Context) error {
		out := s.probeMirrorBounded(probeCtx, target.idx, target.uri, fetchOpts, timeout)
		s.actor.SendControl(&ctrlMirrorProbed{
			mirrorIdx: target.idx,
			mirrorGen: target.gen,
			probeGen:  target.probeGen,
			meta:      out.meta,
			rtt:       out.rtt,
			err:       out.err,
		})
		return nil
	}); err != nil {
		s.mirrorProbesInFlight--
		s.mirrors.clearProbing(target.idx, target.gen)
	}
}

func (s *Session) handleMirrorProbed(msg *ctrlMirrorProbed) {
	if msg == nil {
		return
	}
	if s.mirrorProbesInFlight > 0 {
		s.mirrorProbesInFlight--
	}
	if s.phase == phaseStopping {
		return
	}
	if s.phase == phasePausing || s.phase == phaseErrorFlushing {
		s.maybeStartTerminalFlush()
		return
	}
	if s.isRunCanceled() {
		s.stopOnRunCanceled()
		return
	}
	if msg.mirrorGen != s.mirrors.gen {
		return
	}
	if msg.probeGen != s.mirrors.probeGen {
		s.mirrors.clearProbing(msg.mirrorIdx, msg.mirrorGen)
		if s.phase == phaseTransferring {
			s.scheduleNext()
		}
		return
	}
	if s.phase != phaseTransferring {
		s.mirrors.clearProbing(msg.mirrorIdx, msg.mirrorGen)
		return
	}

	err := msg.err
	if err == nil {
		err = s.validateDynamicMirrorProbe(msg.meta)
	}
	now := s.engine.clock.Now()
	countSession := len(s.activeWorkers) == 0 && !s.mirrors.hasProbedHealthy(now)
	if s.mirrors.applyDynamicProbeOutcome(
		msg.mirrorIdx, msg.mirrorGen, msg.meta, msg.rtt, err, now, s.opts.RetryWait.Std(), countSession,
	) {
		s.publishServerEntries()
	}
	s.scheduleNext()
}

func (s *Session) validateDynamicMirrorProbe(meta ports.ResourceMeta) error {
	if meta.ContentLength != s.totalLength {
		return fmt.Errorf("%w: mirror content-length %d != %d", ports.ErrSourceChanged, meta.ContentLength, s.totalLength)
	}
	if s.rangedMode && !meta.AcceptRanges {
		return ports.ErrUnsupportedRange
	}
	return nil
}

func (s *Session) evictWorkersOnMirror(mirrorIdx int, mirrorGen uint64) {
	for _, id := range s.sortedActiveWorkerIDs() {
		w := s.activeWorkers[id]
		if w != nil && !w.evicted && w.mirrorIdx == mirrorIdx && w.mirrorGen == mirrorGen {
			w.evicted = true
			w.evictReason = evictHotSwap
			w.cancel()
		}
	}
}
