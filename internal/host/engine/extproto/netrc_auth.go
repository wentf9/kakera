package extproto

import (
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/internal/host/httpauth"
)

// resolveWebDAVCredentials 按优先级 URL > Config > Netrc > 无认证 裁决 WebDAV 凭证。
func resolveWebDAVCredentials(
	hasURLUser bool,
	urlUser string,
	urlPass secret.Box,
	cfgUser string,
	cfgPass secret.Box,
	netrc *httpauth.NetrcStore,
	host string,
) (string, secret.Box, error) {
	if hasURLUser {
		if hasControlChars(urlUser) {
			return "", secret.None(), wrapRedactedErr(ErrUnsupportedURI, "WebDAV username contains control characters", nil)
		}
		return urlUser, urlPass, nil
	}
	if cfgUser != "" || cfgPass.IsValid() {
		return cfgUser, cfgPass, nil
	}
	if netrc != nil && netrc.IsValid() && host != "" {
		if login, pass, _, ok := netrc.Lookup(host, true); ok {
			if hasControlChars(login) {
				return "", secret.None(), wrapRedactedErr(ErrInvalidConfig, "WebDAV netrc login contains control characters", nil)
			}
			return login, pass, nil
		}
	}
	return "", secret.None(), nil
}

// resolveFTPCredentials 按优先级 URL > Config > Netrc > anonymous 裁决 FTP 凭证。
func resolveFTPCredentials(
	hasURLUser bool,
	urlUser string,
	urlPass secret.Box,
	cfgUser string,
	cfgPass secret.Box,
	netrc *httpauth.NetrcStore,
	host string,
) (string, secret.Box, error) {
	if hasURLUser && urlUser != "" {
		if hasControlChars(urlUser) {
			return "", secret.None(), wrapRedactedErr(ErrUnsupportedURI, "FTP username contains control characters", nil)
		}
		return urlUser, urlPass, nil
	}
	if hasURLUser && urlPass.IsValid() {
		user := fallbackFTPUsername(cfgUser, netrc, host)
		if hasControlChars(user) {
			return "", secret.None(), wrapRedactedErr(ErrInvalidConfig, "FTP username contains control characters", nil)
		}
		return user, urlPass, nil
	}
	if cfgUser != "" || cfgPass.IsValid() {
		user := cfgUser
		if user == "" {
			user = "anonymous"
		}
		return user, cfgPass, nil
	}
	if netrc != nil && netrc.IsValid() && host != "" {
		if login, pass, _, ok := netrc.Lookup(host, true); ok {
			if hasControlChars(login) {
				return "", secret.None(), wrapRedactedErr(ErrInvalidConfig, "FTP netrc login contains control characters", nil)
			}
			if login == "" {
				login = "anonymous"
			}
			return login, pass, nil
		}
	}
	return "anonymous", secret.None(), nil
}

func fallbackFTPUsername(cfgUser string, netrc *httpauth.NetrcStore, host string) string {
	if cfgUser != "" {
		return cfgUser
	}
	if netrc != nil && netrc.IsValid() && host != "" {
		if login, _, _, ok := netrc.Lookup(host, true); ok && login != "" {
			return login
		}
	}
	return "anonymous"
}
