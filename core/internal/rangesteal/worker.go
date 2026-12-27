package rangesteal

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/interval"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

type probeInput struct {
	probeGen           uint64
	mirrorGen          uint64
	uris               []string
	opts               option.EffectiveTaskOptions
	fetchOpts          ports.FetchOptions
	priorProgress      task.TaskProgress
	forceResetProgress bool
}

func (s *Session) launchProbe() {
	if s.probeActive || s.workerNursery == nil {
		return
	}
	s.probeGen++
	probeCtx, probeCancel := context.WithCancel(s.workerNursery.Context())
	s.probeActive = true
	s.probeCancel = probeCancel
	in := probeInput{
		probeGen:           s.probeGen,
		mirrorGen:          s.mirrors.gen,
		uris:               s.mirrors.urisCopy(),
		opts:               s.opts.Clone(),
		fetchOpts:          buildFetchOptions(s.opts, "", "", 0),
		priorProgress:      s.task.Progress.Clone(),
		forceResetProgress: s.priorProgressWiped.Load(),
	}
	if err := s.workerNursery.Go(func(_ context.Context) error {
		defer probeCancel()
		msg := s.executeProbe(probeCtx, in)
		if !s.actor.SendControl(&msg) {
			closeSinkBestEffort(msg.sink)
		}
		return nil
	}); err != nil {
		probeCancel()
		s.probeActive = false
		s.probeCancel = nil
	}
}

func (s *Session) executeProbe(ctx context.Context, in probeInput) ctrlProbeDone {
	meta, primaryIdx, outcomes, err := s.probeMirrorsWithRetry(ctx, in)
	if err != nil {
		return ctrlProbeDone{probeGen: in.probeGen, mirrorGen: in.mirrorGen, probeOutcomes: outcomes, err: err}
	}
	if meta.ContentLength < task.UnknownLength {
		return ctrlProbeDone{
			probeGen:      in.probeGen,
			mirrorGen:     in.mirrorGen,
			primaryIdx:    primaryIdx,
			probeOutcomes: outcomes,
			err:           fmt.Errorf("%w: invalid content-length %d", ports.ErrFatalRemote, meta.ContentLength),
		}
	}
	targetDest, partDest, err := resolveTargetAndPartDest(
		&s.task, in.uris, in.opts, meta, s.engine.cfg.PartSuffix, s.engine.flavor,
	)
	if err != nil {
		return ctrlProbeDone{probeGen: in.probeGen, mirrorGen: in.mirrorGen, primaryIdx: primaryIdx, probeOutcomes: outcomes, err: err}
	}
	initialSegs, validatorReset := resolveInitialSegments(in.priorProgress, meta, in.opts.Continue)
	prep, err := prepareWorkDirAndCheckSpace(
		s.engine.fs, s.workDir, partDest, meta.ContentLength, initialSegs, validatorReset,
	)
	if prep.partWiped {
		s.priorProgressWiped.Store(true)
	}
	if err != nil {
		return ctrlProbeDone{probeGen: in.probeGen, mirrorGen: in.mirrorGen, primaryIdx: primaryIdx, probeOutcomes: outcomes, partWiped: prep.partWiped, err: err}
	}
	initialSegs = prep.resolvedSegs
	resetProgress := validatorReset || prep.partReset || in.forceResetProgress
	if err := ctx.Err(); err != nil {
		return ctrlProbeDone{probeGen: in.probeGen, mirrorGen: in.mirrorGen, primaryIdx: primaryIdx, probeOutcomes: outcomes, partWiped: prep.partWiped, err: err}
	}
	if err := s.emitResolvedMetadata(ctx, targetDest, meta, initialSegs, resetProgress); err != nil {
		return ctrlProbeDone{probeGen: in.probeGen, mirrorGen: in.mirrorGen, primaryIdx: primaryIdx, probeOutcomes: outcomes, partWiped: prep.partWiped, err: err}
	}
	if err := ctx.Err(); err != nil {
		return ctrlProbeDone{probeGen: in.probeGen, mirrorGen: in.mirrorGen, primaryIdx: primaryIdx, probeOutcomes: outcomes, partWiped: prep.partWiped, err: err}
	}
	s.cb.OnStateHint(task.StateActive)

	sink, err := s.engine.sinkFactory.OpenSink(ctx, ports.DiskSinkConfig{
		Dir:          s.workDir,
		Dest:         partDest,
		TotalLength:  meta.ContentLength,
		Preallocate:  meta.ContentLength > 0,
		OnAckFlushed: s.onAckFlushed,
	})
	if err != nil {
		return ctrlProbeDone{probeGen: in.probeGen, mirrorGen: in.mirrorGen, primaryIdx: primaryIdx, probeOutcomes: outcomes, partWiped: prep.partWiped, err: err}
	}
	if err := ctx.Err(); err != nil {
		closeSinkBestEffort(sink)
		return ctrlProbeDone{probeGen: in.probeGen, mirrorGen: in.mirrorGen, primaryIdx: primaryIdx, probeOutcomes: outcomes, partWiped: prep.partWiped, err: err}
	}
	return ctrlProbeDone{
		probeGen:      in.probeGen,
		mirrorGen:     in.mirrorGen,
		meta:          meta,
		primaryIdx:    primaryIdx,
		targetDest:    targetDest,
		partDest:      partDest,
		initialSegs:   initialSegs,
		sink:          sink,
		probeOutcomes: outcomes,
		partWiped:     prep.partWiped,
	}
}

func (s *Session) emitResolvedMetadata(
	ctx context.Context,
	targetDest pathalg.LocalRootedDest,
	meta ports.ResourceMeta,
	initialSegs interval.Set,
	resetProgress bool,
) error {
	resolved := ports.ResolvedMetadata{
		Name:        targetDest.Base(),
		TotalLength: meta.ContentLength,
		Files: []task.TaskFile{
			{
				Index:           1,
				RelPath:         targetDest,
				Length:          meta.ContentLength,
				CompletedLength: initialSegs.TotalCovered(),
				Selected:        true,
			},
		},
		ETag:          meta.ETag,
		LastModified:  meta.LastModified,
		AcceptRanges:  meta.AcceptRanges,
		ResetProgress: resetProgress,
	}
	return s.cb.OnMetadataResolved(ctx, resolved)
}

func (s *Session) probeMirrorsWithRetry(
	ctx context.Context,
	in probeInput,
) (ports.ResourceMeta, int, []mirrorProbeOutcome, error) {
	dead := make([]bool, len(in.uris))
	permanentByIdx := make(map[int]mirrorProbeOutcome)
	for attempt := 1; ; attempt++ {
		meta, primaryIdx, roundOutcomes, roundTransient, roundExpired, roundFatal, err := s.probeOneRound(ctx, in, dead, permanentByIdx)
		if err == nil {
			merged := mergeProbeOutcomes(len(in.uris), permanentByIdx, roundOutcomes)
			return meta, primaryIdx, merged, nil
		}
		if ctx.Err() != nil {
			return ports.ResourceMeta{}, -1, mergeProbeOutcomes(len(in.uris), permanentByIdx, nil), ctx.Err()
		}
		if roundTransient == nil {
			merged := mergeProbeOutcomes(len(in.uris), permanentByIdx, roundOutcomes)
			return ports.ResourceMeta{}, -1, merged, terminalProbeError(len(in.uris), permanentByIdx, roundExpired, roundFatal, err)
		}
		if in.opts.MaxTries > 0 && attempt >= in.opts.MaxTries {
			return ports.ResourceMeta{}, -1, mergeProbeOutcomes(len(in.uris), permanentByIdx, roundOutcomes), roundTransient
		}
		backoff := computeBackoff(in.opts.RetryWait.Std(), attempt, roundTransient)
		if sleepErr := s.engine.clock.Sleep(ctx, backoff); sleepErr != nil {
			return ports.ResourceMeta{}, -1, mergeProbeOutcomes(len(in.uris), permanentByIdx, roundOutcomes), sleepErr
		}
	}
}

func terminalProbeError(
	totalMirrors int,
	permanentByIdx map[int]mirrorProbeOutcome,
	roundExpired, roundFatal, fallback error,
) error {
	var fatalErr error
	for i := range totalMirrors {
		r, ok := permanentByIdx[i]
		if !ok || r.err == nil {
			continue
		}
		if errors.Is(r.err, ports.ErrLinkExpired) {
			return r.err
		}
		if fatalErr == nil {
			fatalErr = r.err
		}
	}
	if roundExpired != nil {
		return roundExpired
	}
	if fatalErr != nil {
		return fatalErr
	}
	if roundFatal != nil {
		return roundFatal
	}
	return fallback
}

func preferEarlierTransient(cur, cand error) error {
	if cur == nil {
		return cand
	}
	if retryAfterOf(cand) < retryAfterOf(cur) {
		return cand
	}
	return cur
}

func retryAfterOf(err error) time.Duration {
	if re, ok := errors.AsType[*ports.RemoteError](err); ok && re.RetryAfter > 0 {
		return re.RetryAfter
	}
	return 0
}

func (s *Session) probeOneRound(
	ctx context.Context,
	in probeInput,
	dead []bool,
	permanentByIdx map[int]mirrorProbeOutcome,
) (meta ports.ResourceMeta, primaryIdx int, roundOutcomes []mirrorProbeOutcome, transientErr, expiredErr, fatalErr, lastErr error) {
	active := collectActiveIndices(len(in.uris), dead)
	if len(active) == 0 {
		return ports.ResourceMeta{}, -1, nil, nil, nil, nil, ports.ErrFatalRemote
	}
	if len(active) == 1 {
		roundOutcomes = []mirrorProbeOutcome{
			s.probeMirrorBounded(ctx, active[0], in.uris[active[0]], in.fetchOpts, in.opts.ConnectTimeout.Std()),
		}
	} else {
		roundOutcomes = s.probeMirrorsConcurrent(ctx, in, active)
	}
	if ctx.Err() != nil {
		return ports.ResourceMeta{}, -1, nil, nil, nil, nil, ctx.Err()
	}

	var succeeded []int
	for slot, r := range roundOutcomes {
		if r.err == nil {
			succeeded = append(succeeded, slot)
			continue
		}
		lastErr = r.err
		switch {
		case errors.Is(r.err, ports.ErrLinkExpired):
			dead[r.index] = true
			permanentByIdx[r.index] = r
			if expiredErr == nil {
				expiredErr = r.err
			}
		case isPermanentMirrorError(r.err):
			dead[r.index] = true
			permanentByIdx[r.index] = r
			if fatalErr == nil {
				fatalErr = r.err
			}
		default:
			transientErr = preferEarlierTransient(transientErr, r.err)
		}
	}
	if len(succeeded) == 0 {
		if lastErr == nil {
			lastErr = ports.ErrFatalRemote
		}
		return ports.ResourceMeta{}, -1, roundOutcomes, transientErr, expiredErr, fatalErr, lastErr
	}

	primarySlot := selectPrimaryProbeSlot(roundOutcomes, succeeded, in.priorProgress, in.opts.Continue)
	primary := roundOutcomes[primarySlot]
	validateMirrorCompatibility(roundOutcomes, succeeded, primary, dead, permanentByIdx)
	return primary.meta, primary.index, roundOutcomes, nil, nil, nil, nil
}

func collectActiveIndices(n int, dead []bool) []int {
	active := make([]int, 0, n)
	for i := range n {
		if !dead[i] {
			active = append(active, i)
		}
	}
	return active
}

func (s *Session) probeSingleMirror(ctx context.Context, idx int, uri string, fetchOpts ports.FetchOptions) mirrorProbeOutcome {
	start := s.engine.clock.Now()
	meta, err := s.engine.fetcher.Probe(ctx, []string{uri}, fetchOpts)
	rtt := max(s.engine.clock.Since(start), time.Duration(0))
	if err == nil && meta.ContentLength < task.UnknownLength {
		err = fmt.Errorf("%w: invalid content-length %d", ports.ErrFatalRemote, meta.ContentLength)
	}
	return mirrorProbeOutcome{index: idx, meta: meta, rtt: rtt, err: err}
}

func (s *Session) probeMirrorsConcurrent(
	ctx context.Context,
	in probeInput,
	activeIndices []int,
) []mirrorProbeOutcome {
	results := make([]mirrorProbeOutcome, len(activeIndices))
	probeCtx, probeCancel := context.WithCancelCause(ctx)
	defer probeCancel(nil)

	timerCtx, timerCancel := context.WithCancel(ctx)
	defer timerCancel()

	firstHealthyCh := make(chan struct{}, 1)
	connectTimeout := in.opts.ConnectTimeout.Std()
	graceDur := probeStragglerGrace(connectTimeout)

	_ = conc.RunWait(ctx, func(_ context.Context, outer *conc.Nursery) error {
		_ = outer.Go(func(_ context.Context) error {
			s.waitProbeTimeoutOrStragglerGrace(timerCtx, connectTimeout, graceDur, firstHealthyCh, probeCancel)
			return nil
		})
		_ = outer.Go(func(_ context.Context) error {
			defer timerCancel()
			_ = conc.RunWait(probeCtx, func(pCtx context.Context, inner *conc.Nursery) error {
				for slot, mIdx := range activeIndices {
					uri := in.uris[mIdx]
					_ = inner.Go(func(_ context.Context) error {
						out := s.probeSingleMirror(pCtx, mIdx, uri, in.fetchOpts)
						if out.err == nil {
							select {
							case firstHealthyCh <- struct{}{}:
							default:
							}
						} else if ctx.Err() == nil {
							classifyConcurrentProbeError(pCtx, &out)
						}
						results[slot] = out
						return nil
					})
				}
				return nil
			})
			return nil
		})
		return nil
	})
	return results
}

func classifyConcurrentProbeError(pCtx context.Context, out *mirrorProbeOutcome) {
	cause := context.Cause(pCtx)
	switch {
	case errors.Is(cause, errProbeStragglerCut) &&
		(errors.Is(out.err, context.Canceled) || errors.Is(out.err, errProbeStragglerCut)):
		out.stragglerCut = true
		out.err = errProbeStragglerCut
	case errors.Is(cause, context.DeadlineExceeded):
		out.err = context.DeadlineExceeded
	}
}

func selectPrimaryProbeSlot(outcomes []mirrorProbeOutcome, succeeded []int, prior task.TaskProgress, allowContinue bool) int {
	var candidates []int
	if allowContinue && !prior.Segments.IsEmpty() && prior.TotalLength >= 0 {
		for _, slot := range succeeded {
			if outcomes[slot].meta.ContentLength == prior.TotalLength {
				candidates = append(candidates, slot)
			}
		}
	}
	if len(candidates) == 0 {
		if consensus := pickConsensusSizeCandidates(outcomes, succeeded); len(consensus) > 0 {
			candidates = consensus
		} else {
			candidates = succeeded
		}
	}

	best := candidates[0]
	for _, slot := range candidates[1:] {
		if probeCandidateBetter(outcomes[slot], outcomes[best]) {
			best = slot
		}
	}
	return best
}

func pickConsensusSizeCandidates(outcomes []mirrorProbeOutcome, succeeded []int) []int {
	if len(succeeded) < 3 {
		return nil
	}
	counts := make(map[int64]int, len(succeeded))
	bestCount := 0
	for _, slot := range succeeded {
		cl := outcomes[slot].meta.ContentLength
		if cl < 0 {
			continue
		}
		counts[cl]++
		if counts[cl] > bestCount {
			bestCount = counts[cl]
		}
	}
	if bestCount < 2 {
		return nil
	}
	var bestSlots []int
	var bestRep mirrorProbeOutcome
	for _, slot := range succeeded {
		cl := outcomes[slot].meta.ContentLength
		if cl < 0 || counts[cl] != bestCount {
			continue
		}
		if len(bestSlots) == 0 {
			bestSlots = collectSizeSlots(outcomes, succeeded, cl)
			bestRep = bestOutcomeInSlots(outcomes, bestSlots)
			continue
		}
		if cl == bestRep.meta.ContentLength {
			continue
		}
		candSlots := collectSizeSlots(outcomes, succeeded, cl)
		candRep := bestOutcomeInSlots(outcomes, candSlots)
		if probeCandidateBetter(candRep, bestRep) {
			bestSlots = candSlots
			bestRep = candRep
		}
	}
	return bestSlots
}

func collectSizeSlots(outcomes []mirrorProbeOutcome, succeeded []int, size int64) []int {
	var out []int
	for _, slot := range succeeded {
		if outcomes[slot].meta.ContentLength == size {
			out = append(out, slot)
		}
	}
	return out
}

func bestOutcomeInSlots(outcomes []mirrorProbeOutcome, slots []int) mirrorProbeOutcome {
	best := outcomes[slots[0]]
	for _, slot := range slots[1:] {
		if probeCandidateBetter(outcomes[slot], best) {
			best = outcomes[slot]
		}
	}
	return best
}

func probeCandidateBetter(cand, cur mirrorProbeOutcome) bool {
	candRanged := cand.meta.AcceptRanges && cand.meta.ContentLength > 0
	curRanged := cur.meta.AcceptRanges && cur.meta.ContentLength > 0
	if candRanged != curRanged {
		return candRanged
	}
	if cand.rtt != cur.rtt {
		return cand.rtt < cur.rtt
	}
	return cand.index < cur.index
}

func validateMirrorCompatibility(
	outcomes []mirrorProbeOutcome,
	succeeded []int,
	primary mirrorProbeOutcome,
	dead []bool,
	permanentByIdx map[int]mirrorProbeOutcome,
) {
	primaryRanged := primary.meta.AcceptRanges && primary.meta.ContentLength > 0
	for _, slot := range succeeded {
		r := outcomes[slot]
		if r.index == primary.index {
			continue
		}
		if r.meta.ContentLength != primary.meta.ContentLength {
			r.err = fmt.Errorf("%w: mirror content-length %d != %d", ports.ErrSourceChanged, r.meta.ContentLength, primary.meta.ContentLength)
			outcomes[slot] = r
			dead[r.index] = true
			permanentByIdx[r.index] = r
			continue
		}
		if primaryRanged && !r.meta.AcceptRanges {
			r.err = ports.ErrUnsupportedRange
			outcomes[slot] = r
			dead[r.index] = true
			permanentByIdx[r.index] = r
		}
	}
}

func mergeProbeOutcomes(totalMirrors int, permanentByIdx map[int]mirrorProbeOutcome, roundOutcomes []mirrorProbeOutcome) []mirrorProbeOutcome {
	byIdx := make(map[int]mirrorProbeOutcome, totalMirrors)
	for idx, r := range permanentByIdx {
		byIdx[idx] = r
	}
	for _, r := range roundOutcomes {
		byIdx[r.index] = r
	}
	merged := make([]mirrorProbeOutcome, 0, len(byIdx))
	for i := range totalMirrors {
		if r, ok := byIdx[i]; ok {
			merged = append(merged, r)
		}
	}
	return merged
}

func (s *Session) spawnWorker() {
	if s.workerNursery == nil {
		return
	}
	s.nextWorkerID++
	workerID := s.nextWorkerID
	s.liveWorkers[workerID] = struct{}{}
	if err := s.workerNursery.Go(func(nurseryCtx context.Context) error {
		s.runWorker(nurseryCtx, workerID)
		return nil
	}); err != nil {
		delete(s.liveWorkers, workerID)
	}
}

func (s *Session) runWorker(nurseryCtx context.Context, workerID int) {
	defer s.actor.SendControl(&ctrlWorkerExit{workerID: workerID})

	buf := make([]byte, s.engine.cfg.ReadBufferSize)
	for {
		reply := make(chan sliceGrant, 1)
		if err := s.actor.SendAcquire(nurseryCtx, actorReq{workerID: workerID, reply: reply}); err != nil {
			return
		}
		var grant sliceGrant
		select {
		case grant = <-reply:
		case <-nurseryCtx.Done():
			return
		case <-s.actor.Done():
			return
		}
		if grant.stop || grant.slice == nil {
			return
		}
		done := s.executeSlice(workerID, grant, buf)
		s.actor.SendControl(&done)
		if s.stopRequested.Load() {
			return
		}
	}
}

func (s *Session) executeSlice(workerID int, grant sliceGrant, buf []byte) ctrlSliceDone {
	base := ctrlSliceDone{
		workerID:  workerID,
		slice:     grant.slice,
		mirrorIdx: grant.mirrorIdx,
		mirrorGen: grant.mirrorGen,
	}
	fetchStart, fetchEnd, empty := computeFetchRange(grant)
	if empty {
		return base
	}
	rc, err := s.engine.fetcher.FetchRange(grant.sliceCtx, grant.uri, fetchStart, fetchEnd, grant.fetchOpts)
	if err != nil {
		base.err = err
		return base
	}
	defer func() { _ = rc.Close() }()

	return s.copySliceStream(base, grant, rc, buf)
}

func computeFetchRange(grant sliceGrant) (start, end int64, empty bool) {
	if !grant.rangedMode {
		return 0, task.UnknownLength, false
	}
	start = grant.slice.Start
	end = grant.slice.End.Load()
	if end <= start {
		return 0, 0, true
	}
	return start, end, false
}

func (s *Session) copySliceStream(
	res ctrlSliceDone,
	grant sliceGrant,
	rc io.ReadCloser,
	buf []byte,
) ctrlSliceDone {
	cur := grant.slice.Start
	var totalRead int64
	for {
		if err := grant.sliceCtx.Err(); err != nil {
			res.bytesRead = totalRead
			res.err = err
			return res
		}
		if reachedSliceLimit(cur, grant) {
			res.bytesRead = totalRead
			res.reachedEOF = !grant.rangedMode
			return res
		}
		n, readErr := rc.Read(buf)
		if n > 0 {
			written, stopped, diskErr, err := s.processReadChunk(grant, cur, buf[:n])
			cur += written
			totalRead += written
			if err != nil {
				res.bytesRead = totalRead
				res.diskErr = diskErr
				res.err = err
				return res
			}
			if stopped || reachedSliceLimit(cur, grant) {
				res.bytesRead = totalRead
				res.reachedEOF = !grant.rangedMode
				return res
			}
		}
		if readErr != nil {
			return finalizeStreamReadError(res, grant, cur, totalRead, readErr)
		}
	}
}

func (s *Session) processReadChunk(
	grant sliceGrant,
	cur int64,
	chunk []byte,
) (written int64, stopped, diskErr bool, err error) {
	take := clampTake(int64(len(chunk)), cur, grant)
	if take <= 0 {
		return 0, true, false, nil
	}
	if waitErr := s.rateChain.WaitN(grant.sliceCtx, take); waitErr != nil {
		return 0, false, false, waitErr
	}
	take = clampTake(take, cur, grant)
	if take <= 0 {
		return 0, true, false, nil
	}
	if subErr := grant.sink.Submit(grant.sliceCtx, cur, chunk[:take]); subErr != nil {
		return 0, false, grant.sliceCtx.Err() == nil, subErr
	}
	grant.slice.ReadCursor.Store(cur + take)
	s.sessionEWMA.Add(take)
	grant.ewma.Add(take)
	if grant.mirrorEWMA != nil {
		grant.mirrorEWMA.Add(take)
	}
	if grant.mirrorBytes != nil {
		grant.mirrorBytes.Add(take)
	}
	return take, false, false, nil
}

func clampTake(n, cur int64, grant sliceGrant) int64 {
	if n <= 0 {
		return 0
	}
	if grant.rangedMode {
		rem := grant.slice.End.Load() - cur
		if rem <= 0 {
			return 0
		}
		return min(n, rem)
	}
	if grant.knownTotal > 0 {
		rem := grant.knownTotal - cur
		if rem <= 0 {
			return 0
		}
		return min(n, rem)
	}
	return n
}

func reachedSliceLimit(cur int64, grant sliceGrant) bool {
	if grant.rangedMode {
		return cur >= grant.slice.End.Load()
	}
	return grant.knownTotal > 0 && cur >= grant.knownTotal
}

func finalizeStreamReadError(
	res ctrlSliceDone,
	grant sliceGrant,
	cur, totalRead int64,
	readErr error,
) ctrlSliceDone {
	res.bytesRead = totalRead
	if !errors.Is(readErr, io.EOF) {
		res.err = readErr
		return res
	}
	if grant.rangedMode {
		if cur >= grant.slice.End.Load() {
			return res
		}
		res.err = &ports.RemoteError{
			Kind:    ports.ErrTransientRemote,
			Message: "unexpected EOF before slice end",
			Cause:   io.ErrUnexpectedEOF,
		}
		return res
	}
	if grant.knownTotal > 0 && cur < grant.knownTotal {
		res.err = &ports.RemoteError{
			Kind:    ports.ErrTransientRemote,
			Message: "unexpected EOF before content-length",
			Cause:   io.ErrUnexpectedEOF,
		}
		return res
	}
	res.reachedEOF = true
	res.bytesRead = cur
	return res
}

func (s *Session) scheduleRetryTimer(d time.Duration) {
	if s.waitingRetry || s.workerNursery == nil {
		return
	}
	if d < minBackoffDuration {
		d = minBackoffDuration
	}
	s.retryGen++
	gen := s.retryGen
	retryCtx, retryCancel := context.WithCancel(s.workerNursery.Context())
	s.waitingRetry = true
	s.retryCancel = retryCancel
	if err := s.workerNursery.Go(func(_ context.Context) error {
		defer retryCancel()
		if err := s.engine.clock.Sleep(retryCtx, d); err != nil {
			return nil
		}
		s.actor.SendControl(&ctrlRetryWakeup{gen: gen})
		return nil
	}); err != nil {
		retryCancel()
		s.waitingRetry = false
		s.retryCancel = nil
	}
}
