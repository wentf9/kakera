package automation

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

const maxRelocateHTTPDrainBytes = 4096

// RelocatePassOptions carries pass-wide defaults and optional offline sample_response override.
type RelocatePassOptions struct {
	DefaultHTTPTimeout      time.Duration
	DefaultMaxResponseBytes int64
	SampleResponse          []byte
	HasSampleResponse       bool
}

type relocatePayloadCacheEntry struct {
	body []byte
	err  error
}

type relocateLocatorCacheKey struct {
	ruleID    string
	idx       int
	urlOrPath string
}

// RelocateLocatorPassCache caches pass-scoped HTTP and file_json reads across tasks within one pass.
type RelocateLocatorPassCache struct {
	opts      RelocatePassOptions
	httpPass  map[relocateLocatorCacheKey]relocatePayloadCacheEntry
	httpCount map[relocateLocatorCacheKey]int
	filePass  map[relocateLocatorCacheKey]relocatePayloadCacheEntry
}

// NewRelocateLocatorPassCache initializes an isolated per-pass locator cache.
func NewRelocateLocatorPassCache(opts RelocatePassOptions) *RelocateLocatorPassCache {
	if opts.DefaultHTTPTimeout <= 0 {
		opts.DefaultHTTPTimeout = DefaultRelocateHTTPTimeout
	}
	if opts.DefaultMaxResponseBytes <= 0 {
		opts.DefaultMaxResponseBytes = DefaultRelocateMaxResponseBytes
	}
	return &RelocateLocatorPassCache{
		opts:      opts,
		httpPass:  make(map[relocateLocatorCacheKey]relocatePayloadCacheEntry),
		httpCount: make(map[relocateLocatorCacheKey]int),
		filePass:  make(map[relocateLocatorCacheKey]relocatePayloadCacheEntry),
	}
}

// RelocateLocatorResult captures both verified matches and stage-by-stage diagnostic traces.
type RelocateLocatorResult struct {
	Extracted      []string
	Mapped         []string
	CandidateDirs  []string
	VerifiedDirs   []string
	VerifiedTraces []RelocateTestCandidateTrace
	FileSnapshots  map[string][]RelocateFileSnapshot
	EffectiveMode  RelocateVerifyMode
	Warnings       []string
	Err            error
}

// EvaluateHints performs O(1) verification on push-hint directories strictly confined under ruleAllowedRoots.
func EvaluateHints(
	ctx context.Context,
	rfs RelocateFS,
	t *task.Task,
	hints []string,
	verifyMode RelocateVerifyMode,
	sourcePrefixes []string,
	ruleAllowedRoots []string,
) RelocateLocatorResult {
	res := RelocateLocatorResult{
		Extracted:     append([]string(nil), hints...),
		FileSnapshots: make(map[string][]RelocateFileSnapshot),
	}
	if ctx == nil || rfs == nil || t == nil {
		res.Err = fmt.Errorf("%w: context, fs, and task are required", ErrInvalidArgument)
		return res
	}
	if err := ctx.Err(); err != nil {
		res.Err = err
		return res
	}
	flavor := rfs.LocalPathFlavor()
	seen := make(map[string]struct{}, len(hints))
	for _, raw := range hints {
		d, err := ParseRelocateLocalDir(raw, flavor)
		if err != nil {
			res.VerifiedTraces = append(res.VerifiedTraces, RelocateTestCandidateTrace{Dir: redact.Text(raw), Detail: "invalid_candidate_dir"})
			continue
		}
		clean := relocateLocalDirSlash(d)
		key := RelocateDirKey(clean)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		res.Mapped = append(res.Mapped, clean)
		res.CandidateDirs = append(res.CandidateDirs, clean)
	}
	verifyCandidateList(ctx, rfs, t, verifyMode, sourcePrefixes, ruleAllowedRoots, &res)
	return res
}

// EvaluateRelocateLocator runs a single compiled locator (path_rewrite, http_json, file_json, or local_scan).
func EvaluateRelocateLocator(
	ctx context.Context,
	rfs RelocateFS,
	httpProvider HTTPClientProvider,
	rule *CompiledRelocateRule,
	locatorIdx int,
	t *task.Task,
	cache *RelocateLocatorPassCache,
) RelocateLocatorResult {
	if rule == nil || locatorIdx < 0 || locatorIdx >= len(rule.Locators) {
		return RelocateLocatorResult{Err: fmt.Errorf("%w: invalid locator index", ErrInvalidArgument)}
	}
	if cache == nil {
		cache = NewRelocateLocatorPassCache(RelocatePassOptions{})
	}
	loc := &rule.Locators[locatorIdx]
	switch loc.Kind {
	case RelocateLocatorPathRewrite:
		return EvaluatePathRewriteLocator(ctx, rfs, loc, t, rule.VerifyMode, rule.Match.SourcePrefixes)
	case RelocateLocatorHTTPJSON:
		return EvaluateHTTPJSONLocator(ctx, rfs, httpProvider, loc, locatorIdx, t, rule.VerifyMode, rule.Match.SourcePrefixes, cache)
	case RelocateLocatorFileJSON:
		return EvaluateFileJSONLocator(ctx, rfs, loc, locatorIdx, t, rule.VerifyMode, rule.Match.SourcePrefixes, cache)
	case RelocateLocatorLocalScan:
		return EvaluateLocalScanLocator(ctx, rfs, loc, t, rule.VerifyMode, rule.Match.SourcePrefixes)
	case RelocateLocatorHints, RelocateLocatorKindInvalid:
		return RelocateLocatorResult{Err: fmt.Errorf("%w: unsupported locator kind %v", ErrInvalidArgument, loc.Kind)}
	default:
		return RelocateLocatorResult{Err: fmt.Errorf("%w: unsupported locator kind %v", ErrInvalidArgument, loc.Kind)}
	}
}

// EvaluatePathRewriteLocator generates deterministic rewrite/regex/template candidates and verifies them.
func EvaluatePathRewriteLocator(
	ctx context.Context,
	rfs RelocateFS,
	loc *CompiledRelocateLocator,
	t *task.Task,
	verifyMode RelocateVerifyMode,
	sourcePrefixes []string,
) RelocateLocatorResult {
	res := RelocateLocatorResult{FileSnapshots: make(map[string][]RelocateFileSnapshot)}
	if ctx == nil || rfs == nil || loc == nil || t == nil {
		res.Err = fmt.Errorf("%w: context, fs, locator, and task are required", ErrInvalidArgument)
		return res
	}
	flavor := rfs.LocalPathFlavor()
	vars := RelocateTaskVarsFromTask(t)
	var rawCands []string
	if t.TargetDir.IsValid() && t.TargetDir.Flavor() == flavor {
		taskDir := relocateLocalDirSlash(t.TargetDir)
		if loc.FromPrefix != "" && loc.ToPrefix != "" {
			if rewritten, ok := rewriteDirPrefix(taskDir, loc.FromPrefix, loc.ToPrefix, flavor); ok {
				rawCands = append(rawCands, rewritten)
			}
		}
		if loc.MatchRegex != nil && loc.MatchRegex.MatchString(taskDir) {
			rep := expandRelocateTemplateWith(loc.Replace, vars, escapeRegexpReplaceDollar)
			rawCands = append(rawCands, loc.MatchRegex.ReplaceAllString(taskDir, rep))
		}
	}
	for _, tmpl := range loc.Dirs {
		rawCands = append(rawCands, ExpandRelocateTemplate(tmpl, vars))
	}
	res.Extracted = rawCands
	seen := make(map[string]struct{}, len(rawCands))
	for _, raw := range rawCands {
		d, err := ParseRelocateLocalDir(raw, flavor)
		if err != nil {
			res.VerifiedTraces = append(res.VerifiedTraces, RelocateTestCandidateTrace{Dir: redact.Text(raw), Detail: "invalid_candidate_dir"})
			continue
		}
		clean := relocateLocalDirSlash(d)
		if !WithinRelocatePrefixes(clean, loc.AllowedRoots) {
			res.VerifiedTraces = append(res.VerifiedTraces, RelocateTestCandidateTrace{Dir: clean, Detail: "outside_allowed_roots"})
			continue
		}
		key := RelocateDirKey(clean)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		res.Mapped = append(res.Mapped, clean)
		res.CandidateDirs = append(res.CandidateDirs, clean)
	}
	verifyCandidateList(ctx, rfs, t, verifyMode, sourcePrefixes, loc.AllowedRoots, &res)
	return res
}

// EvaluateHTTPJSONLocator fetches (or uses cached/sample) JSON over HTTP, extracts candidates, and verifies them.
func EvaluateHTTPJSONLocator(
	ctx context.Context,
	rfs RelocateFS,
	httpProvider HTTPClientProvider,
	loc *CompiledRelocateLocator,
	locatorIdx int,
	t *task.Task,
	verifyMode RelocateVerifyMode,
	sourcePrefixes []string,
	cache *RelocateLocatorPassCache,
) RelocateLocatorResult {
	res := RelocateLocatorResult{FileSnapshots: make(map[string][]RelocateFileSnapshot)}
	if ctx == nil || rfs == nil || loc == nil || t == nil || loc.ExtractSpec == nil {
		res.Err = fmt.Errorf("%w: context, fs, locator, extract_spec, and task are required", ErrInvalidArgument)
		return res
	}
	if cache == nil {
		cache = NewRelocateLocatorPassCache(RelocatePassOptions{})
	}
	maxBytes := loc.MaxResponseBytes
	if maxBytes <= 0 {
		maxBytes = cache.opts.DefaultMaxResponseBytes
	}
	vars := RelocateTaskVarsFromTask(t)
	body, err := resolveHTTPJSONBody(ctx, httpProvider, loc, locatorIdx, vars, maxBytes, cache)
	if err != nil {
		res.Err = err
		return res
	}
	return finishExtractLocator(ctx, rfs, loc, t, vars, body, RelocateFileFormatJSON, 0, verifyMode, sourcePrefixes, res)
}

func resolveHTTPJSONBody(
	ctx context.Context,
	httpProvider HTTPClientProvider,
	loc *CompiledRelocateLocator,
	locatorIdx int,
	vars RelocateTaskVars,
	maxBytes int64,
	cache *RelocateLocatorPassCache,
) ([]byte, error) {
	if cache.opts.HasSampleResponse {
		if int64(len(cache.opts.SampleResponse)) > maxBytes {
			return nil, fmt.Errorf("%w: sample_response exceeds %d bytes", ErrFileTooLarge, maxBytes)
		}
		return cache.opts.SampleResponse, nil
	}
	key := relocateLocatorCacheKey{ruleID: loc.ruleID, idx: locatorIdx, urlOrPath: loc.URL}
	if loc.Scope == RelocateHTTPScopePass {
		if entry, ok := cache.httpPass[key]; ok {
			return entry.body, entry.err
		}
		body, err := fetchRelocateHTTPJSON(ctx, httpProvider, loc, RelocateTaskVars{}, maxBytes, cache.opts.DefaultHTTPTimeout)
		if err == nil || ctx.Err() == nil {
			cache.httpPass[key] = relocatePayloadCacheEntry{body: body, err: err}
		}
		return body, err
	}
	if cache.httpCount[key] >= loc.MaxRequestsPerPass {
		return nil, fmt.Errorf("%w: task-scoped http_json reached max_requests_per_pass (%d)", ErrConflict, loc.MaxRequestsPerPass)
	}
	cache.httpCount[key]++
	return fetchRelocateHTTPJSON(ctx, httpProvider, loc, vars, maxBytes, cache.opts.DefaultHTTPTimeout)
}

func fetchRelocateHTTPJSON(
	ctx context.Context,
	httpProvider HTTPClientProvider,
	loc *CompiledRelocateLocator,
	vars RelocateTaskVars,
	maxBytes int64,
	defaultTimeout time.Duration,
) (body []byte, retErr error) {
	if httpProvider == nil {
		return nil, ErrControllerClosed
	}
	timeout := defaultTimeout
	if d, ok := loc.Timeout.Get(); ok {
		timeout = d.Std()
	}
	baseClient := httpProvider.SubscriptionHTTPClient(timeout)
	if baseClient == nil {
		return nil, ErrControllerClosed
	}
	client := wrapRelocateHTTPClient(baseClient, loc.AllowRedirects, loc.HeaderEnv)
	req, reqCancel, err := buildRelocateHTTPRequest(ctx, loc, vars, timeout)
	if err != nil {
		return nil, err
	}
	defer reqCancel()

	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("http_json request %s: %s", redact.URL(loc.URL), loc.scrubSecrets(err.Error()))
	}
	defer func() {
		_, drainErr := io.Copy(io.Discard, io.LimitReader(resp.Body, maxRelocateHTTPDrainBytes))
		closeErr := resp.Body.Close()
		if retErr == nil && closeErr != nil {
			retErr = fmt.Errorf("http_json close %s: %s", redact.URL(loc.URL), loc.scrubSecrets(closeErr.Error()))
		} else if retErr == nil && drainErr != nil && !errors.Is(drainErr, io.EOF) {
			retErr = fmt.Errorf("http_json drain %s: %s", redact.URL(loc.URL), loc.scrubSecrets(drainErr.Error()))
		}
	}()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("http_json %s: HTTP %d", redact.URL(loc.URL), resp.StatusCode)
	}
	if resp.ContentLength > maxBytes {
		return nil, fmt.Errorf("%w: http_json %s exceeds %d bytes", ErrFileTooLarge, redact.URL(loc.URL), maxBytes)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("http_json read %s: %s", redact.URL(loc.URL), loc.scrubSecrets(err.Error()))
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%w: http_json %s exceeds %d bytes", ErrFileTooLarge, redact.URL(loc.URL), maxBytes)
	}
	return data, nil
}

func buildRelocateHTTPRequest(
	ctx context.Context,
	loc *CompiledRelocateLocator,
	vars RelocateTaskVars,
	timeout time.Duration,
) (*http.Request, context.CancelFunc, error) {
	secretQuery, err := loc.ResolveSecretQuery()
	if err != nil {
		return nil, nil, err
	}
	reqURL, err := AppendRelocateQueryParams(loc.URL, loc.Query, secretQuery, vars)
	if err != nil {
		return nil, nil, fmt.Errorf("http_json url %s: %s", redact.URL(loc.URL), loc.scrubSecrets(err.Error()))
	}
	var bodyReader io.Reader
	hasJSONBody := false
	if loc.Method == http.MethodPost && loc.BodyJSON != nil {
		rawBody, berr := MarshalRelocateJSONBody(loc.BodyJSON, vars)
		if berr != nil {
			return nil, nil, fmt.Errorf("http_json body_json: %w", berr)
		}
		bodyReader = bytes.NewReader(rawBody)
		hasJSONBody = true
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	req, err := http.NewRequestWithContext(reqCtx, loc.Method, reqURL, bodyReader)
	if err != nil {
		cancel()
		return nil, nil, fmt.Errorf("%w: build %s request for %s", ErrInvalidArgument, loc.Method, redact.URL(loc.URL))
	}
	if hasJSONBody {
		req.Header.Set("Content-Type", "application/json")
	}
	if err := loc.ApplyHTTPHeaders(req); err != nil {
		cancel()
		return nil, nil, err
	}
	return req, cancel, nil
}

func wrapRelocateHTTPClient(base *http.Client, allowRedirects bool, secretHeaderEnv map[string]string) *http.Client {
	cloned := *base
	if !allowRedirects {
		cloned.CheckRedirect = func(*http.Request, []*http.Request) error {
			return fmt.Errorf("%w: redirects are disabled", ErrInvalidArgument)
		}
		return &cloned
	}
	origCheck := base.CheckRedirect
	cloned.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) > MaxRelocateRedirects {
			return fmt.Errorf("too many redirects (limit %d)", MaxRelocateRedirects)
		}
		if req == nil || req.URL == nil || (!strings.EqualFold(req.URL.Scheme, "http") && !strings.EqualFold(req.URL.Scheme, "https")) {
			return fmt.Errorf("unsupported redirect URL")
		}
		if origCheck != nil {
			if err := origCheck(req, via); err != nil {
				return err
			}
		}
		if rssRedirectChangesOriginOrDowngrades(req.URL, via) {
			stripSensitiveRedirectHeaders(req.Header)
			for hdr := range secretHeaderEnv {
				req.Header.Del(hdr)
			}
		}
		return nil
	}
	return &cloned
}

// EvaluateFileJSONLocator reads a local JSON/NDJSON file safely via WithRoot (cached per pass), extracts candidates, and verifies them.
func EvaluateFileJSONLocator(
	ctx context.Context,
	rfs RelocateFS,
	loc *CompiledRelocateLocator,
	locatorIdx int,
	t *task.Task,
	verifyMode RelocateVerifyMode,
	sourcePrefixes []string,
	cache *RelocateLocatorPassCache,
) RelocateLocatorResult {
	res := RelocateLocatorResult{FileSnapshots: make(map[string][]RelocateFileSnapshot)}
	if ctx == nil || rfs == nil || loc == nil || t == nil || loc.ExtractSpec == nil {
		res.Err = fmt.Errorf("%w: context, fs, locator, extract_spec, and task are required", ErrInvalidArgument)
		return res
	}
	if cache == nil {
		cache = NewRelocateLocatorPassCache(RelocatePassOptions{})
	}
	maxBytes := loc.MaxBytes
	if maxBytes <= 0 {
		maxBytes = cache.opts.DefaultMaxResponseBytes
	}
	body, err := resolveFileJSONBody(ctx, rfs, loc, locatorIdx, maxBytes, cache)
	if err != nil {
		res.Err = err
		return res
	}
	vars := RelocateTaskVarsFromTask(t)
	return finishExtractLocator(ctx, rfs, loc, t, vars, body, loc.FileFormat, loc.MaxLines, verifyMode, sourcePrefixes, res)
}

func resolveFileJSONBody(
	ctx context.Context,
	rfs RelocateFS,
	loc *CompiledRelocateLocator,
	locatorIdx int,
	maxBytes int64,
	cache *RelocateLocatorPassCache,
) ([]byte, error) {
	if cache.opts.HasSampleResponse {
		if int64(len(cache.opts.SampleResponse)) > maxBytes {
			return nil, fmt.Errorf("%w: sample_response exceeds %d bytes", ErrFileTooLarge, maxBytes)
		}
		return cache.opts.SampleResponse, nil
	}
	key := relocateLocatorCacheKey{ruleID: loc.ruleID, idx: locatorIdx, urlOrPath: loc.FilePath}
	if entry, ok := cache.filePass[key]; ok {
		return entry.body, entry.err
	}
	body, err := readRelocateFileBounded(ctx, rfs, loc.FilePath, maxBytes)
	if err == nil || ctx.Err() == nil {
		cache.filePass[key] = relocatePayloadCacheEntry{body: body, err: err}
	}
	return body, err
}

func readRelocateFileBounded(ctx context.Context, rfs RelocateFS, filePath string, maxBytes int64) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	flavor := rfs.LocalPathFlavor()
	parentDir, baseDest, err := splitRelocateFileParentAndBase(filePath, flavor)
	if err != nil {
		return nil, err
	}
	var out []byte
	err = rfs.WithRoot(parentDir, func(root ports.RootHandle) (cbErr error) {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		fi, lerr := root.Lstat(baseDest)
		if lerr != nil {
			return lerr
		}
		if fi.IsSymlink {
			return fmt.Errorf("%w: file_json target must not be a symlink", ports.ErrPathEscape)
		}
		if fi.IsDir || !fi.Mode.IsRegular() {
			return fmt.Errorf("%w: file_json target must be a regular file", ErrUnsupportedFile)
		}
		if fi.Size > maxBytes {
			return fmt.Errorf("%w: file_json exceeds %d bytes", ErrFileTooLarge, maxBytes)
		}
		rc, oerr := root.OpenRead(baseDest)
		if oerr != nil {
			return oerr
		}
		defer func() {
			if cerr := rc.Close(); cerr != nil && cbErr == nil {
				cbErr = cerr
			}
		}()
		data, rerr := io.ReadAll(io.LimitReader(rc, maxBytes+1))
		if rerr != nil {
			return rerr
		}
		if int64(len(data)) > maxBytes {
			return fmt.Errorf("%w: file_json exceeds %d bytes", ErrFileTooLarge, maxBytes)
		}
		out = data
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func splitRelocateFileParentAndBase(filePath string, flavor pathalg.LocalPathFlavor) (pathalg.LocalDir, pathalg.LocalRootedDest, error) {
	var zeroDir pathalg.LocalDir
	var zeroDest pathalg.LocalRootedDest
	clean, err := ParseRelocateLocalFile(filePath, flavor)
	if err != nil {
		return zeroDir, zeroDest, err
	}
	slash := strings.LastIndexByte(clean, '/')
	if slash < 0 || slash == len(clean)-1 {
		return zeroDir, zeroDest, fmt.Errorf("%w: invalid file path", ErrInvalidArgument)
	}
	parentRaw := clean[:slash]
	if flavor == pathalg.LocalPathFlavorPOSIX && parentRaw == "" {
		parentRaw = "/"
	} else if flavor == pathalg.LocalPathFlavorWindows && len(parentRaw) == 2 {
		parentRaw += "/"
	}
	baseRaw := clean[slash+1:]
	parentDir, err := ParseRelocateLocalDir(parentRaw, flavor)
	if err != nil {
		return zeroDir, zeroDest, err
	}
	baseDest, err := pathalg.ParseLocalRootedDestFor(baseRaw, flavor)
	if err != nil {
		return zeroDir, zeroDest, fmt.Errorf("%w: %w", ErrInvalidArgument, err)
	}
	return parentDir, baseDest, nil
}

func finishExtractLocator(
	ctx context.Context,
	rfs RelocateFS,
	loc *CompiledRelocateLocator,
	t *task.Task,
	vars RelocateTaskVars,
	body []byte,
	format RelocateFileFormat,
	maxLines int,
	verifyMode RelocateVerifyMode,
	sourcePrefixes []string,
	res RelocateLocatorResult,
) RelocateLocatorResult {
	extracted, warnings, err := loc.ExtractSpec.ExtractBytes(body, format, maxLines, vars)
	res.Warnings = append(res.Warnings, warnings...)
	if err != nil {
		res.Err = err
		return res
	}
	res.Extracted = extracted
	flavor := rfs.LocalPathFlavor()
	selected, err := relocateSelectedFiles(t, flavor)
	if err != nil {
		res.Err = err
		return res
	}
	selPaths := selectedFileRelPaths(selected)
	candSeen := make(map[string]struct{})
	droppedCount := 0
	for _, raw := range extracted {
		mappedDir, confineRoots, dropReason := mapExtractedPath(raw, loc, flavor)
		if dropReason != "" {
			if droppedCount < maxRelocateRejectedTraces {
				res.VerifiedTraces = append(res.VerifiedTraces, RelocateTestCandidateTrace{
					Dir:    redact.Text(raw),
					Detail: dropReason,
				})
			}
			droppedCount++
			continue
		}
		res.Mapped = append(res.Mapped, mappedDir)
		cands := []string{mappedDir}
		if loc.StripFileSuffixes {
			cands = StripFileSuffixCandidates(mappedDir, selPaths, confineRoots)
		}
		for _, c := range cands {
			key := RelocateDirKey(c)
			if key == "" {
				continue
			}
			if _, dup := candSeen[key]; dup {
				continue
			}
			candSeen[key] = struct{}{}
			res.CandidateDirs = append(res.CandidateDirs, c)
		}
	}
	if droppedCount > maxRelocateRejectedTraces {
		res.VerifiedTraces = append(res.VerifiedTraces, RelocateTestCandidateTrace{
			Detail: fmt.Sprintf("... (%d more dropped paths omitted)", droppedCount-maxRelocateRejectedTraces),
		})
	}
	verifyCandidateList(ctx, rfs, t, verifyMode, sourcePrefixes, loc.AllowedRoots, &res)
	return res
}

func mapExtractedPath(raw string, loc *CompiledRelocateLocator, flavor pathalg.LocalPathFlavor) (string, []string, string) {
	if len(loc.PathMaps) > 0 {
		mapped, root, ok := MapRelocateVirtualPath(raw, loc.PathMaps, flavor)
		if !ok {
			return "", nil, "unmapped_path"
		}
		return mapped, []string{root}, ""
	}
	clean, cFlavor := CleanRelocateLocalDir(raw)
	if clean == "" || cFlavor != flavor {
		return "", nil, "invalid_candidate_dir"
	}
	if !WithinRelocatePrefixes(clean, loc.AllowedRoots) {
		return "", nil, "outside_allowed_roots"
	}
	return clean, loc.AllowedRoots, ""
}

func verifyCandidateList(
	ctx context.Context,
	rfs RelocateFS,
	t *task.Task,
	verifyMode RelocateVerifyMode,
	sourcePrefixes []string,
	allowedRoots []string,
	res *RelocateLocatorResult,
) {
	rejectedCount := 0
	for _, cand := range res.CandidateDirs {
		if len(res.VerifiedDirs) > 1 {
			break
		}
		vr := VerifyRelocateCandidate(ctx, rfs, t, cand, verifyMode, sourcePrefixes, allowedRoots)
		if vr.FatalErr != nil {
			res.Err = vr.FatalErr
			return
		}
		detail := vr.FailureReason
		if vr.FailedFile != "" {
			detail += ":" + vr.FailedFile
		}
		if vr.Matched {
			res.VerifiedTraces = append(res.VerifiedTraces, RelocateTestCandidateTrace{
				Dir:      cand,
				Verified: true,
				Detail:   detail,
			})
			res.VerifiedDirs = append(res.VerifiedDirs, cand)
			res.FileSnapshots[RelocateDirKey(cand)] = vr.FileSnapshots
			res.EffectiveMode = vr.EffectiveVerifyMode
			continue
		}
		if rejectedCount < maxRelocateRejectedTraces {
			res.VerifiedTraces = append(res.VerifiedTraces, RelocateTestCandidateTrace{
				Dir:      cand,
				Verified: false,
				Detail:   detail,
			})
		}
		rejectedCount++
	}
	if rejectedCount > maxRelocateRejectedTraces {
		res.VerifiedTraces = append(res.VerifiedTraces, RelocateTestCandidateTrace{
			Detail: fmt.Sprintf("... (%d more rejected candidates omitted)", rejectedCount-maxRelocateRejectedTraces),
		})
	}
}

func rewriteDirPrefix(taskDir, fromPrefix, toPrefix string, flavor pathalg.LocalPathFlavor) (string, bool) {
	if !WithinRelocatePrefixes(taskDir, []string{fromPrefix}) {
		return "", false
	}
	if SameRelocateLocalDir(taskDir, fromPrefix) {
		return toPrefix, true
	}
	if flavor == pathalg.LocalPathFlavorPOSIX {
		tail, ok := strings.CutPrefix(taskDir, strings.TrimSuffix(fromPrefix, "/")+"/")
		if !ok {
			return "", false
		}
		return joinRelocateBaseSubpath(toPrefix, "/"+tail), true
	}
	// Windows case-insensitive segment-based prefix cut preserving original tail casing and UTF-8 boundaries.
	if len(taskDir) < 3 || len(fromPrefix) < 3 {
		return "", false
	}
	taskRest := taskDir[3:]
	fromRest := fromPrefix[3:]
	if fromRest == "" {
		return joinRelocateBaseSubpath(toPrefix, "/"+taskRest), true
	}
	taskSegs := strings.Split(taskRest, "/")
	fromSegs := strings.Split(fromRest, "/")
	if len(taskSegs) <= len(fromSegs) {
		return "", false
	}
	return joinRelocateBaseSubpath(toPrefix, "/"+strings.Join(taskSegs[len(fromSegs):], "/")), true
}

func escapeRegexpReplaceDollar(s string) string {
	return strings.ReplaceAll(s, "$", "$$")
}

func (l *CompiledRelocateLocator) scrubSecrets(s string) string {
	out := redact.Text(s)
	if l == nil || out == "" {
		return out
	}
	scrubBox := func(val string) {
		out = strings.ReplaceAll(out, val, redact.Placeholder)
		if esc := url.QueryEscape(val); esc != val {
			out = strings.ReplaceAll(out, esc, redact.Placeholder)
		}
		if esc := url.PathEscape(val); esc != val {
			out = strings.ReplaceAll(out, esc, redact.Placeholder)
		}
	}
	for _, box := range l.sensitiveHeaders {
		if val, ok := box.Reveal(); ok && val != "" {
			scrubBox(val)
		}
	}
	for _, box := range l.envSecrets {
		if val, ok := box.Reveal(); ok && val != "" {
			scrubBox(val)
		}
	}
	return out
}
