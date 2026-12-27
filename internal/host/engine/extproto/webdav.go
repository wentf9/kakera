package extproto

import (
	"context"
	"crypto/tls"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/httpauth"
)

const (
	maxPropfindBodyBytes = 1 * miB
	propfindBodyXML      = `<?xml version="1.0" encoding="utf-8"?><D:propfind xmlns:D="DAV:"><D:prop><D:resourcetype/><D:getcontentlength/><D:getetag/><D:getlastmodified/></D:prop></D:propfind>`
)

type WebDAVConfig struct {
	BaseConfig
	Username   string
	Password   secret.Box
	Netrc      *httpauth.NetrcStore
	HTTPClient *http.Client
	TLSConfig  *tls.Config
}

//kakera:opaque
//kakera:failclosed
type WebDAVEngine struct {
	cfg            WebDAVConfig
	netrc          *httpauth.NetrcStore
	httpClient     *http.Client
	ownsHTTPClient bool
	life           engineLifecycle
	valid          bool
}

var (
	_ ports.ProtocolEngine                   = (*WebDAVEngine)(nil)
	_ ports.GlobalDownloadLimiterAwareEngine = (*WebDAVEngine)(nil)
)

func NewWebDAVEngine(cfg WebDAVConfig) (*WebDAVEngine, error) {
	base, err := validateBaseConfig(cfg.BaseConfig)
	if err != nil {
		return nil, err
	}
	if hasControlChars(cfg.Username) {
		return nil, fmt.Errorf("%w: %w: WebDAV Username contains control characters", ErrInvalidConfig, ports.ErrInvalidArgument)
	}
	norm := cfg
	norm.BaseConfig = base

	client := norm.HTTPClient
	owns := false
	if client == nil {
		client = newDefaultHTTPClient(norm.TLSConfig, false)
		owns = true
	} else {
		client = wrapHTTPClientWithSafeRedirect(client)
	}
	return &WebDAVEngine{
		cfg:            norm,
		netrc:          norm.Netrc,
		httpClient:     client,
		ownsHTTPClient: owns,
		life:           newEngineLifecycle(),
		valid:          true,
	}, nil
}

func (e *WebDAVEngine) IsValid() bool {
	return e != nil && e.valid && !e.life.closed.Load()
}

// SetNetrcStore 线程安全地热替换 WebDAV 引擎使用的 .netrc 凭证存储。
func (e *WebDAVEngine) SetNetrcStore(store *httpauth.NetrcStore) {
	if e == nil || !e.valid {
		return
	}
	e.life.credMu.Lock()
	if !e.life.closed.Load() {
		e.netrc = store
	}
	e.life.credMu.Unlock()
}

func (e *WebDAVEngine) SetGlobalDownloadLimiter(lim ports.RateLimiter) error {
	if !e.IsValid() {
		return ErrEngineClosed
	}
	e.life.setGlobalDownloadLimiter(lim)
	return nil
}

func (e *WebDAVEngine) Protocol() task.Protocol {
	return task.ProtocolWebDAV
}

func (e *WebDAVEngine) CanHandle(uri string) bool {
	auth, _, ok := splitAuthorityScheme(uri, "webdav://", "webdavs://")
	return ok && auth != ""
}

func (e *WebDAVEngine) Start(
	ctx context.Context,
	t *task.Task,
	opts option.EffectiveTaskOptions,
	cb ports.SessionCallbacks,
) (ports.ProtocolSession, error) {
	if err := e.checkUsable(); err != nil {
		return nil, err
	}
	return startSession(ctx, e.cfg.BaseConfig, task.ProtocolWebDAV, e.CanHandle, &e.life, t, opts, cb, e.runTransfer)
}

func (e *WebDAVEngine) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), defaultShutdownTimeout)
	defer cancel()
	return e.CloseContext(ctx)
}

func (e *WebDAVEngine) CloseContext(ctx context.Context) error {
	if e == nil || !e.valid {
		return nil
	}
	err := e.life.closeAll(ctx)
	if e.ownsHTTPClient && e.httpClient != nil {
		e.httpClient.CloseIdleConnections()
	}
	e.life.credMu.Lock()
	e.cfg.Password = secret.None()
	e.netrc = nil
	e.life.credMu.Unlock()
	return err
}

func (e *WebDAVEngine) checkUsable() error {
	if e == nil || !e.valid {
		return ErrInvalidEngine
	}
	if e.life.closed.Load() {
		return ErrEngineClosed
	}
	return nil
}

type webdavTarget struct {
	httpURL       string
	parsedURL     *url.URL
	username      string
	hasURLUser    bool
	urlPassBox    secret.Box
	isExplicitDir bool
}

func (e *WebDAVEngine) parseTarget(rawURI string) (*webdavTarget, error) {
	u, err := url.Parse(rawURI)
	if err != nil || u.Host == "" || u.Hostname() == "" {
		return nil, wrapRedactedErr(ErrUnsupportedURI, "invalid WebDAV URI", err)
	}
	switch strings.ToLower(u.Scheme) {
	case "webdav":
		u.Scheme = "http"
	case "webdavs":
		u.Scheme = "https"
	default:
		return nil, wrapRedactedErr(ErrUnsupportedURI, "unsupported WebDAV scheme", nil)
	}

	tgt := &webdavTarget{}
	if u.User != nil {
		tgt.hasURLUser = true
		tgt.username = u.User.Username()
		if pw, hasPW := u.User.Password(); hasPW {
			tgt.urlPassBox = secret.New(pw)
		}
		u.User = nil
	}
	if u.Path == "" {
		u.Path = "/"
	}
	tgt.isExplicitDir = strings.HasSuffix(u.Path, "/")
	tgt.httpURL = u.String()
	tgt.parsedURL = u
	return tgt, nil
}

func (e *WebDAVEngine) runTransfer(ctx context.Context, s *Session) error {
	rawURI := s.primaryURI()
	tgt, err := e.parseTarget(rawURI)
	if err != nil {
		return err
	}

	opts := s.currentOptions()
	client, cleanupClient := e.clientForOptions(opts)
	defer cleanupClient()

	username, passBox, err := e.resolveCredentials(tgt)
	if err != nil {
		return err
	}
	tgt.username = username

	if tgt.isExplicitDir {
		return e.runCollectionTransfer(ctx, s, client, tgt, tgt.parsedURL, passBox, opts, rawURI)
	}

	probe, err := e.probeWebDAV(ctx, client, tgt, passBox, opts)
	if err != nil {
		return err
	}
	if probe.isCollection {
		return e.runCollectionTransfer(ctx, s, client, tgt, probe.collectionURL, passBox, opts, rawURI)
	}

	meta := probe.meta
	if shouldUseHTTPRangePlan(s.taskSnapshot.Progress, meta, opts, e.cfg.MaxWorkersCap) {
		plan, alreadyComplete, planErr := s.prepareSingleFilePlan(ctx, meta, tgt.httpURL)
		if planErr != nil {
			return planErr
		}
		if alreadyComplete {
			return nil
		}
		nonRangeMeta := meta
		nonRangeMeta.AcceptRanges = false
		fallback := func(fbCtx context.Context) error {
			return e.downloadWebDAV(fbCtx, s, client, tgt, passBox, s.currentOptions(), nonRangeMeta, 0)
		}
		return s.runTransferPlan(ctx, plan, e.newSliceWorkerFactory(client, tgt, passBox, s), fallback)
	}

	resumeOffset, alreadyComplete, err := s.prepareTransfer(ctx, meta)
	if err != nil {
		return err
	}
	if alreadyComplete {
		return nil
	}
	return e.downloadWebDAV(ctx, s, client, tgt, passBox, opts, meta, resumeOffset)
}

func (e *WebDAVEngine) runCollectionTransfer(
	ctx context.Context,
	s *Session,
	client *http.Client,
	tgt *webdavTarget,
	rootURL *url.URL,
	passBox secret.Box,
	opts option.EffectiveTaskOptions,
	rawURI string,
) error {
	entries, err := e.listWebDAVRecursive(ctx, client, rootURL, tgt.username, passBox, opts)
	if err != nil {
		return err
	}
	suggestedRoot := extractRecursiveRootName(rawURI)
	return s.runRecursivePlan(ctx, suggestedRoot, entries, e.newSliceWorkerFactory(client, tgt, passBox, s))
}

func (e *WebDAVEngine) resolveCredentials(tgt *webdavTarget) (string, secret.Box, error) {
	e.life.credMu.RLock()
	defer e.life.credMu.RUnlock()
	if e.life.closed.Load() {
		return "", secret.None(), ErrEngineClosed
	}
	host := ""
	if tgt.parsedURL != nil {
		host = tgt.parsedURL.Hostname()
	}
	return resolveWebDAVCredentials(tgt.hasURLUser, tgt.username, tgt.urlPassBox, e.cfg.Username, e.cfg.Password, e.netrc, host)
}

func (e *WebDAVEngine) resolvePasswordBox(tgt *webdavTarget) (secret.Box, error) {
	_, passBox, err := e.resolveCredentials(tgt)
	return passBox, err
}

func (e *WebDAVEngine) clientForOptions(opts option.EffectiveTaskOptions) (*http.Client, func()) {
	if !opts.CheckCertificate && e.cfg.HTTPClient == nil {
		tmp := newDefaultHTTPClient(e.cfg.TLSConfig, true)
		return tmp, tmp.CloseIdleConnections
	}
	return e.httpClient, func() {}
}

type webdavProbeResult struct {
	meta          remoteResource
	isCollection  bool
	collectionURL *url.URL
}

type webdavHeadResult struct {
	meta            remoteResource
	needPropfind    bool
	propfindURL     *url.URL
	redirectedToDir bool
}

func (e *WebDAVEngine) probeWebDAV(
	ctx context.Context,
	client *http.Client,
	tgt *webdavTarget,
	passBox secret.Box,
	opts option.EffectiveTaskOptions,
) (webdavProbeResult, error) {
	probeCtx, cancel := withBoundedTimeout(ctx, requestTimeoutFor(opts))
	defer cancel()

	headRes, err := e.probeHead(probeCtx, client, tgt, passBox, opts)
	if err != nil {
		return webdavProbeResult{}, err
	}
	if !headRes.needPropfind {
		return webdavProbeResult{meta: headRes.meta}, nil
	}

	pfURL := headRes.propfindURL
	if pfURL == nil {
		pfURL = tgt.parsedURL
	}
	pfRes, pfFatal, pfErr := e.probePropfind(probeCtx, client, pfURL, tgt.username, passBox, opts)
	if pfErr != nil {
		if !pfFatal && !headRes.redirectedToDir &&
			(headRes.meta.TotalLength != task.UnknownLength || headRes.meta.ETag != "" || headRes.meta.LastModified != "") {
			return webdavProbeResult{meta: headRes.meta}, nil
		}
		return webdavProbeResult{}, pfErr
	}
	if pfRes.isCollection {
		return pfRes, nil
	}
	meta := mergeWebDAVProbeMeta(headRes.meta, pfRes.meta)
	return webdavProbeResult{meta: meta}, nil
}

func mergeWebDAVProbeMeta(headMeta, pfMeta remoteResource) remoteResource {
	meta := pfMeta
	if meta.SuggestedName == "" {
		meta.SuggestedName = headMeta.SuggestedName
	}
	if meta.TotalLength == task.UnknownLength && headMeta.TotalLength >= 0 {
		meta.TotalLength = headMeta.TotalLength
		meta.AcceptRanges = headMeta.AcceptRanges
	}
	if meta.ETag == "" {
		meta.ETag = headMeta.ETag
	}
	if meta.LastModified == "" {
		meta.LastModified = headMeta.LastModified
	}
	return meta
}

func (e *WebDAVEngine) probeHead(
	ctx context.Context,
	client *http.Client,
	tgt *webdavTarget,
	passBox secret.Box,
	opts option.EffectiveTaskOptions,
) (webdavHeadResult, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, tgt.httpURL, nil)
	if err != nil {
		return webdavHeadResult{}, wrapRedactedErr(ErrUnsupportedURI, "build WebDAV HEAD request", err)
	}
	applyCustomHTTPHeaders(req, opts)
	applyHTTPBasicAuth(req, tgt.username, passBox)

	resp, err := client.Do(req)
	if err != nil {
		return webdavHeadResult{}, wrapRedactedErr(ErrProtocol, "WebDAV HEAD "+redact.URL(tgt.httpURL), err)
	}
	defer drainAndCloseBody(resp.Body)

	var finalURL *url.URL
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL
	}
	redirectedToDir := finalURL != nil &&
		strings.HasSuffix(finalURL.Path, "/") &&
		!strings.HasSuffix(tgt.parsedURL.Path, "/") &&
		isSameWebDAVOrigin(tgt.parsedURL, finalURL)

	if redirectedToDir {
		return handleWebDAVRedirectedHead(resp, tgt, finalURL)
	}

	if resp.StatusCode == http.StatusMethodNotAllowed || resp.StatusCode == http.StatusNotImplemented {
		return webdavHeadResult{
			meta: remoteResource{
				SuggestedName: extractURLBaseName(tgt.httpURL),
				TotalLength:   task.UnknownLength,
			},
			needPropfind: true,
			propfindURL:  tgt.parsedURL,
		}, nil
	}
	if resp.StatusCode != http.StatusOK {
		return webdavHeadResult{}, classifyHTTPStatusError("WebDAV HEAD", tgt.httpURL, resp.StatusCode)
	}

	meta := extractWebDAVHeadMeta(resp, tgt.httpURL)
	ct := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Type")))
	needPropfind := meta.TotalLength == task.UnknownLength || meta.TotalLength == 0 || strings.Contains(ct, "unix-directory")
	return webdavHeadResult{
		meta:         meta,
		needPropfind: needPropfind,
		propfindURL:  tgt.parsedURL,
	}, nil
}

func handleWebDAVRedirectedHead(resp *http.Response, tgt *webdavTarget, finalURL *url.URL) (webdavHeadResult, error) {
	switch resp.StatusCode {
	case http.StatusOK:
		return webdavHeadResult{
			meta:            extractWebDAVHeadMeta(resp, tgt.httpURL),
			needPropfind:    true,
			propfindURL:     finalURL,
			redirectedToDir: true,
		}, nil
	case http.StatusMethodNotAllowed, http.StatusNotImplemented, http.StatusForbidden:
		return webdavHeadResult{
			meta: remoteResource{
				SuggestedName: extractURLBaseName(tgt.httpURL),
				TotalLength:   task.UnknownLength,
			},
			needPropfind:    true,
			propfindURL:     finalURL,
			redirectedToDir: true,
		}, nil
	default:
		return webdavHeadResult{}, classifyHTTPStatusError("WebDAV HEAD", tgt.httpURL, resp.StatusCode)
	}
}

func extractWebDAVHeadMeta(resp *http.Response, rawURL string) remoteResource {
	totalLen := resp.ContentLength
	if totalLen < 0 {
		totalLen = task.UnknownLength
	}
	ar := strings.TrimSpace(resp.Header.Get("Accept-Ranges"))
	acceptRanges := strings.EqualFold(ar, "bytes") || (ar == "" && totalLen > 0)
	return remoteResource{
		SuggestedName: extractURLBaseName(rawURL),
		TotalLength:   totalLen,
		ETag:          strings.TrimSpace(resp.Header.Get("ETag")),
		LastModified:  strings.TrimSpace(resp.Header.Get("Last-Modified")),
		AcceptRanges:  acceptRanges,
	}
}

func (e *WebDAVEngine) probePropfind(
	ctx context.Context,
	client *http.Client,
	targetURL *url.URL,
	username string,
	passBox secret.Box,
	opts option.EffectiveTaskOptions,
) (res webdavProbeResult, fatal bool, err error) {
	rawURL := targetURL.String()
	req, err := http.NewRequestWithContext(ctx, "PROPFIND", rawURL, strings.NewReader(propfindBodyXML))
	if err != nil {
		return webdavProbeResult{}, false, wrapRedactedErr(ErrUnsupportedURI, "build WebDAV PROPFIND request", err)
	}
	req.Header.Set("Depth", "0")
	req.Header.Set("Content-Type", "application/xml; charset=utf-8")
	applyCustomHTTPHeaders(req, opts)
	applyHTTPBasicAuth(req, username, passBox)

	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return webdavProbeResult{}, true, ctx.Err()
		}
		return webdavProbeResult{}, false, wrapRedactedErr(ErrProtocol, "WebDAV PROPFIND "+redact.URL(rawURL), err)
	}
	finalURL := targetURL
	if resp.Request != nil && resp.Request.URL != nil {
		if !isSameWebDAVOrigin(targetURL, resp.Request.URL) {
			drainAndCloseBody(resp.Body)
			return webdavProbeResult{}, true, wrapRedactedErr(ErrProtocol, "WebDAV PROPFIND redirected outside origin", nil)
		}
		finalURL = resp.Request.URL
	}
	if resp.StatusCode != http.StatusMultiStatus && resp.StatusCode != http.StatusOK {
		drainAndCloseBody(resp.Body)
		statusErr := classifyHTTPStatusError("WebDAV PROPFIND", rawURL, resp.StatusCode)
		isFatal := resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden
		return webdavProbeResult{}, isFatal, statusErr
	}

	limit := min(e.cfg.MaxListingBytes, maxPropfindBodyBytes)
	body, err := readLimitedHTTPListingBody(ctx, resp.Body, limit, "WebDAV PROPFIND")
	if err != nil {
		return webdavProbeResult{}, true, err
	}
	responses, err := parsePropfindResponses(body)
	if err != nil {
		return webdavProbeResult{}, false, err
	}
	entry, err := selectDepth0Response(finalURL, responses)
	if err != nil {
		return webdavProbeResult{}, false, err
	}
	if entry.isCollection {
		return webdavProbeResult{
			isCollection:  true,
			collectionURL: ensureTrailingSlashURL(finalURL),
		}, false, nil
	}
	totalLen := task.UnknownLength
	if entry.hasContentLength {
		totalLen = entry.contentLength
	}
	return webdavProbeResult{
		meta: remoteResource{
			SuggestedName: extractURLBaseName(rawURL),
			TotalLength:   totalLen,
			ETag:          entry.etag,
			LastModified:  entry.lastModified,
			AcceptRanges:  totalLen > 0,
		},
	}, false, nil
}

func (e *WebDAVEngine) downloadWebDAV(
	ctx context.Context,
	s *Session,
	client *http.Client,
	tgt *webdavTarget,
	passBox secret.Box,
	opts option.EffectiveTaskOptions,
	meta remoteResource,
	resumeOffset int64,
) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, tgt.httpURL, nil)
	if err != nil {
		return wrapRedactedErr(ErrUnsupportedURI, "build WebDAV GET request", err)
	}
	applyCustomHTTPHeaders(req, opts)
	applyHTTPBasicAuth(req, tgt.username, passBox)
	if resumeOffset > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", resumeOffset))
		if meta.ETag != "" {
			req.Header.Set("If-Range", meta.ETag)
		} else if meta.LastModified != "" {
			req.Header.Set("If-Range", meta.LastModified)
		}
	}

	resp, err := client.Do(req)
	if err != nil {
		return wrapRedactedErr(ErrProtocol, "WebDAV GET "+redact.URL(tgt.httpURL), err)
	}
	defer drainAndCloseBody(resp.Body)

	startOffset, expectedTotal, err := resolveHTTPGetResponse(ctx, s, resp, meta, resumeOffset, "WebDAV GET", tgt.httpURL)
	if err != nil {
		return err
	}
	_, err = s.streamFromReader(ctx, resp.Body, startOffset, expectedTotal)
	return err
}

func applyHTTPBasicAuth(req *http.Request, username string, passBox secret.Box) {
	if strings.TrimSpace(req.Header.Get("Authorization")) != "" {
		return
	}
	if pw, ok := passBox.Reveal(); ok {
		req.SetBasicAuth(username, pw)
		return
	}
	if username != "" {
		req.SetBasicAuth(username, "")
	}
}
