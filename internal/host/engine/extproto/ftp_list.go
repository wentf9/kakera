package extproto

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/ports"
)

type ftpInitialControlHolder struct {
	mu   sync.Mutex
	ctrl *ftpControl
}

func (h *ftpInitialControlHolder) peek() *ftpControl {
	h.mu.Lock()
	c := h.ctrl
	h.mu.Unlock()
	return c
}

func (h *ftpInitialControlHolder) claim() *ftpControl {
	h.mu.Lock()
	c := h.ctrl
	h.ctrl = nil
	h.mu.Unlock()
	return c
}

func (h *ftpInitialControlHolder) closeUnused() {
	if c := h.claim(); c != nil {
		_ = c.close()
	}
}

func dialFTPDataConn(
	ctx context.Context,
	ctrl *ftpControl,
	dialTimeout time.Duration,
) (rawConn net.Conn, closeRaw func(), stopData func() bool, err error) {
	dataAddr, err := ctrl.openPassiveAddr()
	if err != nil {
		return nil, nil, nil, err
	}
	rawConn, err = (&net.Dialer{Timeout: dialTimeout}).DialContext(ctx, "tcp", dataAddr)
	if err != nil {
		return nil, nil, nil, err
	}
	closeRaw = sync.OnceFunc(func() { _ = rawConn.Close() })
	stopData = context.AfterFunc(ctx, closeRaw)
	return rawConn, closeRaw, stopData, nil
}

func (e *FTPEngine) runFTPFixedSizeFile(
	ctx context.Context,
	s *Session,
	initial *ftpInitialControlHolder,
	params ftpDialParams,
	sizeVal int64,
) error {
	ctrl := initial.peek()
	acceptRanges, err := ctrl.probeRestSupport()
	if err != nil {
		return err
	}
	meta := remoteResource{
		SuggestedName: extractUntrustedBase(params.tgt.remotePath),
		TotalLength:   sizeVal,
		AcceptRanges:  acceptRanges,
	}
	plan, alreadyComplete, err := s.prepareSingleFilePlan(ctx, meta, params.tgt.remotePath)
	if err != nil {
		return err
	}
	if alreadyComplete {
		ctrl.quitBestEffort()
		return nil
	}
	return s.runTransferPlan(ctx, plan, e.newFTPWorkerFactory(initial, params), nil)
}

func (e *FTPEngine) runFTPRecursive(
	ctx context.Context,
	s *Session,
	initial *ftpInitialControlHolder,
	params ftpDialParams,
) error {
	entries, err := e.listFTPRecursive(ctx, initial.peek(), params)
	if err != nil {
		return err
	}
	return s.runRecursivePlan(ctx, "", entries, e.newFTPWorkerFactory(initial, params))
}

type ftpListedItem struct {
	name         string
	isDir        bool
	size         int64
	hasSize      bool
	lastModified string
}

type ftpDirBFSItem struct {
	remoteDir string
	relPrefix []string
	depth     int
}

func normalizeFTPDirPath(p string) string {
	trimmed := strings.TrimRight(p, "/")
	if trimmed == "" {
		return "/"
	}
	if !strings.HasPrefix(trimmed, "/") {
		return "/" + trimmed
	}
	return trimmed
}

func joinFTPPath(dir, name string) string {
	if dir == "/" {
		return "/" + name
	}
	return dir + "/" + name
}

func parseNonNegDecimal(s string) (int64, bool) {
	if s == "" {
		return 0, false
	}
	var v int64
	for i := range len(s) {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		d := int64(c - '0')
		if v > (math.MaxInt64-d)/10 {
			return 0, false
		}
		v = v*10 + d
	}
	return v, true
}

type ftpListState struct {
	visited   map[string]struct{}
	seenFiles map[string]struct{}
	queue     []ftpDirBFSItem
	entries   []remoteListedEntry
}

func (e *FTPEngine) listFTPRecursive(
	ctx context.Context,
	ctrl *ftpControl,
	params ftpDialParams,
) ([]remoteListedEntry, error) {
	rootDir := normalizeFTPDirPath(params.tgt.remotePath)
	st := &ftpListState{
		visited:   map[string]struct{}{rootDir: {}},
		seenFiles: make(map[string]struct{}),
		queue:     []ftpDirBFSItem{{remoteDir: rootDir, depth: 0}},
	}
	var (
		totalListedBytes int64
		mlsdUnsupported  bool
	)

	for len(st.queue) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		cur := st.queue[0]
		st.queue = st.queue[1:]

		if err := ftpCWDForListing(ctrl, cur.remoteDir); err != nil {
			return nil, err
		}
		remBudget := e.cfg.MaxListingBytes - totalListedBytes
		if remBudget < 0 {
			return nil, wrapRedactedErr(ErrRecursiveLimitExceeded, "FTP recursive listing byte limit exceeded", nil)
		}

		items, bytesRead, err := e.readFTPDirectoryEntries(ctx, ctrl, params, remBudget, &mlsdUnsupported)
		if err != nil {
			return nil, err
		}
		totalListedBytes += bytesRead

		for _, it := range items {
			if err := e.collectFTPDirEntry(ctrl, cur, it, st); err != nil {
				return nil, err
			}
		}
	}

	if len(st.entries) == 0 {
		return nil, wrapRedactedErr(ErrEmptyDirectory, "FTP directory contains no downloadable files", nil)
	}
	acceptRanges, err := ctrl.probeRestSupport()
	if err != nil {
		return nil, err
	}
	for i := range st.entries {
		st.entries[i].AcceptRanges = acceptRanges
	}
	return st.entries, nil
}

func (e *FTPEngine) collectFTPDirEntry(ctrl *ftpControl, cur ftpDirBFSItem, it ftpListedItem, st *ftpListState) error {
	if shouldSkipFTPListedName(it.name) {
		return nil
	}
	if strings.ContainsRune(it.name, '/') {
		return fmt.Errorf("%w: FTP listing entry %q contains '/'", pathalg.ErrPathTraversal, it.name)
	}
	fullPath := joinFTPPath(cur.remoteDir, it.name)
	if it.isDir {
		nextDepth := cur.depth + 1
		if e.cfg.MaxRecursiveDepth > 0 && nextDepth > e.cfg.MaxRecursiveDepth {
			return wrapRedactedErr(ErrRecursiveLimitExceeded, fmt.Sprintf("FTP recursive depth %d exceeds limit %d", nextDepth, e.cfg.MaxRecursiveDepth), nil)
		}
		if _, seen := st.visited[fullPath]; !seen {
			st.visited[fullPath] = struct{}{}
			st.queue = append(st.queue, ftpDirBFSItem{remoteDir: fullPath, relPrefix: appendSegCopy(cur.relPrefix, it.name), depth: nextDepth})
		}
		return nil
	}
	if _, dup := st.seenFiles[fullPath]; dup {
		return nil
	}
	st.seenFiles[fullPath] = struct{}{}

	fileSize := it.size
	if !it.hasSize {
		sz, ok, sErr := ctrl.trySize(fullPath)
		if sErr != nil {
			return sErr
		}
		if !ok {
			return wrapRedactedErr(ErrProtocol, "FTP LIST entry missing size and SIZE command failed", nil)
		}
		fileSize = sz
	}
	st.entries = append(st.entries, remoteListedEntry{
		RelSegments:  appendSegCopy(cur.relPrefix, it.name),
		RemoteKey:    fullPath,
		Size:         fileSize,
		LastModified: it.lastModified,
	})
	if e.cfg.MaxRecursiveFiles > 0 && len(st.entries) > e.cfg.MaxRecursiveFiles {
		return wrapRedactedErr(ErrRecursiveLimitExceeded, fmt.Sprintf("FTP recursive file count exceeds limit %d", e.cfg.MaxRecursiveFiles), nil)
	}
	return nil
}

func ftpCWDForListing(ctrl *ftpControl, dir string) error {
	code, msg, err := ctrl.cmd("CWD " + dir)
	if err != nil {
		return wrapRedactedErr(ErrProtocol, "FTP CWD failed", err)
	}
	switch code {
	case 250:
		return nil
	case 550:
		return wrapRedactedErr(ErrRemoteNotFound, fmt.Sprintf("FTP CWD 550 %s", msg), nil)
	case 530, 532:
		return wrapRedactedErr(ErrAuthFailed, fmt.Sprintf("FTP CWD %d %s", code, msg), nil)
	default:
		return mapFTPCmdReject("FTP CWD", code, msg)
	}
}

func (e *FTPEngine) readFTPDirectoryEntries(
	ctx context.Context,
	ctrl *ftpControl,
	params ftpDialParams,
	maxBytes int64,
	mlsdUnsupported *bool,
) ([]ftpListedItem, int64, error) {
	if !*mlsdUnsupported {
		body, unsupported, err := e.fetchFTPListingData(ctx, ctrl, "MLSD", params, maxBytes)
		if err != nil {
			return nil, 0, err
		}
		if !unsupported {
			return parseMLSDResponse(body), int64(len(body)), nil
		}
		*mlsdUnsupported = true
	}

	body, _, err := e.fetchFTPListingData(ctx, ctrl, "LIST", params, maxBytes)
	if err != nil {
		return nil, 0, err
	}
	return parseFTPListResponse(body), int64(len(body)), nil
}

func (e *FTPEngine) fetchFTPListingData(
	ctx context.Context,
	ctrl *ftpControl,
	cmd string,
	params ftpDialParams,
	maxBytes int64,
) (body string, unsupported bool, err error) {
	rawConn, closeRaw, stopData, err := dialFTPDataConn(ctx, ctrl, params.dialTimeout)
	if err != nil {
		if errors.Is(err, ErrProtocol) || errors.Is(err, errConnLimitReached) || isTransientTransferErr(err) {
			return "", false, err
		}
		return "", false, wrapRedactedErr(ErrProtocol, "FTP "+cmd+" data dial", err)
	}
	defer closeRaw()
	defer stopData()

	code, msg, err := ctrl.cmd(cmd)
	if err != nil {
		return "", false, wrapRedactedErr(ErrProtocol, "FTP "+cmd+" failed", err)
	}
	if cmd == "MLSD" && (code == 500 || code == 502 || code == 504) {
		closeRaw()
		return "", true, nil
	}
	if code != 125 && code != 150 {
		switch code {
		case 550:
			return "", false, wrapRedactedErr(ErrRemoteNotFound, fmt.Sprintf("FTP %s 550 %s", cmd, msg), nil)
		case 530, 532:
			return "", false, wrapRedactedErr(ErrAuthFailed, fmt.Sprintf("FTP %s %d %s", cmd, code, msg), nil)
		default:
			return "", false, mapFTPCmdReject("FTP "+cmd, code, msg)
		}
	}

	reader, tlsData, tlsErr := e.upgradeDataConnTLS(ctx, rawConn, params)
	if tlsErr != nil {
		return "", false, wrapRedactedErr(ErrProtocol, "FTPS "+cmd+" data TLS handshake", tlsErr)
	}
	limit := maxBytes + 1
	if maxBytes == math.MaxInt64 {
		limit = math.MaxInt64
	}
	raw, readErr := io.ReadAll(io.LimitReader(reader, limit))
	if tlsData != nil {
		_ = tlsData.Close()
	}
	closeRaw()
	if readErr != nil {
		if ctx.Err() != nil {
			return "", false, ctx.Err()
		}
		return "", false, wrapRedactedErr(ErrProtocol, "FTP "+cmd+" data read failed", readErr)
	}
	if int64(len(raw)) > maxBytes {
		return "", false, wrapRedactedErr(ErrRecursiveLimitExceeded, fmt.Sprintf("FTP %s response exceeds MaxListingBytes", cmd), nil)
	}

	compCode, compMsg, compErr := ctrl.readResponse()
	if compErr != nil {
		return "", false, wrapRedactedErr(ErrProtocol, "FTP "+cmd+" completion reply", compErr)
	}
	if compCode != 226 && compCode != 250 {
		return "", false, wrapRedactedErr(ErrProtocol, fmt.Sprintf("FTP %s incomplete (%d %s)", cmd, compCode, compMsg), nil)
	}
	return string(raw), false, nil
}

func shouldSkipFTPListedName(name string) bool {
	return name == "" || name == "." || name == ".." || hasControlChars(name)
}

func appendSegCopy(prefix []string, seg string) []string {
	out := make([]string, len(prefix)+1)
	copy(out, prefix)
	out[len(prefix)] = seg
	return out
}

func parseMLSDResponse(body string) []ftpListedItem {
	var out []ftpListedItem
	for _, rawLine := range strings.Split(body, "\n") {
		if line := strings.TrimRight(rawLine, "\r"); line != "" {
			if item, ok := parseMLSDLine(line); ok {
				out = append(out, item)
			}
		}
	}
	return out
}

func parseMLSDLine(line string) (ftpListedItem, bool) {
	spaceIdx := strings.IndexByte(line, ' ')
	if spaceIdx <= 0 || spaceIdx+1 >= len(line) {
		return ftpListedItem{}, false
	}
	factsStr := line[:spaceIdx]
	name := line[spaceIdx+1:]
	if shouldSkipFTPListedName(name) {
		return ftpListedItem{}, false
	}

	var (
		typ     string
		size    int64
		hasSize bool
		modify  string
	)
	for _, token := range strings.Split(factsStr, ";") {
		k, v, ok := strings.Cut(token, "=")
		if !ok {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "type":
			typ = strings.ToLower(strings.TrimSpace(v))
		case "size":
			if sz, okSize := parseNonNegDecimal(strings.TrimSpace(v)); okSize {
				size = sz
				hasSize = true
			}
		case "modify":
			modify = strings.TrimSpace(v)
		}
	}

	switch typ {
	case "file":
		return ftpListedItem{name: name, isDir: false, size: size, hasSize: hasSize, lastModified: modify}, true
	case "dir":
		return ftpListedItem{name: name, isDir: true, lastModified: modify}, true
	default:
		return ftpListedItem{}, false
	}
}

type textFieldSpan struct {
	start int
	end   int
}

func scanFieldSpans(line string, maxFields int) []textFieldSpan {
	var spans []textFieldSpan
	for i, n := 0, len(line); i < n && len(spans) < maxFields; {
		for i < n && (line[i] == ' ' || line[i] == '\t') {
			i++
		}
		if i >= n {
			break
		}
		start := i
		for i < n && line[i] != ' ' && line[i] != '\t' {
			i++
		}
		spans = append(spans, textFieldSpan{start: start, end: i})
	}
	return spans
}

func parseFTPListResponse(body string) []ftpListedItem {
	var out []ftpListedItem
	for _, rawLine := range strings.Split(body, "\n") {
		line := strings.TrimRight(rawLine, "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		if item, ok := parseFTPListLine(line); ok {
			out = append(out, item)
		}
	}
	return out
}

func parseFTPListLine(line string) (ftpListedItem, bool) {
	trimmed := strings.TrimLeft(line, " \t")
	if trimmed == "" || strings.HasPrefix(strings.ToLower(trimmed), "total ") {
		return ftpListedItem{}, false
	}
	if isUnixModePrefix(trimmed) {
		return parseUnixFTPListLine(trimmed)
	}
	return parseDOSFTPListLine(trimmed)
}

func isUnixModePrefix(line string) bool {
	if len(line) < 10 {
		return false
	}
	switch line[0] {
	case '-', 'd', 'l', 'b', 'c', 'p', 's', 'D':
	default:
		return false
	}
	for i := 1; i < 10; i++ {
		switch line[i] {
		case 'r', 'w', 'x', 's', 'S', 't', 'T', '-':
		default:
			return false
		}
	}
	return true
}

func makeUnixListedItem(kind byte, sz int64, name, lastMod string) (ftpListedItem, bool) {
	if shouldSkipFTPListedName(name) {
		return ftpListedItem{}, false
	}
	return ftpListedItem{
		name:         name,
		isDir:        kind == 'd',
		size:         sz,
		hasSize:      kind == '-',
		lastModified: lastMod,
	}, true
}

func parseUnixFTPListLine(line string) (ftpListedItem, bool) {
	kind := line[0]
	if kind != '-' && kind != 'd' {
		return ftpListedItem{}, false
	}
	spans := scanFieldSpans(line, 9)
	if len(spans) >= 9 {
		if sz, ok := parseNonNegDecimal(line[spans[4].start:spans[4].end]); ok && isMonthToken(line[spans[5].start:spans[5].end]) {
			return makeUnixListedItem(kind, sz, line[spans[8].start:], line[spans[5].start:spans[7].end])
		}
	}
	if len(spans) >= 8 {
		if sz, ok := parseNonNegDecimal(line[spans[4].start:spans[4].end]); ok && isISODateToken(line[spans[5].start:spans[5].end]) {
			return makeUnixListedItem(kind, sz, line[spans[7].start:], line[spans[5].start:spans[6].end])
		}
		if sz, ok := parseNonNegDecimal(line[spans[3].start:spans[3].end]); ok && isMonthToken(line[spans[4].start:spans[4].end]) {
			return makeUnixListedItem(kind, sz, line[spans[7].start:], line[spans[4].start:spans[6].end])
		}
	}
	return ftpListedItem{}, false
}

func parseDOSFTPListLine(line string) (ftpListedItem, bool) {
	spans := scanFieldSpans(line, 4)
	if len(spans) < 4 {
		return ftpListedItem{}, false
	}
	dateTok := line[spans[0].start:spans[0].end]
	timeTok := line[spans[1].start:spans[1].end]
	if !strings.ContainsAny(dateTok, "-/") || !strings.Contains(timeTok, ":") {
		return ftpListedItem{}, false
	}
	sizeOrDir := line[spans[2].start:spans[2].end]
	name := line[spans[3].start:]
	if shouldSkipFTPListedName(name) {
		return ftpListedItem{}, false
	}
	lastMod := dateTok + " " + timeTok
	if strings.EqualFold(sizeOrDir, "<DIR>") {
		return ftpListedItem{name: name, isDir: true, lastModified: lastMod}, true
	}
	sz, ok := parseNonNegDecimal(sizeOrDir)
	if !ok {
		return ftpListedItem{}, false
	}
	return ftpListedItem{name: name, isDir: false, size: sz, hasSize: true, lastModified: lastMod}, true
}

func isMonthToken(tok string) bool {
	if len(tok) != 3 {
		return false
	}
	switch strings.ToLower(tok) {
	case "jan", "feb", "mar", "apr", "may", "jun", "jul", "aug", "sep", "oct", "nov", "dec":
		return true
	default:
		return false
	}
}

func isISODateToken(tok string) bool {
	if len(tok) != 10 || tok[4] != '-' || tok[7] != '-' {
		return false
	}
	for i, ch := range tok {
		if i != 4 && i != 7 && (ch < '0' || ch > '9') {
			return false
		}
	}
	return true
}

type ftpSliceWorker struct {
	eng      *FTPEngine
	params   ftpDialParams
	workerID int
	ctrl     *ftpControl
}

func (e *FTPEngine) newFTPWorkerFactory(initial *ftpInitialControlHolder, params ftpDialParams) workerFactory {
	return func(ctx context.Context, workerID int) (sliceWorker, error) {
		var ctrl *ftpControl
		if workerID == 0 && initial != nil {
			ctrl = initial.claim()
		}
		if ctrl == nil {
			var err error
			ctrl, err = e.connectFTPControl(ctx, params, workerID, true)
			if err != nil {
				return nil, err
			}
		}
		return &ftpSliceWorker{eng: e, params: params, workerID: workerID, ctrl: ctrl}, nil
	}
}

func (w *ftpSliceWorker) dropControl() {
	if w.ctrl != nil {
		_ = w.ctrl.close()
		w.ctrl = nil
	}
}

func (w *ftpSliceWorker) Close() error {
	if w.ctrl != nil {
		w.ctrl.quitBestEffort()
		w.dropControl()
	}
	return nil
}

func (w *ftpSliceWorker) FetchSlice(
	ctx context.Context,
	file *transferFileItem,
	sl *rangeSlice,
	write sliceWriteFunc,
) error {
	if w.ctrl == nil {
		ctrl, err := w.eng.connectFTPControl(ctx, w.params, w.workerID, true)
		if err != nil {
			return err
		}
		w.ctrl = ctrl
	}

	stopCtrl := w.ctrl.bindContext(ctx)
	defer stopCtrl()

	offset := max(sl.start, sl.readCursor.Load())
	if offset >= sl.end.Load() {
		return nil
	}

	rawConn, closeRaw, stopData, err := dialFTPDataConn(ctx, w.ctrl, w.params.dialTimeout)
	if err != nil {
		w.dropControl()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, errConnLimitReached) || isTransientTransferErr(err) || errors.Is(err, ErrProtocol) {
			return err
		}
		return newTransientTransferErr("FTP data dial", err, 0)
	}
	defer closeRaw()
	defer stopData()

	if offset > 0 {
		ok, restErr := w.ctrl.tryRest(offset)
		if restErr != nil {
			w.dropControl()
			if errors.Is(restErr, errConnLimitReached) {
				return restErr
			}
			return newTransientTransferErr("FTP REST failed", restErr, 0)
		}
		if !ok {
			w.dropControl()
			return errRangeNotSupported
		}
	}
	if err := w.ctrl.sendRetr(file.RemoteKey); err != nil {
		w.dropControl()
		return err
	}

	streamReader, tlsData, tlsErr := w.eng.upgradeDataConnTLS(ctx, rawConn, w.params)
	if tlsErr != nil {
		w.dropControl()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if isFatalTLSError(tlsErr) {
			return wrapRedactedErr(ErrProtocol, "FTPS data TLS handshake", tlsErr)
		}
		return newTransientTransferErr("FTPS data TLS handshake", tlsErr, 0)
	}
	return w.streamFTPSlice(ctx, file, sl, offset, streamReader, tlsData, closeRaw, write)
}

type ftpSliceStopKind uint8

const (
	ftpSliceContinue ftpSliceStopKind = iota
	ftpSliceStoppedEarly
	ftpSliceReachedEOF
)

func (w *ftpSliceWorker) streamFTPSlice(
	ctx context.Context,
	file *transferFileItem,
	sl *rangeSlice,
	startOffset int64,
	streamReader io.Reader,
	tlsData *tls.Conn,
	closeRaw func(),
	write sliceWriteFunc,
) error {
	buf := make([]byte, defaultStreamBufBytes)
	offset := startOffset
	stopKind := ftpSliceContinue

	for stopKind == ftpSliceContinue {
		if err := ctx.Err(); err != nil {
			w.dropControl()
			return err
		}
		if offset >= sl.end.Load() {
			stopKind = ftpSliceStoppedEarly
			break
		}
		n, readErr := streamReader.Read(buf)
		if n > 0 {
			nextOff, kind, err := w.writeFTPSliceChunk(ctx, file, sl, offset, buf[:n], readErr, streamReader, write)
			if err != nil {
				w.dropControl()
				return err
			}
			offset = nextOff
			if kind != ftpSliceContinue {
				stopKind = kind
				break
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				stopKind = ftpSliceReachedEOF
				break
			}
			w.dropControl()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return newTransientTransferErr("FTP data read failed", readErr, 0)
		}
	}

	return w.finishFTPSlice(ctx, file, sl, offset, stopKind, tlsData, closeRaw)
}

func (w *ftpSliceWorker) writeFTPSliceChunk(
	ctx context.Context,
	file *transferFileItem,
	sl *rangeSlice,
	offset int64,
	chunk []byte,
	readErr error,
	streamReader io.Reader,
	write sliceWriteFunc,
) (int64, ftpSliceStopKind, error) {
	allowed, hitEnd := sl.claimWriteSpan(offset, int64(len(chunk)))
	if allowed > 0 {
		if err := write(offset, chunk[:allowed]); err != nil {
			return offset, ftpSliceContinue, err
		}
		offset += allowed
	}
	if !hitEnd {
		return offset, ftpSliceContinue, nil
	}
	if file.Length >= 0 && offset == file.Length && int64(len(chunk)) > allowed {
		return offset, ftpSliceContinue, wrapRedactedErr(ports.ErrSourceChanged, fmt.Sprintf("FTP remote sent excess bytes past expected length %d", file.Length), nil)
	}
	if file.Length < 0 || offset < file.Length {
		return offset, ftpSliceStoppedEarly, nil
	}
	if readErr != nil {
		return offset, ftpSliceContinue, nil
	}
	return offset, ftpSliceReachedEOF, probeFTPDataEOF(ctx, streamReader, file.Length)
}

func probeFTPDataEOF(ctx context.Context, streamReader io.Reader, fileLen int64) error {
	var extra [1]byte
	extraN, extraErr := streamReader.Read(extra[:])
	if extraN > 0 {
		return wrapRedactedErr(ports.ErrSourceChanged, fmt.Sprintf("FTP remote sent excess bytes past expected length %d", fileLen), nil)
	}
	if errors.Is(extraErr, io.EOF) {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return newTransientTransferErr("FTP data EOF read failed", extraErr, 0)
}

func (w *ftpSliceWorker) finishFTPSlice(
	ctx context.Context,
	file *transferFileItem,
	sl *rangeSlice,
	offset int64,
	stopKind ftpSliceStopKind,
	tlsData *tls.Conn,
	closeRaw func(),
) error {
	if stopKind == ftpSliceStoppedEarly {
		// Early mid-file stop: close both data and control conns to avoid ABOR / control reply desync.
		closeRaw()
		w.dropControl()
		return nil
	}
	curEnd := sl.end.Load()
	if offset < curEnd {
		closeRaw()
		w.dropControl()
		return newTransientTransferErr(fmt.Sprintf("FTP premature EOF at %d/%d", offset, curEnd), ErrTruncatedTransfer, 0)
	}
	// Only reuse control connection when slice ran to full file EOF and 226/250 reply is read cleanly.
	if tlsData != nil {
		_ = tlsData.Close()
	}
	closeRaw()
	if stopKind != ftpSliceReachedEOF || file.Length < 0 || curEnd != file.Length {
		w.dropControl()
		return nil
	}
	code, msg, err := w.ctrl.readResponse()
	if err != nil {
		w.dropControl()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return newTransientTransferErr("FTP transfer completion reply", err, 0)
	}
	if code != 226 && code != 250 {
		w.dropControl()
		return wrapRedactedErr(ErrProtocol, fmt.Sprintf("FTP transfer incomplete (%d %s)", code, msg), nil)
	}
	return nil
}
