package extproto

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"

	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

const (
	defaultS3Region    = "us-east-1"
	s3ServiceName      = "s3"
	aws4Algorithm      = "AWS4-HMAC-SHA256"
	aws4RequestSuffix  = "aws4_request"
	emptyPayloadSHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
)

type S3Config struct {
	BaseConfig
	Endpoint        string
	Region          string
	AccessKeyID     string
	SecretAccessKey secret.Box
	UsePathStyle    bool
	SkipVerifyTLS   bool
	HTTPClient      *http.Client
}

// s3ConfigSnapshot uses RWMutex instead of atomic.Pointer because kakeravet/secretguard forbids generic wrappers around secret.Box.
type s3ConfigSnapshot struct {
	region          string
	accessKeyID     string
	secretAccessKey secret.Box
	usePathStyle    bool
	skipVerifyTLS   bool
	endpointURL     *url.URL
	httpClient      *http.Client
	ownsHTTPClient  bool
}

//kakera:opaque
//kakera:failclosed
type PreparedS3Update struct {
	initialized bool
	mu          sync.Mutex
	consumed    bool
	eng         *S3Engine
	staged      s3ConfigSnapshot
	rawClient   *http.Client
}

func (p *PreparedS3Update) IsValid() bool {
	if p == nil || !p.initialized {
		return false
	}
	p.mu.Lock()
	valid := !p.consumed && p.eng != nil
	p.mu.Unlock()
	return valid
}

func (p *PreparedS3Update) consume() (*S3Engine, s3ConfigSnapshot, *http.Client, bool) {
	if p == nil || !p.initialized {
		return nil, s3ConfigSnapshot{}, nil, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.consumed || p.eng == nil {
		return nil, s3ConfigSnapshot{}, nil, false
	}
	p.consumed = true
	eng := p.eng
	staged := p.staged
	rawClient := p.rawClient
	p.eng = nil
	p.staged = s3ConfigSnapshot{}
	p.rawClient = nil
	return eng, staged, rawClient, true
}

func (p *PreparedS3Update) Abort() {
	_, _, _, _ = p.consume()
}

func (p *PreparedS3Update) Commit() error {
	eng, staged, rawClient, ok := p.consume()
	if !ok {
		return fmt.Errorf("%w: prepared S3 update is invalid or already consumed", ErrInvalidConfig)
	}
	return eng.commitPrepared(staged, rawClient)
}

//kakera:opaque
//kakera:failclosed
type S3Engine struct {
	base  BaseConfig
	mu    sync.RWMutex
	snap  *s3ConfigSnapshot
	life  engineLifecycle
	valid bool
}

var (
	_ ports.ProtocolEngine                   = (*S3Engine)(nil)
	_ ports.GlobalDownloadLimiterAwareEngine = (*S3Engine)(nil)
)

func NewS3Engine(cfg S3Config) (*S3Engine, error) {
	base, err := validateBaseConfig(cfg.BaseConfig)
	if err != nil {
		return nil, err
	}
	snap, err := validateAndNormalizeS3Config(cfg)
	if err != nil {
		return nil, err
	}

	client := cfg.HTTPClient
	owns := false
	if client == nil {
		client = newDefaultHTTPClient(nil, snap.skipVerifyTLS)
		owns = true
	} else {
		client = wrapHTTPClientWithSafeRedirect(client)
	}
	snap.httpClient = client
	snap.ownsHTTPClient = owns
	return &S3Engine{
		base:  base,
		snap:  &snap,
		life:  newEngineLifecycle(),
		valid: true,
	}, nil
}

func ValidateS3Config(cfg S3Config) error {
	_, err := validateAndNormalizeS3Config(cfg)
	return err
}

func (e *S3Engine) PrepareUpdate(cfg S3Config) (*PreparedS3Update, error) {
	if err := e.checkUsable(); err != nil {
		return nil, err
	}
	staged, err := validateAndNormalizeS3Config(cfg)
	if err != nil {
		return nil, err
	}
	return &PreparedS3Update{
		initialized: true,
		eng:         e,
		staged:      staged,
		rawClient:   cfg.HTTPClient,
	}, nil
}

func (e *S3Engine) UpdateConfig(cfg S3Config) error {
	prepared, err := e.PrepareUpdate(cfg)
	if err != nil {
		return err
	}
	return prepared.Commit()
}

func (e *S3Engine) commitPrepared(staged s3ConfigSnapshot, rawClient *http.Client) error {
	if err := e.checkUsable(); err != nil {
		return err
	}
	e.mu.Lock()
	if e.life.closed.Load() || e.snap == nil {
		e.mu.Unlock()
		return ErrEngineClosed
	}
	old := e.snap
	client, owns, replaced := resolveNextS3HTTPClient(old, rawClient, staged.skipVerifyTLS)
	next := staged
	next.httpClient = client
	next.ownsHTTPClient = owns
	closeOldIdle := old.ownsHTTPClient && old.httpClient != nil &&
		(replaced || old.endpointURL.String() != next.endpointURL.String())
	oldClient := old.httpClient
	e.snap = &next
	e.mu.Unlock()

	if closeOldIdle {
		oldClient.CloseIdleConnections()
	}
	return nil
}

func resolveNextS3HTTPClient(old *s3ConfigSnapshot, rawClient *http.Client, skipVerifyTLS bool) (client *http.Client, owns, replaced bool) {
	if rawClient != nil {
		return wrapHTTPClientWithSafeRedirect(rawClient), false, true
	}
	if !old.ownsHTTPClient {
		return old.httpClient, false, false
	}
	if skipVerifyTLS != old.skipVerifyTLS {
		return newDefaultHTTPClient(nil, skipVerifyTLS), true, true
	}
	return old.httpClient, true, false
}

func (e *S3Engine) currentSnapshot() *s3ConfigSnapshot {
	if e == nil {
		return nil
	}
	e.mu.RLock()
	snap := e.snap
	e.mu.RUnlock()
	return snap
}

func validateAndNormalizeS3Config(cfg S3Config) (s3ConfigSnapshot, error) {
	region := cfg.Region
	if region == "" {
		region = defaultS3Region
	}
	if hasControlChars(region) || strings.ContainsAny(region, " /") {
		return s3ConfigSnapshot{}, fmt.Errorf("%w: %w: invalid S3 Region", ErrInvalidConfig, ports.ErrInvalidArgument)
	}
	if hasControlChars(cfg.AccessKeyID) || strings.ContainsAny(cfg.AccessKeyID, " /") {
		return s3ConfigSnapshot{}, fmt.Errorf("%w: %w: invalid S3 AccessKeyID", ErrInvalidConfig, ports.ErrInvalidArgument)
	}
	if cfg.AccessKeyID != "" && !cfg.SecretAccessKey.IsValid() {
		return s3ConfigSnapshot{}, fmt.Errorf("%w: %w: S3 SecretAccessKey is required when AccessKeyID is set", ErrInvalidConfig, ports.ErrInvalidArgument)
	}
	if cfg.SecretAccessKey.IsValid() && cfg.AccessKeyID == "" {
		return s3ConfigSnapshot{}, fmt.Errorf("%w: %w: S3 AccessKeyID and SecretAccessKey must be paired", ErrInvalidConfig, ports.ErrInvalidArgument)
	}

	rawEP := cfg.Endpoint
	if rawEP == "" {
		rawEP = "https://s3." + region + ".amazonaws.com"
	}
	if hasControlChars(rawEP) {
		return s3ConfigSnapshot{}, fmt.Errorf("%w: %w: S3 Endpoint contains control characters", ErrInvalidConfig, ports.ErrInvalidArgument)
	}
	epURL, err := url.Parse(rawEP)
	if err != nil || epURL.Host == "" || epURL.Hostname() == "" || epURL.Opaque != "" {
		return s3ConfigSnapshot{}, fmt.Errorf("%w: %w: invalid S3 Endpoint", ErrInvalidConfig, ports.ErrInvalidArgument)
	}
	scheme := strings.ToLower(epURL.Scheme)
	if scheme != "http" && scheme != "https" {
		return s3ConfigSnapshot{}, fmt.Errorf("%w: %w: S3 Endpoint must use http or https scheme", ErrInvalidConfig, ports.ErrInvalidArgument)
	}
	return s3ConfigSnapshot{
		region:          region,
		accessKeyID:     cfg.AccessKeyID,
		secretAccessKey: cfg.SecretAccessKey,
		usePathStyle:    cfg.UsePathStyle,
		skipVerifyTLS:   cfg.SkipVerifyTLS,
		endpointURL:     epURL,
	}, nil
}

func (e *S3Engine) IsValid() bool {
	return e != nil && e.valid && !e.life.closed.Load()
}

func (e *S3Engine) SetGlobalDownloadLimiter(lim ports.RateLimiter) error {
	if !e.IsValid() {
		return ErrEngineClosed
	}
	e.life.setGlobalDownloadLimiter(lim)
	return nil
}

func (e *S3Engine) Protocol() task.Protocol {
	return task.ProtocolS3
}

func (e *S3Engine) CanHandle(uri string) bool {
	bucket, rest, ok := splitAuthorityScheme(uri, "s3://")
	return ok && isValidS3BucketName(bucket) && len(rest) >= 1 && rest[0] == '/'
}

func isValidS3BucketName(bucket string) bool {
	if len(bucket) < 3 || len(bucket) > 63 || strings.Contains(bucket, "..") {
		return false
	}
	if !isLowerAlnum(bucket[0]) || !isLowerAlnum(bucket[len(bucket)-1]) {
		return false
	}
	for i := range len(bucket) {
		c := bucket[i]
		if !isLowerAlnum(c) && c != '-' && c != '.' {
			return false
		}
	}
	return true
}

func isLowerAlnum(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
}

func (e *S3Engine) Start(
	ctx context.Context,
	t *task.Task,
	opts option.EffectiveTaskOptions,
	cb ports.SessionCallbacks,
) (ports.ProtocolSession, error) {
	if err := e.checkUsable(); err != nil {
		return nil, err
	}
	return startSession(ctx, e.base, task.ProtocolS3, e.CanHandle, &e.life, t, opts, cb, e.runTransfer)
}

func (e *S3Engine) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), defaultShutdownTimeout)
	defer cancel()
	return e.CloseContext(ctx)
}

func (e *S3Engine) CloseContext(ctx context.Context) error {
	if e == nil || !e.valid {
		return nil
	}
	err := e.life.closeAll(ctx)
	e.mu.Lock()
	old := e.snap
	e.snap = nil
	e.mu.Unlock()
	if old != nil && old.ownsHTTPClient && old.httpClient != nil {
		old.httpClient.CloseIdleConnections()
	}
	return err
}

func (e *S3Engine) checkUsable() error {
	if e == nil || !e.valid {
		return ErrInvalidEngine
	}
	if e.life.closed.Load() {
		return ErrEngineClosed
	}
	return nil
}

func (e *S3Engine) buildObjectURL(snap *s3ConfigSnapshot, rawURI string) (objectURL string, suggestedName string, err error) {
	if snap == nil || snap.endpointURL == nil {
		return "", "", ErrEngineClosed
	}
	parsed, err := parseS3URI(rawURI)
	if err != nil {
		return "", "", err
	}
	if parsed.key == "" {
		return "", "", wrapRedactedErr(ErrUnsupportedURI, "s3 URI missing object key", nil)
	}
	objectURL, err = buildS3ObjectURLFromKey(snap, parsed.bucket, parsed.key, parsed.rawQuery)
	if err != nil {
		return "", "", err
	}
	return objectURL, extractUntrustedBase(parsed.key), nil
}

func (e *S3Engine) runTransfer(ctx context.Context, s *Session) error {
	snap := e.currentSnapshot()
	if snap == nil || e.life.closed.Load() {
		return ErrEngineClosed
	}
	defer func() {
		if snap.ownsHTTPClient && snap.httpClient != nil && e.currentSnapshot() != snap {
			snap.httpClient.CloseIdleConnections()
		}
	}()

	rawURI := s.primaryURI()
	parsed, err := parseS3URI(rawURI)
	if err != nil {
		return err
	}

	opts := s.currentOptions()
	client, cleanupClient := e.clientForOptions(snap, opts)
	defer cleanupClient()

	if parsed.explicitPrefix {
		return e.runPrefixTransfer(ctx, snap, s, client, parsed.bucket, parsed.key, opts)
	}
	return e.runSingleObjectTransfer(ctx, snap, s, client, parsed, opts)
}

func (e *S3Engine) runSingleObjectTransfer(
	ctx context.Context,
	snap *s3ConfigSnapshot,
	s *Session,
	client *http.Client,
	parsed s3ParsedURI,
	opts option.EffectiveTaskOptions,
) error {
	objectURL, err := buildS3ObjectURLFromKey(snap, parsed.bucket, parsed.key, parsed.rawQuery)
	if err != nil {
		return err
	}
	meta, err := e.headObject(ctx, snap, client, objectURL, extractUntrustedBase(parsed.key), opts)
	if err != nil {
		if errors.Is(err, ErrRemoteNotFound) && parsed.rawQuery == "" {
			probePrefix := parsed.key + "/"
			exists, probeErr := e.probePrefixExists(ctx, snap, client, parsed.bucket, probePrefix, opts)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if probeErr == nil && exists {
				return e.runPrefixTransfer(ctx, snap, s, client, parsed.bucket, probePrefix, opts)
			}
		}
		return err
	}

	if shouldUseHTTPRangePlan(s.taskSnapshot.Progress, meta, opts, e.base.MaxWorkersCap) {
		plan, alreadyComplete, planErr := s.prepareSingleFilePlan(ctx, meta, parsed.key)
		if planErr != nil {
			return planErr
		}
		if alreadyComplete {
			return nil
		}
		nonRangeMeta := meta
		nonRangeMeta.AcceptRanges = false
		fallback := func(fbCtx context.Context) error {
			return e.getObject(fbCtx, snap, s, client, objectURL, s.currentOptions(), nonRangeMeta, 0)
		}
		return s.runTransferPlan(ctx, plan, e.newSliceWorkerFactory(snap, client, s, parsed.bucket, parsed.rawQuery), fallback)
	}

	resumeOffset, alreadyComplete, err := s.prepareTransfer(ctx, meta)
	if err != nil {
		return err
	}
	if alreadyComplete {
		return nil
	}
	return e.getObject(ctx, snap, s, client, objectURL, opts, meta, resumeOffset)
}

func (e *S3Engine) clientForOptions(snap *s3ConfigSnapshot, opts option.EffectiveTaskOptions) (*http.Client, func()) {
	if snap == nil {
		return nil, func() {}
	}
	if !opts.CheckCertificate && !snap.skipVerifyTLS && snap.ownsHTTPClient {
		tmp := newDefaultHTTPClient(nil, true)
		return tmp, tmp.CloseIdleConnections
	}
	return snap.httpClient, func() {}
}

func (e *S3Engine) headObject(
	ctx context.Context,
	snap *s3ConfigSnapshot,
	client *http.Client,
	objectURL string,
	suggestedName string,
	opts option.EffectiveTaskOptions,
) (remoteResource, error) {
	headCtx, cancel := withBoundedTimeout(ctx, requestTimeoutFor(opts))
	defer cancel()

	req, err := http.NewRequestWithContext(headCtx, http.MethodHead, objectURL, nil)
	if err != nil {
		return remoteResource{}, wrapRedactedErr(ErrUnsupportedURI, "build S3 HEAD request", err)
	}
	applyCustomHTTPHeaders(req, opts)
	if err := e.signRequest(snap, req); err != nil {
		return remoteResource{}, err
	}

	resp, err := client.Do(req)
	if err != nil {
		return remoteResource{}, wrapRedactedErr(ErrProtocol, "S3 HEAD "+redact.URL(objectURL), err)
	}
	defer drainAndCloseBody(resp.Body)

	if resp.StatusCode != http.StatusOK {
		return remoteResource{}, classifyHTTPStatusError("S3 HEAD", objectURL, resp.StatusCode)
	}
	totalLen := resp.ContentLength
	if totalLen < 0 {
		totalLen = task.UnknownLength
	}
	ar := strings.TrimSpace(resp.Header.Get("Accept-Ranges"))
	acceptRanges := !strings.EqualFold(ar, "none") && totalLen > 0
	return remoteResource{
		SuggestedName: suggestedName,
		TotalLength:   totalLen,
		ETag:          strings.TrimSpace(resp.Header.Get("ETag")),
		LastModified:  strings.TrimSpace(resp.Header.Get("Last-Modified")),
		AcceptRanges:  acceptRanges,
	}, nil
}

func (e *S3Engine) getObject(
	ctx context.Context,
	snap *s3ConfigSnapshot,
	s *Session,
	client *http.Client,
	objectURL string,
	opts option.EffectiveTaskOptions,
	meta remoteResource,
	resumeOffset int64,
) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, objectURL, nil)
	if err != nil {
		return wrapRedactedErr(ErrUnsupportedURI, "build S3 GET request", err)
	}
	applyCustomHTTPHeaders(req, opts)
	if resumeOffset > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", resumeOffset))
		if meta.ETag != "" {
			req.Header.Set("If-Match", meta.ETag)
		}
	}
	if err := e.signRequest(snap, req); err != nil {
		return err
	}

	resp, err := client.Do(req)
	if err != nil {
		return wrapRedactedErr(ErrProtocol, "S3 GET "+redact.URL(objectURL), err)
	}
	defer drainAndCloseBody(resp.Body)

	startOffset, expectedTotal, err := resolveHTTPGetResponse(ctx, s, resp, meta, resumeOffset, "S3 GET", objectURL)
	if err != nil {
		return err
	}
	_, err = s.streamFromReader(ctx, resp.Body, startOffset, expectedTotal)
	return err
}

func (e *S3Engine) signRequest(snap *s3ConfigSnapshot, req *http.Request) error {
	if snap == nil || e.life.closed.Load() {
		return ErrEngineClosed
	}
	now := e.base.Clock.Now().UTC()
	amzDate := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")

	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", emptyPayloadSHA256)
	if snap.accessKeyID == "" || !snap.secretAccessKey.IsValid() {
		return nil
	}

	host := req.Host
	if host == "" {
		host = req.URL.Host
	}
	signedHost := canonicalSigV4Host(req.URL.Scheme, host)
	canonicalHeaders, signedHeaders := buildCanonicalHeaders(signedHost, req.Header)
	canonicalReq := buildCanonicalRequest(req.Method, req.URL, canonicalHeaders, signedHeaders)
	reqHash := sha256.Sum256([]byte(canonicalReq))
	scope := dateStamp + "/" + snap.region + "/" + s3ServiceName + "/" + aws4RequestSuffix
	stringToSign := aws4Algorithm + "\n" + amzDate + "\n" + scope + "\n" + hex.EncodeToString(reqHash[:])

	signature := computeAWS4Signature(snap.secretAccessKey, dateStamp, snap.region, s3ServiceName, stringToSign)
	authHeader := fmt.Sprintf("%s Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		aws4Algorithm, snap.accessKeyID, scope, signedHeaders, signature)
	req.Header.Set("Authorization", authHeader)
	return nil
}

func computeAWS4Signature(secretBox secret.Box, dateStamp, region, service, stringToSign string) string {
	kDate := deriveAWS4KDate(secretBox, []byte(dateStamp))
	kRegion := hmacSHA256Bytes(kDate, []byte(region))
	kService := hmacSHA256Bytes(kRegion, []byte(service))
	kSigning := hmacSHA256Bytes(kService, []byte(aws4RequestSuffix))
	sig := hmacSHA256Bytes(kSigning, []byte(stringToSign))
	return hex.EncodeToString(sig)
}

func deriveAWS4KDate(secretBox secret.Box, dateStamp []byte) []byte {
	plain, _ := secretBox.Reveal()
	key := make([]byte, 4+len(plain))
	copy(key, "AWS4")
	copy(key[4:], plain)
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(dateStamp)
	return mac.Sum(nil)
}

func hmacSHA256Bytes(key, msg []byte) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(msg)
	return mac.Sum(nil)
}

func canonicalSigV4Host(scheme, host string) string {
	h, port, err := net.SplitHostPort(host)
	if err != nil {
		return host
	}
	if (strings.EqualFold(scheme, "http") && port == "80") ||
		(strings.EqualFold(scheme, "https") && port == "443") {
		if strings.Contains(h, ":") {
			return "[" + h + "]"
		}
		return h
	}
	return host
}

func buildCanonicalRequest(method string, u *url.URL, canonicalHeaders, signedHeaders string) string {
	path := u.Path
	if path == "" {
		path = "/"
	}
	canonicalURI := awsURIEncode(path, false)
	canonicalQuery := normalizeAWSQuery(u.RawQuery)
	return strings.Join([]string{
		method,
		canonicalURI,
		canonicalQuery,
		canonicalHeaders,
		signedHeaders,
		emptyPayloadSHA256,
	}, "\n")
}

func buildCanonicalHeaders(host string, hdr http.Header) (canonicalHeaders, signedHeaders string) {
	byName := map[string][]string{
		"host": {normalizeHeaderValue(host)},
	}
	for k, vals := range hdr {
		lower := strings.ToLower(k)
		if !strings.HasPrefix(lower, "x-amz-") && lower != "range" && lower != "if-match" {
			continue
		}
		for _, v := range vals {
			byName[lower] = append(byName[lower], normalizeHeaderValue(v))
		}
	}

	names := make([]string, 0, len(byName))
	for name := range byName {
		names = append(names, name)
	}
	slices.Sort(names)

	var ch strings.Builder
	for _, name := range names {
		ch.WriteString(name)
		ch.WriteByte(':')
		ch.WriteString(strings.Join(byName[name], ","))
		ch.WriteByte('\n')
	}
	return ch.String(), strings.Join(names, ";")
}

func normalizeHeaderValue(v string) string {
	return strings.Join(strings.Fields(strings.TrimSpace(v)), " ")
}

// normalizeAWSQuery uses url.PathUnescape instead of url.ParseQuery so literal '+' is not decoded as space, keeping wire and AWS SigV4 queries identical.
func normalizeAWSQuery(rawQuery string) string {
	if rawQuery == "" {
		return ""
	}
	type kv struct {
		k string
		v string
	}
	var items []kv
	for _, pair := range strings.Split(rawQuery, "&") {
		if pair == "" {
			continue
		}
		rawK, rawV, _ := strings.Cut(pair, "=")
		dk, err := url.PathUnescape(rawK)
		if err != nil {
			dk = rawK
		}
		dv, err := url.PathUnescape(rawV)
		if err != nil {
			dv = rawV
		}
		items = append(items, kv{
			k: awsURIEncode(dk, true),
			v: awsURIEncode(dv, true),
		})
	}
	if len(items) == 0 {
		return ""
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

func awsURIEncode(s string, encodeSlash bool) string {
	const upperHex = "0123456789ABCDEF"
	var b strings.Builder
	b.Grow(len(s))
	for i := range len(s) {
		c := s[i]
		if isAWSUnreserved(c) || (!encodeSlash && c == '/') {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(upperHex[c>>4])
		b.WriteByte(upperHex[c&0x0f])
	}
	return b.String()
}

func isAWSUnreserved(c byte) bool {
	return (c >= 'A' && c <= 'Z') ||
		(c >= 'a' && c <= 'z') ||
		(c >= '0' && c <= '9') ||
		c == '-' || c == '_' || c == '.' || c == '~'
}
