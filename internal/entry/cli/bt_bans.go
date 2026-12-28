package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"unicode"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/internal/termstyle"
)

const maxBTBanReasonBytes = 128

//kakera:failclosed
type BTBansActionKind uint8

const (
	BTBansActionInvalid BTBansActionKind = iota
	BTBansActionList
	BTBansActionAdd
	BTBansActionRemove
	BTBansActionClear
	BTBansActionRefresh
)

func (k BTBansActionKind) IsValid() bool {
	switch k {
	case BTBansActionList, BTBansActionAdd, BTBansActionRemove, BTBansActionClear, BTBansActionRefresh:
		return true
	default:
		return false
	}
}

func (k BTBansActionKind) String() string {
	switch k {
	case BTBansActionList:
		return "ls"
	case BTBansActionAdd:
		return "add"
	case BTBansActionRemove:
		return "rm"
	case BTBansActionClear:
		return "clear"
	case BTBansActionRefresh:
		return "refresh"
	default:
		return "invalid"
	}
}

type BTBansFlags struct {
	Client ClientFlags
	Action BTBansActionKind
	Prefix string
	TTL    algebraic.Option[algebraic.Duration]
	Reason algebraic.Option[string]
}

type BTAntiLeechRuleSubscriptionDTO struct {
	URL             string `json:"url"`
	CIDRCount       int    `json:"cidr_count"`
	PeerIDCount     int    `json:"peer_id_count"`
	ClientNameCount int    `json:"client_name_count"`
	LastAttemptAt   string `json:"last_attempt_at,omitempty"`
	LastSuccessAt   string `json:"last_success_at,omitempty"`
	LastError       string `json:"last_error,omitempty"`
	NotModified     bool   `json:"not_modified,omitzero"`
}

type BTBanEntryDTO struct {
	Prefix        string `json:"prefix"`
	Source        string `json:"source"`
	Reason        string `json:"reason"`
	Rule          string `json:"rule"`
	PeerID        string `json:"peer_id"`
	ClientName    string `json:"client_name"`
	InfoHash      string `json:"info_hash"`
	UploadedBytes int64  `json:"uploaded_bytes"`
	BannedAt      string `json:"banned_at"`
	ExpiresAt     string `json:"expires_at"`
}

type BTAntiLeechBansDTO struct {
	BTEnabled                 bool                             `json:"bt_enabled"`
	AntiLeechEnabled          bool                             `json:"anti_leech_enabled"`
	Mode                      string                           `json:"mode"`
	StaticBlockedCount        int                              `json:"static_blocked_count"`
	SubscribedCIDRCount       int                              `json:"subscribed_cidr_count"`
	SubscribedPeerIDCount     int                              `json:"subscribed_peer_id_count"`
	SubscribedClientNameCount int                              `json:"subscribed_client_name_count"`
	StallPausedCount          int                              `json:"stall_paused_count"`
	Bans                      []BTBanEntryDTO                  `json:"bans"`
	RuleSubscriptions         []BTAntiLeechRuleSubscriptionDTO `json:"rule_subscriptions"`
}

type ManualBTBanRequest struct {
	Prefix string `json:"prefix"`
	TTL    string `json:"ttl,omitempty"`
	Reason string `json:"reason,omitempty"`
}

type UnbanBTResponse struct {
	Removed bool `json:"removed"`
}

type ClearBTBansResponse struct {
	Cleared int `json:"cleared"`
}

type RefreshBTRulesResponse struct {
	SubscribedCIDRCount       int                              `json:"subscribed_cidr_count"`
	SubscribedPeerIDCount     int                              `json:"subscribed_peer_id_count"`
	SubscribedClientNameCount int                              `json:"subscribed_client_name_count"`
	RuleSubscriptions         []BTAntiLeechRuleSubscriptionDTO `json:"rule_subscriptions"`
}

func FormatBTBansUsage(progName string) string {
	prog := normalizeProgName(progName)
	var b strings.Builder
	b.WriteString("Usage:\n")
	fmt.Fprintf(&b, "  %s bt-bans [ls|list] [flags]\n", prog)
	fmt.Fprintf(&b, "  %s bt-bans add|ban [flags] <ip-or-cidr>\n", prog)
	fmt.Fprintf(&b, "  %s bt-bans rm|unban|del [flags] <ip-or-cidr>\n", prog)
	fmt.Fprintf(&b, "  %s bt-bans clear [flags]\n", prog)
	fmt.Fprintf(&b, "  %s bt-bans refresh [flags]\n\n", prog)
	b.WriteString("Actions:\n")
	b.WriteString("  ls, list             List anti-leech status, active bans, and rule subscriptions (default)\n")
	b.WriteString("  add, ban             Manually ban an IPv4 (/32) or IPv6 (/64-/128) peer or prefix\n")
	b.WriteString("  rm, unban, del       Remove an active dynamic ban by IP or CIDR prefix\n")
	b.WriteString("  clear                Clear all active dynamic bans\n")
	b.WriteString("  refresh              Refresh external anti-leech rule subscriptions\n\n")
	b.WriteString("Add Flags:\n")
	b.WriteString("      --ttl <duration>       Manual ban TTL as a positive Go duration (e.g. 30m, 1h)\n")
	b.WriteString("      --reason <text>        Optional manual ban reason (no control characters, max 128 bytes)\n\n")
	b.WriteString("Flags:\n")
	appendClientFlagsUsage(&b, "bt-bans")
	return b.String()
}

func (c *APIClient) GetBTBans(ctx context.Context) (BTAntiLeechBansDTO, error) {
	var out BTAntiLeechBansDTO
	if err := c.doJSON(ctx, http.MethodGet, "/kakera/api/v1/bt/bans", nil, nil, &out); err != nil {
		return BTAntiLeechBansDTO{}, err
	}
	out.Mode = c.redactString(out.Mode)
	if out.Bans == nil {
		out.Bans = []BTBanEntryDTO{}
	} else {
		for i, entry := range out.Bans {
			out.Bans[i] = c.redactBTBanEntry(entry)
		}
	}
	out.RuleSubscriptions = c.normalizeAndRedactRuleSubscriptions(out.RuleSubscriptions)
	return out, nil
}

func (c *APIClient) ManualBTBan(ctx context.Context, req ManualBTBanRequest) (BTBanEntryDTO, error) {
	if !c.IsValid() {
		return BTBanEntryDTO{}, ErrInvalidAPIConfig
	}
	if err := validateCLIBTBanPrefix(req.Prefix); err != nil {
		return BTBanEntryDTO{}, err
	}
	if req.TTL != "" {
		if _, err := parseCLIBTBanTTL(req.TTL); err != nil {
			return BTBanEntryDTO{}, fmt.Errorf("%w: %s", ErrInvalidArgs, err.Error())
		}
	}
	if req.Reason != "" {
		if _, err := normalizeCLIBTBanReason(req.Reason, true); err != nil {
			return BTBanEntryDTO{}, fmt.Errorf("%w: %s", ErrInvalidArgs, err.Error())
		}
	}
	var out BTBanEntryDTO
	if err := c.doJSON(ctx, http.MethodPost, "/kakera/api/v1/bt/bans", nil, req, &out); err != nil {
		return BTBanEntryDTO{}, err
	}
	return c.redactBTBanEntry(out), nil
}

func (c *APIClient) UnbanBT(ctx context.Context, prefix string) (UnbanBTResponse, error) {
	if !c.IsValid() {
		return UnbanBTResponse{}, ErrInvalidAPIConfig
	}
	if err := validateCLIBTBanPrefix(prefix); err != nil {
		return UnbanBTResponse{}, err
	}
	var out UnbanBTResponse
	if err := c.doJSON(ctx, http.MethodDelete, "/kakera/api/v1/bt/bans", url.Values{"prefix": []string{prefix}}, nil, &out); err != nil {
		return UnbanBTResponse{}, err
	}
	return out, nil
}

func (c *APIClient) ClearBTBans(ctx context.Context) (ClearBTBansResponse, error) {
	var out ClearBTBansResponse
	if err := c.doJSON(ctx, http.MethodDelete, "/kakera/api/v1/bt/bans", url.Values{"all": []string{"true"}}, nil, &out); err != nil {
		return ClearBTBansResponse{}, err
	}
	return out, nil
}

func (c *APIClient) RefreshBTRules(ctx context.Context) (RefreshBTRulesResponse, error) {
	var out RefreshBTRulesResponse
	if err := c.doJSON(ctx, http.MethodPost, "/kakera/api/v1/bt/rules/refresh", nil, nil, &out); err != nil {
		return RefreshBTRulesResponse{}, err
	}
	out.RuleSubscriptions = c.normalizeAndRedactRuleSubscriptions(out.RuleSubscriptions)
	return out, nil
}

func (c *APIClient) redactBTBanEntry(e BTBanEntryDTO) BTBanEntryDTO {
	e.Prefix = c.redactString(e.Prefix)
	e.Source = c.redactString(e.Source)
	e.Reason = c.redactString(e.Reason)
	e.Rule = c.redactString(e.Rule)
	e.PeerID = c.redactString(e.PeerID)
	e.ClientName = c.redactString(e.ClientName)
	e.InfoHash = c.redactString(e.InfoHash)
	e.BannedAt = c.redactString(e.BannedAt)
	e.ExpiresAt = c.redactString(e.ExpiresAt)
	return e
}

func (c *APIClient) normalizeAndRedactRuleSubscriptions(subs []BTAntiLeechRuleSubscriptionDTO) []BTAntiLeechRuleSubscriptionDTO {
	if subs == nil {
		return []BTAntiLeechRuleSubscriptionDTO{}
	}
	out := make([]BTAntiLeechRuleSubscriptionDTO, len(subs))
	for i, s := range subs {
		s.URL = c.redactURL(s.URL)
		s.LastAttemptAt = c.redactString(s.LastAttemptAt)
		s.LastSuccessAt = c.redactString(s.LastSuccessAt)
		s.LastError = c.redactString(s.LastError)
		out[i] = s
	}
	return out
}

func (c *APIClient) redactURL(raw string) string {
	cleaned := redact.URL(raw)
	if c != nil && c.token != "" {
		cleaned = strings.ReplaceAll(cleaned, c.token, redact.Placeholder)
	}
	return cleaned
}

func parseBTBansArgs(args []string) (ParsedCommand, error) {
	action, rest, err := resolveBTBansAction(args)
	if err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}

	var flags BTBansFlags
	flags.Action = action
	var deferred clientDeferredErrs
	fs := flag.NewFlagSet("bt-bans "+action.String(), flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	registerClientFlags(fs, &flags.Client, &deferred)
	if action == BTBansActionAdd {
		fs.Var(&btBanTTLFlag{dst: &flags.TTL}, "ttl", "manual ban duration (positive Go duration)")
		fs.Var(&btBanReasonFlag{dst: &flags.Reason}, "reason", "optional manual ban reason")
	}

	posArgs, helpRequested, err := parseClientFlagSet(fs, rest, &deferred)
	if err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	if helpRequested {
		return ParsedCommand{Kind: CommandHelp, HelpTopic: "bt-bans"}, nil
	}
	if err := validateBTBansPositionalArgs(&flags, posArgs); err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	return ParsedCommand{Kind: CommandBTBans, BTBans: flags}, nil
}

func resolveBTBansAction(args []string) (BTBansActionKind, []string, error) {
	if len(args) == 0 {
		return BTBansActionList, nil, nil
	}
	switch args[0] {
	case "ls", "list":
		return BTBansActionList, args[1:], nil
	case "add", "ban":
		return BTBansActionAdd, args[1:], nil
	case "rm", "unban", "del":
		return BTBansActionRemove, args[1:], nil
	case "clear":
		return BTBansActionClear, args[1:], nil
	case "refresh":
		return BTBansActionRefresh, args[1:], nil
	default:
		if strings.HasPrefix(args[0], "-") {
			return BTBansActionList, args, nil
		}
		return BTBansActionInvalid, nil, fmt.Errorf(
			"%w: unknown bt-bans action %q (expected ls, add, rm, clear, or refresh)",
			ErrInvalidArgs,
			redactFlagError(args[0]),
		)
	}
}

func validateBTBansPositionalArgs(flags *BTBansFlags, posArgs []string) error {
	switch flags.Action {
	case BTBansActionList, BTBansActionClear, BTBansActionRefresh:
		if len(posArgs) > 0 {
			return fmt.Errorf("%w: unexpected positional argument %q for bt-bans %s", ErrInvalidArgs, redactFlagError(posArgs[0]), flags.Action.String())
		}
		return nil
	case BTBansActionAdd, BTBansActionRemove:
		if len(posArgs) == 0 {
			return fmt.Errorf("%w: bt-bans %s requires <ip-or-cidr>", ErrInvalidArgs, flags.Action.String())
		}
		if len(posArgs) > 1 {
			return fmt.Errorf("%w: unexpected positional argument %q for bt-bans %s", ErrInvalidArgs, redactFlagError(posArgs[1]), flags.Action.String())
		}
		if err := validateCLIBTBanPrefix(posArgs[0]); err != nil {
			return err
		}
		flags.Prefix = posArgs[0]
		return nil
	default:
		return fmt.Errorf("%w: invalid bt-bans action %q", ErrInvalidArgs, flags.Action.String())
	}
}

func validateCLIBTBanPrefix(raw string) error {
	if raw == "" || strings.TrimSpace(raw) != raw || hasBTBanControlChars(raw) {
		return fmt.Errorf("%w: prefix is empty, padded, or contains control characters", ErrInvalidArgs)
	}
	if strings.ContainsRune(raw, '%') {
		return fmt.Errorf("%w: IPv6 zone identifier is not allowed", ErrInvalidArgs)
	}
	if !strings.ContainsRune(raw, '/') {
		addr, err := netip.ParseAddr(raw)
		if err != nil || !addr.IsValid() || addr.Zone() != "" {
			return fmt.Errorf("%w: invalid IP address %q", ErrInvalidArgs, redactFlagError(raw))
		}
		return nil
	}
	p, err := netip.ParsePrefix(raw)
	if err != nil || !p.IsValid() {
		return fmt.Errorf("%w: invalid CIDR prefix %q", ErrInvalidArgs, redactFlagError(raw))
	}
	addr, bits := p.Addr(), p.Bits()
	valid := (addr.Is4In6() && bits == 128) || (addr.Is4() && bits == 32) || (!addr.Is4() && !addr.Is4In6() && bits >= 64)
	if !valid {
		return fmt.Errorf("%w: manual ban only supports IPv4 /32 or IPv6 /64-/128", ErrInvalidArgs)
	}
	return nil
}

func parseCLIBTBanTTL(raw string) (algebraic.Duration, error) {
	if raw == "" || strings.TrimSpace(raw) != raw || hasBTBanControlChars(raw) {
		return algebraic.ZeroDuration(), errors.New("ttl must be a positive Go duration without padding or control characters")
	}
	d, err := algebraic.ParseDuration(raw)
	if err != nil {
		return algebraic.ZeroDuration(), fmt.Errorf("invalid ttl duration: %w", err)
	}
	if !d.IsPositive() {
		return algebraic.ZeroDuration(), errors.New("ttl must be positive")
	}
	return d, nil
}

func normalizeCLIBTBanReason(raw string, allowEmpty bool) (string, error) {
	if hasBTBanControlChars(raw) {
		return "", errors.New("reason must not contain control characters")
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" && !allowEmpty {
		return "", errors.New("reason must not be empty")
	}
	if len(trimmed) > maxBTBanReasonBytes {
		return "", fmt.Errorf("reason exceeds %d bytes", maxBTBanReasonBytes)
	}
	return trimmed, nil
}

func hasBTBanControlChars(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

type btBanTTLFlag struct {
	dst *algebraic.Option[algebraic.Duration]
}

func (f *btBanTTLFlag) String() string {
	if f == nil || f.dst == nil {
		return ""
	}
	if v, ok := f.dst.Get(); ok {
		return v.String()
	}
	return ""
}

func (f *btBanTTLFlag) Set(raw string) error {
	d, err := parseCLIBTBanTTL(raw)
	if err != nil {
		return err
	}
	*f.dst = algebraic.Some(d)
	return nil
}

type btBanReasonFlag struct {
	dst *algebraic.Option[string]
}

func (f *btBanReasonFlag) String() string {
	if f == nil || f.dst == nil {
		return ""
	}
	v, _ := f.dst.Get()
	return v
}

func (f *btBanReasonFlag) Set(raw string) error {
	trimmed, err := normalizeCLIBTBanReason(raw, false)
	if err != nil {
		return err
	}
	*f.dst = algebraic.Some(trimmed)
	return nil
}

func runBTBansCommand(ctx context.Context, client *APIClient, flags BTBansFlags, jsonMode bool, out io.Writer, styler termstyle.Styler) error {
	switch flags.Action {
	case BTBansActionList:
		resp, err := client.GetBTBans(ctx)
		if err != nil {
			return err
		}
		if jsonMode {
			return RenderJSON(out, resp)
		}
		return RenderBTBans(out, resp, styler)
	case BTBansActionAdd:
		return runBTBansAdd(ctx, client, flags, jsonMode, out, styler)
	case BTBansActionRemove:
		resp, err := client.UnbanBT(ctx, flags.Prefix)
		if err != nil {
			return err
		}
		if jsonMode {
			return RenderJSON(out, resp)
		}
		return RenderBTBanRemoved(out, flags.Prefix, resp, styler)
	case BTBansActionClear:
		resp, err := client.ClearBTBans(ctx)
		if err != nil {
			return err
		}
		if jsonMode {
			return RenderJSON(out, resp)
		}
		return RenderBTBansCleared(out, resp, styler)
	case BTBansActionRefresh:
		resp, err := client.RefreshBTRules(ctx)
		if err != nil {
			return err
		}
		if jsonMode {
			return RenderJSON(out, resp)
		}
		return RenderBTRulesRefreshed(out, resp, styler)
	default:
		return fmt.Errorf("%w: invalid bt-bans action %q", ErrInvalidArgs, flags.Action.String())
	}
}

func runBTBansAdd(ctx context.Context, client *APIClient, flags BTBansFlags, jsonMode bool, out io.Writer, styler termstyle.Styler) error {
	req := ManualBTBanRequest{Prefix: flags.Prefix}
	if ttl, ok := flags.TTL.Get(); ok {
		req.TTL = ttl.String()
	}
	if reason, ok := flags.Reason.Get(); ok {
		req.Reason = reason
	}
	entry, err := client.ManualBTBan(ctx, req)
	if err != nil {
		return err
	}
	if jsonMode {
		return RenderJSON(out, entry)
	}
	return RenderBTBanAdded(out, entry, styler)
}

func RenderBTBans(w io.Writer, dto BTAntiLeechBansDTO, styler termstyle.Styler) error {
	if w == nil {
		return nil
	}
	var b strings.Builder
	writeBTBansSummary(&b, dto, styler)
	b.WriteByte('\n')
	writeBTBansTable(&b, dto.Bans, styler)
	b.WriteByte('\n')
	writeBTRuleSubscriptionsTable(&b, dto.RuleSubscriptions, styler)
	_, err := io.WriteString(w, b.String())
	return err
}

func RenderBTBanAdded(w io.Writer, entry BTBanEntryDTO, styler termstyle.Styler) error {
	if w == nil {
		return nil
	}
	prefix := sanitizeBTDisplayText(entry.Prefix)
	var details []string
	if rule := sanitizeBTDisplayText(entry.Rule); rule != "" {
		details = append(details, "rule: "+rule)
	} else if reason := sanitizeBTDisplayText(entry.Reason); reason != "" {
		details = append(details, "reason: "+reason)
	}
	if exp := sanitizeBTDisplayText(entry.ExpiresAt); exp != "" {
		details = append(details, "expires: "+exp)
	}
	if len(details) == 0 {
		_, err := fmt.Fprintf(w, "%s %s\n", styler.Success("Banned"), styler.Bold(prefix))
		return err
	}
	_, err := fmt.Fprintf(w, "%s %s (%s)\n", styler.Success("Banned"), styler.Bold(prefix), strings.Join(details, ", "))
	return err
}

func RenderBTBanRemoved(w io.Writer, prefix string, resp UnbanBTResponse, styler termstyle.Styler) error {
	if w == nil {
		return nil
	}
	cleanPrefix := sanitizeBTDisplayText(prefix)
	if !resp.Removed {
		_, err := fmt.Fprintf(w, "%s\n", styler.Muted("No active ban matched "+cleanPrefix))
		return err
	}
	_, err := fmt.Fprintf(w, "%s %s\n", styler.Success("Unbanned"), styler.Bold(cleanPrefix))
	return err
}

func RenderBTBansCleared(w io.Writer, resp ClearBTBansResponse, styler termstyle.Styler) error {
	if w == nil {
		return nil
	}
	if resp.Cleared <= 0 {
		_, err := fmt.Fprintln(w, styler.Muted("No active dynamic bans to clear."))
		return err
	}
	_, err := fmt.Fprintf(w, "%s %s active ban(s)\n", styler.Success("Cleared"), styler.Bold(strconv.Itoa(resp.Cleared)))
	return err
}

func RenderBTRulesRefreshed(w io.Writer, resp RefreshBTRulesResponse, styler termstyle.Styler) error {
	if w == nil {
		return nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s (CIDRs: %d, peer IDs: %d, clients: %d)\n\n",
		styler.Success("Refreshed BT anti-leech rules"), resp.SubscribedCIDRCount, resp.SubscribedPeerIDCount, resp.SubscribedClientNameCount)
	writeBTRuleSubscriptionsTable(&b, resp.RuleSubscriptions, styler)
	_, err := io.WriteString(w, b.String())
	return err
}

func writeBTBansSummary(b *strings.Builder, dto BTAntiLeechBansDTO, styler termstyle.Styler) {
	btStatus := styler.Muted("disabled")
	if dto.BTEnabled {
		btStatus = styler.Success("enabled")
	}
	alStatus := styler.Muted("disabled")
	if dto.AntiLeechEnabled {
		alStatus = styler.Success("enabled")
	}
	if mode := sanitizeBTDisplayText(dto.Mode); mode != "" {
		alStatus = fmt.Sprintf("%s (mode: %s)", alStatus, styler.Accent(mode))
	}
	fmt.Fprintf(b, "%s  %s\n%s  %s\n%s  static CIDRs: %d | subscribed: %d CIDRs, %d peer IDs, %d clients | stall-paused: %d\n",
		styler.Muted("BT Engine:  "), btStatus,
		styler.Muted("Anti-Leech: "), alStatus,
		styler.Muted("Rules:      "), dto.StaticBlockedCount, dto.SubscribedCIDRCount, dto.SubscribedPeerIDCount, dto.SubscribedClientNameCount, dto.StallPausedCount,
	)
}

func writeBTBansTable(b *strings.Builder, bans []BTBanEntryDTO, styler termstyle.Styler) {
	fmt.Fprintf(b, "%s\n", styler.Bold(fmt.Sprintf("Active Bans (%d):", len(bans))))
	if len(bans) == 0 {
		fmt.Fprintf(b, "  %s\n", styler.Muted("No active dynamic bans."))
		return
	}
	const (
		colPrefix, colSource, colReason, colRule, colPeer, colUploaded = 20, 8, 18, 18, 24, 10
	)
	header := fmt.Sprintf("%s %s %s %s %s %s  EXPIRES",
		padRight("PREFIX", colPrefix), padRight("SOURCE", colSource), padRight("REASON", colReason),
		padRight("RULE", colRule), padRight("PEER", colPeer), padLeft("UPLOADED", colUploaded))
	fmt.Fprintf(b, "%s\n", styler.Bold(header))

	for _, entry := range bans {
		fmt.Fprintf(b, "%s %s %s %s %s %s  %s\n",
			padRight(styler.Bold(defaultDash(sanitizeBTDisplayText(entry.Prefix))), colPrefix),
			padRight(defaultDash(sanitizeBTDisplayText(entry.Source)), colSource),
			padRight(defaultDash(sanitizeBTDisplayText(entry.Reason)), colReason),
			padRight(defaultDash(sanitizeBTDisplayText(entry.Rule)), colRule),
			padRight(formatBTBanPeer(entry.ClientName, entry.PeerID), colPeer),
			padLeft(FormatBytes(max(entry.UploadedBytes, 0)), colUploaded),
			styler.Muted(defaultDash(sanitizeBTDisplayText(entry.ExpiresAt))),
		)
	}
}

func writeBTRuleSubscriptionsTable(b *strings.Builder, subs []BTAntiLeechRuleSubscriptionDTO, styler termstyle.Styler) {
	fmt.Fprintf(b, "%s\n", styler.Bold(fmt.Sprintf("Rule Subscriptions (%d):", len(subs))))
	if len(subs) == 0 {
		fmt.Fprintf(b, "  %s\n", styler.Muted("No rule subscriptions configured."))
		return
	}
	const (
		colURL, colCIDRs, colPeerIDs, colClients = 36, 6, 8, 7
	)
	header := fmt.Sprintf("%s %s %s %s  STATUS",
		padRight("URL", colURL), padLeft("CIDRS", colCIDRs), padLeft("PEER_IDS", colPeerIDs), padLeft("CLIENTS", colClients))
	fmt.Fprintf(b, "%s\n", styler.Bold(header))

	for _, sub := range subs {
		fmt.Fprintf(b, "%s %s %s %s  %s\n",
			padRight(defaultDash(sanitizeBTDisplayURL(sub.URL)), colURL),
			padLeft(strconv.Itoa(sub.CIDRCount), colCIDRs),
			padLeft(strconv.Itoa(sub.PeerIDCount), colPeerIDs),
			padLeft(strconv.Itoa(sub.ClientNameCount), colClients),
			formatBTSubStatus(sub, styler),
		)
	}
}

func formatBTSubStatus(sub BTAntiLeechRuleSubscriptionDTO, styler termstyle.Styler) string {
	if lastErr := sanitizeBTDisplayText(sub.LastError); lastErr != "" {
		return styler.Error("error: " + lastErr)
	}
	successAt := sanitizeBTDisplayText(sub.LastSuccessAt)
	if sub.NotModified {
		if successAt != "" {
			return styler.Muted("not modified (" + successAt + ")")
		}
		return styler.Muted("not modified")
	}
	if successAt != "" {
		return styler.Success("ok") + " " + styler.Muted("("+successAt+")")
	}
	if attemptAt := sanitizeBTDisplayText(sub.LastAttemptAt); attemptAt != "" {
		return styler.Warn("pending") + " " + styler.Muted("("+attemptAt+")")
	}
	return styler.Muted("never synced")
}

func formatBTBanPeer(clientName, peerID string) string {
	client := sanitizeBTDisplayText(clientName)
	pid := sanitizeBTDisplayText(peerID)
	switch {
	case client != "" && pid != "":
		return client + " (" + pid + ")"
	case client != "":
		return client
	case pid != "":
		return pid
	default:
		return "-"
	}
}

func sanitizeBTDisplayText(raw string) string {
	if raw == "" {
		return ""
	}
	return strings.TrimSpace(replaceBTControlChars(termstyle.StripANSI(redact.Text(raw))))
}

func sanitizeBTDisplayURL(raw string) string {
	if raw == "" {
		return ""
	}
	return strings.TrimSpace(replaceBTControlChars(termstyle.StripANSI(redact.URL(raw))))
}

func replaceBTControlChars(s string) string {
	if !hasBTBanControlChars(s) {
		return s
	}
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
}

func defaultDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
