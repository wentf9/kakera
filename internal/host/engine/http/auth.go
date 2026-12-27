package http

import (
	"encoding/base64"
	nethttp "net/http"
	"net/url"
	"strings"
	"sync/atomic"

	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/httpauth"
)

// initialAuthPolicy 描述首跳或回退请求允许应用的认证策略（fail-closed：零值无效）。
//
//kakera:failclosed
type initialAuthPolicy uint8

const (
	// initialAuthInvalid 表示未设置的非法认证策略（fail-closed）。
	initialAuthInvalid initialAuthPolicy = iota
	// initialAuthFull 允许 Cookie 合并与 .netrc（包含 default 回退），用于正常首跳。
	initialAuthFull
	// initialAuthCrossOriginFallback 允许 Cookie 合并与 .netrc 精确主机匹配（禁用 default），用于跨源回退与订阅客户端。
	initialAuthCrossOriginFallback
	// initialAuthDowngraded 允许 Cookie 合并（天然拦截 Secure）并严禁发送 .netrc，用于已发生 HTTPS->HTTP 降级的回退请求。
	initialAuthDowngraded
)

func (f *Fetcher) authStores() (*httpauth.CookieStore, *httpauth.NetrcStore) {
	f.authMu.RLock()
	cookies := f.cookies
	netrc := f.netrc
	f.authMu.RUnlock()
	return cookies, netrc
}

func (f *Fetcher) applyInitialRequestAuth(req *nethttp.Request, policy initialAuthPolicy) {
	if f == nil || req == nil || req.URL == nil {
		return
	}
	cookies, netrc := f.authStores()
	if cookies != nil && cookies.IsValid() {
		if merged, ok := cookies.MatchHeader(req.URL, req.Header.Values("Cookie")); ok {
			req.Header.Set("Cookie", merged)
		}
	}

	var allowNetrc, allowDefault bool
	switch policy {
	case initialAuthFull:
		allowNetrc, allowDefault = true, true
	case initialAuthCrossOriginFallback:
		allowNetrc, allowDefault = true, false
	case initialAuthInvalid, initialAuthDowngraded:
		allowNetrc, allowDefault = false, false
	default:
		// 未知策略按 fail-closed 处理，不注入 .netrc 凭证。
		return
	}
	if !allowNetrc {
		return
	}
	applyNetrcAuthIfAbsent(req, netrc, allowDefault)
}

func (f *Fetcher) checkRedirectPolicyWithAuth(
	req *nethttp.Request,
	via []*nethttp.Request,
	maxRedirects int,
	explicitCookies []string,
	priorDowngraded bool,
	credsStripped *atomic.Bool,
	downgradedOut *atomic.Bool,
) error {
	if err := validateRedirectTargetAndLimit(req, via, maxRedirects); err != nil {
		return err
	}
	stripped := redirectChainMustStripCredentials(req.URL, via)
	downgraded := priorDowngraded || redirectChainHasDowngrade(req.URL, via)
	if stripped {
		req.Header.Del("Authorization")
		req.Header.Del("Proxy-Authorization")
		req.Header.Del("Cookie")
		if credsStripped != nil {
			credsStripped.Store(true)
		}
	}
	if downgraded && downgradedOut != nil {
		downgradedOut.Store(true)
	}
	f.applyRedirectRequestAuth(req, explicitCookies, stripped, downgraded)
	req.Header.Set("Accept-Encoding", "identity")
	return nil
}

func (f *Fetcher) applyRedirectRequestAuth(
	req *nethttp.Request,
	explicitCookies []string,
	stripped bool,
	downgraded bool,
) {
	if f == nil || req == nil || req.URL == nil {
		return
	}
	cookies, netrc := f.authStores()
	// 无论当前 CookieStore 是否有效，均先清除从 via[0] 复制的旧合并 Cookie，
	// 防止热重载清空 CookieStore 后旧路径专属 Cookie 跨路径残留泄露。
	req.Header.Del("Cookie")
	var explicit []string
	if !stripped {
		explicit = explicitCookies
	}
	if cookies != nil && cookies.IsValid() {
		if merged, ok := cookies.MatchHeader(req.URL, explicit); ok {
			req.Header.Set("Cookie", merged)
		}
	} else {
		for _, v := range explicit {
			req.Header.Add("Cookie", v)
		}
	}
	if !downgraded {
		// 重定向跳严格禁用 .netrc default 回退，防止向非预期目标主机泄露默认凭证。
		applyNetrcAuthIfAbsent(req, netrc, false)
	}
}

func applyNetrcAuthIfAbsent(req *nethttp.Request, netrc *httpauth.NetrcStore, allowDefault bool) {
	if req == nil || req.URL == nil || netrc == nil || !netrc.IsValid() {
		return
	}
	if req.URL.User != nil || hasAuthorizationHeader(req.Header) {
		return
	}
	login, pass, _, ok := netrc.Lookup(req.URL.Hostname(), allowDefault)
	if !ok {
		return
	}
	applyNetrcBasicAuth(req, login, pass)
}

func applyNetrcBasicAuth(req *nethttp.Request, login string, pass secret.Box) {
	pw := ""
	if plain, ok := pass.Reveal(); ok {
		pw = plain
	}
	if login == "" && pw == "" {
		return
	}
	// 构造 "login:password" 临时缓冲并编码为 Base64，使用后立即清零明文缓冲。
	raw := make([]byte, 0, len(login)+1+len(pw))
	raw = append(raw, login...)
	raw = append(raw, ':')
	raw = append(raw, pw...)
	encoded := base64.StdEncoding.EncodeToString(raw)
	clear(raw)
	req.Header.Set("Authorization", "Basic "+encoded)
}

func hasAuthorizationHeader(h nethttp.Header) bool {
	for _, v := range h.Values("Authorization") {
		if strings.TrimSpace(v) != "" {
			return true
		}
	}
	return false
}

func extractExplicitCookiesFromOpts(opts ports.FetchOptions) []string {
	if len(opts.Headers) == 0 {
		return nil
	}
	var out []string
	for k, vals := range opts.Headers {
		if strings.EqualFold(strings.TrimSpace(k), "cookie") {
			out = append(out, vals...)
		}
	}
	return out
}

func redirectChainHasDowngrade(next *url.URL, via []*nethttp.Request) bool {
	if len(via) == 0 || next == nil {
		return false
	}
	prev := via[0].URL
	for i := 1; i < len(via); i++ {
		cur := via[i].URL
		if hopDowngradesScheme(prev, cur) {
			return true
		}
		prev = cur
	}
	return hopDowngradesScheme(prev, next) || hopDowngradesScheme(via[0].URL, next)
}

func hopDowngradesScheme(from, to *url.URL) bool {
	if from == nil || to == nil {
		return false
	}
	return strings.EqualFold(from.Scheme, "https") && strings.EqualFold(to.Scheme, "http")
}
