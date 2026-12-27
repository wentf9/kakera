package main

import (
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/wentf9/kakera/internal/host/config"
	"github.com/wentf9/kakera/internal/host/httpauth"
	"github.com/wentf9/kakera/internal/host/sys"
)

type stagedNetworkReload struct {
	dnsChanged         bool
	nextDNS            *sys.CustomDNSResolver
	enableHTTP3Changed bool
	nextEnableHTTP3    bool
	proxyChanged       bool
	proxy              *stagedProxyReload
	hooks              *stagedHookReload

	cookiesChanged   bool
	cookiesRotated   bool
	nextCookies      []httpauth.Cookie
	hasCookieFile    bool
	cookieFileDigest [32]byte

	netrcChanged     bool
	netrcRotated     bool
	netrcClear       bool
	nextNetrcEntries []httpauth.NetrcEntry
	nextNetrcPath    string
	hasNetrcFile     bool
	netrcFileDigest  [32]byte
}

func (s *stagedNetworkReload) abort() {
	if s == nil {
		return
	}
	if s.nextDNS != nil {
		_ = s.nextDNS.Close()
		s.nextDNS = nil
	}
	if s.proxy != nil {
		s.proxy.abort()
		s.proxy = nil
	}
	if s.hooks != nil {
		s.hooks.abort()
		s.hooks = nil
	}
	s.nextCookies = nil
	s.nextNetrcEntries = nil
}

func networkDNSConfigEqual(a, b config.NetworkConfig) bool {
	return slices.Equal(a.DNSServers, b.DNSServers) &&
		a.DoHURL == b.DoHURL &&
		a.IPPreference == b.IPPreference
}

func hooksConfigEqual(a, b config.HooksConfig) bool {
	return a.ShellTimeout.Std() == b.ShellTimeout.Std() &&
		maps.Equal(a.Scripts, b.Scripts) &&
		webhookConfigsEqual(a.Webhooks, b.Webhooks)
}

func (r *configReloader) prepareNetworkReloadLocked(next *config.Config, probeAuth bool) (_ *stagedNetworkReload, retErr error) {
	prev := r.active.Config
	staged := &stagedNetworkReload{}
	defer func() {
		if retErr != nil {
			staged.abort()
		}
	}()

	if !networkDNSConfigEqual(prev.Network, next.Network) && r.dnsWrapper != nil {
		if !r.dnsWrapper.IsValid() {
			return nil, sys.ErrInvalidDNSResolver
		}
		nextDNS, err := next.NewDNSResolver()
		if err != nil {
			return nil, err
		}
		staged.dnsChanged = true
		staged.nextDNS = nextDNS
	}

	if prev.Network.EnableHTTP3 != next.Network.EnableHTTP3 && r.fetcher != nil {
		staged.enableHTTP3Changed = true
		staged.nextEnableHTTP3 = next.Network.EnableHTTP3
	}

	if err := r.prepareCookiesReloadLocked(staged, prev.Network, next.Network, probeAuth); err != nil {
		return nil, err
	}
	if err := r.prepareNetrcReloadLocked(staged, prev.Network, next.Network, probeAuth); err != nil {
		return nil, err
	}

	targetChanged := !prev.Proxy.Target.Equal(next.Proxy.Target)
	noProxyChanged := !slices.Equal(prev.Proxy.NoProxy, next.Proxy.NoProxy)
	rulesChanged := !proxyRulesEqual(prev.Proxy.Rules, next.Proxy.Rules)
	if (targetChanged || noProxyChanged || rulesChanged) && r.proxyWrapper != nil {
		rebuildRules := targetChanged || rulesChanged
		sp, err := r.proxyWrapper.Prepare(next, rebuildRules)
		if err != nil {
			return nil, err
		}
		staged.proxyChanged = true
		staged.proxy = sp
	}

	if !hooksConfigEqual(prev.Hooks, next.Hooks) && r.hookWrapper != nil {
		sh, err := r.hookWrapper.Prepare(next)
		if err != nil {
			return nil, err
		}
		staged.hooks = sh
	}

	return staged, nil
}

// prepareCookiesReloadLocked 预读取并校验 network.cookies_file；校验失败不产生任何副作用。
func (r *configReloader) prepareCookiesReloadLocked(
	staged *stagedNetworkReload,
	prev, next config.NetworkConfig,
	probeAuth bool,
) error {
	if r.cookieStore == nil {
		return nil
	}
	prevPath := strings.TrimSpace(prev.CookiesFile)
	nextPath := strings.TrimSpace(next.CookiesFile)
	pathChanged := prevPath != nextPath
	if !pathChanged && (!probeAuth || nextPath == "") {
		return nil
	}
	if nextPath == "" {
		staged.cookiesChanged = true
		staged.hasCookieFile = false
		return nil
	}
	cookies, digest, hasFile, err := loadCookiesFile(r.sfs, nextPath)
	if err != nil {
		return err
	}
	prevDigest, prevOK := r.fileDigests[httpCookiesDigestKey]
	rotated := !pathChanged && hasFile && (!prevOK || prevDigest != digest)
	if !pathChanged && !rotated {
		return nil
	}
	staged.cookiesChanged = true
	staged.cookiesRotated = rotated
	staged.nextCookies = cookies
	staged.hasCookieFile = hasFile
	staged.cookieFileDigest = digest
	return nil
}

// prepareNetrcReloadLocked 预读取并校验 .netrc 凭证；支持显式路径与默认候选路径探测轮换。
func (r *configReloader) prepareNetrcReloadLocked(
	staged *stagedNetworkReload,
	prev, next config.NetworkConfig,
	probeAuth bool,
) error {
	if r.netrcStore == nil {
		return nil
	}
	cfgChanged := prev.NetrcEnabled != next.NetrcEnabled ||
		strings.TrimSpace(prev.NetrcPath) != strings.TrimSpace(next.NetrcPath)
	if !cfgChanged && (!probeAuth || !next.NetrcEnabled) {
		return nil
	}
	if !next.NetrcEnabled {
		staged.netrcChanged = true
		staged.netrcClear = true
		return nil
	}
	entries, resolvedPath, digest, hasFile, err := loadNetrcConfig(r.sfs, r.env, next, r.logger)
	if err != nil {
		return err
	}
	prevDigest, prevOK := r.fileDigests[httpNetrcDigestKey]
	contentChanged := r.netrcResolvedPath != resolvedPath || prevOK != hasFile || (hasFile && prevDigest != digest)
	if !cfgChanged && !contentChanged {
		return nil
	}
	staged.netrcChanged = true
	staged.netrcRotated = !cfgChanged && contentChanged
	staged.netrcClear = !hasFile
	staged.nextNetrcEntries = entries
	staged.nextNetrcPath = resolvedPath
	staged.hasNetrcFile = hasFile
	staged.netrcFileDigest = digest
	return nil
}

func (r *configReloader) commitNetworkReloadLocked(staged *stagedNetworkReload) (authRotated bool, err error) {
	if staged == nil {
		return false, nil
	}
	defer staged.abort()

	var errs []error
	if staged.dnsChanged && staged.nextDNS != nil && r.dnsWrapper != nil {
		nextDNS := staged.nextDNS
		staged.nextDNS = nil
		if swapErr := r.dnsWrapper.Swap(nextDNS); swapErr != nil {
			errs = append(errs, swapErr)
		}
	}
	if staged.enableHTTP3Changed && r.fetcher != nil {
		r.fetcher.SetEnableHTTP3(staged.nextEnableHTTP3)
	}
	rotated, authErr := r.commitHTTPAuthReloadLocked(staged)
	authRotated = rotated
	if authErr != nil {
		errs = append(errs, authErr)
	}
	if staged.proxy != nil && r.proxyWrapper != nil {
		sp := staged.proxy
		staged.proxy = nil
		if commitErr := r.proxyWrapper.Commit(sp); commitErr != nil {
			errs = append(errs, commitErr)
		}
	}
	if (staged.dnsChanged || staged.proxyChanged) && r.fetcher != nil {
		r.fetcher.RetireIdleTransports()
	}
	if staged.hooks != nil && r.hookWrapper != nil {
		sh := staged.hooks
		staged.hooks = nil
		if commitErr := r.hookWrapper.Commit(sh); commitErr != nil {
			errs = append(errs, commitErr)
		}
	}
	return authRotated, errors.Join(errs...)
}

func (r *configReloader) commitHTTPAuthReloadLocked(staged *stagedNetworkReload) (authRotated bool, err error) {
	var errs []error
	if staged.cookiesChanged && r.cookieStore != nil {
		// 仅原子替换文件层 Cookie，完整保留 runtimeCookies 内存导入层。
		if repErr := r.cookieStore.ReplaceFileCookies(staged.nextCookies); repErr != nil {
			errs = append(errs, repErr)
		} else {
			authRotated = authRotated || staged.cookiesRotated
			r.updateAuthDigestLocked(httpCookiesDigestKey, staged.hasCookieFile, staged.cookieFileDigest)
		}
	}
	if staged.netrcChanged && r.netrcStore != nil {
		if staged.netrcClear || !staged.hasNetrcFile {
			r.netrcStore.Clear()
			r.netrcResolvedPath = ""
			authRotated = authRotated || staged.netrcRotated
			r.updateAuthDigestLocked(httpNetrcDigestKey, false, [32]byte{})
		} else if repErr := r.netrcStore.Replace(staged.nextNetrcEntries); repErr != nil {
			errs = append(errs, repErr)
		} else {
			r.netrcResolvedPath = staged.nextNetrcPath
			authRotated = authRotated || staged.netrcRotated
			r.updateAuthDigestLocked(httpNetrcDigestKey, true, staged.netrcFileDigest)
		}
	}
	return authRotated, errors.Join(errs...)
}

func (r *configReloader) updateAuthDigestLocked(key string, hasFile bool, digest [32]byte) {
	if hasFile {
		if r.fileDigests == nil {
			r.fileDigests = make(map[string][32]byte, 2)
		}
		r.fileDigests[key] = digest
		return
	}
	delete(r.fileDigests, key)
}
