package extproto

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/interval"
	"github.com/wentf9/kakera/core/ports"
)

type sftpTaggedReply struct {
	reqID   uint32
	pktType byte
	body    []byte
	err     error
}

type sftpInflightRead struct {
	off    int64
	reqLen int64
}

type sftpShortReadRange struct {
	off    int64
	length int64
}

type sftpPipelinedClient struct {
	r       io.Reader
	w       io.Writer
	closeFn func()

	writeMu sync.Mutex
	nextID  atomic.Uint32

	mu       sync.Mutex
	inflight map[uint32]chan<- sftpTaggedReply
	closed   bool
	readErr  error

	nursery *conc.Nursery
	doneCh  chan struct{}
}

func newSFTPPipelinedClient(
	r io.Reader,
	w io.Writer,
	initialReqID uint32,
	closeFn func(),
) (*sftpPipelinedClient, error) {
	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		return nil, err
	}
	c := &sftpPipelinedClient{
		r:        r,
		w:        w,
		closeFn:  closeFn,
		inflight: make(map[uint32]chan<- sftpTaggedReply),
		nursery:  nursery,
		doneCh:   make(chan struct{}),
	}
	c.nextID.Store(initialReqID)
	if err := nursery.Go(c.readLoop); err != nil {
		_ = nursery.Close()
		return nil, err
	}
	return c, nil
}

func (c *sftpPipelinedClient) readLoop(_ context.Context) error {
	defer close(c.doneCh)
	for {
		pktType, body, err := readSFTPPacket(c.r)
		if err != nil {
			c.failAll(err)
			return nil
		}
		if len(body) < 4 {
			c.failAll(wrapRedactedErr(ErrProtocol, fmt.Sprintf("SFTP reply type %d missing request-id", pktType), nil))
			return nil
		}
		reqID := binary.BigEndian.Uint32(body[:4])
		c.mu.Lock()
		ch, ok := c.inflight[reqID]
		if ok {
			delete(c.inflight, reqID)
		}
		c.mu.Unlock()
		if ok {
			select {
			case ch <- sftpTaggedReply{reqID: reqID, pktType: pktType, body: body}:
			default:
			}
		}
	}
}

func (c *sftpPipelinedClient) failAll(err error) {
	if err == nil {
		err = io.EOF
	}
	c.mu.Lock()
	if c.readErr == nil {
		c.readErr = err
	}
	pending := c.inflight
	c.inflight = make(map[uint32]chan<- sftpTaggedReply)
	c.mu.Unlock()

	for reqID, ch := range pending {
		select {
		case ch <- sftpTaggedReply{reqID: reqID, err: err}:
		default:
		}
	}
}

func (c *sftpPipelinedClient) Close() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	alreadyClosed := c.closed
	c.closed = true
	c.mu.Unlock()
	if !alreadyClosed && c.closeFn != nil {
		c.closeFn()
	}
	c.failAll(io.EOF)
	if c.nursery != nil {
		_ = c.nursery.Close()
	}
	<-c.doneCh
	return nil
}

func (c *sftpPipelinedClient) sendAsync(
	pktType byte,
	buildPayload func(reqID uint32) []byte,
	replyCh chan<- sftpTaggedReply,
) (uint32, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	reqID := c.nextID.Add(1)
	c.mu.Lock()
	if c.closed || c.readErr != nil {
		err := c.readErr
		if err == nil {
			err = io.EOF
		}
		c.mu.Unlock()
		return 0, err
	}
	c.inflight[reqID] = replyCh
	c.mu.Unlock()

	payload := buildPayload(reqID)
	if err := writeSFTPPacket(c.w, pktType, payload); err != nil {
		c.mu.Lock()
		delete(c.inflight, reqID)
		c.mu.Unlock()
		return 0, err
	}
	return reqID, nil
}

func (c *sftpPipelinedClient) deregister(reqID uint32) {
	c.mu.Lock()
	delete(c.inflight, reqID)
	c.mu.Unlock()
}

func (c *sftpPipelinedClient) deregisterAll(pending map[uint32]sftpInflightRead) {
	if len(pending) == 0 {
		return
	}
	c.mu.Lock()
	for reqID := range pending {
		delete(c.inflight, reqID)
	}
	c.mu.Unlock()
}

func (c *sftpPipelinedClient) doRequest(
	ctx context.Context,
	pktType byte,
	buildPayload func(reqID uint32) []byte,
) (uint32, byte, []byte, error) {
	replyCh := make(chan sftpTaggedReply, 1)
	reqID, err := c.sendAsync(pktType, buildPayload, replyCh)
	if err != nil {
		if ctx.Err() != nil {
			return 0, 0, nil, ctx.Err()
		}
		return 0, 0, nil, newTransientTransferErr("SFTP request send failed", err, 0)
	}
	select {
	case rep := <-replyCh:
		if rep.err != nil {
			if ctx.Err() != nil {
				return 0, 0, nil, ctx.Err()
			}
			return 0, 0, nil, newTransientTransferErr("SFTP request reply failed", rep.err, 0)
		}
		return reqID, rep.pktType, rep.body, nil
	case <-ctx.Done():
		c.deregister(reqID)
		return 0, 0, nil, ctx.Err()
	}
}

func (c *sftpPipelinedClient) openRead(ctx context.Context, remotePath string) ([]byte, error) {
	reqID, pktType, body, err := c.doRequest(ctx, sshFXPOpen, func(id uint32) []byte {
		return buildSFTPOpenReadPayload(id, remotePath)
	})
	if err != nil {
		return nil, err
	}
	return parseHandleReply(reqID, pktType, body)
}

func (c *sftpPipelinedClient) closeHandle(ctx context.Context, handle []byte) error {
	if len(handle) == 0 {
		return nil
	}
	reqID, pktType, body, err := c.doRequest(ctx, sshFXPClose, func(id uint32) []byte {
		return buildSFTPHandleReqPayload(id, handle)
	})
	if err != nil {
		return err
	}
	return parseCloseReply(reqID, pktType, body)
}

func (c *sftpPipelinedClient) readSlicePipelined(
	ctx context.Context,
	handle []byte,
	fileLen int64,
	sl *rangeSlice,
	chunkSize int,
	pipelineDepth int,
	write sliceWriteFunc,
) error {
	if sl == nil || write == nil {
		return fmt.Errorf("%w: invalid SFTP pipelined read arguments", ports.ErrInvalidArgument)
	}
	depth := min(max(pipelineDepth, minSFTPPipelineDepth), maxSFTPPipelineDepth)
	chunk := min(max(chunkSize, minSFTPReadChunk), maxSFTPReadChunk)

	replyCh := make(chan sftpTaggedReply, depth)
	inflight := make(map[uint32]sftpInflightRead, depth)
	defer c.deregisterAll(inflight)

	var (
		shortRetry []sftpShortReadRange
		completed  ackRangeTracker
	)
	contiguous := max(sl.start, sl.readCursor.Load())
	if contiguous > sl.start {
		completed.resetRanges([]interval.Range{{Start: sl.start, End: contiguous}})
	}

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := c.refillPipeline(ctx, handle, sl, chunk, depth, &shortRetry, inflight, replyCh); err != nil {
			return err
		}
		if len(inflight) == 0 {
			return nil
		}

		var rep sftpTaggedReply
		select {
		case rep = <-replyCh:
		case <-ctx.Done():
			return ctx.Err()
		}

		req, ok := inflight[rep.reqID]
		if !ok {
			if rep.err != nil {
				return classifySFTPReadTransportErr(ctx, "SFTP pipelined read failed", rep.err)
			}
			continue
		}
		delete(inflight, rep.reqID)

		if rep.err != nil {
			return classifySFTPReadTransportErr(ctx, "SFTP READ reply failed", rep.err)
		}
		if err := processSFTPReadReply(rep, req, fileLen, sl, &completed, &contiguous, &shortRetry, write); err != nil {
			return err
		}
	}
}

func (c *sftpPipelinedClient) refillPipeline(
	ctx context.Context,
	handle []byte,
	sl *rangeSlice,
	chunkSize int,
	depth int,
	shortRetry *[]sftpShortReadRange,
	inflight map[uint32]sftpInflightRead,
	replyCh chan<- sftpTaggedReply,
) error {
	for len(inflight) < depth {
		var off, reqLen int64
		if len(*shortRetry) > 0 {
			item := (*shortRetry)[0]
			*shortRetry = (*shortRetry)[1:]
			off = item.off
			reqLen = item.length
		} else {
			var ok bool
			off, reqLen, ok = sl.tryReserveIssue(int64(chunkSize))
			if !ok {
				return nil
			}
		}
		sendOff := uint64(off)
		sendLen := uint32(reqLen)
		reqID, err := c.sendAsync(sshFXPRead, func(id uint32) []byte {
			return buildSFTPReadPayload(id, handle, sendOff, sendLen)
		}, replyCh)
		if err != nil {
			return classifySFTPReadTransportErr(ctx, "SFTP READ send failed", err)
		}
		inflight[reqID] = sftpInflightRead{off: off, reqLen: reqLen}
	}
	return nil
}

func processSFTPReadReply(
	rep sftpTaggedReply,
	req sftpInflightRead,
	fileLen int64,
	sl *rangeSlice,
	completed *ackRangeTracker,
	contiguous *int64,
	shortRetry *[]sftpShortReadRange,
	write sliceWriteFunc,
) error {
	data, eof, parseErr := parseReadReply(rep.reqID, rep.pktType, rep.body)
	if parseErr != nil {
		return parseErr
	}
	if eof || len(data) == 0 {
		return newTransientTransferErr(
			fmt.Sprintf("SFTP premature EOF at offset %d (expected %d bytes)", req.off, req.reqLen),
			ErrTruncatedTransfer,
			0,
		)
	}
	dataLen := int64(len(data))
	if dataLen > req.reqLen || (fileLen >= 0 && req.off+dataLen > fileLen) {
		return wrapRedactedErr(
			ports.ErrSourceChanged,
			fmt.Sprintf("SFTP server oversent %d bytes at offset %d (requested %d, file length %d)", dataLen, req.off, req.reqLen, fileLen),
			nil,
		)
	}
	if err := write(req.off, data); err != nil {
		return err
	}
	completed.addFlushed(req.off, dataLen)
	if len(completed.ranges) > 0 && completed.ranges[0].Start <= *contiguous && completed.ranges[0].End > *contiguous {
		*contiguous = completed.ranges[0].End
		sl.readCursor.Store(*contiguous)
	}
	if dataLen < req.reqLen {
		*shortRetry = append(*shortRetry, sftpShortReadRange{
			off:    req.off + dataLen,
			length: req.reqLen - dataLen,
		})
	}
	return nil
}

func classifySFTPReadTransportErr(ctx context.Context, msg string, err error) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, ErrProtocol) || errors.Is(err, ErrAuthFailed) || errors.Is(err, ErrRemoteNotFound) {
		return err
	}
	return newTransientTransferErr(msg, err, 0)
}

type sftpRawSession struct {
	sshClient *ssh.Client
	closeNet  func()
	sshSess   *ssh.Session
	stdin     io.WriteCloser
	stdout    io.Reader
	wire      *sftpWireClient
	closeOnce func()
}

func (rs *sftpRawSession) Close() {
	if rs == nil || rs.closeOnce == nil {
		return
	}
	rs.closeOnce()
}

type sftpInitialSessionHolder struct {
	mu            sync.Mutex
	raw           *sftpRawSession
	adoptedHandle []byte
	adoptedPath   string
}

func (h *sftpInitialSessionHolder) peekWire() *sftpWireClient {
	h.mu.Lock()
	var w *sftpWireClient
	if h.raw != nil {
		w = h.raw.wire
	}
	h.mu.Unlock()
	return w
}

func (h *sftpInitialSessionHolder) setAdoptedHandle(handle []byte, remotePath string) {
	h.mu.Lock()
	h.adoptedHandle = handle
	h.adoptedPath = remotePath
	h.mu.Unlock()
}

func (h *sftpInitialSessionHolder) claim() (*sftpRawSession, []byte, string) {
	h.mu.Lock()
	raw := h.raw
	handle := h.adoptedHandle
	path := h.adoptedPath
	h.raw = nil
	h.adoptedHandle = nil
	h.adoptedPath = ""
	h.mu.Unlock()
	return raw, handle, path
}

func (h *sftpInitialSessionHolder) closeUnused(ctx context.Context) {
	raw, handle, _ := h.claim()
	if raw == nil {
		return
	}
	if len(handle) > 0 && ctx.Err() == nil && raw.wire != nil {
		_ = raw.wire.closeHandle(handle)
	}
	raw.Close()
}

type sftpConnSession struct {
	closeOnce func()
	pipe      *sftpPipelinedClient
}

func promoteRawSFTPSession(raw *sftpRawSession) (*sftpConnSession, error) {
	var initID uint32
	if raw.wire != nil {
		initID = raw.wire.nextID
	}
	pipe, err := newSFTPPipelinedClient(raw.stdout, raw.stdin, initID, raw.closeOnce)
	if err != nil {
		raw.Close()
		return nil, err
	}
	return &sftpConnSession{
		closeOnce: raw.closeOnce,
		pipe:      pipe,
	}, nil
}

func (cs *sftpConnSession) Close() error {
	if cs == nil {
		return nil
	}
	if cs.pipe != nil {
		_ = cs.pipe.Close()
	}
	if cs.closeOnce != nil {
		cs.closeOnce()
	}
	return nil
}

type sftpSliceWorker struct {
	eng           *SFTPEngine
	snap          *sftpConfigSnapshot
	tgt           *sftpTarget
	authMethods   []ssh.AuthMethod
	dialTimeout   time.Duration
	rawURI        string
	workerID      int
	conn          *sftpConnSession
	adoptedHandle []byte
	adoptedPath   string
}

func (e *SFTPEngine) newSFTPWorkerFactory(
	initial *sftpInitialSessionHolder,
	snap *sftpConfigSnapshot,
	tgt *sftpTarget,
	authMethods []ssh.AuthMethod,
	dialTimeout time.Duration,
	rawURI string,
) workerFactory {
	return func(ctx context.Context, workerID int) (sliceWorker, error) {
		var (
			raw           *sftpRawSession
			adoptedHandle []byte
			adoptedPath   string
		)
		if workerID == 0 && initial != nil {
			raw, adoptedHandle, adoptedPath = initial.claim()
		}
		if raw == nil {
			var err error
			raw, err = e.openRawSFTPSession(ctx, snap, tgt, authMethods, dialTimeout, rawURI, workerID, true)
			if err != nil {
				return nil, err
			}
		}
		conn, err := promoteRawSFTPSession(raw)
		if err != nil {
			return nil, err
		}
		return &sftpSliceWorker{
			eng:           e,
			snap:          snap,
			tgt:           tgt,
			authMethods:   authMethods,
			dialTimeout:   dialTimeout,
			rawURI:        rawURI,
			workerID:      workerID,
			conn:          conn,
			adoptedHandle: adoptedHandle,
			adoptedPath:   adoptedPath,
		}, nil
	}
}

func (w *sftpSliceWorker) dropConn() {
	w.adoptedHandle = nil
	w.adoptedPath = ""
	if w.conn != nil {
		_ = w.conn.Close()
		w.conn = nil
	}
}

func (w *sftpSliceWorker) Close() error {
	w.dropConn()
	return nil
}

func (w *sftpSliceWorker) FetchSlice(
	ctx context.Context,
	file *transferFileItem,
	sl *rangeSlice,
	write sliceWriteFunc,
) error {
	if w.conn == nil {
		raw, err := w.eng.openRawSFTPSession(ctx, w.snap, w.tgt, w.authMethods, w.dialTimeout, w.rawURI, w.workerID, true)
		if err != nil {
			return err
		}
		conn, err := promoteRawSFTPSession(raw)
		if err != nil {
			return err
		}
		w.conn = conn
	}

	stopSlice := context.AfterFunc(ctx, w.conn.closeOnce)
	defer stopSlice()

	handle, err := w.acquireFileHandle(ctx, file.RemoteKey)
	if err != nil {
		w.dropConn()
		return err
	}

	readErr := w.conn.pipe.readSlicePipelined(
		ctx, handle, file.Length, sl, w.snap.readChunkSize, w.snap.pipelineDepth, write,
	)
	if readErr != nil {
		w.dropConn()
		return readErr
	}

	if closeErr := w.conn.pipe.closeHandle(ctx, handle); closeErr != nil {
		w.dropConn()
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	return nil
}

func (w *sftpSliceWorker) acquireFileHandle(ctx context.Context, remoteKey string) ([]byte, error) {
	if len(w.adoptedHandle) > 0 {
		h := w.adoptedHandle
		p := w.adoptedPath
		w.adoptedHandle = nil
		w.adoptedPath = ""
		if p == remoteKey {
			return h, nil
		}
		_ = w.conn.pipe.closeHandle(ctx, h)
	}
	return w.conn.pipe.openRead(ctx, remoteKey)
}
