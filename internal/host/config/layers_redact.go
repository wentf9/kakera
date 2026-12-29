package config

import (
	"encoding/json/jsontext"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/sys"
)

func ResolveRedactedPatch(current *Config, patch SparseLayer) (SparseLayer, error) {
	if current == nil {
		return SparseLayer{}, fmt.Errorf("%w: nil current Config", ErrInvalidConfig)
	}
	out := patch.Clone()
	for _, key := range patch.Keys() {
		raw, _ := patch.Get(key)
		spec, ok := LookupFieldSpec(key)
		if !ok || spec.SecretKind == SecretNone {
			continue
		}
		var err error
		switch spec.SecretKind {
		case SecretScalar:
			err = resolveRedactedScalarSecret(current, key, raw, &out)
		case SecretComposite:
			switch key {
			case "automation.relocate.rules":
				err = resolveRedactedRelocateRules(current.Automation.Relocate.Rules, raw, &out)
			case "proxy.all_proxy":
				err = resolveRedactedAllProxy(current.Proxy.Target, raw, &out)
			case "proxy.rules":
				err = resolveRedactedProxyRules(current, raw, &out)
			case "hooks.webhooks":
				err = resolveRedactedWebhooks(current.Hooks.Webhooks, raw, &out)
			case "download.header":
				err = resolveRedactedDownloadHeader(current.Download.Header, raw, &out)
			case "download.referer":
				err = resolveRedactedDownloadReferer(current.Download.Referer, raw, &out)
			}
		}
		if err != nil {
			return SparseLayer{}, err
		}
	}
	return out, nil
}

func resolveRedactedScalarSecret(current *Config, key string, raw jsontext.Value, out *SparseLayer) error {
	var val string
	if err := decodeSparseJSON(raw, key, true, &val); err != nil {
		return err
	}
	if val != redact.Placeholder {
		return nil
	}
	if !currentScalarSecret(current, key).IsValid() {
		return fmt.Errorf("%w: %s contains redacted placeholder with no configured secret", ErrInvalidConfig, key)
	}
	out.Delete(key)
	return nil
}

func currentScalarSecret(current *Config, key string) secret.Box {
	switch key {
	case "server.secret":
		return current.Server.Secret
	case "compat.aria2.secret":
		return current.Compat.Aria2.Secret
	case "compat.qbittorrent.password":
		return current.Compat.QBittorrent.Password
	case "compat.transmission.password":
		return current.Compat.Transmission.Password
	case "extproto.s3.secret_access_key":
		return current.ExtProto.S3.SecretAccessKey
	case "extproto.sftp.password":
		return current.ExtProto.SFTP.Password
	case "extproto.sftp.passphrase":
		return current.ExtProto.SFTP.Passphrase
	default:
		return secret.None()
	}
}

func resolveRedactedAllProxy(target ports.ProxyTarget, raw jsontext.Value, out *SparseLayer) error {
	var val string
	if err := decodeSparseJSON(raw, "proxy.all_proxy", true, &val); err != nil {
		return err
	}
	trimmed := strings.TrimSpace(val)
	hasCreds := target.Username != "" || target.Password.IsValid()
	if target.Kind != ports.ProxyKindDirect && hasCreds && trimmed == target.String() {
		out.Delete("proxy.all_proxy")
		return nil
	}
	if strings.Contains(trimmed, redact.Placeholder) {
		return fmt.Errorf("%w: proxy.all_proxy contains redacted placeholder that does not match current proxy", ErrInvalidConfig)
	}
	return nil
}

func resolveRedactedProxyRules(current *Config, raw jsontext.Value, out *SparseLayer) error {
	var rules []YAMLProxyRuleConfig
	if err := decodeSparseJSON(raw, "proxy.rules", true, &rules); err != nil {
		return err
	}
	needsResolve := slices.ContainsFunc(rules, func(r YAMLProxyRuleConfig) bool {
		return strings.Contains(r.ProxyURL, redact.Placeholder)
	})
	if !needsResolve {
		return nil
	}
	curRules, err := current.BuildProxyRules()
	if err != nil {
		return err
	}
	for i := range rules {
		if !strings.Contains(rules[i].ProxyURL, redact.Placeholder) {
			continue
		}
		kind, kindErr := sys.ParseProxyRuleKind(rules[i].Kind)
		if kindErr != nil {
			return fmt.Errorf("%w: proxy.rules[%d].kind: %w", ErrInvalidConfig, i, kindErr)
		}
		act, resolved, resErr := sys.ResolveRedactedProxyAction(curRules, kind, rules[i].Pattern, rules[i].ProxyURL)
		if resErr != nil {
			return fmt.Errorf("%w: proxy.rules[%d]: %w", ErrInvalidConfig, i, resErr)
		}
		if !resolved {
			return fmt.Errorf("%w: proxy.rules[%d].proxy_url contains unresolved redacted placeholder", ErrInvalidConfig, i)
		}
		reconstructed, fmtErr := formatProxyTargetURL(act.Target())
		if fmtErr != nil {
			return fmt.Errorf("%w: proxy.rules[%d]: %w", ErrInvalidConfig, i, fmtErr)
		}
		if strings.Contains(reconstructed, redact.Placeholder) {
			return fmt.Errorf("%w: proxy.rules[%d].proxy_url still contains redacted placeholder", ErrInvalidConfig, i)
		}
		rules[i].ProxyURL = reconstructed
	}
	return setSparseJSON(out, "proxy.rules", rules)
}

func formatProxyTargetURL(target ports.ProxyTarget) (string, error) {
	if !target.IsValid() || target.Kind == ports.ProxyKindDirect {
		return "", fmt.Errorf("resolved proxy target is invalid")
	}
	u := url.URL{
		Scheme: target.Kind.String(),
		Host:   target.Address,
	}
	if pw, hasPW := target.Password.Reveal(); hasPW {
		u.User = url.UserPassword(target.Username, pw)
	} else if target.Username != "" {
		u.User = url.User(target.Username)
	}
	return u.String(), nil
}

func resolveRedactedWebhooks(current []WebhookConfig, raw jsontext.Value, out *SparseLayer) error {
	var webhooks []YAMLWebhookConfig
	if err := decodeSparseJSON(raw, "hooks.webhooks", true, &webhooks); err != nil {
		return err
	}
	modified := false
	for i := range webhooks {
		if !webhookNeedsRedactionResolve(&webhooks[i]) {
			continue
		}
		matched, err := matchSingleWebhookByURL(current, i, webhooks[i].URL)
		if err != nil {
			return err
		}
		if webhooks[i].Secret == redact.Placeholder {
			plain, ok := matched.Secret.Reveal()
			if !ok {
				return fmt.Errorf("%w: hooks.webhooks[%d].secret contains redacted placeholder with no configured secret", ErrInvalidConfig, i)
			}
			webhooks[i].Secret = plain
		}
		if err := restoreWebhookHeaders(matched.Headers, i, webhooks[i].Headers); err != nil {
			return err
		}
		modified = true
	}
	if !modified {
		return nil
	}
	return setSparseJSON(out, "hooks.webhooks", webhooks)
}

func webhookNeedsRedactionResolve(w *YAMLWebhookConfig) bool {
	if w.Secret == redact.Placeholder {
		return true
	}
	for k, v := range w.Headers {
		if redact.IsSensitiveHeader(k) && v == redact.Placeholder {
			return true
		}
	}
	return false
}

func matchSingleWebhookByURL(current []WebhookConfig, idx int, rawURL string) (WebhookConfig, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return WebhookConfig{}, fmt.Errorf("%w: hooks.webhooks[%d].url is empty", ErrInvalidConfig, idx)
	}
	var matched WebhookConfig
	count := 0
	for _, cur := range current {
		if strings.TrimSpace(cur.URL) == trimmed {
			matched = cur
			count++
		}
	}
	if count == 0 {
		return WebhookConfig{}, fmt.Errorf("%w: hooks.webhooks[%d] (%s) does not match any active webhook", ErrInvalidConfig, idx, redact.URL(trimmed))
	}
	if count > 1 {
		return WebhookConfig{}, fmt.Errorf("%w: hooks.webhooks[%d] (%s) matches multiple active webhooks; re-enter credentials", ErrInvalidConfig, idx, redact.URL(trimmed))
	}
	return matched, nil
}

func restoreWebhookHeaders(curHeaders map[string]string, idx int, patchHeaders map[string]string) error {
	patchCounts := make(map[string]int, len(patchHeaders))
	for k := range patchHeaders {
		patchCounts[strings.ToLower(strings.TrimSpace(k))]++
	}
	for _, key := range slices.Sorted(maps.Keys(patchHeaders)) {
		if !redact.IsSensitiveHeader(key) || patchHeaders[key] != redact.Placeholder {
			continue
		}
		trimmedKey := strings.TrimSpace(key)
		if trimmedKey == "" {
			return fmt.Errorf("%w: hooks.webhooks[%d].headers contains empty header name", ErrInvalidConfig, idx)
		}
		if patchCounts[strings.ToLower(trimmedKey)] > 1 {
			return fmt.Errorf("%w: hooks.webhooks[%d].headers[%q] appears multiple times; re-enter value", ErrInvalidConfig, idx, redact.Text(trimmedKey))
		}
		var matchedVal string
		count := 0
		for _, ck := range slices.Sorted(maps.Keys(curHeaders)) {
			if strings.EqualFold(strings.TrimSpace(ck), trimmedKey) {
				matchedVal = curHeaders[ck]
				count++
			}
		}
		if count == 0 {
			return fmt.Errorf("%w: hooks.webhooks[%d].headers[%q] contains redacted placeholder with no matching active header", ErrInvalidConfig, idx, redact.Text(trimmedKey))
		}
		if count > 1 {
			return fmt.Errorf("%w: hooks.webhooks[%d].headers[%q] matches multiple active headers; re-enter value", ErrInvalidConfig, idx, redact.Text(trimmedKey))
		}
		patchHeaders[key] = matchedVal
	}
	return nil
}

func resolveRedactedDownloadHeader(current []string, raw jsontext.Value, out *SparseLayer) error {
	var headers []string
	if err := decodeSparseJSON(raw, "download.header", true, &headers); err != nil {
		return err
	}
	if !slices.ContainsFunc(headers, func(h string) bool {
		return strings.Contains(h, redact.Placeholder)
	}) {
		return nil
	}
	if len(current) > 0 && slices.Equal(headers, redact.HeaderSlice(current)) {
		out.Delete("download.header")
		return nil
	}
	placeholderCounts := make(map[string]int, len(headers))
	for _, h := range headers {
		if strings.Contains(h, redact.Placeholder) {
			placeholderCounts[h]++
		}
	}
	for i, h := range headers {
		if !strings.Contains(h, redact.Placeholder) {
			continue
		}
		if placeholderCounts[h] > 1 {
			return fmt.Errorf("%w: download.header[%d] appears multiple times with redacted placeholder; re-enter header", ErrInvalidConfig, i)
		}
		restored, err := restoreSingleRedactedHeader(current, i, h)
		if err != nil {
			return err
		}
		headers[i] = restored
	}
	return setSparseJSON(out, "download.header", headers)
}

func restoreSingleRedactedHeader(current []string, idx int, redactedLine string) (string, error) {
	var matched string
	count := 0
	for _, cur := range current {
		redacted := redact.HeaderLine(cur)
		if redacted != cur && redacted == redactedLine {
			matched = cur
			count++
		}
	}
	if count == 0 {
		return "", fmt.Errorf("%w: download.header[%d] contains redacted placeholder with no matching active header", ErrInvalidConfig, idx)
	}
	if count > 1 {
		return "", fmt.Errorf("%w: download.header[%d] matches multiple active headers; re-enter header", ErrInvalidConfig, idx)
	}
	return matched, nil
}

func resolveRedactedDownloadReferer(current string, raw jsontext.Value, out *SparseLayer) error {
	var val string
	if err := decodeSparseJSON(raw, "download.referer", true, &val); err != nil {
		return err
	}
	if !strings.Contains(val, redact.Placeholder) {
		return nil
	}
	if current != "" {
		redacted := redact.URL(current)
		if redacted != current && val == redacted {
			out.Delete("download.referer")
			return nil
		}
	}
	return fmt.Errorf("%w: download.referer contains redacted placeholder that does not match current referer", ErrInvalidConfig)
}
