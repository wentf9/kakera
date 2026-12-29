package bt

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/sys"
)

func verifyNoLeaks(t *testing.T) {
	t.Helper()
	goleak.VerifyNone(t)
}

type trackerAnnounceRecord struct {
	Event      string
	InfoHash   [20]byte
	PeerID     string
	UserAgent  string
	Port       int
	Uploaded   int64
	Downloaded int64
	Left       int64
	RawQuery   string
}

type trackerPeerEntry struct {
	ip   net.IP
	port uint16
}

type loopbackTracker struct {
	srv     *httptest.Server
	mu      sync.Mutex
	peers   map[[20]byte]map[string]trackerPeerEntry
	records []trackerAnnounceRecord
	notify  chan struct{}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func newLoopbackTracker(t *testing.T) *loopbackTracker {
	t.Helper()
	tr := &loopbackTracker{
		peers:  make(map[[20]byte]map[string]trackerPeerEntry),
		notify: make(chan struct{}, 64),
	}
	tr.srv = httptest.NewServer(http.HandlerFunc(tr.handleAnnounce))
	return tr
}

func (tr *loopbackTracker) Close() {
	if tr != nil && tr.srv != nil {
		tr.srv.Close()
	}
}

func (tr *loopbackTracker) URL(extraQuery string) string {
	if extraQuery == "" {
		return tr.srv.URL + "/announce"
	}
	return tr.srv.URL + "/announce?" + extraQuery
}

func (tr *loopbackTracker) handleAnnounce(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	rawIH := q.Get("info_hash")
	if len(rawIH) != 20 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	var ih [20]byte
	copy(ih[:], rawIH)

	peerID := q.Get("peer_id")
	event := q.Get("event")
	port, _ := strconv.Atoi(q.Get("port"))
	uploaded, _ := strconv.ParseInt(q.Get("uploaded"), 10, 64)
	downloaded, _ := strconv.ParseInt(q.Get("downloaded"), 10, 64)
	left, _ := strconv.ParseInt(q.Get("left"), 10, 64)

	rec := trackerAnnounceRecord{
		Event:      event,
		InfoHash:   ih,
		PeerID:     peerID,
		UserAgent:  r.UserAgent(),
		Port:       port,
		Uploaded:   uploaded,
		Downloaded: downloaded,
		Left:       left,
		RawQuery:   r.URL.RawQuery,
	}

	tr.mu.Lock()
	tr.records = append(tr.records, rec)
	swarm, ok := tr.peers[ih]
	if !ok {
		swarm = make(map[string]trackerPeerEntry)
		tr.peers[ih] = swarm
	}
	if event == "stopped" {
		delete(swarm, peerID)
	} else if port > 0 && port <= 65535 {
		swarm[peerID] = trackerPeerEntry{
			ip:   net.IPv4(127, 0, 0, 1).To4(),
			port: uint16(port),
		}
	}
	var compact []byte
	for pid, pe := range swarm {
		if pid == peerID {
			continue
		}
		var entry [6]byte
		copy(entry[:4], pe.ip.To4())
		binary.BigEndian.PutUint16(entry[4:6], pe.port)
		compact = append(compact, entry[:]...)
	}
	tr.mu.Unlock()

	select {
	case tr.notify <- struct{}{}:
	default:
	}

	resp := map[string]any{
		"interval":   60,
		"complete":   1,
		"incomplete": 1,
		"peers":      compact,
	}
	var buf bytes.Buffer
	_ = bencode.NewEncoder(&buf).Encode(resp)
	w.Header().Set("Content-Type", "text/plain")
	_, _ = w.Write(buf.Bytes())
}

func (tr *loopbackTracker) Records() []trackerAnnounceRecord {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	out := make([]trackerAnnounceRecord, len(tr.records))
	copy(out, tr.records)
	return out
}

func (tr *loopbackTracker) WaitForRecord(t *testing.T, timeout time.Duration, pred func(trackerAnnounceRecord) bool) trackerAnnounceRecord {
	t.Helper()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for {
		for _, rec := range tr.Records() {
			if pred(rec) {
				return rec
			}
		}
		select {
		case <-tr.notify:
		case <-deadline.C:
			t.Fatalf("timed out after %v waiting for tracker announce record; got %+v", timeout, tr.Records())
		}
	}
}

type seedFileSpec struct {
	relPath string
	data    []byte
}

type builtTestTorrent struct {
	metaBlob  []byte
	metaInfo  *metainfo.MetaInfo
	info      metainfo.Info
	infoHash  metainfo.Hash
	magnetURI string
	digests   map[string][32]byte
}

func buildTestTorrent(
	t *testing.T,
	fs ports.ScopedRootFS,
	seedDir pathalg.LocalDir,
	name string,
	files []seedFileSpec,
	pieceLength int64,
	trackerURL string,
	private bool,
) builtTestTorrent {
	t.Helper()
	if err := fs.EnsureRoot(seedDir, defaultDirPerm); err != nil {
		t.Fatalf("EnsureRoot(%s): %v", seedDir.Raw(), err)
	}
	flavor := fs.LocalPathFlavor()
	digests := make(map[string][32]byte, len(files))

	var info metainfo.Info
	info.Name = name
	info.PieceLength = pieceLength
	if private {
		priv := true
		info.Private = &priv
	}

	var concat bytes.Buffer
	if len(files) == 1 && files[0].relPath == "" {
		dest, err := pathalg.LocalRootedDestFromComponentsFor(flavor, name)
		if err != nil {
			t.Fatalf("LocalRootedDestFromComponentsFor(%s): %v", name, err)
		}
		writeSeedFile(t, fs, seedDir, dest, files[0].data)
		info.Length = int64(len(files[0].data))
		concat.Write(files[0].data)
		digests[name] = sha256.Sum256(files[0].data)
	} else {
		for _, sf := range files {
			comps := append([]string{name}, strings.Split(sf.relPath, "/")...)
			dest, err := pathalg.LocalRootedDestFromComponentsFor(flavor, comps...)
			if err != nil {
				t.Fatalf("LocalRootedDestFromComponentsFor(%v): %v", comps, err)
			}
			writeSeedFile(t, fs, seedDir, dest, sf.data)
			info.Files = append(info.Files, metainfo.FileInfo{
				Path:   strings.Split(sf.relPath, "/"),
				Length: int64(len(sf.data)),
			})
			concat.Write(sf.data)
			digests[strings.Join(comps, "/")] = sha256.Sum256(sf.data)
		}
	}

	pieces, err := metainfo.GeneratePieces(bytes.NewReader(concat.Bytes()), pieceLength, nil)
	if err != nil {
		t.Fatalf("GeneratePieces: %v", err)
	}
	info.Pieces = pieces

	infoBytes, err := bencode.Marshal(&info)
	if err != nil {
		t.Fatalf("bencode.Marshal(info): %v", err)
	}
	mi := &metainfo.MetaInfo{
		Announce:  trackerURL,
		InfoBytes: infoBytes,
	}
	if trackerURL != "" {
		mi.AnnounceList = [][]string{{trackerURL}}
	}
	var blob bytes.Buffer
	if err := mi.Write(&blob); err != nil {
		t.Fatalf("mi.Write: %v", err)
	}
	ih := mi.HashInfoBytes()

	magnet := "magnet:?xt=urn:btih:" + ih.HexString() + "&dn=" + url.QueryEscape(name)
	if trackerURL != "" {
		magnet += "&tr=" + url.QueryEscape(trackerURL)
	}
	return builtTestTorrent{
		metaBlob:  blob.Bytes(),
		metaInfo:  mi,
		info:      info,
		infoHash:  ih,
		magnetURI: magnet,
		digests:   digests,
	}
}

func writeSeedFile(t *testing.T, fs ports.ScopedRootFS, dir pathalg.LocalDir, dest pathalg.LocalRootedDest, data []byte) {
	t.Helper()
	raf, err := fs.OpenRandomAccess(dir, dest, defaultFilePerm)
	if err != nil {
		t.Fatalf("OpenRandomAccess(%s): %v", dest.SlashPath(), err)
	}
	if len(data) > 0 {
		if _, err := raf.WriteAt(data, 0); err != nil {
			_ = raf.Close()
			t.Fatalf("WriteAt(%s): %v", dest.SlashPath(), err)
		}
	}
	if err := errors.Join(raf.Sync(), raf.Close()); err != nil {
		t.Fatalf("Sync/Close(%s): %v", dest.SlashPath(), err)
	}
}

func newLoopbackSeeder(
	t *testing.T,
	fs ports.ScopedRootFS,
	seedDir pathalg.LocalDir,
	built builtTestTorrent,
) (*torrent.Client, *torrent.Torrent, func()) {
	t.Helper()
	cc := torrent.NewDefaultClientConfig()
	cc.DefaultStorage = disabledStorageClient{}
	cc.Slogger = slog.New(slog.DiscardHandler)
	cc.ListenHost = func(string) string { return "127.0.0.1" }
	cc.ListenPort = 0
	cc.NoDHT = true
	cc.DisablePEX = true
	cc.NoDefaultPortForwarding = true
	cc.DisableWebtorrent = true
	cc.DisableIPv6 = true
	cc.DisableUTP = true
	cc.Seed = true
	cc.Bep20 = "-SD0100-"

	cl, err := torrent.NewClient(cc)
	if err != nil {
		t.Fatalf("torrent.NewClient(seeder): %v", err)
	}

	opts := defaultTestEffectiveOptions()
	layout, err := buildTorrentLayout(&built.info, opts, nil, DefaultPartSuffix, fs.LocalPathFlavor())
	if err != nil {
		cl.Close()
		t.Fatalf("buildTorrentLayout(seeder): %v", err)
	}
	st := newScopedTorrentStorage(context.Background(), fs, seedDir, seedDir, layout, true, nil)

	spec := torrent.TorrentSpecFromMetaInfo(built.metaInfo)
	spec.Storage = st
	spec.DisallowDataDownload = true
	tor, _, err := cl.AddTorrentSpec(spec)
	if err != nil {
		_ = st.Close()
		cl.Close()
		t.Fatalf("seeder.AddTorrentSpec: %v", err)
	}
	<-tor.GotInfo()
	verifyCtx, verifyCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer verifyCancel()
	if err := tor.VerifyDataContext(verifyCtx); err != nil {
		tor.Drop()
		_ = st.Close()
		cl.Close()
		t.Fatalf("seeder.VerifyDataContext: %v", err)
	}
	cleanup := func() {
		tor.Drop()
		_ = st.Close()
		cl.Close()
	}
	return cl, tor, cleanup
}

func makeDeterministicPayload(size int, seed byte) []byte {
	out := make([]byte, size)
	x := uint32(seed) + 1
	for i := range out {
		x = x*1664525 + 1013904223
		out[i] = byte(x >> 24)
	}
	return out
}

func mustTestDir(t *testing.T, raw string) pathalg.LocalDir {
	t.Helper()
	dir, err := osfs.ResolveLocalDir(raw)
	if err != nil {
		t.Fatalf("ResolveLocalDir(%q): %v", raw, err)
	}
	return dir
}

func defaultTestEffectiveOptions() option.EffectiveTaskOptions {
	eff, err := option.Resolve(
		option.TaskOptions{},
		option.CategoryOptions{},
		option.DomainOptions{},
		option.DefaultGlobalOptions(),
	)
	if err != nil {
		panic(err)
	}
	return eff
}

func mustSeedTimeDuration(t *testing.T, d time.Duration) option.SeedTime {
	t.Helper()
	st, err := option.SeedTimeDuration(algebraic.FromStdDuration(d))
	if err != nil {
		t.Fatalf("SeedTimeDuration(%v): %v", d, err)
	}
	return st
}

func makeTestBTTask(
	t *testing.T,
	targetDir pathalg.LocalDir,
	tempDir algebraic.Option[pathalg.LocalDir],
	state task.TaskStateKind,
	metaBlob []byte,
	uris []string,
) *task.Task {
	t.Helper()
	id := task.TaskID(1001)
	now := time.Now().UTC()
	var ihOpt algebraic.Option[task.InfoHash]
	if len(metaBlob) > 0 {
		tm, err := task.ParseTorrentMeta(metaBlob)
		if err != nil {
			t.Fatalf("ParseTorrentMeta: %v", err)
		}
		ihOpt = algebraic.Some(tm.InfoHash)
	} else if len(uris) > 0 {
		if ih, ok := task.ParseMagnetInfoHash(uris[0]); ok {
			ihOpt = algebraic.Some(ih)
		}
	}
	tk := &task.Task{
		ID:              id,
		Protocol:        task.ProtocolBitTorrent,
		State:           state,
		FinalizingPhase: task.FinalizingPhaseNone,
		URIs:            uris,
		InfoHash:        ihOpt,
		MetaBlob:        metaBlob,
		TempDir:         tempDir,
		TargetDir:       targetDir,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if state == task.StateSeeding {
		tk.CompletedAt = algebraic.Some(now)
	}
	return tk
}

type recordingCallbacks struct {
	fs          ports.ScopedRootFS
	workDir     pathalg.LocalDir
	targetDir   pathalg.LocalDir
	partSuffix  string
	autoCommit  bool
	onMetaHook  func(ports.ResolvedMetadata)
	onMetaErr   error
	renameDest  func(pathalg.LocalRootedDest) pathalg.LocalRootedDest
	onComplete1 func()

	mu                sync.Mutex
	sess              ports.ProtocolSession
	pendingFinalFiles []task.TaskFile
	finalizedErr      error
	metas             []ports.ResolvedMetadata
	progresses        []task.TaskProgress
	metrics           []task.TaskLiveMetrics
	stateHints        []task.TaskStateKind
	completedCnt      int
	errKind           task.ErrorKind
	errVal            error
	metaCh            chan ports.ResolvedMetadata
	completedCh       chan int
	errCh             chan error
	seedingHintCh     chan struct{}
}

func newRecordingCallbacks(fs ports.ScopedRootFS, workDir, targetDir pathalg.LocalDir, autoCommit bool) *recordingCallbacks {
	return &recordingCallbacks{
		fs:            fs,
		workDir:       workDir,
		targetDir:     targetDir,
		partSuffix:    DefaultPartSuffix,
		autoCommit:    autoCommit,
		metaCh:        make(chan ports.ResolvedMetadata, 4),
		completedCh:   make(chan int, 8),
		errCh:         make(chan error, 4),
		seedingHintCh: make(chan struct{}, 2),
	}
}

func (c *recordingCallbacks) bindSession(sess ports.ProtocolSession) {
	c.mu.Lock()
	c.sess = sess
	pending := c.pendingFinalFiles
	c.pendingFinalFiles = nil
	c.mu.Unlock()
	if pending != nil {
		if fa, ok := sess.(ports.FinalizedAwareSession); ok {
			if err := fa.OnFinalized(pending); err != nil {
				c.mu.Lock()
				c.finalizedErr = err
				c.mu.Unlock()
			}
		}
	}
}

func (c *recordingCallbacks) OnMetadataResolved(_ context.Context, meta ports.ResolvedMetadata) error {
	cp := meta.Clone()
	c.mu.Lock()
	c.metas = append(c.metas, cp)
	metaErr := c.onMetaErr
	c.mu.Unlock()
	if c.onMetaHook != nil {
		c.onMetaHook(cp)
	}
	select {
	case c.metaCh <- cp:
	default:
	}
	return metaErr
}

func (c *recordingCallbacks) OnProgress(snapshot task.TaskProgress, metrics task.TaskLiveMetrics) {
	cp := snapshot.Clone()
	mc := metrics.Clone()
	c.mu.Lock()
	c.progresses = append(c.progresses, cp)
	c.metrics = append(c.metrics, mc)
	c.mu.Unlock()
}

func (c *recordingCallbacks) OnStateHint(state task.TaskStateKind) {
	c.mu.Lock()
	c.stateHints = append(c.stateHints, state)
	c.mu.Unlock()
	if state == task.StateSeeding {
		select {
		case c.seedingHintCh <- struct{}{}:
		default:
		}
	}
}

func (c *recordingCallbacks) OnCompleted() {
	c.mu.Lock()
	c.completedCnt++
	cnt := c.completedCnt
	var files []task.TaskFile
	if len(c.metas) > 0 {
		files = append([]task.TaskFile(nil), c.metas[len(c.metas)-1].Files...)
	}
	c.mu.Unlock()

	if cnt == 1 && c.autoCommit && c.fs != nil {
		committed := c.commitFiles(files)
		if c.onComplete1 != nil {
			c.onComplete1()
		}
		c.notifyFinalized(committed)
	}

	select {
	case c.completedCh <- cnt:
	default:
	}
}

func (c *recordingCallbacks) commitFiles(files []task.TaskFile) []task.TaskFile {
	_ = c.fs.EnsureRoot(c.targetDir, defaultDirPerm)
	committed := make([]task.TaskFile, len(files))
	copy(committed, files)
	for i, f := range files {
		if !f.Selected {
			continue
		}
		partDest, err := f.RelPath.WithSuffix(c.partSuffix)
		if err != nil {
			continue
		}
		finalDest := f.RelPath
		if c.renameDest != nil {
			finalDest = c.renameDest(finalDest)
		}
		if dirSegs := finalDest.DirSegments(); len(dirSegs) > 0 {
			if parentDest, pErr := pathalg.LocalRootedDestFromComponentsFor(c.fs.LocalPathFlavor(), dirSegs...); pErr == nil {
				_ = c.fs.WithRoot(c.targetDir, func(root ports.RootHandle) error {
					return root.MkdirAll(parentDest, defaultDirPerm)
				})
			}
		}
		_ = c.fs.RenameAcrossDirs(c.workDir, partDest, c.targetDir, finalDest)
		committed[i].RelPath = finalDest
	}
	return committed
}

func (c *recordingCallbacks) notifyFinalized(committed []task.TaskFile) {
	c.mu.Lock()
	sess := c.sess
	if sess == nil {
		c.pendingFinalFiles = committed
		c.mu.Unlock()
		return
	}
	c.mu.Unlock()
	if fa, ok := sess.(ports.FinalizedAwareSession); ok {
		if err := fa.OnFinalized(committed); err != nil {
			c.mu.Lock()
			c.finalizedErr = err
			c.mu.Unlock()
		}
	}
}

func (c *recordingCallbacks) OnError(kind task.ErrorKind, err error) {
	c.mu.Lock()
	c.errKind = kind
	c.errVal = err
	c.mu.Unlock()
	select {
	case c.errCh <- err:
	default:
	}
}

func (c *recordingCallbacks) waitCompleted(t *testing.T, wantCount int, timeout time.Duration) {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		c.mu.Lock()
		got := c.completedCnt
		errVal := c.errVal
		c.mu.Unlock()
		if errVal != nil {
			t.Fatalf("unexpected OnError while waiting for completion #%d: %v", wantCount, errVal)
		}
		if got >= wantCount {
			return
		}
		select {
		case <-c.completedCh:
		case err := <-c.errCh:
			t.Fatalf("unexpected OnError while waiting for completion #%d: %v", wantCount, err)
		case <-timer.C:
			t.Fatalf("timed out after %v waiting for OnCompleted #%d (got %d)", timeout, wantCount, got)
		}
	}
}

func (c *recordingCallbacks) lastMeta() (ports.ResolvedMetadata, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.metas) == 0 {
		return ports.ResolvedMetadata{}, false
	}
	return c.metas[len(c.metas)-1].Clone(), true
}

func readScopedFileSHA256(t *testing.T, fs ports.ScopedRootFS, dir pathalg.LocalDir, dest pathalg.LocalRootedDest) ([32]byte, int64) {
	t.Helper()
	var sum [32]byte
	var size int64
	err := fs.WithRoot(dir, func(root ports.RootHandle) error {
		rc, openErr := root.OpenRead(dest)
		if openErr != nil {
			return openErr
		}
		defer func() { _ = rc.Close() }()
		h := sha256.New()
		n, copyErr := io.Copy(h, rc)
		if copyErr != nil {
			return copyErr
		}
		size = n
		copy(sum[:], h.Sum(nil))
		return nil
	})
	if err != nil {
		t.Fatalf("readScopedFileSHA256(%s): %v", dest.SlashPath(), err)
	}
	return sum, size
}

func newLoopbackEngineConfig(fs ports.ScopedRootFS, logger *slog.Logger) Config {
	return Config{
		FS:                      fs,
		Clock:                   sys.NewRealClock(),
		Logger:                  logger,
		ListenHost:              "127.0.0.1",
		ListenPort:              0,
		EnableDHT:               false,
		EnablePEX:               false,
		EnableLPD:               false,
		NoDefaultPortForwarding: true,
		DisableIPv6:             true,
		DisableUTP:              true,
	}
}

type syncCountingScopedFS struct {
	ports.ScopedRootFS
	partSyncCount atomic.Int64
	partSuffix    string
}

func (f *syncCountingScopedFS) OpenRandomAccess(dir pathalg.LocalDir, dest pathalg.LocalRootedDest, perm fs.FileMode) (ports.RandomAccessFile, error) {
	raf, err := f.ScopedRootFS.OpenRandomAccess(dir, dest, perm)
	if err != nil {
		return nil, err
	}
	isPart := strings.HasSuffix(dest.Base(), f.partSuffix)
	return &syncCountingRAF{RandomAccessFile: raf, counter: &f.partSyncCount, countSync: isPart}, nil
}

func (f *syncCountingScopedFS) OpenRandomAccessReadOnly(dir pathalg.LocalDir, dest pathalg.LocalRootedDest) (ports.RandomAccessFile, error) {
	raf, err := f.ScopedRootFS.OpenRandomAccessReadOnly(dir, dest)
	if err != nil {
		return nil, err
	}
	isPart := strings.HasSuffix(dest.Base(), f.partSuffix)
	return &syncCountingRAF{RandomAccessFile: raf, counter: &f.partSyncCount, countSync: isPart}, nil
}

type syncCountingRAF struct {
	ports.RandomAccessFile
	counter   *atomic.Int64
	countSync bool
}

func (r *syncCountingRAF) Sync() error {
	if r.countSync && r.counter != nil {
		r.counter.Add(1)
	}
	return r.RandomAccessFile.Sync()
}
