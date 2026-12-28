package conformance

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/xml"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/events"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/disk"
	"github.com/wentf9/kakera/internal/host/engine/extproto"
	hosthttp "github.com/wentf9/kakera/internal/host/engine/http"
	"github.com/wentf9/kakera/internal/host/storage/sqlite"
	"github.com/wentf9/kakera/internal/host/sys"
)

const (
	extE2EPartSuffix = ".kakera.part"
	extE2EUser       = "e2euser"
	extE2EPass       = "e2epass-secret"
	extE2ES3Bucket   = "e2e-bucket"
	extE2ES3KeyID    = "AKIAE2ETEST0001"
	extE2ES3Secret   = "e2e-s3-secret-key-0001"
)

type extE2EByteSpan struct {
	start int64
	end   int64
}

type extE2ES3Gate struct {
	key          string
	onlyStart    int64 // >= 0 matches only exact start offset; < 0 matches any start
	prefixBytes  int64
	reachedCh    chan struct{}
	releaseCh    chan struct{}
	reachedOnce  sync.Once
	releasedOnce sync.Once
}

func newExtE2ES3Gate(key string, onlyStart, prefixBytes int64) *extE2ES3Gate {
	return &extE2ES3Gate{
		key:         key,
		onlyStart:   onlyStart,
		prefixBytes: prefixBytes,
		reachedCh:   make(chan struct{}),
		releaseCh:   make(chan struct{}),
	}
}

func (g *extE2ES3Gate) markReached() {
	g.reachedOnce.Do(func() { close(g.reachedCh) })
}

func (g *extE2ES3Gate) release() {
	g.releasedOnce.Do(func() { close(g.releaseCh) })
}

func (g *extE2ES3Gate) isReleased() bool {
	select {
	case <-g.releaseCh:
		return true
	default:
		return false
	}
}

func (g *extE2ES3Gate) waitReached(t *testing.T, timeout time.Duration) {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-g.reachedCh:
	case <-timer.C:
		t.Fatalf("timed out waiting for S3 gate on key %q", g.key)
	}
}

type extE2ES3Server struct {
	srv      *httptest.Server
	bucket   string
	pageSize int

	mu          sync.Mutex
	objects     map[string][]byte
	etags       map[string]string
	gate        *extE2ES3Gate
	fetchCounts map[string]int
	rangeSpans  map[string][]extE2EByteSpan
	sawSigV4    atomic.Bool
}

func startExtE2ES3Server(t *testing.T, bucket string, objects map[string][]byte, pageSize int) *extE2ES3Server {
	t.Helper()
	cp := make(map[string][]byte, len(objects))
	etags := make(map[string]string, len(objects))
	for k, v := range objects {
		cp[k] = slices.Clone(v)
		etags[k] = `"` + sha256Hex(v)[:16] + `"`
	}
	s := &extE2ES3Server{
		bucket:      bucket,
		pageSize:    pageSize,
		objects:     cp,
		etags:       etags,
		fetchCounts: make(map[string]int),
		rangeSpans:  make(map[string][]extE2EByteSpan),
	}
	s.srv = httptest.NewServer(http.HandlerFunc(s.serveHTTP))
	return s
}

func (s *extE2ES3Server) URL() string { return s.srv.URL }

func (s *extE2ES3Server) Close() {
	s.releaseGate()
	s.srv.Close()
}

func (s *extE2ES3Server) setGate(g *extE2ES3Gate) {
	s.mu.Lock()
	s.gate = g
	s.mu.Unlock()
}

func (s *extE2ES3Server) releaseGate() {
	s.mu.Lock()
	g := s.gate
	s.mu.Unlock()
	if g != nil {
		g.release()
	}
}

func (s *extE2ES3Server) resetMetrics() {
	s.mu.Lock()
	s.fetchCounts = make(map[string]int)
	s.rangeSpans = make(map[string][]extE2EByteSpan)
	s.mu.Unlock()
}

func (s *extE2ES3Server) fetchCount(key string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fetchCounts[key]
}

func (s *extE2ES3Server) requestedSpans(key string) []extE2EByteSpan {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.rangeSpans[key])
}

func (s *extE2ES3Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 ") {
		s.sawSigV4.Store(true)
	}
	trimmed := strings.TrimPrefix(r.URL.Path, "/")
	bucket, key, hasSlash := strings.Cut(trimmed, "/")
	if bucket != s.bucket {
		http.NotFound(w, r)
		return
	}
	if r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2" && (!hasSlash || key == "") {
		s.serveListObjectsV2(w, r)
		return
	}
	s.serveObject(w, r, key)
}

func (s *extE2ES3Server) serveListObjectsV2(w http.ResponseWriter, r *http.Request) {
	prefix := r.URL.Query().Get("prefix")
	token := r.URL.Query().Get("continuation-token")
	maxKeys := s.pageSize
	if rawMax := r.URL.Query().Get("max-keys"); rawMax != "" {
		if n, err := strconv.Atoi(rawMax); err == nil && n > 0 && (maxKeys <= 0 || n < maxKeys) {
			maxKeys = n
		}
	}

	s.mu.Lock()
	var keys []string
	for k := range s.objects {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	startIdx := 0
	if token != "" {
		if n, err := strconv.Atoi(token); err == nil && n >= 0 && n <= len(keys) {
			startIdx = n
		}
	}
	endIdx := len(keys)
	truncated := false
	nextToken := ""
	if maxKeys > 0 && startIdx+maxKeys < endIdx {
		endIdx = startIdx + maxKeys
		truncated = true
		nextToken = strconv.Itoa(endIdx)
	}

	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>`)
	b.WriteString(`<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">`)
	fmt.Fprintf(&b, `<IsTruncated>%t</IsTruncated>`, truncated)
	if truncated {
		fmt.Fprintf(&b, `<NextContinuationToken>%s</NextContinuationToken>`, nextToken)
	}
	for _, k := range keys[startIdx:endIdx] {
		var esc bytes.Buffer
		_ = xml.EscapeText(&esc, []byte(k))
		fmt.Fprintf(&b, `<Contents><Key>%s</Key><Size>%d</Size><ETag>%s</ETag><LastModified>2025-10-21T07:28:00.000Z</LastModified></Contents>`,
			esc.String(), len(s.objects[k]), s.etags[k])
	}
	b.WriteString(`</ListBucketResult>`)
	s.mu.Unlock()

	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, b.String())
}

func (s *extE2ES3Server) serveObject(w http.ResponseWriter, r *http.Request, key string) {
	s.mu.Lock()
	data, ok := s.objects[key]
	etag := s.etags[key]
	gate := s.gate
	s.mu.Unlock()
	if !ok {
		http.NotFound(w, r)
		return
	}

	total := int64(len(data))
	w.Header().Set("ETag", etag)
	w.Header().Set("Accept-Ranges", "bytes")
	if r.Method == http.MethodHead {
		w.Header().Set("Content-Length", strconv.FormatInt(total, 10))
		w.WriteHeader(http.StatusOK)
		return
	}
	if ifMatch := strings.TrimSpace(r.Header.Get("If-Match")); ifMatch != "" && ifMatch != etag {
		w.WriteHeader(http.StatusPreconditionFailed)
		return
	}

	start, end, partial, err := parseSingleByteRange(r.Header.Get("Range"), total)
	if err != nil {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", total))
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		return
	}

	s.mu.Lock()
	s.fetchCounts[key]++
	if total > 0 {
		s.rangeSpans[key] = append(s.rangeSpans[key], extE2EByteSpan{start: start, end: end})
	}
	s.mu.Unlock()

	if partial {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end-1, total))
		w.Header().Set("Content-Length", strconv.FormatInt(end-start, 10))
		w.WriteHeader(http.StatusPartialContent)
	} else {
		w.Header().Set("Content-Length", strconv.FormatInt(total, 10))
		w.WriteHeader(http.StatusOK)
	}
	if total == 0 {
		return
	}

	span := data[start:end]
	if gate != nil && gate.key == key && (gate.onlyStart < 0 || gate.onlyStart == start) && !gate.isReleased() {
		streamExtE2EGatedBytes(w, r, span, gate)
		return
	}
	_, _ = w.Write(span)
}

func streamExtE2EGatedBytes(w http.ResponseWriter, r *http.Request, span []byte, gate *extE2ES3Gate) {
	flusher, _ := w.(http.Flusher)
	prefix := min(gate.prefixBytes, int64(len(span)))
	if prefix > 0 {
		if _, err := w.Write(span[:prefix]); err != nil {
			return
		}
		if flusher != nil {
			flusher.Flush()
		}
	}
	gate.markReached()
	select {
	case <-gate.releaseCh:
	case <-r.Context().Done():
		return
	}
	if prefix < int64(len(span)) {
		_, _ = w.Write(span[prefix:])
		if flusher != nil {
			flusher.Flush()
		}
	}
}

// --- Loopback WebDAV server ---

type extE2EWebDAVServer struct {
	srv   *httptest.Server
	user  string
	pass  string
	files map[string][]byte
	dirs  map[string]struct{}
	etags map[string]string
}

func startExtE2EWebDAVServer(t *testing.T, user, pass string, files map[string][]byte) *extE2EWebDAVServer {
	t.Helper()
	cp := make(map[string][]byte, len(files))
	etags := make(map[string]string, len(files))
	dirs := map[string]struct{}{"/": {}}
	for rawPath, data := range files {
		clean := "/" + strings.TrimPrefix(path.Clean("/"+rawPath), "/")
		cp[clean] = slices.Clone(data)
		etags[clean] = `"` + sha256Hex(data)[:16] + `"`
		cur := path.Dir(clean)
		for cur != "/" && cur != "." {
			dirs[cur] = struct{}{}
			cur = path.Dir(cur)
		}
	}
	s := &extE2EWebDAVServer{user: user, pass: pass, files: cp, dirs: dirs, etags: etags}
	s.srv = httptest.NewServer(http.HandlerFunc(s.serveHTTP))
	return s
}

func (s *extE2EWebDAVServer) WebDAVURL(p string) string {
	return strings.Replace(s.srv.URL, "http://", "webdav://", 1) + p
}

func (s *extE2EWebDAVServer) Close() { s.srv.Close() }

func (s *extE2EWebDAVServer) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if s.user != "" {
		u, p, ok := r.BasicAuth()
		if !ok || u != s.user || p != s.pass {
			w.Header().Set("WWW-Authenticate", `Basic realm="e2e-dav"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
	}
	norm := normDAVPath(r.URL.Path)
	switch r.Method {
	case "PROPFIND":
		s.servePropfind(w, r, norm)
	case http.MethodHead, http.MethodGet:
		s.serveFile(w, r, norm)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func normDAVPath(p string) string {
	if p == "" || p == "/" {
		return "/"
	}
	clean := path.Clean("/" + strings.TrimPrefix(p, "/"))
	return clean
}

func (s *extE2EWebDAVServer) servePropfind(w http.ResponseWriter, r *http.Request, norm string) {
	depth := strings.TrimSpace(r.Header.Get("Depth"))
	if _, isDir := s.dirs[norm]; isDir {
		s.writeDAVDirPropfind(w, norm, depth != "0")
		return
	}
	data, ok := s.files[norm]
	if !ok {
		http.NotFound(w, r)
		return
	}
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="utf-8"?><D:multistatus xmlns:D="DAV:">`)
	writeDAVFileResponse(&b, norm, int64(len(data)), s.etags[norm])
	b.WriteString(`</D:multistatus>`)
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusMultiStatus)
	_, _ = io.WriteString(w, b.String())
}

func (s *extE2EWebDAVServer) writeDAVDirPropfind(w http.ResponseWriter, dir string, includeChildren bool) {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="utf-8"?><D:multistatus xmlns:D="DAV:">`)
	writeDAVDirResponse(&b, dir)
	if includeChildren {
		var childDirs []string
		for d := range s.dirs {
			if d != dir && path.Dir(d) == dir {
				childDirs = append(childDirs, d)
			}
		}
		sort.Strings(childDirs)
		for _, cd := range childDirs {
			writeDAVDirResponse(&b, cd)
		}
		var childFiles []string
		for f := range s.files {
			if path.Dir(f) == dir {
				childFiles = append(childFiles, f)
			}
		}
		sort.Strings(childFiles)
		for _, cf := range childFiles {
			writeDAVFileResponse(&b, cf, int64(len(s.files[cf])), s.etags[cf])
		}
	}
	b.WriteString(`</D:multistatus>`)
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusMultiStatus)
	_, _ = io.WriteString(w, b.String())
}

func encodeDAVHref(p string, isDir bool) string {
	segs := strings.Split(strings.Trim(p, "/"), "/")
	var b strings.Builder
	b.WriteByte('/')
	for i, seg := range segs {
		if seg == "" {
			continue
		}
		if i > 0 {
			b.WriteByte('/')
		}
		b.WriteString(url.PathEscape(seg))
	}
	if isDir && !strings.HasSuffix(b.String(), "/") {
		b.WriteByte('/')
	}
	return b.String()
}

func writeDAVDirResponse(b *strings.Builder, dir string) {
	href := encodeDAVHref(dir, true)
	fmt.Fprintf(b,
		`<D:response><D:href>%s</D:href><D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop>`+
			`<D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`,
		href,
	)
}

func writeDAVFileResponse(b *strings.Builder, filePath string, size int64, etag string) {
	href := encodeDAVHref(filePath, false)
	fmt.Fprintf(b,
		`<D:response><D:href>%s</D:href><D:propstat><D:prop><D:resourcetype/><D:getcontentlength>%d</D:getcontentlength>`+
			`<D:getetag>%s</D:getetag></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`,
		href, size, etag,
	)
}

func (s *extE2EWebDAVServer) serveFile(w http.ResponseWriter, r *http.Request, norm string) {
	if _, isDir := s.dirs[norm]; isDir {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	data, ok := s.files[norm]
	if !ok {
		http.NotFound(w, r)
		return
	}
	total := int64(len(data))
	w.Header().Set("ETag", s.etags[norm])
	w.Header().Set("Accept-Ranges", "bytes")
	if r.Method == http.MethodHead {
		w.Header().Set("Content-Length", strconv.FormatInt(total, 10))
		w.WriteHeader(http.StatusOK)
		return
	}
	start, end, partial, err := parseSingleByteRange(r.Header.Get("Range"), total)
	if err != nil {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", total))
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		return
	}
	if partial {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end-1, total))
		w.Header().Set("Content-Length", strconv.FormatInt(end-start, 10))
		w.WriteHeader(http.StatusPartialContent)
	} else {
		w.Header().Set("Content-Length", strconv.FormatInt(total, 10))
		w.WriteHeader(http.StatusOK)
	}
	if total > 0 {
		_, _ = w.Write(data[start:end])
	}
}

// --- Loopback FTP / FTPS server (conc.Nursery, zero bare go) ---

type extE2EFTPServer struct {
	ln      net.Listener
	nursery *conc.Nursery
	user    string
	pass    string
	tlsCfg  *tls.Config
	files   map[string][]byte
	dirs    map[string][]extE2EFTPEntry

	mu    sync.Mutex
	conns map[net.Conn]struct{}
}

type extE2EFTPEntry struct {
	name  string
	isDir bool
	size  int64
}

func generateLoopbackE2ETLS(t *testing.T) (serverCfg, clientCfg *tls.Config) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("ecdsa.GenerateKey: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("x509.CreateCertificate: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("x509.ParseCertificate: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: priv}},
	}, &tls.Config{
		MinVersion: tls.VersionTLS12,
		RootCAs:    pool,
		ServerName: "127.0.0.1",
	}
}

func buildExtE2ETreeIndex(files map[string][]byte) (map[string][]byte, map[string][]extE2EFTPEntry) {
	normFiles := make(map[string][]byte, len(files))
	dirChildren := map[string]map[string]extE2EFTPEntry{"/": {}}
	ensureDir := func(d string) {
		if _, ok := dirChildren[d]; !ok {
			dirChildren[d] = make(map[string]extE2EFTPEntry)
		}
	}
	for rawPath, data := range files {
		clean := "/" + strings.TrimPrefix(path.Clean("/"+rawPath), "/")
		normFiles[clean] = slices.Clone(data)
		parent := path.Dir(clean)
		ensureDir(parent)
		dirChildren[parent][path.Base(clean)] = extE2EFTPEntry{name: path.Base(clean), size: int64(len(data))}
		for cur := parent; cur != "/" && cur != "."; {
			up := path.Dir(cur)
			ensureDir(up)
			dirChildren[up][path.Base(cur)] = extE2EFTPEntry{name: path.Base(cur), isDir: true}
			cur = up
		}
	}
	dirs := make(map[string][]extE2EFTPEntry, len(dirChildren))
	for d, kids := range dirChildren {
		list := make([]extE2EFTPEntry, 0, len(kids))
		for _, item := range kids {
			list = append(list, item)
		}
		sort.Slice(list, func(i, j int) bool { return list[i].name < list[j].name })
		dirs[d] = list
	}
	return normFiles, dirs
}

func startExtE2EFTPServer(t *testing.T, user, pass string, files map[string][]byte, tlsCfg *tls.Config) *extE2EFTPServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen(ftp): %v", err)
	}
	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		_ = ln.Close()
		t.Fatalf("conc.NewNursery(ftp): %v", err)
	}
	normFiles, dirs := buildExtE2ETreeIndex(files)
	s := &extE2EFTPServer{
		ln:      ln,
		nursery: nursery,
		user:    user,
		pass:    pass,
		tlsCfg:  tlsCfg,
		files:   normFiles,
		dirs:    dirs,
		conns:   make(map[net.Conn]struct{}),
	}
	if err := nursery.Go(s.acceptLoop); err != nil {
		_ = ln.Close()
		_ = nursery.Close()
		t.Fatalf("nursery.Go(ftp): %v", err)
	}
	return s
}

func (s *extE2EFTPServer) Addr() string { return s.ln.Addr().String() }

func (s *extE2EFTPServer) Close() {
	_ = s.ln.Close()
	s.mu.Lock()
	for c := range s.conns {
		_ = c.Close()
	}
	s.mu.Unlock()
	_ = s.nursery.Close()
}

func (s *extE2EFTPServer) acceptLoop(_ context.Context) error {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return nil
		}
		s.mu.Lock()
		s.conns[conn] = struct{}{}
		s.mu.Unlock()
		c := conn
		_ = s.nursery.Go(func(gCtx context.Context) error {
			defer func() {
				s.mu.Lock()
				delete(s.conns, c)
				s.mu.Unlock()
				_ = c.Close()
			}()
			s.serveConn(gCtx, c)
			return nil
		})
	}
}

type extE2EFTPSession struct {
	srv     *extE2EFTPServer
	conn    net.Conn
	reader  *bufio.Reader
	gotUser string
	cwd     string
	restOff int64
	protP   bool
	dataLn  net.Listener
}

func (s *extE2EFTPServer) serveConn(ctx context.Context, conn net.Conn) {
	sess := &extE2EFTPSession{srv: s, conn: conn, reader: bufio.NewReader(conn), cwd: "/"}
	defer sess.closeDataLn()
	sess.reply("220 e2e-ftp ready")
	for {
		line, err := sess.reader.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		verb, arg, _ := strings.Cut(line, " ")
		if err := sess.dispatch(ctx, strings.ToUpper(strings.TrimSpace(verb)), arg); err != nil {
			return
		}
	}
}

func (ms *extE2EFTPSession) reply(msg string) { _, _ = io.WriteString(ms.conn, msg+"\r\n") }

func (ms *extE2EFTPSession) closeDataLn() {
	if ms.dataLn != nil {
		_ = ms.dataLn.Close()
		ms.dataLn = nil
	}
}

func (ms *extE2EFTPSession) dispatch(ctx context.Context, verb, arg string) error {
	switch verb {
	case "AUTH":
		return ms.handleAuth(ctx, arg)
	case "USER":
		ms.gotUser = arg
		ms.reply("331 Password required")
	case "PASS":
		if ms.gotUser == ms.srv.user && arg == ms.srv.pass {
			ms.reply("230 Login successful")
		} else {
			ms.reply("530 Login incorrect")
		}
	case "PBSZ":
		ms.reply("200 PBSZ=0")
	case "PROT":
		ms.protP = strings.EqualFold(arg, "P")
		ms.reply("200 PROT set")
	case "TYPE":
		ms.reply("200 Binary mode")
	case "CWD":
		norm := normDAVPath(arg)
		if _, ok := ms.srv.dirs[norm]; ok {
			ms.cwd = norm
			ms.reply("250 Directory changed")
		} else {
			ms.reply("550 Not a directory")
		}
	case "SIZE":
		if data, ok := ms.srv.files[normDAVPath(arg)]; ok {
			ms.reply(fmt.Sprintf("213 %d", len(data)))
		} else {
			ms.reply("550 File not found")
		}
	case "REST":
		off, err := strconv.ParseInt(strings.TrimSpace(arg), 10, 64)
		if err != nil || off < 0 {
			ms.reply("501 Invalid REST")
		} else {
			ms.restOff = off
			ms.reply("350 Restart position accepted")
		}
	case "EPSV":
		ms.handleEPSV()
	case "MLSD":
		return ms.handleMLSD(ctx)
	case "RETR":
		return ms.handleRetr(ctx, arg)
	case "QUIT":
		ms.reply("221 Goodbye")
		return io.EOF
	default:
		ms.reply("502 Not implemented")
	}
	return nil
}

func (ms *extE2EFTPSession) handleAuth(ctx context.Context, arg string) error {
	if !strings.EqualFold(arg, "TLS") || ms.srv.tlsCfg == nil {
		ms.reply("502 AUTH unsupported")
		return nil
	}
	ms.reply("234 Proceed with TLS")
	tc := tls.Server(ms.conn, ms.srv.tlsCfg)
	if err := tc.HandshakeContext(ctx); err != nil {
		return err
	}
	ms.conn = tc
	ms.reader = bufio.NewReader(tc)
	return nil
}

func (ms *extE2EFTPSession) handleEPSV() {
	ms.closeDataLn()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		ms.reply("425 EPSV failed")
		return
	}
	ms.dataLn = ln
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	ms.reply(fmt.Sprintf("229 Entering Extended Passive Mode (|||%s|)", port))
}

func (ms *extE2EFTPSession) acceptDataConn(ctx context.Context) (net.Conn, error) {
	if ms.dataLn == nil {
		return nil, io.ErrUnexpectedEOF
	}
	dc, err := ms.dataLn.Accept()
	ms.closeDataLn()
	if err != nil {
		return nil, err
	}
	if ms.protP && ms.srv.tlsCfg != nil {
		tc := tls.Server(dc, ms.srv.tlsCfg)
		if err := tc.HandshakeContext(ctx); err != nil {
			_ = dc.Close()
			return nil, err
		}
		return tc, nil
	}
	return dc, nil
}

func (ms *extE2EFTPSession) handleMLSD(ctx context.Context) error {
	ms.reply("150 Opening MLSD data connection")
	dc, err := ms.acceptDataConn(ctx)
	if err != nil {
		ms.reply("425 Data connection failed")
		return nil
	}
	var b strings.Builder
	for _, item := range ms.srv.dirs[ms.cwd] {
		if item.isDir {
			fmt.Fprintf(&b, "type=dir;modify=20251021072800; %s\r\n", item.name)
		} else {
			fmt.Fprintf(&b, "type=file;size=%d;modify=20251021072800; %s\r\n", item.size, item.name)
		}
	}
	_, _ = io.WriteString(dc, b.String())
	_ = dc.Close()
	ms.reply("226 MLSD complete")
	return nil
}

func (ms *extE2EFTPSession) handleRetr(ctx context.Context, arg string) error {
	data, ok := ms.srv.files[normDAVPath(arg)]
	if !ok {
		ms.restOff = 0
		ms.reply("550 File not found")
		return nil
	}
	off := ms.restOff
	ms.restOff = 0
	if off > int64(len(data)) {
		ms.reply("554 Invalid REST offset")
		return nil
	}
	ms.reply("150 Opening binary data connection")
	dc, err := ms.acceptDataConn(ctx)
	if err != nil {
		ms.reply("425 Data connection failed")
		return nil
	}
	_, writeErr := dc.Write(data[off:])
	_ = dc.Close()
	if writeErr != nil {
		return writeErr
	}
	ms.reply("226 Transfer complete")
	return nil
}

// --- Loopback SFTP v3 server (golang.org/x/crypto/ssh + conc.Nursery) ---

const (
	e2eSFTPInit      = 1
	e2eSFTPVersion   = 2
	e2eSFTPOpen      = 3
	e2eSFTPClose     = 4
	e2eSFTPRead      = 5
	e2eSFTPLstat     = 7
	e2eSFTPFstat     = 8
	e2eSFTPOpendir   = 11
	e2eSFTPReaddir   = 12
	e2eSFTPStat      = 17
	e2eSFTPStatus    = 101
	e2eSFTPPktHandle = 102
	e2eSFTPData      = 103
	e2eSFTPName      = 104
	e2eSFTPAttrs     = 105

	e2eSFTPAttrSize  = 0x01
	e2eSFTPAttrPerms = 0x04
	e2eSFTPAttrTime  = 0x08
)

type extE2ESFTPServer struct {
	ln           net.Listener
	nursery      *conc.Nursery
	hostSigner   ssh.Signer
	serverCfg    *ssh.ServerConfig
	files        map[string][]byte
	dirs         map[string][]extE2EFTPEntry
	maxReadBytes uint32

	mu    sync.Mutex
	conns map[net.Conn]struct{}
}

func startExtE2ESFTPServer(t *testing.T, user, pass string, files map[string][]byte, maxReadBytes uint32) *extE2ESFTPServer {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("ecdsa.GenerateKey(sftp): %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("ssh.NewSignerFromKey: %v", err)
	}
	cfg := &ssh.ServerConfig{
		PasswordCallback: func(c ssh.ConnMetadata, p []byte) (*ssh.Permissions, error) {
			if c.User() == user && string(p) == pass {
				return nil, nil
			}
			return nil, fmt.Errorf("invalid sftp credentials")
		},
	}
	cfg.AddHostKey(signer)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen(sftp): %v", err)
	}
	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		_ = ln.Close()
		t.Fatalf("conc.NewNursery(sftp): %v", err)
	}
	normFiles, dirs := buildExtE2ETreeIndex(files)
	s := &extE2ESFTPServer{
		ln:           ln,
		nursery:      nursery,
		hostSigner:   signer,
		serverCfg:    cfg,
		files:        normFiles,
		dirs:         dirs,
		maxReadBytes: maxReadBytes,
		conns:        make(map[net.Conn]struct{}),
	}
	if err := nursery.Go(s.acceptLoop); err != nil {
		_ = ln.Close()
		_ = nursery.Close()
		t.Fatalf("nursery.Go(sftp): %v", err)
	}
	return s
}

func (s *extE2ESFTPServer) Addr() string { return s.ln.Addr().String() }

func (s *extE2ESFTPServer) KnownHostsLine() []byte {
	host, port, _ := net.SplitHostPort(s.ln.Addr().String())
	authKey := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(s.hostSigner.PublicKey())))
	return fmt.Appendf(nil, "[%s]:%s %s\n", host, port, authKey)
}

func (s *extE2ESFTPServer) Close() {
	_ = s.ln.Close()
	s.mu.Lock()
	for c := range s.conns {
		_ = c.Close()
	}
	s.mu.Unlock()
	_ = s.nursery.Close()
}

func (s *extE2ESFTPServer) acceptLoop(_ context.Context) error {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return nil
		}
		s.mu.Lock()
		s.conns[conn] = struct{}{}
		s.mu.Unlock()
		c := conn
		_ = s.nursery.Go(func(gCtx context.Context) error {
			defer func() {
				s.mu.Lock()
				delete(s.conns, c)
				s.mu.Unlock()
				_ = c.Close()
			}()
			s.serveSSHConn(gCtx, c)
			return nil
		})
	}
}

func (s *extE2ESFTPServer) serveSSHConn(_ context.Context, conn net.Conn) {
	sc, chans, reqs, err := ssh.NewServerConn(conn, s.serverCfg)
	if err != nil {
		return
	}
	defer func() { _ = sc.Close() }()
	_ = s.nursery.Go(func(context.Context) error {
		ssh.DiscardRequests(reqs)
		return nil
	})
	for newCh := range chans {
		if newCh.ChannelType() != "session" {
			_ = newCh.Reject(ssh.UnknownChannelType, "only session supported")
			continue
		}
		ch, chReqs, err := newCh.Accept()
		if err != nil {
			continue
		}
		channel := ch
		requests := chReqs
		_ = s.nursery.Go(func(gCtx context.Context) error {
			defer func() { _ = channel.Close() }()
			s.serveSFTPChannel(gCtx, channel, requests)
			return nil
		})
	}
}

type e2eSFTPHandle struct {
	isDir    bool
	data     []byte
	dirItems []extE2EFTPEntry
	dirSent  bool
}

func (s *extE2ESFTPServer) serveSFTPChannel(ctx context.Context, ch ssh.Channel, reqs <-chan *ssh.Request) {
	started := make(chan struct{}, 1)
	_ = s.nursery.Go(func(context.Context) error {
		for req := range reqs {
			if req.Type == "subsystem" && len(req.Payload) >= 4 {
				n := binary.BigEndian.Uint32(req.Payload[:4])
				if int(4+n) <= len(req.Payload) && string(req.Payload[4:4+n]) == "sftp" {
					_ = req.Reply(true, nil)
					select {
					case started <- struct{}{}:
					default:
					}
					continue
				}
			}
			_ = req.Reply(false, nil)
		}
		return nil
	})
	select {
	case <-started:
	case <-ctx.Done():
		return
	}

	handles := make(map[string]*e2eSFTPHandle)
	nextID := 0
	for {
		pktType, body, err := e2eReadSFTPPacket(ch)
		if err != nil {
			return
		}
		if err := s.handleSFTPPacket(ch, pktType, body, handles, &nextID); err != nil {
			return
		}
	}
}

func (s *extE2ESFTPServer) handleSFTPPacket(
	ch ssh.Channel,
	pktType byte,
	body []byte,
	handles map[string]*e2eSFTPHandle,
	nextID *int,
) error {
	switch pktType {
	case e2eSFTPInit:
		var p [4]byte
		binary.BigEndian.PutUint32(p[:], 3)
		return e2eWriteSFTPPacket(ch, e2eSFTPVersion, p[:])
	case e2eSFTPStat, e2eSFTPLstat:
		return s.handleSFTPStat(ch, body)
	case e2eSFTPOpendir:
		return s.handleSFTPOpendir(ch, body, handles, nextID)
	case e2eSFTPReaddir:
		return s.handleSFTPReaddir(ch, body, handles)
	case e2eSFTPOpen:
		return s.handleSFTPOpen(ch, body, handles, nextID)
	case e2eSFTPFstat:
		return s.handleSFTPFstat(ch, body, handles)
	case e2eSFTPRead:
		return s.handleSFTPRead(ch, body, handles)
	case e2eSFTPClose:
		reqID, rest := binary.BigEndian.Uint32(body[:4]), body[4:]
		hid, _ := e2eReadSFTPString(rest)
		delete(handles, string(hid))
		return e2eWriteSFTPStatus(ch, reqID, 0, "ok")
	default:
		return fmt.Errorf("unsupported sftp packet %d", pktType)
	}
}

func (s *extE2ESFTPServer) handleSFTPStat(ch ssh.Channel, body []byte) error {
	reqID := binary.BigEndian.Uint32(body[:4])
	rawPath, _ := e2eReadSFTPString(body[4:])
	norm := normDAVPath(string(rawPath))
	if _, isDir := s.dirs[norm]; isDir {
		p := binary.BigEndian.AppendUint32(nil, reqID)
		p = e2eAppendSFTPAttrs(p, 0, 0o040755)
		return e2eWriteSFTPPacket(ch, e2eSFTPAttrs, p)
	}
	if data, ok := s.files[norm]; ok {
		p := binary.BigEndian.AppendUint32(nil, reqID)
		p = e2eAppendSFTPAttrs(p, uint64(len(data)), 0o100644)
		return e2eWriteSFTPPacket(ch, e2eSFTPAttrs, p)
	}
	return e2eWriteSFTPStatus(ch, reqID, 2, "no such file")
}

func (s *extE2ESFTPServer) handleSFTPOpendir(ch ssh.Channel, body []byte, handles map[string]*e2eSFTPHandle, nextID *int) error {
	reqID := binary.BigEndian.Uint32(body[:4])
	rawPath, _ := e2eReadSFTPString(body[4:])
	norm := normDAVPath(string(rawPath))
	items, ok := s.dirs[norm]
	if !ok {
		return e2eWriteSFTPStatus(ch, reqID, 2, "no such dir")
	}
	*nextID++
	hid := "d" + strconv.Itoa(*nextID)
	handles[hid] = &e2eSFTPHandle{isDir: true, dirItems: items}
	p := binary.BigEndian.AppendUint32(nil, reqID)
	p = e2eAppendSFTPString(p, []byte(hid))
	return e2eWriteSFTPPacket(ch, e2eSFTPPktHandle, p)
}

func (s *extE2ESFTPServer) handleSFTPReaddir(ch ssh.Channel, body []byte, handles map[string]*e2eSFTPHandle) error {
	reqID := binary.BigEndian.Uint32(body[:4])
	hid, _ := e2eReadSFTPString(body[4:])
	h, ok := handles[string(hid)]
	if !ok || !h.isDir {
		return e2eWriteSFTPStatus(ch, reqID, 2, "bad dir handle")
	}
	if h.dirSent {
		return e2eWriteSFTPStatus(ch, reqID, 1, "eof")
	}
	h.dirSent = true
	p := binary.BigEndian.AppendUint32(nil, reqID)
	p = binary.BigEndian.AppendUint32(p, uint32(len(h.dirItems)))
	for _, item := range h.dirItems {
		p = e2eAppendSFTPString(p, []byte(item.name))
		p = e2eAppendSFTPString(p, []byte(item.name))
		if item.isDir {
			p = e2eAppendSFTPAttrs(p, 0, 0o040755)
		} else {
			p = e2eAppendSFTPAttrs(p, uint64(item.size), 0o100644)
		}
	}
	return e2eWriteSFTPPacket(ch, e2eSFTPName, p)
}

func (s *extE2ESFTPServer) handleSFTPOpen(ch ssh.Channel, body []byte, handles map[string]*e2eSFTPHandle, nextID *int) error {
	reqID := binary.BigEndian.Uint32(body[:4])
	rawPath, _ := e2eReadSFTPString(body[4:])
	data, ok := s.files[normDAVPath(string(rawPath))]
	if !ok {
		return e2eWriteSFTPStatus(ch, reqID, 2, "no such file")
	}
	*nextID++
	hid := "f" + strconv.Itoa(*nextID)
	handles[hid] = &e2eSFTPHandle{data: data}
	p := binary.BigEndian.AppendUint32(nil, reqID)
	p = e2eAppendSFTPString(p, []byte(hid))
	return e2eWriteSFTPPacket(ch, e2eSFTPPktHandle, p)
}

func (s *extE2ESFTPServer) handleSFTPFstat(ch ssh.Channel, body []byte, handles map[string]*e2eSFTPHandle) error {
	reqID := binary.BigEndian.Uint32(body[:4])
	hid, _ := e2eReadSFTPString(body[4:])
	h, ok := handles[string(hid)]
	if !ok || h.isDir {
		return e2eWriteSFTPStatus(ch, reqID, 2, "bad file handle")
	}
	p := binary.BigEndian.AppendUint32(nil, reqID)
	p = e2eAppendSFTPAttrs(p, uint64(len(h.data)), 0o100644)
	return e2eWriteSFTPPacket(ch, e2eSFTPAttrs, p)
}

func (s *extE2ESFTPServer) handleSFTPRead(ch ssh.Channel, body []byte, handles map[string]*e2eSFTPHandle) error {
	reqID := binary.BigEndian.Uint32(body[:4])
	hid, rest := e2eReadSFTPString(body[4:])
	off := binary.BigEndian.Uint64(rest[:8])
	length := binary.BigEndian.Uint32(rest[8:12])
	h, ok := handles[string(hid)]
	if !ok || h.isDir {
		return e2eWriteSFTPStatus(ch, reqID, 2, "bad file handle")
	}
	if off >= uint64(len(h.data)) {
		return e2eWriteSFTPStatus(ch, reqID, 1, "eof")
	}
	if s.maxReadBytes > 0 && length > s.maxReadBytes {
		length = s.maxReadBytes
	}
	end := min(off+uint64(length), uint64(len(h.data)))
	p := binary.BigEndian.AppendUint32(nil, reqID)
	p = e2eAppendSFTPString(p, h.data[off:end])
	return e2eWriteSFTPPacket(ch, e2eSFTPData, p)
}

func e2eReadSFTPPacket(r io.Reader) (byte, []byte, error) {
	var lenBuf [4]byte
	if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(lenBuf[:])
	if n < 1 || n > 4<<20 {
		return 0, nil, fmt.Errorf("invalid sftp packet length %d", n)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return 0, nil, err
	}
	return buf[0], buf[1:], nil
}

func e2eWriteSFTPPacket(w io.Writer, pktType byte, payload []byte) error {
	var hdr [5]byte
	binary.BigEndian.PutUint32(hdr[:4], uint32(1+len(payload)))
	hdr[4] = pktType
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	_, err := w.Write(payload)
	return err
}

func e2eWriteSFTPStatus(w io.Writer, reqID, code uint32, msg string) error {
	p := binary.BigEndian.AppendUint32(nil, reqID)
	p = binary.BigEndian.AppendUint32(p, code)
	p = e2eAppendSFTPString(p, []byte(msg))
	p = e2eAppendSFTPString(p, []byte("en"))
	return e2eWriteSFTPPacket(w, e2eSFTPStatus, p)
}

func e2eAppendSFTPString(dst, s []byte) []byte {
	dst = binary.BigEndian.AppendUint32(dst, uint32(len(s)))
	return append(dst, s...)
}

func e2eReadSFTPString(b []byte) (val, rest []byte) {
	if len(b) < 4 {
		return nil, nil
	}
	n := binary.BigEndian.Uint32(b[:4])
	if int(4+n) > len(b) {
		return nil, nil
	}
	return b[4 : 4+n], b[4+n:]
}

func e2eAppendSFTPAttrs(dst []byte, size uint64, mode uint32) []byte {
	dst = binary.BigEndian.AppendUint32(dst, e2eSFTPAttrSize|e2eSFTPAttrPerms|e2eSFTPAttrTime)
	dst = binary.BigEndian.AppendUint64(dst, size)
	dst = binary.BigEndian.AppendUint32(dst, mode)
	dst = binary.BigEndian.AppendUint32(dst, 1700000000)
	dst = binary.BigEndian.AppendUint32(dst, 1700000001)
	return dst
}

// --- Full-stack Core Engine + SQLite + osfs + DiskSinkFactory + ExtProto Harness ---

type extE2EHarnessConfig struct {
	s3Endpoint     string
	ftpTLSClient   *tls.Config
	sftpKnownHosts []byte
}

type extE2EHarness struct {
	t           *testing.T
	cfg         extE2EHarnessConfig
	sfs         *osfs.ScopedFS
	stateDir    pathalg.LocalDir
	downloadDir pathalg.LocalDir

	store       *sqlite.Store
	sinkFactory *disk.SinkFactory
	fetcher     *hosthttp.Fetcher
	s3Eng       *extproto.S3Engine
	webdavEng   *extproto.WebDAVEngine
	ftpEng      *extproto.FTPEngine
	sftpEng     *extproto.SFTPEngine
	eng         *engine.Engine
	closed      bool
}

func newExtE2EHarness(t *testing.T, cfg extE2EHarnessConfig) *extE2EHarness {
	t.Helper()
	sfs := osfs.NewScopedFS()
	stateDir, downloadDir := prepareEnvDirs(t, sfs)
	h := &extE2EHarness{
		t:           t,
		cfg:         cfg,
		sfs:         sfs,
		stateDir:    stateDir,
		downloadDir: downloadDir,
	}
	h.start()
	return h
}

func (h *extE2EHarness) start() {
	h.t.Helper()
	ctx := context.Background()
	clk := sys.NewRealClock()
	ent := sys.NewCryptoEntropy()

	store := openEnvStore(h.t, ctx, h.sfs, h.stateDir)
	budget, err := disk.NewGlobalBufferBudget(16 << 20)
	if err != nil {
		_ = store.Close()
		h.t.Fatalf("NewGlobalBufferBudget: %v", err)
	}
	sinkFactory, err := disk.NewSinkFactory(disk.FactoryConfig{
		FS:           h.sfs,
		Clock:        clk,
		Budget:       budget,
		FlushTimeout: 25 * time.Millisecond,
	})
	if err != nil {
		_ = store.Close()
		h.t.Fatalf("disk.NewSinkFactory: %v", err)
	}
	fetcher, err := hosthttp.NewFetcher(hosthttp.Config{SOCKS5Dialer: sys.DialSOCKS5})
	if err != nil {
		_ = store.Close()
		h.t.Fatalf("hosthttp.NewFetcher: %v", err)
	}

	base := extproto.BaseConfig{
		FS:          h.sfs,
		SinkFactory: sinkFactory,
		Clock:       clk,
		PartSuffix:  extE2EPartSuffix,
	}

	var extras []ports.ProtocolEngine
	if h.cfg.s3Endpoint != "" {
		s3Eng, s3Err := extproto.NewS3Engine(extproto.S3Config{
			BaseConfig:      base,
			Endpoint:        h.cfg.s3Endpoint,
			Region:          "us-east-1",
			AccessKeyID:     extE2ES3KeyID,
			SecretAccessKey: secret.New(extE2ES3Secret),
			UsePathStyle:    true,
		})
		if s3Err != nil {
			h.t.Fatalf("NewS3Engine: %v", s3Err)
		}
		h.s3Eng = s3Eng
		extras = append(extras, s3Eng)
	}

	wdEng, err := extproto.NewWebDAVEngine(extproto.WebDAVConfig{
		BaseConfig: base,
		Username:   extE2EUser,
		Password:   secret.New(extE2EPass),
	})
	if err != nil {
		h.t.Fatalf("NewWebDAVEngine: %v", err)
	}
	h.webdavEng = wdEng
	extras = append(extras, wdEng)

	ftpEng, err := extproto.NewFTPEngine(extproto.FTPConfig{
		BaseConfig: base,
		Username:   extE2EUser,
		Password:   secret.New(extE2EPass),
		TLSConfig:  h.cfg.ftpTLSClient,
	})
	if err != nil {
		h.t.Fatalf("NewFTPEngine: %v", err)
	}
	h.ftpEng = ftpEng
	extras = append(extras, ftpEng)

	if len(h.cfg.sftpKnownHosts) > 0 {
		hkCB, hkErr := extproto.ParseKnownHostsCallback(h.cfg.sftpKnownHosts)
		if hkErr != nil {
			h.t.Fatalf("ParseKnownHostsCallback: %v", hkErr)
		}
		sftpEng, sftpErr := extproto.NewSFTPEngine(extproto.SFTPConfig{
			BaseConfig:      base,
			HostKeyCallback: hkCB,
			Username:        extE2EUser,
			Password:        secret.New(extE2EPass),
			ReadChunkSize:   32 << 10,
			PipelineDepth:   8,
		})
		if sftpErr != nil {
			h.t.Fatalf("NewSFTPEngine: %v", sftpErr)
		}
		h.sftpEng = sftpEng
		extras = append(extras, sftpEng)
	}

	eng, err := engine.New(engine.Config{
		Repo:                  store,
		FS:                    h.sfs,
		Clock:                 clk,
		Entropy:               ent,
		DefaultTargetDir:      h.downloadDir,
		RangeFetcher:          fetcher,
		DiskSinkFactory:       sinkFactory,
		ExtraEngines:          extras,
		PartSuffix:            extE2EPartSuffix,
		ProgressFlushInterval: 50 * time.Millisecond,
		AutoResumeOnBootstrap: false,
	})
	if err != nil {
		h.t.Fatalf("engine.New: %v", err)
	}
	if err := eng.Bootstrap(ctx); err != nil {
		h.t.Fatalf("engine.Bootstrap: %v", err)
	}

	h.store = store
	h.sinkFactory = sinkFactory
	h.fetcher = fetcher
	h.eng = eng
	h.closed = false
}

func (h *extE2EHarness) close() {
	if h == nil || h.closed {
		return
	}
	h.closed = true
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if h.eng != nil {
		_ = h.eng.Close(ctx)
		h.eng = nil
	}
	if h.sftpEng != nil {
		_ = h.sftpEng.CloseContext(ctx)
		h.sftpEng = nil
	}
	if h.ftpEng != nil {
		_ = h.ftpEng.CloseContext(ctx)
		h.ftpEng = nil
	}
	if h.webdavEng != nil {
		_ = h.webdavEng.CloseContext(ctx)
		h.webdavEng = nil
	}
	if h.s3Eng != nil {
		_ = h.s3Eng.CloseContext(ctx)
		h.s3Eng = nil
	}
	if h.fetcher != nil {
		_ = h.fetcher.Close()
		h.fetcher = nil
	}
	h.sinkFactory = nil
	if h.store != nil {
		_ = h.store.Close()
		h.store = nil
	}
}

func (h *extE2EHarness) restart() {
	h.t.Helper()
	h.close()
	h.start()
}

func (h *extE2EHarness) waitState(t *testing.T, id task.TaskID, want task.TaskStateKind, timeout time.Duration) *task.Task {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last *task.Task
	for time.Now().Before(deadline) {
		tk, err := h.eng.Tasks().Get(context.Background(), id)
		if err == nil {
			last = tk
			if tk.State == want {
				return tk
			}
			if tk.State.IsTerminal() && tk.State != want {
				t.Fatalf("task %s reached terminal state %s (errKind=%s msg=%q), want %s",
					id, tk.State, tk.ErrorKind, tk.ErrorMessage, want)
			}
		}
		time.Sleep(testPollInterval)
	}
	t.Fatalf("timed out waiting for task %s state %s; last=%+v", id, want, last)
	return nil
}

func (h *extE2EHarness) waitCondition(t *testing.T, id task.TaskID, desc string, timeout time.Duration, pred func(*task.Task) bool) *task.Task {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last *task.Task
	for time.Now().Before(deadline) {
		tk, err := h.eng.Tasks().Get(context.Background(), id)
		if err == nil {
			last = tk
			if pred(tk) {
				return tk
			}
		}
		time.Sleep(testPollInterval)
	}
	t.Fatalf("timed out waiting for task %s (%s); last=%+v", id, desc, last)
	return nil
}

func (h *extE2EHarness) waitPartFilePrefixMatches(t *testing.T, dir pathalg.LocalDir, relSlash string, wantPrefix []byte, timeout time.Duration) {
	t.Helper()
	full := filepath.Join(dir.Raw(), filepath.FromSlash(relSlash))
	deadline := time.Now().Add(timeout)
	buf := make([]byte, len(wantPrefix))
	for time.Now().Before(deadline) {
		f, err := os.Open(full)
		if err == nil {
			n, rErr := io.ReadFull(f, buf)
			_ = f.Close()
			if rErr == nil && n == len(wantPrefix) && bytes.Equal(buf, wantPrefix) {
				return
			}
		}
		time.Sleep(testPollInterval)
	}
	t.Fatalf("timed out waiting for %s prefix (%d bytes) to flush to disk", full, len(wantPrefix))
}

func (h *extE2EHarness) assertNoPartFiles(t *testing.T, dir pathalg.LocalDir) {
	t.Helper()
	var leftover []string
	err := filepath.WalkDir(dir.Raw(), func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !d.IsDir() && strings.HasSuffix(d.Name(), extE2EPartSuffix) {
			leftover = append(leftover, p)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("WalkDir(%s): %v", dir.Raw(), err)
	}
	if len(leftover) > 0 {
		t.Fatalf("found leftover .part files in %s: %v", dir.Raw(), leftover)
	}
}

func (h *extE2EHarness) assertFileSHA256(t *testing.T, dir pathalg.LocalDir, relSlash string, want []byte) {
	t.Helper()
	full := filepath.Join(dir.Raw(), filepath.FromSlash(relSlash))
	got, err := os.ReadFile(full)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", full, err)
	}
	if len(got) != len(want) || sha256Hex(got) != sha256Hex(want) {
		t.Fatalf("file %s content mismatch: got len=%d sha256=%s, want len=%d sha256=%s",
			relSlash, len(got), sha256Hex(got), len(want), sha256Hex(want))
	}
}

type extE2EStateRecorder struct {
	mu          sync.Mutex
	transitions map[task.TaskID][]task.TaskStateKind
	sub         *events.SystemSubscription
	nursery     *conc.Nursery
}

func startExtE2EStateRecorder(t *testing.T, eng *engine.Engine) *extE2EStateRecorder {
	t.Helper()
	sub, err := eng.Events().SubscribeWithBuffer(context.Background(), 256)
	if err != nil {
		t.Fatalf("SubscribeWithBuffer: %v", err)
	}
	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		sub.Close()
		t.Fatalf("NewNursery(stateRecorder): %v", err)
	}
	rec := &extE2EStateRecorder{
		transitions: make(map[task.TaskID][]task.TaskStateKind),
		sub:         sub,
		nursery:     nursery,
	}
	if err := nursery.Go(func(ctx context.Context) error {
		for {
			ev, ok, nextErr := sub.Next(ctx)
			if nextErr != nil || !ok {
				return nil
			}
			if sc, isSC := ev.(*events.TaskStateChanged); isSC {
				rec.mu.Lock()
				rec.transitions[sc.TaskID()] = append(rec.transitions[sc.TaskID()], sc.To())
				rec.mu.Unlock()
			}
		}
	}); err != nil {
		sub.Close()
		_ = nursery.Close()
		t.Fatalf("nursery.Go(stateRecorder): %v", err)
	}
	return rec
}

func (r *extE2EStateRecorder) close() {
	r.sub.Close()
	_ = r.nursery.Close()
}

func (r *extE2EStateRecorder) assertSubsequence(t *testing.T, id task.TaskID, want []task.TaskStateKind, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		r.mu.Lock()
		got := slices.Clone(r.transitions[id])
		r.mu.Unlock()
		if hasStateSubsequence(got, want) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	r.mu.Lock()
	got := slices.Clone(r.transitions[id])
	r.mu.Unlock()
	t.Fatalf("task %s state transitions %v missing required subsequence %v", id, got, want)
}

func hasStateSubsequence(got, want []task.TaskStateKind) bool {
	idx := 0
	for _, st := range got {
		if idx < len(want) && st == want[idx] {
			idx++
		}
	}
	return idx == len(want)
}
