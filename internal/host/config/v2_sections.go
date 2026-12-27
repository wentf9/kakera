package config

import (
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/sys"
)

const (
	minutesPerHour = 60
	minutesPerDay  = 24 * minutesPerHour
)

func applyYAMLProxyRules(dst *ProxyConfig, src *YAMLProxyConfig) error {
	if len(src.Rules) == 0 {
		return nil
	}
	rules := make([]ProxyRuleConfig, 0, len(src.Rules))
	for i := range src.Rules {
		r, err := convertYAMLProxyRule(i, &src.Rules[i])
		if err != nil {
			return err
		}
		rules = append(rules, r)
	}
	dst.Rules = rules
	return nil
}

func convertYAMLProxyRule(idx int, src *YAMLProxyRuleConfig) (ProxyRuleConfig, error) {
	if strings.ContainsAny(src.Kind, "\x00\r\n") {
		return ProxyRuleConfig{}, fmt.Errorf("%w: proxy.rules[%d].kind contains control characters", ErrInvalidConfig, idx)
	}
	kind, err := sys.ParseProxyRuleKind(src.Kind)
	if err != nil {
		return ProxyRuleConfig{}, fmt.Errorf("%w: proxy.rules[%d].kind: %w", ErrInvalidConfig, idx, err)
	}
	if strings.ContainsAny(src.Pattern, "\x00\r\n") {
		return ProxyRuleConfig{}, fmt.Errorf("%w: proxy.rules[%d].pattern contains control characters", ErrInvalidConfig, idx)
	}
	pattern := strings.TrimSpace(src.Pattern)
	if kind == sys.ProxyRuleKindDefault && pattern != "" {
		return ProxyRuleConfig{}, fmt.Errorf("%w: proxy.rules[%d].pattern must be empty for default rule", ErrInvalidConfig, idx)
	}
	if kind != sys.ProxyRuleKindDefault && pattern == "" {
		return ProxyRuleConfig{}, fmt.Errorf("%w: proxy.rules[%d].pattern is required for %s rule", ErrInvalidConfig, idx, kind)
	}
	target, err := parseYAMLProxyRuleTarget(idx, src.Action, src.ProxyURL)
	if err != nil {
		return ProxyRuleConfig{}, err
	}
	return ProxyRuleConfig{
		Kind:    kind,
		Pattern: pattern,
		Target:  target,
	}, nil
}

func parseYAMLProxyRuleTarget(idx int, rawAction, rawURL string) (ports.ProxyTarget, error) {
	if strings.ContainsAny(rawAction, "\x00\r\n") {
		return ports.ProxyTarget{}, fmt.Errorf("%w: proxy.rules[%d].action contains control characters", ErrInvalidConfig, idx)
	}
	action := strings.ToLower(strings.TrimSpace(rawAction))
	switch action {
	case "direct":
		if strings.TrimSpace(rawURL) != "" {
			return ports.ProxyTarget{}, fmt.Errorf("%w: proxy.rules[%d].proxy_url must be empty when action is direct", ErrInvalidConfig, idx)
		}
		return ports.ProxyTarget{Kind: ports.ProxyKindDirect}, nil
	case "proxy":
		if strings.TrimSpace(rawURL) == "" {
			return ports.ProxyTarget{}, fmt.Errorf("%w: proxy.rules[%d].proxy_url is required when action is proxy", ErrInvalidConfig, idx)
		}
		target, err := sys.ParseProxyTarget(rawURL)
		if err != nil {
			return ports.ProxyTarget{}, fmt.Errorf("%w: proxy.rules[%d].proxy_url: %w", ErrInvalidConfig, idx, err)
		}
		if target.Kind == ports.ProxyKindDirect {
			return ports.ProxyTarget{}, fmt.Errorf("%w: proxy.rules[%d].proxy_url must specify a proxy endpoint", ErrInvalidConfig, idx)
		}
		return target, nil
	default:
		return ports.ProxyTarget{}, fmt.Errorf("%w: proxy.rules[%d].action %q must be direct or proxy", ErrInvalidConfig, idx, redact.Text(rawAction))
	}
}

func validateProxyRulesConfig(rules []ProxyRuleConfig) error {
	for i, r := range rules {
		if err := validateOneProxyRuleConfig(i, r); err != nil {
			return err
		}
	}
	return nil
}

func validateOneProxyRuleConfig(idx int, r ProxyRuleConfig) error {
	if !r.Kind.IsValid() {
		return fmt.Errorf("%w: proxy.rules[%d].kind is invalid", ErrInvalidConfig, idx)
	}
	if strings.ContainsAny(r.Pattern, "\x00\r\n") {
		return fmt.Errorf("%w: proxy.rules[%d].pattern contains control characters", ErrInvalidConfig, idx)
	}
	if !r.Target.IsValid() {
		return fmt.Errorf("%w: proxy.rules[%d] target is invalid", ErrInvalidConfig, idx)
	}
	if _, err := buildSysProxyRule(idx, r, ports.ProxyTarget{Kind: ports.ProxyKindDirect}); err != nil {
		return err
	}
	return nil
}

func (c *Config) BuildProxyRules() ([]sys.ProxyRule, error) {
	if c == nil {
		return nil, fmt.Errorf("%w: nil Config", ErrInvalidConfig)
	}
	if len(c.Proxy.Rules) == 0 {
		return nil, nil
	}
	out := make([]sys.ProxyRule, 0, len(c.Proxy.Rules))
	for i, r := range c.Proxy.Rules {
		rule, err := buildSysProxyRule(i, r, r.Target)
		if err != nil {
			return nil, err
		}
		out = append(out, rule)
	}
	return out, nil
}

func (c *Config) NewRuleProxyRouter(dns ports.DNSResolver) (*sys.RuleProxyRouter, error) {
	if c == nil {
		return nil, fmt.Errorf("%w: nil Config", ErrInvalidConfig)
	}
	rules, err := c.BuildProxyRules()
	if err != nil {
		return nil, err
	}
	router, err := sys.NewRuleProxyRouter(sys.RuleProxyRouterConfig{
		Rules:    rules,
		Resolver: dns,
	})
	if err != nil {
		return nil, fmt.Errorf("%w: build rule proxy router: %w", ErrInvalidConfig, err)
	}
	return router, nil
}

func (c *Config) BuildEffectiveProxyRules() (rules []sys.ProxyRule, hasFallback bool, err error) {
	if c == nil {
		return nil, false, fmt.Errorf("%w: nil Config", ErrInvalidConfig)
	}
	if len(c.Proxy.Rules) == 0 {
		return nil, false, nil
	}
	rules, err = c.BuildProxyRules()
	if err != nil {
		return nil, false, err
	}
	if !hasDefaultProxyRule(c.Proxy.Rules) && c.Proxy.Target.Kind != ports.ProxyKindDirect {
		fallbackRule, fbErr := c.buildFallbackDefaultProxyRule()
		if fbErr != nil {
			return nil, false, fbErr
		}
		return append(rules, fallbackRule), true, nil
	}
	return rules, false, nil
}

func (c *Config) newProxyRouterFromRules(dns ports.DNSResolver) (*sys.RuleProxyRouter, error) {
	rules, _, err := c.BuildEffectiveProxyRules()
	if err != nil {
		return nil, err
	}
	router, err := sys.NewRuleProxyRouter(sys.RuleProxyRouterConfig{
		Rules:    rules,
		Resolver: dns,
	})
	if err != nil {
		return nil, fmt.Errorf("%w: build rule proxy router: %w", ErrInvalidConfig, err)
	}
	return router, nil
}

func hasDefaultProxyRule(rules []ProxyRuleConfig) bool {
	for _, r := range rules {
		if r.Kind == sys.ProxyRuleKindDefault {
			return true
		}
	}
	return false
}

func (c *Config) buildFallbackDefaultProxyRule() (sys.ProxyRule, error) {
	act, err := sys.NewProxyRuleAction(c.Proxy.Target)
	if err != nil {
		return nil, fmt.Errorf("%w: fallback proxy rule action: %w", ErrInvalidConfig, err)
	}
	rule, err := sys.NewDefaultRule(act)
	if err != nil {
		return nil, fmt.Errorf("%w: fallback default proxy rule: %w", ErrInvalidConfig, err)
	}
	return rule, nil
}

func buildSysProxyRule(idx int, r ProxyRuleConfig, target ports.ProxyTarget) (sys.ProxyRule, error) {
	act, err := sys.NewProxyRuleAction(target)
	if err != nil {
		return nil, fmt.Errorf("%w: proxy.rules[%d]: %w", ErrInvalidConfig, idx, err)
	}
	switch r.Kind {
	case sys.ProxyRuleKindDomainSuffix:
		rule, err := sys.NewDomainSuffixRule(r.Pattern, act)
		if err != nil {
			return nil, fmt.Errorf("%w: proxy.rules[%d]: %w", ErrInvalidConfig, idx, err)
		}
		return rule, nil
	case sys.ProxyRuleKindKeyword:
		rule, err := sys.NewKeywordRule(r.Pattern, act)
		if err != nil {
			return nil, fmt.Errorf("%w: proxy.rules[%d]: %w", ErrInvalidConfig, idx, err)
		}
		return rule, nil
	case sys.ProxyRuleKindCIDR:
		rule, err := sys.ParseCIDRRule(r.Pattern, act)
		if err != nil {
			return nil, fmt.Errorf("%w: proxy.rules[%d]: %w", ErrInvalidConfig, idx, err)
		}
		return rule, nil
	case sys.ProxyRuleKindDefault:
		if strings.TrimSpace(r.Pattern) != "" {
			return nil, fmt.Errorf("%w: proxy.rules[%d].pattern must be empty for default rule", ErrInvalidConfig, idx)
		}
		rule, err := sys.NewDefaultRule(act)
		if err != nil {
			return nil, fmt.Errorf("%w: proxy.rules[%d]: %w", ErrInvalidConfig, idx, err)
		}
		return rule, nil
	case sys.ProxyRuleKindInvalid:
		return nil, fmt.Errorf("%w: proxy.rules[%d].kind is invalid", ErrInvalidConfig, idx)
	default:
		return nil, fmt.Errorf("%w: proxy.rules[%d].kind %v is invalid", ErrInvalidConfig, idx, r.Kind)
	}
}

func applyYAMLSchedule(dst *ScheduleConfig, src *YAMLScheduleConfig) error {
	if src.Enabled != nil {
		dst.Enabled = *src.Enabled
	}
	if src.DefaultLimit != nil {
		dst.DefaultLimit = *src.DefaultLimit
	}
	if len(src.Windows) == 0 {
		return nil
	}
	windows := make([]RateWindowConfig, 0, len(src.Windows))
	for i, w := range src.Windows {
		conv, err := convertYAMLRateWindow(i, w)
		if err != nil {
			return err
		}
		windows = append(windows, conv)
	}
	dst.Windows = windows
	return nil
}

func convertYAMLRateWindow(idx int, w YAMLRateWindowConfig) (RateWindowConfig, error) {
	days, err := parseWeekdays(idx, w.Days)
	if err != nil {
		return RateWindowConfig{}, err
	}
	startMin, err := parseClockMinute(w.Start, false)
	if err != nil {
		return RateWindowConfig{}, fmt.Errorf("%w: schedule.windows[%d].start: %w", ErrInvalidConfig, idx, err)
	}
	endMin, err := parseClockMinute(w.End, true)
	if err != nil {
		return RateWindowConfig{}, fmt.Errorf("%w: schedule.windows[%d].end: %w", ErrInvalidConfig, idx, err)
	}
	limit := option.UnlimitedByteRate()
	if w.Limit != nil {
		limit = *w.Limit
	}
	return RateWindowConfig{
		Days:        days,
		StartMinute: startMin,
		EndMinute:   endMin,
		Limit:       limit,
	}, nil
}

func parseWeekdays(idx int, rawDays []string) ([]time.Weekday, error) {
	if len(rawDays) == 0 {
		return nil, nil
	}
	out := make([]time.Weekday, 0, len(rawDays))
	for _, raw := range rawDays {
		if strings.ContainsAny(raw, "\x00\r\n") {
			return nil, fmt.Errorf("%w: schedule.windows[%d].days contains control characters", ErrInvalidConfig, idx)
		}
		wd, err := parseWeekdayName(raw)
		if err != nil {
			return nil, fmt.Errorf("%w: schedule.windows[%d].days: %w", ErrInvalidConfig, idx, err)
		}
		if !slices.Contains(out, wd) {
			out = append(out, wd)
		}
	}
	return out, nil
}

func parseWeekdayName(raw string) (time.Weekday, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "sun", "sunday":
		return time.Sunday, nil
	case "mon", "monday":
		return time.Monday, nil
	case "tue", "tues", "tuesday":
		return time.Tuesday, nil
	case "wed", "wednesday":
		return time.Wednesday, nil
	case "thu", "thur", "thurs", "thursday":
		return time.Thursday, nil
	case "fri", "friday":
		return time.Friday, nil
	case "sat", "saturday":
		return time.Saturday, nil
	default:
		return time.Sunday, fmt.Errorf("unknown weekday %q", redact.Text(raw))
	}
}

func parseClockMinute(raw string, allow2400 bool) (int, error) {
	if strings.ContainsAny(raw, "\x00\r\n") {
		return 0, fmt.Errorf("must not contain control characters")
	}
	trimmed := strings.TrimSpace(raw)
	hhStr, mmStr, ok := strings.Cut(trimmed, ":")
	if !ok || !isTwoASCIIDigits(hhStr) || !isTwoASCIIDigits(mmStr) {
		return 0, fmt.Errorf("must be in HH:MM format, got %q", redact.Text(raw))
	}
	hh, err := strconv.Atoi(hhStr)
	if err != nil {
		return 0, fmt.Errorf("invalid hour in %q", redact.Text(raw))
	}
	mm, err := strconv.Atoi(mmStr)
	if err != nil {
		return 0, fmt.Errorf("invalid minute in %q", redact.Text(raw))
	}
	if hh == 24 && mm == 0 && allow2400 {
		return minutesPerDay, nil
	}
	if hh < 0 || hh >= 24 || mm < 0 || mm >= minutesPerHour {
		return 0, fmt.Errorf("clock time %q out of range", redact.Text(raw))
	}
	return hh*minutesPerHour + mm, nil
}

func isTwoASCIIDigits(s string) bool {
	return len(s) == 2 &&
		s[0] >= '0' && s[0] <= '9' &&
		s[1] >= '0' && s[1] <= '9'
}

func validateScheduleConfig(s *ScheduleConfig) error {
	for i, w := range s.Windows {
		sw := sys.RateScheduleWindow{
			Days:        w.Days,
			StartMinute: w.StartMinute,
			EndMinute:   w.EndMinute,
			Limit:       w.Limit,
		}
		if err := sw.Validate(); err != nil {
			return fmt.Errorf("%w: schedule.windows[%d]: %w", ErrInvalidConfig, i, err)
		}
	}
	return nil
}

func (c *Config) BuildRateScheduleWindows() ([]sys.RateScheduleWindow, error) {
	if c == nil {
		return nil, fmt.Errorf("%w: nil Config", ErrInvalidConfig)
	}
	if err := validateScheduleConfig(&c.Schedule); err != nil {
		return nil, err
	}
	if len(c.Schedule.Windows) == 0 {
		return nil, nil
	}
	out := make([]sys.RateScheduleWindow, len(c.Schedule.Windows))
	for i, w := range c.Schedule.Windows {
		out[i] = sys.RateScheduleWindow{
			Days:        slices.Clone(w.Days),
			StartMinute: w.StartMinute,
			EndMinute:   w.EndMinute,
			Limit:       w.Limit,
		}
	}
	return out, nil
}

func applyYAMLAPI(dst *APIConfig, src *YAMLAPIConfig) {
	if src.Enabled != nil {
		dst.Enabled = *src.Enabled
	}
	if src.EnableMetrics != nil {
		dst.EnableMetrics = *src.EnableMetrics
	}
	if src.EnablePprof != nil {
		dst.EnablePprof = *src.EnablePprof
	}
}

func applyYAMLExtProto(dst *ExtProtoConfig, src *YAMLExtProtoConfig) error {
	if err := applyYAMLS3(&dst.S3, &src.S3); err != nil {
		return err
	}
	return applyYAMLSFTP(&dst.SFTP, &src.SFTP)
}

func applyYAMLS3(dst *S3Config, src *YAMLS3Config) error {
	if strings.ContainsAny(src.SecretAccessKey, "\x00\r\n") {
		return fmt.Errorf("%w: extproto.s3.secret_access_key must not contain control characters", ErrInvalidConfig)
	}
	if src.Endpoint != "" {
		if strings.ContainsAny(src.Endpoint, "\x00\r\n") {
			return fmt.Errorf("%w: extproto.s3.endpoint must not contain control characters", ErrInvalidConfig)
		}
		dst.Endpoint = strings.TrimSpace(src.Endpoint)
	}
	if src.Region != "" {
		if strings.ContainsAny(src.Region, "\x00\r\n") {
			return fmt.Errorf("%w: extproto.s3.region must not contain control characters", ErrInvalidConfig)
		}
		dst.Region = strings.TrimSpace(src.Region)
	}
	if src.AccessKeyID != "" {
		if strings.ContainsAny(src.AccessKeyID, "\x00\r\n") {
			return fmt.Errorf("%w: extproto.s3.access_key_id must not contain control characters", ErrInvalidConfig)
		}
		dst.AccessKeyID = strings.TrimSpace(src.AccessKeyID)
	}
	if src.SecretAccessKey != "" {
		dst.SecretAccessKey = secret.New(src.SecretAccessKey)
	}
	if src.UsePathStyle != nil {
		dst.UsePathStyle = *src.UsePathStyle
	}
	if src.SkipVerifyTLS != nil {
		dst.SkipVerifyTLS = *src.SkipVerifyTLS
	}
	return nil
}

func applyYAMLSFTP(dst *SFTPConfig, src *YAMLSFTPConfig) error {
	if strings.ContainsAny(src.Password, "\x00\r\n") {
		return fmt.Errorf("%w: extproto.sftp.password must not contain control characters", ErrInvalidConfig)
	}
	if strings.ContainsAny(src.Passphrase, "\x00\r\n") {
		return fmt.Errorf("%w: extproto.sftp.passphrase must not contain control characters", ErrInvalidConfig)
	}
	if src.KnownHostsFile != "" {
		if strings.ContainsAny(src.KnownHostsFile, "\x00\r\n") {
			return fmt.Errorf("%w: extproto.sftp.known_hosts_file must not contain control characters", ErrInvalidConfig)
		}
		dst.KnownHostsFile = strings.TrimSpace(src.KnownHostsFile)
	}
	if src.Username != "" {
		if strings.ContainsAny(src.Username, "\x00\r\n") {
			return fmt.Errorf("%w: extproto.sftp.username must not contain control characters", ErrInvalidConfig)
		}
		dst.Username = strings.TrimSpace(src.Username)
	}
	if src.PrivateKeyFile != "" {
		if strings.ContainsAny(src.PrivateKeyFile, "\x00\r\n") {
			return fmt.Errorf("%w: extproto.sftp.private_key_file must not contain control characters", ErrInvalidConfig)
		}
		dst.PrivateKeyFile = strings.TrimSpace(src.PrivateKeyFile)
	}
	if src.Password != "" {
		dst.Password = secret.New(src.Password)
	}
	if src.Passphrase != "" {
		dst.Passphrase = secret.New(src.Passphrase)
	}
	return nil
}

func validateExtProtoConfig(e *ExtProtoConfig) error {
	if err := validateS3Config(&e.S3); err != nil {
		return err
	}
	return validateSFTPConfig(&e.SFTP)
}

func validateS3Config(s *S3Config) error {
	if s.Endpoint != "" {
		if err := validateHTTPURLField("extproto.s3.endpoint", s.Endpoint); err != nil {
			return err
		}
	}
	if strings.ContainsAny(s.Region, "\x00\r\n") {
		return fmt.Errorf("%w: extproto.s3.region must not contain control characters", ErrInvalidConfig)
	}
	if strings.ContainsAny(s.AccessKeyID, "\x00\r\n") {
		return fmt.Errorf("%w: extproto.s3.access_key_id must not contain control characters", ErrInvalidConfig)
	}
	return nil
}

func validateSFTPConfig(s *SFTPConfig) error {
	for _, f := range []struct{ name, val string }{
		{"extproto.sftp.known_hosts_file", s.KnownHostsFile},
		{"extproto.sftp.username", s.Username},
		{"extproto.sftp.private_key_file", s.PrivateKeyFile},
	} {
		if strings.ContainsAny(f.val, "\x00\r\n") {
			return fmt.Errorf("%w: %s must not contain control characters", ErrInvalidConfig, f.name)
		}
	}
	return nil
}

func validateHTTPURLField(fieldName, raw string) error {
	if strings.ContainsAny(raw, "\x00\r\n") {
		return fmt.Errorf("%w: %s must not contain control characters", ErrInvalidConfig, fieldName)
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return fmt.Errorf("%w: %s must not be empty", ErrInvalidConfig, fieldName)
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Opaque != "" || u.Hostname() == "" {
		return fmt.Errorf("%w: %s %q is invalid", ErrInvalidConfig, fieldName, redact.URL(trimmed))
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("%w: %s %q must use http or https scheme", ErrInvalidConfig, fieldName, redact.URL(trimmed))
	}
	if port := u.Port(); port != "" {
		portNum, convErr := strconv.Atoi(port)
		if convErr != nil || portNum < 1 || portNum > 65535 {
			return fmt.Errorf("%w: %s %q has invalid port", ErrInvalidConfig, fieldName, redact.URL(trimmed))
		}
	}
	return nil
}
