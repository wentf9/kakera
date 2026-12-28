package conformance

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	jsonv2 "encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/conc"
)

const aws4EmptySHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

type authSwapServerFixture struct {
	srv         *httptest.Server
	headerName  string
	headerValue string
	payload     []byte
	etag        string
	authedHits  atomic.Int32
	unauthHits  atomic.Int32
}

func newAuthSwapServerFixture(path, headerName, headerValue string, payload []byte) *authSwapServerFixture {
	f := &authSwapServerFixture{
		headerName:  headerName,
		headerValue: headerValue,
		payload:     payload,
		etag:        `"` + sha256Hex(payload)[:16] + `"`,
	}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != path {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get(f.headerName) != f.headerValue {
			f.unauthHits.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		f.authedHits.Add(1)
		w.Header().Set("ETag", f.etag)
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Type", "application/octet-stream")
		http.ServeContent(w, r, "hotswap.bin", time.Unix(1700000000, 0), bytes.NewReader(f.payload))
	}))
	return f
}

func (f *authSwapServerFixture) url(path string) string { return f.srv.URL + path }
func (f *authSwapServerFixture) close()                 { f.srv.Close() }

type hlsAES128Fixture struct {
	srv               *httptest.Server
	expectedPayload   []byte
	expectedSHA256    string
	key1Hits          atomic.Int32
	key2Hits          atomic.Int32
	missingHeaderHits atomic.Int32
}

func newHLSAES128Fixture(t *testing.T, authHeader, authValue string) *hlsAES128Fixture {
	t.Helper()
	key1 := []byte("0123456789abcdef")
	key2 := []byte("fedcba9876543210")
	explicitIV := [16]byte{0x10, 0x20, 0x30, 0x40, 0x50, 0x60, 0x70, 0x80, 0x90, 0xa0, 0xb0, 0xc0, 0xd0, 0xe0, 0xf0, 0x01}

	const (
		nonBlockAlignedSegLen       = 4093
		exactAESBlockMultipleSegLen = 4096
		explicitIVSegLen            = 5127
	)
	seg0 := makeDeterministicPayload(0xe1, nonBlockAlignedSegLen)
	seg1 := makeDeterministicPayload(0xe2, exactAESBlockMultipleSegLen)
	explicitIVSeg := makeDeterministicPayload(0xe3, explicitIVSegLen)
	expected := slices.Concat(seg0, seg1, explicitIVSeg)

	const mediaSeq uint64 = 10
	enc0 := encryptAES128CBCPKCS7(t, seg0, key1, hlsSeqIV(mediaSeq))
	enc1 := encryptAES128CBCPKCS7(t, seg1, key1, hlsSeqIV(mediaSeq+1))
	enc2 := encryptAES128CBCPKCS7(t, explicitIVSeg, key2, explicitIV)

	f := &hlsAES128Fixture{
		expectedPayload: expected,
		expectedSHA256:  sha256Hex(expected),
	}
	checkHdr := func(r *http.Request) {
		if authHeader != "" && r.Header.Get(authHeader) != authValue {
			f.missingHeaderHits.Add(1)
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/hls/master.m3u8", func(w http.ResponseWriter, r *http.Request) {
		checkHdr(r)
		_, _ = io.WriteString(w, strings.Join([]string{
			"#EXTM3U",
			"#EXT-X-VERSION:3",
			`#EXT-X-STREAM-INF:BANDWIDTH=800000,RESOLUTION=640x360`,
			"low/index.m3u8",
			`#EXT-X-STREAM-INF:BANDWIDTH=5000000,RESOLUTION=1920x1080`,
			"high/index.m3u8",
		}, "\n"))
	})
	mux.HandleFunc("/hls/high/index.m3u8", func(w http.ResponseWriter, r *http.Request) {
		checkHdr(r)
		_, _ = io.WriteString(w, strings.Join([]string{
			"#EXTM3U",
			"#EXT-X-VERSION:3",
			"#EXT-X-TARGETDURATION:6",
			"#EXT-X-MEDIA-SEQUENCE:10",
			`#EXT-X-KEY:METHOD=AES-128,URI="/hls/keys/k1.key"`,
			"#EXTINF:6.0,",
			"seg0.ts",
			"#EXTINF:6.0,",
			"seg1.ts",
			fmt.Sprintf(`#EXT-X-KEY:METHOD=AES-128,URI="/hls/keys/k2.key",IV=0x%s`, hex.EncodeToString(explicitIV[:])),
			"#EXTINF:6.0,",
			"seg2.ts",
			"#EXT-X-ENDLIST",
		}, "\n"))
	})
	mux.HandleFunc("/hls/keys/k1.key", func(w http.ResponseWriter, r *http.Request) {
		checkHdr(r)
		f.key1Hits.Add(1)
		_, _ = w.Write(key1)
	})
	mux.HandleFunc("/hls/keys/k2.key", func(w http.ResponseWriter, r *http.Request) {
		checkHdr(r)
		f.key2Hits.Add(1)
		_, _ = w.Write(key2)
	})
	mux.HandleFunc("/hls/high/seg0.ts", func(w http.ResponseWriter, r *http.Request) { checkHdr(r); _, _ = w.Write(enc0) })
	mux.HandleFunc("/hls/high/seg1.ts", func(w http.ResponseWriter, r *http.Request) { checkHdr(r); _, _ = w.Write(enc1) })
	mux.HandleFunc("/hls/high/seg2.ts", func(w http.ResponseWriter, r *http.Request) { checkHdr(r); _, _ = w.Write(enc2) })

	f.srv = httptest.NewServer(mux)
	return f
}

func (f *hlsAES128Fixture) hlsPlusURL() string { return "hls+" + f.srv.URL + "/hls/master.m3u8" }
func (f *hlsAES128Fixture) close()             { f.srv.Close() }

func hlsSeqIV(seq uint64) [16]byte {
	var iv [16]byte
	binary.BigEndian.PutUint64(iv[8:], seq)
	return iv
}

func encryptAES128CBCPKCS7(t *testing.T, plain, key []byte, iv [16]byte) []byte {
	t.Helper()
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatalf("aes.NewCipher: %v", err)
	}
	padLen := aes.BlockSize - (len(plain) % aes.BlockSize)
	padded := make([]byte, len(plain)+padLen)
	copy(padded, plain)
	for i := len(plain); i < len(padded); i++ {
		padded[i] = byte(padLen)
	}
	out := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv[:]).CryptBlocks(out, padded)
	return out
}

type webdavLoopbackFixture struct {
	srv          *httptest.Server
	user         string
	pass         string
	files        map[string][]byte
	propfindHits atomic.Int32
	getHits      atomic.Int32
	authFailHits atomic.Int32
}

func newWebDAVLoopbackFixture(user, pass string, files map[string][]byte) *webdavLoopbackFixture {
	f := &webdavLoopbackFixture{
		user:  user,
		pass:  pass,
		files: files,
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	return f
}

func (f *webdavLoopbackFixture) hostPort() string { return strings.TrimPrefix(f.srv.URL, "http://") }
func (f *webdavLoopbackFixture) close()           { f.srv.Close() }

func (f *webdavLoopbackFixture) handle(w http.ResponseWriter, r *http.Request) {
	u, p, ok := r.BasicAuth()
	if !ok || u != f.user || p != f.pass {
		f.authFailHits.Add(1)
		w.Header().Set("WWW-Authenticate", `Basic realm="kakera-conformance"`)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	data, exists := f.files[r.URL.Path]
	if !exists {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	etag := `"` + sha256Hex(data)[:16] + `"`
	const lastMod = "Wed, 21 Oct 2025 07:28:00 GMT"

	switch r.Method {
	case http.MethodHead:
		w.WriteHeader(http.StatusMethodNotAllowed)
	case "PROPFIND":
		f.propfindHits.Add(1)
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		w.WriteHeader(http.StatusMultiStatus)
		_, _ = fmt.Fprintf(w,
			`<?xml version="1.0" encoding="utf-8"?>`+
				`<D:multistatus xmlns:D="DAV:"><D:response><D:propstat><D:prop>`+
				`<D:getcontentlength>%d</D:getcontentlength>`+
				`<D:getetag>%s</D:getetag>`+
				`<D:getlastmodified>%s</D:getlastmodified>`+
				`</D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response></D:multistatus>`,
			len(data), etag, lastMod,
		)
	case http.MethodGet:
		f.getHits.Add(1)
		w.Header().Set("ETag", etag)
		w.Header().Set("Last-Modified", lastMod)
		w.Header().Set("Accept-Ranges", "bytes")
		http.ServeContent(w, r, "webdav.bin", time.Unix(1700000000, 0), bytes.NewReader(data))
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

type s3SigV4LoopbackFixture struct {
	srv          *httptest.Server
	accessKeyID  string
	secretKey    string
	region       string
	objects      map[string][]byte
	verifiedHits atomic.Int32
	rejectedHits atomic.Int32
}

func newS3SigV4LoopbackFixture(accessKeyID, secretKey, region string, objects map[string][]byte) *s3SigV4LoopbackFixture {
	f := &s3SigV4LoopbackFixture{
		accessKeyID: accessKeyID,
		secretKey:   secretKey,
		region:      region,
		objects:     objects,
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	return f
}

func (f *s3SigV4LoopbackFixture) url() string { return f.srv.URL }
func (f *s3SigV4LoopbackFixture) close()      { f.srv.Close() }

func (f *s3SigV4LoopbackFixture) handle(w http.ResponseWriter, r *http.Request) {
	if err := f.verifySigV4(r); err != nil {
		f.rejectedHits.Add(1)
		http.Error(w, "SignatureDoesNotMatch: "+err.Error(), http.StatusForbidden)
		return
	}
	f.verifiedHits.Add(1)

	data, ok := f.objects[r.URL.Path]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	etag := `"` + sha256Hex(data)[:16] + `"`
	w.Header().Set("ETag", etag)
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Content-Type", "application/octet-stream")
	if r.Method == http.MethodHead {
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.WriteHeader(http.StatusOK)
		return
	}
	http.ServeContent(w, r, "object.bin", time.Unix(1700000000, 0), bytes.NewReader(data))
}

func (f *s3SigV4LoopbackFixture) verifySigV4(r *http.Request) error {
	amzDate := r.Header.Get("X-Amz-Date")
	payloadHash := r.Header.Get("X-Amz-Content-Sha256")
	auth := r.Header.Get("Authorization")
	if len(amzDate) < 8 || payloadHash != aws4EmptySHA256 {
		return fmt.Errorf("missing or invalid X-Amz-Date / X-Amz-Content-Sha256")
	}
	const prefix = "AWS4-HMAC-SHA256 "
	rest, ok := strings.CutPrefix(auth, prefix)
	if !ok {
		return fmt.Errorf("missing AWS4-HMAC-SHA256 prefix")
	}
	fields := parseSigV4AuthFields(rest)
	dateStamp := amzDate[:8]
	scope := dateStamp + "/" + f.region + "/s3/aws4_request"
	if fields["Credential"] != f.accessKeyID+"/"+scope {
		return fmt.Errorf("credential mismatch: %q", fields["Credential"])
	}
	signedHeaders := fields["SignedHeaders"]
	canonicalHdrs := buildSigV4CanonicalHeaders(r, signedHeaders)
	canonicalReq := strings.Join([]string{
		r.Method,
		sigV4URIEncode(r.URL.Path, false),
		buildSigV4CanonicalQuery(r.URL.Query()),
		canonicalHdrs,
		signedHeaders,
		payloadHash,
	}, "\n")
	reqHash := sha256.Sum256([]byte(canonicalReq))
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		scope,
		hex.EncodeToString(reqHash[:]),
	}, "\n")
	wantSig := deriveSigV4Signature(f.secretKey, dateStamp, f.region, stringToSign)
	if !hmac.Equal([]byte(fields["Signature"]), []byte(wantSig)) {
		return fmt.Errorf("signature mismatch")
	}
	return nil
}

func parseSigV4AuthFields(raw string) map[string]string {
	fields := make(map[string]string, 3)
	for part := range strings.SplitSeq(raw, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if ok {
			fields[k] = v
		}
	}
	return fields
}

func buildSigV4CanonicalHeaders(r *http.Request, signedHeaders string) string {
	var b strings.Builder
	for name := range strings.SplitSeq(signedHeaders, ";") {
		if name == "" {
			continue
		}
		var val string
		if name == "host" {
			val = normSigV4Val(r.Host)
		} else {
			vals := r.Header.Values(name)
			norm := make([]string, len(vals))
			for i, v := range vals {
				norm[i] = normSigV4Val(v)
			}
			val = strings.Join(norm, ",")
		}
		b.WriteString(name)
		b.WriteByte(':')
		b.WriteString(val)
		b.WriteByte('\n')
	}
	return b.String()
}

func buildSigV4CanonicalQuery(q url.Values) string {
	if len(q) == 0 {
		return ""
	}
	type kv struct{ k, v string }
	var items []kv
	for k, vals := range q {
		ek := sigV4URIEncode(k, true)
		for _, v := range vals {
			items = append(items, kv{k: ek, v: sigV4URIEncode(v, true)})
		}
	}
	slices.SortFunc(items, func(a, b kv) int {
		if c := cmp.Compare(a.k, b.k); c != 0 {
			return c
		}
		return cmp.Compare(a.v, b.v)
	})
	parts := make([]string, len(items))
	for i, it := range items {
		parts[i] = it.k + "=" + it.v
	}
	return strings.Join(parts, "&")
}

func normSigV4Val(v string) string {
	return strings.Join(strings.Fields(strings.TrimSpace(v)), " ")
}

func sigV4URIEncode(s string, encodeSlash bool) string {
	const hexChars = "0123456789ABCDEF"
	var b strings.Builder
	b.Grow(len(s))
	for i := range len(s) {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '~' || (!encodeSlash && c == '/') {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(hexChars[c>>4])
		b.WriteByte(hexChars[c&0x0f])
	}
	return b.String()
}

func deriveSigV4Signature(secretKey, dateStamp, region, stringToSign string) string {
	kDate := hmacSHA256([]byte("AWS4"+secretKey), []byte(dateStamp))
	kRegion := hmacSHA256(kDate, []byte(region))
	kService := hmacSHA256(kRegion, []byte("s3"))
	kSigning := hmacSHA256(kService, []byte("aws4_request"))
	return hex.EncodeToString(hmacSHA256(kSigning, []byte(stringToSign)))
}

func hmacSHA256(key, msg []byte) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(msg)
	return mac.Sum(nil)
}

type v2SSEEnvelope struct {
	Seq      uint64 `json:"seq"`
	At       string `json:"at"`
	Type     string `json:"type"`
	TaskID   string `json:"task_id,omitempty"`
	Protocol string `json:"protocol,omitempty"`
	From     string `json:"from,omitempty"`
	To       string `json:"to,omitempty"`
}

type v2SSEFrame struct {
	Event    string
	Envelope v2SSEEnvelope
	RawData  string
}

type v2SSEClient struct {
	t         *testing.T
	cancel    context.CancelFunc
	resp      *http.Response
	transport *http.Transport
	nursery   *conc.Nursery
	events    chan v2SSEFrame
	closed    bool
}

func openV2SSEClient(t *testing.T, env *v2ConformanceEnv, token string) *v2SSEClient {
	t.Helper()
	streamCtx, cancel := context.WithCancel(context.Background())
	tr := &http.Transport{}
	client := &http.Client{Transport: tr}

	req, err := http.NewRequestWithContext(streamCtx, http.MethodGet, env.httpSrv.URL+"/kakera/api/v1/events", nil)
	if err != nil {
		cancel()
		t.Fatalf("NewRequest(SSE): %v", err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		cancel()
		tr.CloseIdleConnections()
		t.Fatalf("GET /kakera/api/v1/events: %v", err)
	}
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		cancel()
		tr.CloseIdleConnections()
		t.Fatalf("SSE handshake = (%d, %q, %q)", resp.StatusCode, resp.Header.Get("Content-Type"), string(raw))
	}

	reader := bufio.NewReader(resp.Body)
	firstLine, err := reader.ReadString('\n')
	if err != nil || strings.TrimSpace(firstLine) != ": connected" {
		_ = resp.Body.Close()
		cancel()
		tr.CloseIdleConnections()
		t.Fatalf("SSE initial comment = (%q, %v), want : connected", firstLine, err)
	}
	_, _ = reader.ReadString('\n')

	nursery, err := conc.NewNursery(streamCtx)
	if err != nil {
		_ = resp.Body.Close()
		cancel()
		tr.CloseIdleConnections()
		t.Fatalf("conc.NewNursery(SSE): %v", err)
	}
	c := &v2SSEClient{
		t:         t,
		cancel:    cancel,
		resp:      resp,
		transport: tr,
		nursery:   nursery,
		events:    make(chan v2SSEFrame, 256),
	}
	if err := nursery.Go(func(gCtx context.Context) error {
		readSSEStreamLoop(gCtx, reader, c.events)
		return nil
	}); err != nil {
		_ = nursery.Close()
		_ = resp.Body.Close()
		cancel()
		tr.CloseIdleConnections()
		t.Fatalf("nursery.Go(SSE): %v", err)
	}
	return c
}

func readSSEStreamLoop(ctx context.Context, reader *bufio.Reader, out chan<- v2SSEFrame) {
	var eventName string
	var dataLines []string
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		trimmed := strings.TrimRight(line, "\r\n")
		if trimmed == "" {
			if eventName != "" || len(dataLines) > 0 {
				frame := buildSSEFrame(eventName, strings.Join(dataLines, "\n"))
				select {
				case out <- frame:
				case <-ctx.Done():
					return
				}
				eventName = ""
				dataLines = nil
			}
			continue
		}
		if strings.HasPrefix(trimmed, ":") {
			continue
		}
		if ev, ok := strings.CutPrefix(trimmed, "event:"); ok {
			eventName = strings.TrimSpace(ev)
		} else if d, ok := strings.CutPrefix(trimmed, "data:"); ok {
			dataLines = append(dataLines, strings.TrimSpace(d))
		}
	}
}

func buildSSEFrame(eventName, rawData string) v2SSEFrame {
	frame := v2SSEFrame{Event: eventName, RawData: rawData}
	if rawData != "" {
		_ = jsonv2.Unmarshal([]byte(rawData), &frame.Envelope)
	}
	return frame
}

func (c *v2SSEClient) waitForTypes(timeout time.Duration, taskID string, required []string) []v2SSEFrame {
	c.t.Helper()
	want := make(map[string]bool, len(required))
	for _, k := range required {
		want[k] = false
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	var seen []v2SSEFrame
	for {
		if allTrue(want) {
			return seen
		}
		select {
		case frame := <-c.events:
			seen = append(seen, frame)
			if frame.Envelope.TaskID == taskID {
				if _, tracked := want[frame.Event]; tracked && frame.Envelope.Type == frame.Event {
					want[frame.Event] = true
				}
			}
		case <-timer.C:
			c.t.Fatalf("timed out waiting for SSE events %v for task %s; status=%v seen=%d", required, taskID, want, len(seen))
		}
	}
}

func allTrue(m map[string]bool) bool {
	for _, ok := range m {
		if !ok {
			return false
		}
	}
	return true
}

func (c *v2SSEClient) close() {
	if c == nil || c.closed {
		return
	}
	c.closed = true
	c.cancel()
	_ = c.nursery.Close()
	_ = c.resp.Body.Close()
	c.transport.CloseIdleConnections()
}
