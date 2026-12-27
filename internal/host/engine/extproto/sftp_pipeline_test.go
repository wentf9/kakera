package extproto

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/interval"
	"github.com/wentf9/kakera/core/ports"
)

type pipeReadReq struct {
	reqID  uint32
	offset uint64
	length uint32
}

type testPipePair struct {
	c2sR, c2sW net.Conn
	s2cR, s2cW net.Conn
	closeAll   func()
}

func newTestPipePair() *testPipePair {
	c2sR, c2sW := net.Pipe()
	s2cR, s2cW := net.Pipe()
	return &testPipePair{
		c2sR: c2sR,
		c2sW: c2sW,
		s2cR: s2cR,
		s2cW: s2cW,
		closeAll: sync.OnceFunc(func() {
			_ = c2sR.Close()
			_ = c2sW.Close()
			_ = s2cR.Close()
			_ = s2cW.Close()
		}),
	}
}

func parsePipeReadReq(body []byte) (pipeReadReq, error) {
	reqID, rest, err := readUint32(body)
	if err != nil {
		return pipeReadReq{}, err
	}
	_, rest, err = readSFTPString(rest)
	if err != nil {
		return pipeReadReq{}, err
	}
	off, rest, err := readUint64(rest)
	if err != nil {
		return pipeReadReq{}, err
	}
	length, _, err := readUint32(rest)
	if err != nil {
		return pipeReadReq{}, err
	}
	return pipeReadReq{reqID: reqID, offset: off, length: length}, nil
}

func sendPipeReadData(w net.Conn, reqID uint32, chunk []byte) error {
	var p []byte
	p = binary.BigEndian.AppendUint32(p, reqID)
	p = appendSFTPString(p, chunk)
	return writeSFTPPacketTo(w, sshFXPData, p)
}

func drainPipeRequests(r net.Conn, reqCh chan<- pipeReadReq, doneCh chan<- struct{}) {
	defer close(doneCh)
	for {
		pktType, body, rErr := readSFTPPacketFrom(r)
		if rErr != nil || pktType != sshFXPRead {
			return
		}
		req, pErr := parsePipeReadReq(body)
		if pErr != nil {
			return
		}
		reqCh <- req
	}
}

func collectReqBatch(ctx context.Context, reqCh <-chan pipeReadReq, doneCh <-chan struct{}, maxBatch int, window time.Duration) ([]pipeReadReq, bool) {
	var batch []pipeReadReq
	select {
	case first := <-reqCh:
		batch = append(batch, first)
	case <-doneCh:
		return nil, false
	case <-ctx.Done():
		return nil, false
	}
	timer := time.NewTimer(window)
	defer timer.Stop()
	for len(batch) < maxBatch {
		select {
		case r := <-reqCh:
			batch = append(batch, r)
		case <-doneCh:
			return batch, true
		case <-timer.C:
			return batch, true
		}
	}
	return batch, true
}

func serveReversedBatches(
	ctx context.Context,
	pair *testPipePair,
	payload []byte,
	batchTarget int,
	window time.Duration,
	serverCap uint64,
	peakBatch *atomic.Int32,
	totalReads *atomic.Int64,
) error {
	reqCh := make(chan pipeReadReq, 64)
	doneRead := make(chan struct{})
	sub, err := conc.NewNursery(ctx)
	if err != nil {
		return err
	}
	_ = sub.Go(func(context.Context) error {
		drainPipeRequests(pair.c2sR, reqCh, doneRead)
		return nil
	})
	defer func() { _ = sub.Close() }()

	for {
		batch, ok := collectReqBatch(ctx, reqCh, doneRead, batchTarget, window)
		if !ok {
			return nil
		}
		if peakBatch != nil {
			if n := int32(len(batch)); n > peakBatch.Load() {
				peakBatch.Store(n)
			}
		}
		for i := len(batch) - 1; i >= 0; i-- {
			if err := respondPipeRead(pair.s2cW, batch[i], payload, serverCap, totalReads); err != nil {
				return nil
			}
		}
	}
}

func respondPipeRead(w net.Conn, r pipeReadReq, payload []byte, serverCap uint64, totalReads *atomic.Int64) error {
	if totalReads != nil {
		totalReads.Add(1)
	}
	if r.offset >= uint64(len(payload)) {
		return writeSFTPStatusTo(w, r.reqID, sshFXEOF, "EOF")
	}
	reqLen := uint64(r.length)
	if serverCap > 0 && reqLen > serverCap {
		reqLen = serverCap
	}
	end := min(r.offset+reqLen, uint64(len(payload)))
	return sendPipeReadData(w, r.reqID, payload[r.offset:end])
}

func TestSFTP_PipelineOutOfOrderDemux(t *testing.T) {
	defer verifyNoLeaks(t)

	payload := makeTestPayload(256*1024+333, 0x91)
	wantSum := sha256.Sum256(payload)
	pair := newTestPipePair()
	defer pair.closeAll()

	var peakBatch atomic.Int32
	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		t.Fatalf("NewNursery: %v", err)
	}
	defer func() {
		pair.closeAll()
		_ = nursery.Close()
	}()
	if err := nursery.Go(func(ctx context.Context) error {
		return serveReversedBatches(ctx, pair, payload, 8, 15*time.Millisecond, 0, &peakBatch, nil)
	}); err != nil {
		t.Fatalf("nursery.Go: %v", err)
	}

	client, err := newSFTPPipelinedClient(pair.s2cR, pair.c2sW, 0, pair.closeAll)
	if err != nil {
		t.Fatalf("newSFTPPipelinedClient: %v", err)
	}
	defer func() { _ = client.Close() }()

	sl := newRangeSlice(1, 0, 0, int64(len(payload)))
	outBuf := make([]byte, len(payload))
	var writtenRanges ackRangeTracker
	var prevCursor int64

	err = client.readSlicePipelined(context.Background(), []byte("h1"), int64(len(payload)), sl, 16*1024, 16, func(localOff int64, data []byte) error {
		copy(outBuf[localOff:localOff+int64(len(data))], data)
		writtenRanges.addFlushed(localOff, int64(len(data)))
		cur := sl.readCursor.Load()
		if cur < prevCursor {
			t.Errorf("readCursor moved backwards: %d < %d", cur, prevCursor)
		}
		if cur > 0 && !writtenRanges.intervalSet(int64(len(payload))).ContainsRange(0, cur) {
			t.Errorf("readCursor %d jumped over a hole!", cur)
		}
		prevCursor = cur
		return nil
	})
	if err != nil {
		t.Fatalf("readSlicePipelined: %v", err)
	}
	if sl.readCursor.Load() != int64(len(payload)) {
		t.Fatalf("final readCursor = %d, want %d", sl.readCursor.Load(), len(payload))
	}
	if peakBatch.Load() < 2 {
		t.Fatalf("expected pipelined in-flight batch >= 2, got %d", peakBatch.Load())
	}
	if sha256.Sum256(outBuf) != wantSum {
		t.Fatal("reconstructed payload SHA-256 mismatch")
	}
}

func TestSFTP_PipelineShortReadResubmission(t *testing.T) {
	defer verifyNoLeaks(t)

	payload := makeTestPayload(192*1024+719, 0x92)
	wantSum := sha256.Sum256(payload)
	const serverCap = 5123

	pair := newTestPipePair()
	defer pair.closeAll()

	var totalReads atomic.Int64
	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		t.Fatalf("NewNursery: %v", err)
	}
	defer func() {
		pair.closeAll()
		_ = nursery.Close()
	}()
	if err := nursery.Go(func(ctx context.Context) error {
		return serveReversedBatches(ctx, pair, payload, 4, 5*time.Millisecond, serverCap, nil, &totalReads)
	}); err != nil {
		t.Fatalf("nursery.Go: %v", err)
	}

	client, err := newSFTPPipelinedClient(pair.s2cR, pair.c2sW, 0, pair.closeAll)
	if err != nil {
		t.Fatalf("newSFTPPipelinedClient: %v", err)
	}
	defer func() { _ = client.Close() }()

	sl := newRangeSlice(1, 0, 0, int64(len(payload)))
	outBuf := make([]byte, len(payload))
	writeCounts := make([]int, len(payload))

	err = client.readSlicePipelined(context.Background(), []byte("h-short"), int64(len(payload)), sl, 32*1024, 8, func(localOff int64, data []byte) error {
		for i, b := range data {
			idx := int(localOff) + i
			writeCounts[idx]++
			outBuf[idx] = b
		}
		return nil
	})
	if err != nil {
		t.Fatalf("readSlicePipelined(short-read): %v", err)
	}
	if sl.readCursor.Load() != int64(len(payload)) {
		t.Fatalf("readCursor = %d, want %d", sl.readCursor.Load(), len(payload))
	}
	for i, cnt := range writeCounts {
		if cnt != 1 {
			t.Fatalf("byte %d written %d times, want exactly 1", i, cnt)
		}
	}
	if sha256.Sum256(outBuf) != wantSum {
		t.Fatal("short-read reconstructed payload SHA-256 mismatch")
	}
	if minReads := int64(len(payload)) / serverCap; totalReads.Load() < minReads {
		t.Fatalf("totalReads = %d, expected >= %d", totalReads.Load(), minReads)
	}
}

func runPipeErrorCase(t *testing.T, sliceLen int64, depth int, replyFn func(w net.Conn, req pipeReadReq) error) error {
	t.Helper()
	pair := newTestPipePair()
	defer pair.closeAll()

	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		t.Fatalf("NewNursery: %v", err)
	}
	defer func() {
		pair.closeAll()
		_ = nursery.Close()
	}()
	_ = nursery.Go(func(context.Context) error {
		for {
			pktType, body, rErr := readSFTPPacketFrom(pair.c2sR)
			if rErr != nil || pktType != sshFXPRead {
				return nil
			}
			req, pErr := parsePipeReadReq(body)
			if pErr != nil {
				return nil
			}
			if wErr := replyFn(pair.s2cW, req); wErr != nil {
				return nil
			}
		}
	})

	client, err := newSFTPPipelinedClient(pair.s2cR, pair.c2sW, 0, pair.closeAll)
	if err != nil {
		t.Fatalf("newSFTPPipelinedClient: %v", err)
	}
	defer func() { _ = client.Close() }()

	sl := newRangeSlice(1, 0, 0, sliceLen)
	return client.readSlicePipelined(context.Background(), []byte("h"), sliceLen, sl, 4096, depth, func(int64, []byte) error {
		return nil
	})
}

func TestSFTP_PipelineOversendAndPrematureEOF(t *testing.T) {
	defer verifyNoLeaks(t)

	t.Run("Oversend", func(t *testing.T) {
		err := runPipeErrorCase(t, 4096, 4, func(w net.Conn, req pipeReadReq) error {
			return sendPipeReadData(w, req.reqID, bytes.Repeat([]byte("X"), int(req.length)+128))
		})
		if !errors.Is(err, ports.ErrSourceChanged) {
			t.Fatalf("oversend err = %v, want ports.ErrSourceChanged", err)
		}
	})

	t.Run("PrematureEOF", func(t *testing.T) {
		err := runPipeErrorCase(t, 8192, 2, func(w net.Conn, req pipeReadReq) error {
			return writeSFTPStatusTo(w, req.reqID, sshFXEOF, "EOF")
		})
		if !errors.Is(err, ErrTruncatedTransfer) || !isTransientTransferErr(err) {
			t.Fatalf("premature EOF err = %v, want ErrTruncatedTransfer + transient", err)
		}
	})
}

func serveBarrierPipeWorker(pair *testPipePair, payload []byte, holdCount int, fullCh chan<- struct{}, releaseCh <-chan struct{}) {
	var held []pipeReadReq
	signaled := false
	for {
		pktType, body, rErr := readSFTPPacketFrom(pair.c2sR)
		if rErr != nil || pktType != sshFXPRead {
			return
		}
		req, pErr := parsePipeReadReq(body)
		if pErr != nil {
			return
		}
		if !signaled {
			held = append(held, req)
			if len(held) == holdCount {
				signaled = true
				close(fullCh)
				<-releaseCh
				for _, h := range held {
					if wErr := respondPipeRead(pair.s2cW, h, payload, 0, nil); wErr != nil {
						return
					}
				}
				held = nil
			}
			continue
		}
		if wErr := respondPipeRead(pair.s2cW, req, payload, 0, nil); wErr != nil {
			return
		}
	}
}

func serveImmediatePipeWorker(pair *testPipePair, payload []byte) {
	for {
		pktType, body, rErr := readSFTPPacketFrom(pair.c2sR)
		if rErr != nil || pktType != sshFXPRead {
			return
		}
		req, pErr := parsePipeReadReq(body)
		if pErr != nil {
			return
		}
		if wErr := respondPipeRead(pair.s2cW, req, payload, 0, nil); wErr != nil {
			return
		}
	}
}

func TestSFTP_PipelineDynamicStealZeroOverlap(t *testing.T) {
	defer verifyNoLeaks(t)

	const totalSize = 256 * 1024
	payload := makeTestPayload(totalSize, 0x93)
	wantSum := sha256.Sum256(payload)

	sched := newExtRangeScheduler(
		[]rangeFileSpec{{fileIdx: 0, length: totalSize, acceptRanges: true}},
		[]filePendingRange{{fileIdx: 0, r: interval.Range{Start: 0, End: totalSize}}},
		2,
		16*1024,
	)
	defer sched.close()

	sl0, ok, err := sched.acquire(context.Background(), 0)
	if err != nil || !ok {
		t.Fatalf("worker 0 acquire failed: ok=%v err=%v", ok, err)
	}

	pair0 := newTestPipePair()
	pair1 := newTestPipePair()
	defer pair0.closeAll()
	defer pair1.closeAll()

	firstFull := make(chan struct{})
	release0 := make(chan struct{})
	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		t.Fatalf("NewNursery: %v", err)
	}
	defer func() {
		pair0.closeAll()
		pair1.closeAll()
		_ = nursery.Close()
	}()
	_ = nursery.Go(func(context.Context) error {
		serveBarrierPipeWorker(pair0, payload, 4, firstFull, release0)
		return nil
	})
	_ = nursery.Go(func(context.Context) error { serveImmediatePipeWorker(pair1, payload); return nil })

	client0, err := newSFTPPipelinedClient(pair0.s2cR, pair0.c2sW, 0, pair0.closeAll)
	if err != nil {
		t.Fatalf("client0: %v", err)
	}
	defer func() { _ = client0.Close() }()
	client1, err := newSFTPPipelinedClient(pair1.s2cR, pair1.c2sW, 0, pair1.closeAll)
	if err != nil {
		t.Fatalf("client1: %v", err)
	}
	defer func() { _ = client1.Close() }()

	var (
		bufMu       sync.Mutex
		outBuf      = make([]byte, totalSize)
		writeCounts = make([]int, totalSize)
		workerBytes [2]int64
	)
	recordWrite := func(worker int) sliceWriteFunc {
		return func(localOff int64, data []byte) error {
			bufMu.Lock()
			for i, b := range data {
				idx := int(localOff) + i
				writeCounts[idx]++
				outBuf[idx] = b
			}
			workerBytes[worker] += int64(len(data))
			bufMu.Unlock()
			return nil
		}
	}

	w0Done := make(chan error, 1)
	_ = nursery.Go(func(ctx context.Context) error {
		rErr := client0.readSlicePipelined(ctx, []byte("h0"), totalSize, sl0, 8*1024, 4, recordWrite(0))
		sched.complete(0, sl0)
		w0Done <- rErr
		return nil
	})

	select {
	case <-firstFull:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for worker 0 pipeline to fill")
	}

	sl1, stolenOK, err := sched.acquire(context.Background(), 1)
	if err != nil || !stolenOK {
		t.Fatalf("worker 1 steal failed: ok=%v err=%v", stolenOK, err)
	}
	if sl1.start < sl0.issuedCursor.Load() {
		t.Fatalf("stolen slice start %d overlapped worker 0 issuedCursor %d", sl1.start, sl0.issuedCursor.Load())
	}
	close(release0)

	if err := client1.readSlicePipelined(context.Background(), []byte("h1"), totalSize, sl1, 8*1024, 4, recordWrite(1)); err != nil {
		t.Fatalf("worker 1 readSlicePipelined: %v", err)
	}
	sched.complete(1, sl1)
	if err := <-w0Done; err != nil {
		t.Fatalf("worker 0 readSlicePipelined: %v", err)
	}

	for i, cnt := range writeCounts {
		if cnt != 1 {
			t.Fatalf("byte %d written %d times (overlap or hole detected!)", i, cnt)
		}
	}
	if workerBytes[0] == 0 || workerBytes[1] == 0 {
		t.Fatalf("expected both workers to write bytes, got %v", workerBytes)
	}
	if sha256.Sum256(outBuf) != wantSum {
		t.Fatal("stolen pipelined payload SHA-256 mismatch")
	}
}

func runCancelWhileInFlightCase(t *testing.T) {
	t.Helper()
	pair := newTestPipePair()
	defer pair.closeAll()

	inFlightSeen := make(chan struct{})
	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		t.Fatalf("NewNursery: %v", err)
	}
	defer func() {
		pair.closeAll()
		_ = nursery.Close()
	}()
	_ = nursery.Go(func(context.Context) error {
		count := 0
		for {
			if _, _, rErr := readSFTPPacketFrom(pair.c2sR); rErr != nil {
				return nil
			}
			count++
			if count == 4 {
				close(inFlightSeen)
			}
		}
	})

	client, err := newSFTPPipelinedClient(pair.s2cR, pair.c2sW, 0, pair.closeAll)
	if err != nil {
		t.Fatalf("newSFTPPipelinedClient: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	sl := newRangeSlice(1, 0, 0, 64*1024)
	errCh := make(chan error, 1)
	_ = nursery.Go(func(context.Context) error {
		errCh <- client.readSlicePipelined(ctx, []byte("h"), 64*1024, sl, 4*1024, 8, func(int64, []byte) error {
			return nil
		})
		return nil
	})

	select {
	case <-inFlightSeen:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for in-flight reads")
	}
	cancel()
	_ = client.Close()

	select {
	case gotErr := <-errCh:
		if !errors.Is(gotErr, context.Canceled) {
			t.Fatalf("cancel err = %v, want context.Canceled", gotErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("readSlicePipelined hung after cancel")
	}
}

func runAbruptDisconnectCase(t *testing.T) {
	t.Helper()
	pair := newTestPipePair()
	defer pair.closeAll()

	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		t.Fatalf("NewNursery: %v", err)
	}
	defer func() {
		pair.closeAll()
		_ = nursery.Close()
	}()
	_ = nursery.Go(func(context.Context) error {
		for range 2 {
			if _, _, rErr := readSFTPPacketFrom(pair.c2sR); rErr != nil {
				return nil
			}
		}
		_ = pair.s2cW.Close()
		_ = pair.c2sR.Close()
		return nil
	})

	client, err := newSFTPPipelinedClient(pair.s2cR, pair.c2sW, 0, pair.closeAll)
	if err != nil {
		t.Fatalf("newSFTPPipelinedClient: %v", err)
	}
	defer func() { _ = client.Close() }()

	sl := newRangeSlice(1, 0, 0, 64*1024)
	gotErr := client.readSlicePipelined(context.Background(), []byte("h"), 64*1024, sl, 4*1024, 8, func(int64, []byte) error {
		return nil
	})
	if !isTransientTransferErr(gotErr) {
		t.Fatalf("disconnect err = %v, want transient transfer error", gotErr)
	}
}

func TestSFTP_PipelineCancelAndDisconnectZeroLeak(t *testing.T) {
	defer verifyNoLeaks(t)
	t.Run("CancelWhileInFlight", runCancelWhileInFlightCase)
	t.Run("AbruptServerDisconnect", runAbruptDisconnectCase)
}

func TestSFTP_PipelineDepthConfigValidationAndClamping(t *testing.T) {
	defer verifyNoLeaks(t)

	base, _ := newTestInfra(t)
	hk := FailClosedHostKeyCallback()

	if _, err := NewSFTPEngine(SFTPConfig{BaseConfig: base, HostKeyCallback: hk, PipelineDepth: -1}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("NewSFTPEngine(PipelineDepth=-1) = %v, want ErrInvalidConfig", err)
	}
	if err := ValidateSFTPConfig(SFTPConfig{HostKeyCallback: hk, PipelineDepth: -5}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("ValidateSFTPConfig(PipelineDepth=-5) = %v, want ErrInvalidConfig", err)
	}

	eng, err := NewSFTPEngine(SFTPConfig{BaseConfig: base, HostKeyCallback: hk})
	if err != nil {
		t.Fatalf("NewSFTPEngine(default): %v", err)
	}
	defer func() { _ = eng.Close() }()
	if got := eng.currentSnapshot().pipelineDepth; got != DefaultSFTPPipelineDepth {
		t.Fatalf("default pipelineDepth = %d, want %d", got, DefaultSFTPPipelineDepth)
	}

	if err := eng.UpdateConfig(SFTPConfig{HostKeyCallback: hk, PipelineDepth: 128}); err != nil {
		t.Fatalf("UpdateConfig(clamp high): %v", err)
	}
	if got := eng.currentSnapshot().pipelineDepth; got != maxSFTPPipelineDepth {
		t.Fatalf("clamped high pipelineDepth = %d, want %d", got, maxSFTPPipelineDepth)
	}
	if err := eng.UpdateConfig(SFTPConfig{HostKeyCallback: hk, PipelineDepth: 4}); err != nil {
		t.Fatalf("UpdateConfig(4): %v", err)
	}
	if got := eng.currentSnapshot().pipelineDepth; got != 4 {
		t.Fatalf("pipelineDepth = %d, want 4", got)
	}
	if _, err := eng.PrepareUpdate(SFTPConfig{HostKeyCallback: hk, PipelineDepth: -2}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("PrepareUpdate(PipelineDepth=-2) = %v, want ErrInvalidConfig", err)
	}
}
