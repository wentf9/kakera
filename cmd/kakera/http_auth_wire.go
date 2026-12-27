package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/url"
	"slices"
	"strings"

	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/entry/api"
	"github.com/wentf9/kakera/internal/host/config"
	"github.com/wentf9/kakera/internal/host/engine/dash"
	"github.com/wentf9/kakera/internal/host/engine/hls"
	"github.com/wentf9/kakera/internal/host/httpauth"
)

const (
	httpCookiesDigestKey = "http_cookies_file"
	httpNetrcDigestKey   = "http_netrc_file"
)

type httpAuthBundle struct {
	cookieStore       *httpauth.CookieStore
	netrcStore        *httpauth.NetrcStore
	digests           map[string][32]byte
	netrcResolvedPath string
}

// initHTTPAuthStores 根据初始配置装载文件层 Cookie 与 .netrc 凭证，并记录文件内容摘要。
func initHTTPAuthStores(
	sfs *osfs.ScopedFS,
	env ports.EnvPort,
	netCfg config.NetworkConfig,
	clk ports.Clock,
	logger *slog.Logger,
) (httpAuthBundle, error) {
	cookieStore := httpauth.NewCookieStore(clk)
	netrcStore := httpauth.NewNetrcStore()
	digests := make(map[string][32]byte, 2)

	cookies, cookieDigest, hasCookieFile, err := loadCookiesFile(sfs, netCfg.CookiesFile)
	if err != nil {
		return httpAuthBundle{}, fmt.Errorf("init http cookies: %w", err)
	}
	if hasCookieFile {
		if err := cookieStore.ReplaceFileCookies(cookies); err != nil {
			return httpAuthBundle{}, fmt.Errorf("init http cookies: %w", err)
		}
		digests[httpCookiesDigestKey] = cookieDigest
	}

	entries, resolvedNetrcPath, netrcDigest, hasNetrcFile, err := loadNetrcConfig(sfs, env, netCfg, logger)
	if err != nil {
		return httpAuthBundle{}, fmt.Errorf("init netrc store: %w", err)
	}
	if hasNetrcFile {
		if err := netrcStore.Replace(entries); err != nil {
			return httpAuthBundle{}, fmt.Errorf("init netrc store: %w", err)
		}
		digests[httpNetrcDigestKey] = netrcDigest
	}

	if len(digests) == 0 {
		digests = nil
	}
	return httpAuthBundle{
		cookieStore:       cookieStore,
		netrcStore:        netrcStore,
		digests:           digests,
		netrcResolvedPath: resolvedNetrcPath,
	}, nil
}

// loadCookiesFile 经 ScopedFS 受限读取并解析 network.cookies_file（最大 4 MiB）。
func loadCookiesFile(
	sfs *osfs.ScopedFS,
	rawPath string,
) (cookies []httpauth.Cookie, digest [32]byte, hasFile bool, err error) {
	path := strings.TrimSpace(rawPath)
	if path == "" {
		return nil, [32]byte{}, false, nil
	}
	data, _, exists, readErr := readScopedAuthFile(sfs, path, httpCookiesDigestKey, httpauth.MaxCookieFileBytes)
	if readErr != nil {
		return nil, [32]byte{}, false, fmt.Errorf("%w: %w", config.ErrInvalidConfig, readErr)
	}
	if !exists {
		return nil, [32]byte{}, false, fmt.Errorf("%w: cookies file %q does not exist", config.ErrInvalidConfig, redact.Text(path))
	}
	parsed, parseErr := httpauth.ParseCookies(data)
	if parseErr != nil {
		return nil, [32]byte{}, false, fmt.Errorf("%w: parse cookies file %q: %w", config.ErrInvalidConfig, redact.Text(path), parseErr)
	}
	return parsed, sha256.Sum256(data), true, nil
}

// loadNetrcConfig 根据 network.netrc_enabled 与 network.netrc_path 装载 .netrc 凭证。
// 显式指定路径但不存在时 fail-closed 报错；未指定路径时依次探测默认候选路径，均不存在时静默返回空表。
func loadNetrcConfig(
	sfs *osfs.ScopedFS,
	env ports.EnvPort,
	netCfg config.NetworkConfig,
	logger *slog.Logger,
) (entries []httpauth.NetrcEntry, resolvedPath string, digest [32]byte, hasFile bool, err error) {
	if !netCfg.NetrcEnabled {
		return nil, "", [32]byte{}, false, nil
	}
	explicitPath := strings.TrimSpace(netCfg.NetrcPath)
	if explicitPath != "" {
		data, fi, exists, readErr := readScopedAuthFile(sfs, explicitPath, httpNetrcDigestKey, httpauth.MaxNetrcFileBytes)
		if readErr != nil {
			return nil, "", [32]byte{}, false, fmt.Errorf("%w: %w", config.ErrInvalidConfig, readErr)
		}
		if !exists {
			return nil, "", [32]byte{}, false, fmt.Errorf("%w: netrc file %q does not exist", config.ErrInvalidConfig, redact.Text(explicitPath))
		}
		warnPermissiveNetrc(sfs, logger, explicitPath, fi)
		parsed, parseErr := httpauth.ParseNetrc(data)
		if parseErr != nil {
			return nil, "", [32]byte{}, false, fmt.Errorf("%w: parse netrc file %q: %w", config.ErrInvalidConfig, redact.Text(explicitPath), parseErr)
		}
		return parsed, explicitPath, sha256.Sum256(data), true, nil
	}

	for _, candidate := range config.DefaultNetrcCandidatePaths(env) {
		data, fi, exists, readErr := readScopedAuthFile(sfs, candidate, httpNetrcDigestKey, httpauth.MaxNetrcFileBytes)
		if readErr != nil {
			return nil, "", [32]byte{}, false, fmt.Errorf("%w: %w", config.ErrInvalidConfig, readErr)
		}
		if !exists {
			continue
		}
		warnPermissiveNetrc(sfs, logger, candidate, fi)
		parsed, parseErr := httpauth.ParseNetrc(data)
		if parseErr != nil {
			return nil, "", [32]byte{}, false, fmt.Errorf("%w: parse netrc file %q: %w", config.ErrInvalidConfig, redact.Text(candidate), parseErr)
		}
		return parsed, candidate, sha256.Sum256(data), true, nil
	}
	return nil, "", [32]byte{}, false, nil
}

func warnPermissiveNetrc(sfs *osfs.ScopedFS, logger *slog.Logger, path string, fi ports.FileInfo) {
	if sfs == nil || logger == nil || fi.IsSymlink {
		return
	}
	if sfs.LocalPathFlavor() != pathalg.LocalPathFlavorPOSIX {
		return
	}
	if fi.Mode.Perm()&0o077 != 0 {
		logger.Warn("netrc file has overly permissive permissions; recommend chmod 600",
			slog.String("path", redact.Text(path)),
			slog.String("mode", fmt.Sprintf("%04o", fi.Mode.Perm())),
		)
	}
}

// readScopedAuthFile 通过 ScopedFS 受限读取认证文件并返回元数据；目标文件或父目录不存在时返回 exists=false, err=nil。
func readScopedAuthFile(
	sfs *osfs.ScopedFS,
	rawPath, label string,
	maxBytes int64,
) ([]byte, ports.FileInfo, bool, error) {
	if sfs == nil || !sfs.IsValid() {
		return nil, ports.FileInfo{}, false, fmt.Errorf("scoped filesystem is not initialized")
	}
	dir, dest, err := osfs.SplitLocalFile(rawPath)
	if err != nil {
		return nil, ports.FileInfo{}, false, fmt.Errorf("resolve %s path: %w", label, err)
	}
	var (
		data   []byte
		fi     ports.FileInfo
		exists bool
	)
	err = sfs.WithRoot(dir, func(root ports.RootHandle) error {
		var readErr error
		data, fi, exists, readErr = readScopedAuthFileInRoot(root, dest, rawPath, label, maxBytes)
		return readErr
	})
	if err != nil {
		if isAuthFileNotFound(err) {
			return nil, ports.FileInfo{}, false, nil
		}
		return nil, ports.FileInfo{}, false, fmt.Errorf("read %s: %w", label, err)
	}
	return data, fi, exists, nil
}

func readScopedAuthFileInRoot(
	root ports.RootHandle,
	dest pathalg.LocalRootedDest,
	rawPath, label string,
	maxBytes int64,
) ([]byte, ports.FileInfo, bool, error) {
	info, statErr := root.Lstat(dest)
	if statErr != nil {
		if isAuthFileNotFound(statErr) {
			return nil, ports.FileInfo{}, false, nil
		}
		return nil, ports.FileInfo{}, false, statErr
	}
	if info.IsDir {
		return nil, ports.FileInfo{}, false, fmt.Errorf("%s %q is a directory", label, redact.Text(rawPath))
	}
	rc, openErr := root.OpenRead(dest)
	if openErr != nil {
		if isAuthFileNotFound(openErr) {
			return nil, ports.FileInfo{}, false, nil
		}
		return nil, ports.FileInfo{}, false, openErr
	}
	buf, readErr := io.ReadAll(io.LimitReader(rc, maxBytes+1))
	closeErr := rc.Close()
	if readErr != nil {
		return nil, ports.FileInfo{}, false, readErr
	}
	if closeErr != nil {
		return nil, ports.FileInfo{}, false, closeErr
	}
	if int64(len(buf)) > maxBytes {
		return nil, ports.FileInfo{}, false, fmt.Errorf("%s exceeds maximum allowed size of %d bytes", label, maxBytes)
	}
	return buf, info, true, nil
}

func isAuthFileNotFound(err error) bool {
	return errors.Is(err, ports.ErrNotFound) || errors.Is(err, fs.ErrNotExist)
}

// httpCookieStoreAdapter 将内部双层 httpauth.CookieStore 适配为 API v2 的 HTTPCookieStore 接口。
//
//kakera:opaque
//kakera:failclosed
type httpCookieStoreAdapter struct {
	valid bool
	store *httpauth.CookieStore
}

var _ api.HTTPCookieStore = (*httpCookieStoreAdapter)(nil)

func newHTTPCookieStoreAdapter(store *httpauth.CookieStore) api.HTTPCookieStore {
	if store == nil || !store.IsValid() {
		return nil
	}
	return &httpCookieStoreAdapter{
		valid: true,
		store: store,
	}
}

func (a *httpCookieStoreAdapter) IsValid() bool {
	return a != nil && a.valid && a.store != nil && a.store.IsValid()
}

func (a *httpCookieStoreAdapter) Summary(ctx context.Context) (api.CookieStoreSummaryDTO, error) {
	if !a.IsValid() {
		return api.CookieStoreSummaryDTO{}, api.ErrHandlerClosed
	}
	if ctx != nil && ctx.Err() != nil {
		return api.CookieStoreSummaryDTO{}, ctx.Err()
	}
	return mapCookieStoreSummaryDTO(a.store.Summary()), nil
}

func (a *httpCookieStoreAdapter) ImportRuntimeCookies(
	ctx context.Context,
	content string,
	mode string,
) (int, api.CookieStoreSummaryDTO, error) {
	if !a.IsValid() {
		return 0, api.CookieStoreSummaryDTO{}, api.ErrHandlerClosed
	}
	if ctx != nil && ctx.Err() != nil {
		return 0, api.CookieStoreSummaryDTO{}, ctx.Err()
	}
	parsedMode, err := httpauth.ParseImportMode(mode)
	if err != nil {
		return 0, api.CookieStoreSummaryDTO{}, mapHTTPCookieStoreError(err)
	}
	cookies, err := httpauth.ParseCookies([]byte(content))
	if err != nil {
		return 0, api.CookieStoreSummaryDTO{}, mapHTTPCookieStoreError(err)
	}
	imported, err := a.store.ImportRuntimeCookies(cookies, parsedMode)
	if err != nil {
		return 0, api.CookieStoreSummaryDTO{}, mapHTTPCookieStoreError(err)
	}
	return imported, mapCookieStoreSummaryDTO(a.store.Summary()), nil
}

func (a *httpCookieStoreAdapter) ClearRuntimeCookies(
	ctx context.Context,
	domain string,
) (int, api.CookieStoreSummaryDTO, error) {
	if !a.IsValid() {
		return 0, api.CookieStoreSummaryDTO{}, api.ErrHandlerClosed
	}
	if ctx != nil && ctx.Err() != nil {
		return 0, api.CookieStoreSummaryDTO{}, ctx.Err()
	}
	cleared := a.store.ClearRuntimeCookies(domain)
	return cleared, mapCookieStoreSummaryDTO(a.store.Summary()), nil
}

func mapHTTPCookieStoreError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, httpauth.ErrInvalidStore):
		return fmt.Errorf("%w: %w", api.ErrHandlerClosed, err)
	case errors.Is(err, httpauth.ErrInvalidCookieData),
		errors.Is(err, httpauth.ErrCookieDataTooLarge),
		errors.Is(err, httpauth.ErrTooManyCookies),
		errors.Is(err, httpauth.ErrInvalidImportMode):
		return fmt.Errorf("%w: %w", api.ErrBadRequest, err)
	default:
		return errors.New(redact.Error(err))
	}
}

func mapCookieStoreSummaryDTO(sum httpauth.CookieStoreSummary) api.CookieStoreSummaryDTO {
	domains := make([]api.CookieDomainSummaryDTO, len(sum.Domains))
	for i, d := range sum.Domains {
		domains[i] = api.CookieDomainSummaryDTO{
			Domain:        d.Domain,
			Count:         d.Count,
			SecureCount:   d.SecureCount,
			HTTPOnlyCount: d.HTTPOnlyCount,
			SessionCount:  d.SessionCount,
			ExpiredCount:  d.ExpiredCount,
			Sources:       nonNilConfigStrings(d.Sources),
			Names:         nonNilConfigStrings(d.Names),
		}
	}
	return api.CookieStoreSummaryDTO{
		FileCount:    sum.FileCount,
		RuntimeCount: sum.RuntimeCount,
		TotalCount:   sum.TotalCount,
		Domains:      domains,
	}
}

// hlsStreamingPolicyFromConfig 将全局 StreamingConfig 映射为 HLS 引擎策略。
func hlsStreamingPolicyFromConfig(s config.StreamingConfig) (hls.StreamingPolicy, error) {
	mode, err := hls.ParseTrackSelectionMode(s.TrackSelection)
	if err != nil {
		return hls.StreamingPolicy{}, err
	}
	return hls.StreamingPolicy{
		TrackSelection:    mode,
		AudioLanguages:    slices.Clone(s.AudioLanguages),
		SubtitleLanguages: slices.Clone(s.SubtitleLanguages),
		LiveMaxDuration:   s.HLSLiveMaxDuration.Std(),
		LiveMaxBytes:      s.HLSLiveMaxBytes.Bytes(),
		LiveStallTimeout:  s.HLSLiveStallTimeout.Std(),
		LiveFromStart:     s.HLSLiveFromStart,
	}, nil
}

// dashStreamingPolicyFromConfig 将全局 StreamingConfig 映射为 DASH 引擎策略。
func dashStreamingPolicyFromConfig(s config.StreamingConfig) (dash.StreamingPolicy, error) {
	mode, err := dash.ParseTrackSelectionMode(s.TrackSelection)
	if err != nil {
		return dash.StreamingPolicy{}, err
	}
	return dash.StreamingPolicy{
		TrackSelection:    mode,
		AudioLanguages:    slices.Clone(s.AudioLanguages),
		SubtitleLanguages: slices.Clone(s.SubtitleLanguages),
	}, nil
}

func streamingConfigEqual(a, b config.StreamingConfig) bool {
	return a.DASHEnabled == b.DASHEnabled &&
		a.TrackSelection == b.TrackSelection &&
		slices.Equal(a.AudioLanguages, b.AudioLanguages) &&
		slices.Equal(a.SubtitleLanguages, b.SubtitleLanguages) &&
		a.HLSLiveMaxDuration.Std() == b.HLSLiveMaxDuration.Std() &&
		a.HLSLiveMaxBytes.Bytes() == b.HLSLiveMaxBytes.Bytes() &&
		a.HLSLiveStallTimeout.Std() == b.HLSLiveStallTimeout.Std() &&
		a.HLSLiveFromStart == b.HLSLiveFromStart
}

// matchCookiesForCLI 为 CLI 客户端 `kakera add --load-cookies` 解析本地 Cookie 文件并按 RFC 6265 匹配目标 URL。
// 当同时传入多个目标 URL（如多源镜像）时，仅返回对所有 HTTP(S) 目标 URL 均合法匹配的 Cookie 精确交集，
// 杜绝通过共享 Header 将源 A 的 Cookie 泄露给源 B 或降级发送 Secure Cookie。
func matchCookiesForCLI(
	sfs *osfs.ScopedFS,
	clk ports.Clock,
	cookiePath string,
	rawURIs []string,
) (string, error) {
	data, err := readScopedFileBounded(sfs, cookiePath, httpauth.MaxCookieFileBytes)
	if err != nil {
		return "", err
	}
	cookies, err := httpauth.ParseCookies(data)
	if err != nil {
		return "", err
	}
	if len(cookies) == 0 {
		return "", nil
	}
	store := httpauth.NewCookieStore(clk)
	if err := store.ReplaceFileCookies(cookies); err != nil {
		return "", err
	}

	targets := parseCLIHTTPCookieTargets(rawURIs)
	if len(targets) == 0 {
		return "", nil
	}
	firstHeader, ok := store.MatchHeader(targets[0], nil)
	if !ok || firstHeader == "" {
		return "", nil
	}
	if len(targets) == 1 {
		return firstHeader, nil
	}

	// 多目标 URL 求精确交集：仅保留在每一个目标 URL 上均合法命中且值一致的 name=value 项。
	common := splitCookieHeaderPairs(firstHeader)
	for _, target := range targets[1:] {
		nextHeader, nextOK := store.MatchHeader(target, nil)
		if !nextOK || nextHeader == "" {
			return "", nil
		}
		common = intersectCookieHeaderPairs(common, splitCookieHeaderPairs(nextHeader))
		if len(common) == 0 {
			return "", nil
		}
	}
	return strings.Join(common, "; "), nil
}

func parseCLIHTTPCookieTargets(rawURIs []string) []*url.URL {
	out := make([]*url.URL, 0, len(rawURIs))
	for _, raw := range rawURIs {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		lower := strings.ToLower(trimmed)
		switch {
		case strings.HasPrefix(lower, "hls+http://"), strings.HasPrefix(lower, "hls+https://"):
			trimmed = trimmed[len("hls+"):]
		case strings.HasPrefix(lower, "dash+http://"), strings.HasPrefix(lower, "dash+https://"):
			trimmed = trimmed[len("dash+"):]
		}
		u, err := url.Parse(trimmed)
		if err != nil || u == nil || u.Host == "" {
			continue
		}
		scheme := strings.ToLower(u.Scheme)
		if scheme != "http" && scheme != "https" {
			continue
		}
		out = append(out, u)
	}
	return out
}

func splitCookieHeaderPairs(header string) []string {
	parts := strings.Split(header, ";")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func intersectCookieHeaderPairs(base, other []string) []string {
	otherSet := make(map[string]struct{}, len(other))
	for _, pair := range other {
		otherSet[pair] = struct{}{}
	}
	out := make([]string, 0, len(base))
	for _, pair := range base {
		if _, ok := otherSet[pair]; ok {
			out = append(out, pair)
		}
	}
	return out
}
