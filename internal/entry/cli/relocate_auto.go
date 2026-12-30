package cli

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/internal/termstyle"
)

const (
	// MaxAPIRelocateFileBytes bounds --rule-file and --sample-file reads to Native API v1's 4 MiB body ceiling.
	MaxAPIRelocateFileBytes = 4 << 20
	maxRelocateHints        = 64
)

//kakera:failclosed
type RelocateActionKind uint8

const (
	RelocateActionInvalid RelocateActionKind = iota
	RelocateActionMove
	RelocateActionStatus
	RelocateActionRun
	RelocateActionTest
	RelocateActionHistory
)

func (k RelocateActionKind) IsValid() bool {
	return k >= RelocateActionMove && k <= RelocateActionHistory
}

func (k RelocateActionKind) String() string {
	switch k {
	case RelocateActionMove:
		return "move"
	case RelocateActionStatus:
		return "status"
	case RelocateActionRun:
		return "run"
	case RelocateActionTest:
		return "test"
	case RelocateActionHistory:
		return "history"
	default:
		return "invalid"
	}
}

func parseRelocateSubActionArgs(action RelocateActionKind, rest []string) (ParsedCommand, error) {
	f := RelocateFlags{Action: action}
	var deferred clientDeferredErrs
	fs := flag.NewFlagSet("relocate "+action.String(), flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	registerClientFlags(fs, &f.Client, &deferred)

	switch action {
	case RelocateActionStatus:
		// Client flags only.
	case RelocateActionRun:
		fs.Var(&optAutomationIdentFlag{dst: &f.RuleID, field: "rule_id"}, "rule", "target relocate rule ID")
		fs.Var(&optTaskIDFlag{dst: &f.TaskID}, "task", "target 16-hex task ID")
		fs.Var(&relocateHintListFlag{dst: &f.Hints}, "hint", "candidate target directory hint (repeatable)")
		fs.BoolVar(&f.DryRun, "dry-run", false, "evaluate without modifying tasks")
	case RelocateActionTest:
		fs.Var(&optAutomationIdentFlag{dst: &f.RuleID, field: "rule_id"}, "rule", "saved relocate rule ID to test")
		fs.Var(&optRelocateFilePathFlag{dst: &f.RuleFile, field: "rule-file"}, "rule-file", "path to draft relocate rule JSON file")
		fs.Var(&optTaskIDFlag{dst: &f.TaskID}, "task", "target 16-hex task ID")
		fs.Var(&relocateHintListFlag{dst: &f.Hints}, "hint", "candidate target directory hint (repeatable)")
		fs.Var(&optRelocateFilePathFlag{dst: &f.SampleFile, field: "sample-file"}, "sample-file", "path to offline JSON/NDJSON sample file")
	case RelocateActionHistory:
		fs.Var(&optAutomationIdentFlag{dst: &f.RuleID, field: "rule_id"}, "rule", "filter by relocate rule ID")
		fs.Var(&optTaskIDFlag{dst: &f.TaskID}, "task", "filter by 16-hex task ID")
		fs.Var(&optRelocateHistoryActionFlag{dst: &f.HistoryAct}, "action", "filter by history action")
		fs.Var(&optIntFlag{dst: &f.Limit, min: 1, max: maxAutomationPageLimit}, "limit", "maximum history items to return")
		fs.Var(&optIntFlag{dst: &f.Offset, min: 0, max: maxListOffset}, "offset", "pagination offset")
	default:
		return ParsedCommand{Kind: CommandInvalid}, fmt.Errorf("%w: invalid relocate action %q", ErrInvalidArgs, action.String())
	}

	posArgs, helpRequested, err := parseClientFlagSet(fs, rest, &deferred)
	if err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	if helpRequested {
		return ParsedCommand{Kind: CommandHelp, HelpTopic: "relocate"}, nil
	}
	if len(posArgs) > 0 {
		return ParsedCommand{Kind: CommandInvalid}, fmt.Errorf(
			"%w: unexpected positional argument %q for relocate %s",
			ErrInvalidArgs,
			redactFlagError(posArgs[0]),
			action.String(),
		)
	}
	if action == RelocateActionTest {
		if err := validateRelocateTestFlags(f); err != nil {
			return ParsedCommand{Kind: CommandInvalid}, err
		}
	}
	return ParsedCommand{Kind: CommandRelocate, Relocate: f}, nil
}

func validateRelocateTestFlags(f RelocateFlags) error {
	hasRule := f.RuleID.IsSome()
	hasRuleFile := f.RuleFile.IsSome()
	if hasRule && hasRuleFile {
		return fmt.Errorf("%w: --rule and --rule-file are mutually exclusive", ErrInvalidFlag)
	}
	if !hasRule && !hasRuleFile {
		return fmt.Errorf("%w: relocate test requires either --rule or --rule-file", ErrInvalidFlag)
	}
	return nil
}

func runRelocateAutoCommand(
	ctx context.Context,
	client *APIClient,
	f RelocateFlags,
	jsonMode bool,
	readFile func(path string, maxBytes int64) ([]byte, error),
	out io.Writer,
	styler termstyle.Styler,
) error {
	switch f.Action {
	case RelocateActionStatus:
		status, err := client.GetRelocateStatus(ctx)
		if err != nil {
			return err
		}
		return renderJSONOr(out, jsonMode, status, func() error {
			return RenderRelocateStatus(out, status, styler)
		})
	case RelocateActionRun:
		res, err := client.ReconcileRelocate(ctx, RelocateReconcileRequest{
			RuleID: f.RuleID.OrElse(""),
			TaskID: f.TaskID.OrElse(""),
			DryRun: f.DryRun,
			Hints:  slices.Clone(f.Hints),
		})
		if err != nil {
			return err
		}
		return renderJSONOr(out, jsonMode, res, func() error {
			return RenderRelocateReconcileResult(out, res, styler)
		})
	case RelocateActionTest:
		return runRelocateTestCommand(ctx, client, f, jsonMode, readFile, out, styler)
	case RelocateActionHistory:
		page, err := client.ListRelocateHistory(ctx, RelocateHistoryQuery{
			RuleID: f.RuleID.OrElse(""),
			TaskID: f.TaskID.OrElse(""),
			Action: f.HistoryAct.OrElse(""),
			Limit:  f.Limit.OrElse(0),
			Offset: f.Offset.OrElse(0),
		})
		if err != nil {
			return err
		}
		return renderJSONOr(out, jsonMode, page, func() error {
			return RenderRelocateHistory(out, page, styler)
		})
	default:
		return fmt.Errorf("%w: invalid relocate action %q", ErrInvalidArgs, f.Action.String())
	}
}

func runRelocateTestCommand(
	ctx context.Context,
	client *APIClient,
	f RelocateFlags,
	jsonMode bool,
	readFile func(path string, maxBytes int64) ([]byte, error),
	out io.Writer,
	styler termstyle.Styler,
) error {
	req := RelocateTestRequest{
		RuleID: f.RuleID.OrElse(""),
		TaskID: f.TaskID.OrElse(""),
		Hints:  slices.Clone(f.Hints),
	}
	if rulePath, ok := f.RuleFile.Get(); ok {
		rule, err := loadRelocateRuleFile(rulePath, readFile)
		if err != nil {
			return err
		}
		req.Rule = rule
	}
	if samplePath, ok := f.SampleFile.Get(); ok {
		sample, err := loadRelocateSampleFile(samplePath, readFile)
		if err != nil {
			return err
		}
		req.SampleResponse = sample
	}
	res, err := client.TestRelocateRule(ctx, req)
	if err != nil {
		return err
	}
	return renderJSONOr(out, jsonMode, res, func() error {
		return RenderRelocateTestResult(out, res, styler)
	})
}

func loadRelocateRuleFile(path string, readFile func(string, int64) ([]byte, error)) (*RelocateRuleConfigDTO, error) {
	raw, err := readRelocateBoundedFile(path, "rule", readFile)
	if err != nil {
		return nil, err
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, fmt.Errorf("%w: rule file %q must contain a JSON object", ErrInvalidArgs, redact.Text(path))
	}
	var rule RelocateRuleConfigDTO
	if err := jsonv2.Unmarshal(trimmed, &rule, jsonv2.RejectUnknownMembers(true)); err != nil {
		return nil, fmt.Errorf("%w: invalid rule JSON in %q: %s", ErrInvalidArgs, redact.Text(path), redact.Error(err))
	}
	if err := validateCLIAutomationIdent(rule.ID, "rule.id"); err != nil {
		return nil, err
	}
	if len(rule.Locators) == 0 {
		return nil, fmt.Errorf("%w: rule.locators must not be empty", ErrInvalidArgs)
	}
	return &rule, nil
}

func loadRelocateSampleFile(path string, readFile func(string, int64) ([]byte, error)) (jsontext.Value, error) {
	raw, err := readRelocateBoundedFile(path, "sample", readFile)
	if err != nil {
		return nil, err
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("%w: sample file %q must not be empty", ErrInvalidArgs, redact.Text(path))
	}
	val := jsontext.Value(trimmed)
	if val.IsValid() {
		if bytes.Equal(trimmed, []byte("null")) {
			return nil, fmt.Errorf("%w: sample file %q must not be null", ErrInvalidArgs, redact.Text(path))
		}
		if trimmed[0] == '"' {
			var text string
			if err := jsonv2.Unmarshal(trimmed, &text); err != nil || strings.TrimSpace(text) == "" {
				return nil, fmt.Errorf("%w: sample file %q must not be an empty JSON string", ErrInvalidArgs, redact.Text(path))
			}
			if strings.IndexByte(text, 0) >= 0 {
				return nil, fmt.Errorf("%w: sample file %q must not contain NUL bytes", ErrInvalidArgs, redact.Text(path))
			}
		}
		return jsontext.Value(bytes.Clone(trimmed)), nil
	}
	if !isValidNDJSONBytes(raw) {
		return nil, fmt.Errorf("%w: sample file %q must contain valid JSON or NDJSON", ErrInvalidArgs, redact.Text(path))
	}
	encoded, err := jsonv2.Marshal(string(raw))
	if err != nil {
		return nil, fmt.Errorf("%w: encode sample file %q: %s", ErrInvalidArgs, redact.Text(path), redact.Error(err))
	}
	return jsontext.Value(encoded), nil
}

func readRelocateBoundedFile(path, label string, readFile func(string, int64) ([]byte, error)) ([]byte, error) {
	if readFile == nil {
		return nil, fmt.Errorf("%w: file reader is not configured for relocate test", ErrInvalidAPIConfig)
	}
	raw, err := readFile(path, MaxAPIRelocateFileBytes)
	if err != nil {
		return nil, fmt.Errorf("read %s file %q: %w", label, redact.Text(path), err)
	}
	if int64(len(raw)) > MaxAPIRelocateFileBytes {
		return nil, fmt.Errorf("%w: %s file %q exceeds %d bytes", ErrFileTooLarge, label, redact.Text(path), MaxAPIRelocateFileBytes)
	}
	if bytes.IndexByte(raw, 0) >= 0 {
		return nil, fmt.Errorf("%w: %s file %q must not contain NUL bytes", ErrInvalidArgs, label, redact.Text(path))
	}
	return raw, nil
}

func isValidNDJSONBytes(raw []byte) bool {
	count := 0
	for line := range bytes.SplitSeq(raw, []byte{'\n'}) {
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			continue
		}
		if !jsontext.Value(trimmed).IsValid() {
			return false
		}
		count++
	}
	return count > 0
}

func validateCLIRelocateHistoryAction(raw string) (string, error) {
	act := strings.ToLower(strings.TrimSpace(raw))
	switch act {
	case "relocated", "dry_run", "ambiguous", "settling", "error":
		return act, nil
	default:
		return "", fmt.Errorf(
			"%w: invalid relocate history action %q (expected relocated, dry_run, ambiguous, settling, or error)",
			ErrInvalidArgs,
			redactFlagError(raw),
		)
	}
}

func validateCLIRelocateHints(hints []string) error {
	if len(hints) > maxRelocateHints {
		return fmt.Errorf("%w: hints exceeds maximum of %d entries", ErrInvalidArgs, maxRelocateHints)
	}
	for i, h := range hints {
		if h == "" || strings.TrimSpace(h) != h || hasAutomationASCIICtrl(h) {
			return fmt.Errorf("%w: hints[%d] must be non-empty, trimmed, and free of control characters", ErrInvalidArgs, i)
		}
	}
	return nil
}

func validateCLIRelocateReconcileRequest(req *RelocateReconcileRequest) error {
	if req.RuleID != "" {
		if err := validateCLIAutomationIdent(req.RuleID, "rule_id"); err != nil {
			return err
		}
	}
	if req.TaskID != "" {
		cleanID, err := parseCLIValidTaskID(req.TaskID)
		if err != nil {
			return err
		}
		req.TaskID = cleanID
	}
	return validateCLIRelocateHints(req.Hints)
}

func validateCLIRelocateTestRequest(req *RelocateTestRequest) error {
	hasRuleID := req.RuleID != ""
	hasRule := req.Rule != nil
	if hasRuleID == hasRule {
		return fmt.Errorf("%w: provide exactly one of rule_id or rule", ErrInvalidArgs)
	}
	if hasRuleID {
		if err := validateCLIAutomationIdent(req.RuleID, "rule_id"); err != nil {
			return err
		}
	} else {
		if err := validateCLIAutomationIdent(req.Rule.ID, "rule.id"); err != nil {
			return err
		}
		if len(req.Rule.Locators) == 0 {
			return fmt.Errorf("%w: rule.locators must not be empty", ErrInvalidArgs)
		}
	}
	if req.TaskID != "" {
		cleanID, err := parseCLIValidTaskID(req.TaskID)
		if err != nil {
			return err
		}
		req.TaskID = cleanID
	}
	if err := validateCLIRelocateHints(req.Hints); err != nil {
		return err
	}
	if len(req.SampleResponse) > 0 {
		trimmed := bytes.TrimSpace(req.SampleResponse)
		if len(trimmed) == 0 || !req.SampleResponse.IsValid() {
			return fmt.Errorf("%w: invalid sample_response JSON", ErrInvalidArgs)
		}
	}
	return nil
}

type optTaskIDFlag struct {
	dst *algebraic.Option[string]
}

func (f *optTaskIDFlag) String() string {
	if f == nil || f.dst == nil {
		return ""
	}
	return f.dst.OrElse("")
}

func (f *optTaskIDFlag) Set(raw string) error {
	id, err := parseCLIValidTaskID(raw)
	if err != nil {
		return err
	}
	*f.dst = algebraic.Some(id)
	return nil
}

type relocateHintListFlag struct {
	dst *[]string
}

func (f *relocateHintListFlag) String() string {
	if f == nil || f.dst == nil {
		return ""
	}
	return strings.Join(*f.dst, ",")
}

func (f *relocateHintListFlag) Set(raw string) error {
	if raw == "" || strings.TrimSpace(raw) != raw || hasAutomationASCIICtrl(raw) {
		return errors.New("hint must be non-empty, trimmed, and free of control characters")
	}
	if len(*f.dst) >= maxRelocateHints {
		return fmt.Errorf("hint exceeds maximum of %d entries", maxRelocateHints)
	}
	*f.dst = append(*f.dst, raw)
	return nil
}

type optRelocateHistoryActionFlag struct {
	dst *algebraic.Option[string]
}

func (f *optRelocateHistoryActionFlag) String() string {
	if f == nil || f.dst == nil {
		return ""
	}
	return f.dst.OrElse("")
}

func (f *optRelocateHistoryActionFlag) Set(raw string) error {
	act, err := validateCLIRelocateHistoryAction(raw)
	if err != nil {
		return err
	}
	*f.dst = algebraic.Some(act)
	return nil
}

type optRelocateFilePathFlag struct {
	dst   *algebraic.Option[string]
	field string
}

func (f *optRelocateFilePathFlag) String() string {
	if f == nil || f.dst == nil {
		return ""
	}
	return f.dst.OrElse("")
}

func (f *optRelocateFilePathFlag) Set(raw string) error {
	if hasAutomationASCIICtrl(raw) {
		return fmt.Errorf("%s must not contain control characters", f.field)
	}
	if strings.TrimSpace(raw) == "" {
		return fmt.Errorf("%s must not be empty", f.field)
	}
	*f.dst = algebraic.Some(raw)
	return nil
}

func RenderRelocateStatus(w io.Writer, status RelocateStatusDTO, styler termstyle.Styler) error {
	if w == nil {
		return nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s  %s (relocate: %s, running: %t)\n",
		styler.Muted("Automation: "),
		formatEnabledBadge(status.Enabled, styler),
		formatEnabledBadge(status.RelocateEnabled, styler),
		status.Running,
	)
	fmt.Fprintf(&b, "%s  poll %s | debounce %s | settle %s | timeout %s | max resp %s | retention %dd | active rules %d\n",
		styler.Muted("Settings:   "),
		defaultDash(sanitizeAutomationDisplayText(status.PollInterval)),
		defaultDash(sanitizeAutomationDisplayText(status.EventDebounce)),
		defaultDash(sanitizeAutomationDisplayText(status.SettleDelay)),
		defaultDash(sanitizeAutomationDisplayText(status.HTTPTimeout)),
		FormatBytes(max(status.MaxResponseBytes, 0)),
		status.HistoryRetentionDays,
		status.RulesActive,
	)
	fmt.Fprintf(&b, "%s  runs %d | relocated %d | ambiguous %d | settling %d | errors %d\n",
		styler.Muted("Totals:     "),
		status.RunsTotal, status.RelocatedTotal, status.AmbiguousTotal, status.SettlingTotal, status.ErrorsTotal,
	)
	if last := sanitizeAutomationDisplayText(status.LastRunAt); last != "" {
		fmt.Fprintf(&b, "%s  %s\n", styler.Muted("Last Run:   "), last)
	}
	b.WriteByte('\n')
	writeRelocateRulesTable(&b, status.Rules, styler)
	_, err := io.WriteString(w, b.String())
	return err
}

func writeRelocateRulesTable(b *strings.Builder, rules []RelocateRuleStatusDTO, styler termstyle.Styler) {
	fmt.Fprintf(b, "%s\n", styler.Bold(fmt.Sprintf("Relocate Rules (%d):", len(rules))))
	if len(rules) == 0 {
		fmt.Fprintf(b, "  %s\n", styler.Muted("No relocate rules configured."))
		return
	}
	const colID, colState, colSrc, colVerify, colDry, colLocs, colCounts = 18, 9, 12, 11, 7, 5, 18
	header := padRight("ID", colID) + " " +
		padRight("STATE", colState) + " " +
		padRight("SOURCE", colSrc) + " " +
		padRight("VERIFY", colVerify) + " " +
		padRight("DRYRUN", colDry) + " " +
		padLeft("LOCS", colLocs) + " " +
		padRight("REL/AMB/SET/ERR", colCounts) + " LAST ERROR"
	fmt.Fprintf(b, "%s\n", styler.Bold(header))
	for _, r := range rules {
		counts := fmt.Sprintf("%d/%d/%d/%d", r.RelocatedTotal, r.AmbiguousTotal, r.SettlingTotal, r.ErrorsTotal)
		errCell := styler.Muted("-")
		if e := sanitizeAutomationDisplayText(r.LastError); e != "" {
			errCell = styler.Error(e)
		}
		fmt.Fprintf(b, "%s %s %s %s %s %s %s %s\n",
			padRight(styler.Bold(defaultDash(sanitizeAutomationDisplayText(r.ID))), colID),
			padRight(formatEnabledBadge(r.Enabled, styler), colState),
			padRight(defaultDash(sanitizeAutomationDisplayText(r.SourceCheck)), colSrc),
			padRight(defaultDash(sanitizeAutomationDisplayText(r.VerifyMode)), colVerify),
			padRight(strconv.FormatBool(r.DryRun), colDry),
			padLeft(strconv.Itoa(r.LocatorCount), colLocs),
			padRight(counts, colCounts),
			errCell,
		)
	}
}

func RenderRelocateReconcileResult(w io.Writer, res RelocateReconcileResultDTO, styler termstyle.Styler) error {
	if w == nil {
		return nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s (evaluated: %d, relocated: %d, dry_run: %d, ambiguous: %d, settling: %d, errors: %d)\n",
		styler.Success("Reconciled"),
		res.Evaluated, res.Relocated, res.DryRun, res.Ambiguous, res.Settling, res.Errors,
	)
	if len(res.Items) == 0 {
		fmt.Fprintf(&b, "  %s\n", styler.Muted("No tasks relocated or flagged."))
		_, err := io.WriteString(w, b.String())
		return err
	}
	const colAct, colRule, colTask, colLoc, colVerify = 11, 16, 10, 14, 11
	header := padRight("ACTION", colAct) + " " +
		padRight("RULE", colRule) + " " +
		padRight("TASK", colTask) + " " +
		padRight("LOCATOR", colLoc) + " " +
		padRight("VERIFY", colVerify) + " TARGET"
	b.WriteString(styler.Bold(header) + "\n")
	for _, it := range res.Items {
		target := sanitizeAutomationDisplayText(it.ToDir)
		if target == "" {
			target = sanitizeAutomationDisplayText(it.FromDir)
		}
		b.WriteString(padRight(formatRelocateActionBadge(it.Action, styler), colAct) + " " +
			padRight(defaultDash(sanitizeAutomationDisplayText(it.RuleID)), colRule) + " " +
			padRight(styler.Muted(defaultDash(ShortTaskID(sanitizeAutomationDisplayText(it.TaskID)))), colTask) + " " +
			padRight(formatRelocateLocatorRef(it.LocatorKind, it.LocatorIndex), colLoc) + " " +
			padRight(defaultDash(sanitizeAutomationDisplayText(it.VerifyMode)), colVerify) + " " +
			defaultDash(target) + "\n")
		writeRelocateDetailLine(&b, it.Action, it.Detail, styler)
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func RenderRelocateTestResult(w io.Writer, res RelocateTestResultDTO, styler termstyle.Styler) error {
	if w == nil {
		return nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s  %s (%d task(s))\n",
		styler.Bold("Relocate Test:"),
		defaultDash(sanitizeAutomationDisplayText(res.RuleID)),
		len(res.Tasks),
	)
	for _, w := range res.PreflightWarnings {
		writeRelocatePreflightWarning(&b, w, styler)
	}
	if len(res.Tasks) == 0 {
		fmt.Fprintf(&b, "  %s\n", styler.Muted("No tasks evaluated."))
		_, err := io.WriteString(w, b.String())
		return err
	}
	for _, tr := range res.Tasks {
		writeRelocateTestTaskTrace(&b, tr, styler)
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func writeRelocatePreflightWarning(b *strings.Builder, w RelocateTestPreflightWarningDTO, styler termstyle.Styler) {
	code := sanitizeAutomationDisplayText(w.Code)
	if code == "" {
		code = "preflight"
	}
	scope := code
	if w.LocatorIndex >= 0 {
		scope = fmt.Sprintf("%s @ locator#%d", code, w.LocatorIndex)
	}
	detail := defaultDash(sanitizeAutomationDisplayText(w.Detail))
	fmt.Fprintf(b, "  %s %s\n", styler.Warn("warn ["+scope+"]:"), detail)
}

func writeRelocateTestTaskTrace(b *strings.Builder, tr RelocateTestTaskTraceDTO, styler termstyle.Styler) {
	taskID := defaultDash(ShortTaskID(sanitizeAutomationDisplayText(tr.TaskID)))
	name := defaultDash(sanitizeAutomationDisplayText(tr.TaskName))
	fromDir := defaultDash(sanitizeAutomationDisplayText(tr.FromDir))
	fmt.Fprintf(b, "%s %s %s %s\n",
		formatRelocateDecisionBadge(tr.Decision, styler),
		styler.Muted(taskID),
		styler.Bold(name),
		styler.Muted("(from: "+fromDir+")"),
	)
	if !tr.Matched {
		reason := defaultDash(sanitizeAutomationDisplayText(tr.MatchReason))
		fmt.Fprintf(b, "  %s %s\n", styler.Muted("match:"), reason)
	} else {
		srcCheck := defaultDash(sanitizeAutomationDisplayText(tr.SourceCheck))
		fmt.Fprintf(b, "  %s ready=%t (%s)\n", styler.Muted("source:"), tr.SourceReady, srcCheck)
		if missing := sanitizeDisplaySlice(tr.MissingFiles); len(missing) > 0 {
			fmt.Fprintf(b, "  %s %s\n", styler.Muted("missing:"), strings.Join(missing, ", "))
		}
	}
	for _, loc := range tr.Locators {
		writeRelocateTestLocatorTrace(b, loc, styler)
	}
	if sel := sanitizeAutomationDisplayText(tr.SelectedDir); sel != "" {
		fmt.Fprintf(b, "  %s %s (verify: %s, action: %s)\n",
			styler.Success("selected:"),
			sel,
			defaultDash(sanitizeAutomationDisplayText(tr.VerifyMode)),
			defaultDash(sanitizeAutomationDisplayText(tr.Action)),
		)
	}
	if detail := sanitizeAutomationDisplayText(tr.Detail); detail != "" {
		fmt.Fprintf(b, "  %s %s\n", styler.Muted("detail:"), detail)
	}
}

func writeRelocateTestLocatorTrace(b *strings.Builder, loc RelocateTestLocatorTraceDTO, styler termstyle.Styler) {
	fmt.Fprintf(b, "  %s %s (extracted: %d, mapped: %d, candidates: %d)\n",
		styler.Muted("locator:"),
		formatRelocateLocatorRef(loc.Kind, loc.LocatorIndex),
		len(loc.Extracted), len(loc.Mapped), len(loc.Candidates),
	)
	if errMsg := sanitizeAutomationDisplayText(loc.Error); errMsg != "" {
		fmt.Fprintf(b, "    %s %s\n", styler.Error("error:"), errMsg)
	}
	for _, w := range sanitizeDisplaySlice(loc.Warnings) {
		fmt.Fprintf(b, "    %s %s\n", styler.Warn("warn:"), w)
	}
	for _, c := range loc.Candidates {
		verdict := styler.Warn("FAIL")
		if c.Verified {
			verdict = styler.Success("PASS")
		}
		dir := defaultDash(sanitizeAutomationDisplayText(c.Dir))
		if d := sanitizeAutomationDisplayText(c.Detail); d != "" {
			fmt.Fprintf(b, "    [%s] %s %s\n", verdict, dir, styler.Muted("("+d+")"))
		} else {
			fmt.Fprintf(b, "    [%s] %s\n", verdict, dir)
		}
	}
}

func RenderRelocateHistory(w io.Writer, page RelocateHistoryPageDTO, styler termstyle.Styler) error {
	if w == nil {
		return nil
	}
	if len(page.Items) == 0 {
		_, err := fmt.Fprintln(w, styler.Muted("No relocate history entries found."))
		return err
	}
	const colAct, colRule, colTask, colLoc, colVerify, colDir = 11, 16, 10, 14, 11, 28
	var b strings.Builder
	header := padRight("ACTION", colAct) + " " +
		padRight("RULE", colRule) + " " +
		padRight("TASK", colTask) + " " +
		padRight("LOCATOR", colLoc) + " " +
		padRight("VERIFY", colVerify) + " " +
		padRight("TO DIR", colDir) + " PROCESSED"
	b.WriteString(styler.Bold(header) + "\n")
	for _, item := range page.Items {
		target := sanitizeAutomationDisplayText(item.ToDir)
		if target == "" {
			target = sanitizeAutomationDisplayText(item.FromDir)
		}
		b.WriteString(padRight(formatRelocateActionBadge(item.Action, styler), colAct) + " " +
			padRight(defaultDash(sanitizeAutomationDisplayText(item.RuleID)), colRule) + " " +
			padRight(styler.Muted(defaultDash(ShortTaskID(sanitizeAutomationDisplayText(item.TaskID)))), colTask) + " " +
			padRight(formatRelocateLocatorRef(item.LocatorKind, item.LocatorIndex), colLoc) + " " +
			padRight(defaultDash(sanitizeAutomationDisplayText(item.VerifyMode)), colVerify) + " " +
			padRight(defaultDash(target), colDir) + " " +
			styler.Muted(defaultDash(sanitizeAutomationDisplayText(item.ProcessedAt))) + "\n")
		writeRelocateDetailLine(&b, item.Action, item.Detail, styler)
	}
	writePaginationFooter(&b, int64(len(page.Items)), page.Total, page.Offset, "relocate history entries", styler)
	_, err := io.WriteString(w, b.String())
	return err
}

func writeRelocateDetailLine(b *strings.Builder, action, detail string, styler termstyle.Styler) {
	msg := sanitizeAutomationDisplayText(detail)
	if msg == "" {
		return
	}
	if strings.EqualFold(strings.TrimSpace(action), "error") {
		fmt.Fprintf(b, "  %s %s\n", styler.Error("error:"), msg)
		return
	}
	fmt.Fprintf(b, "  %s %s\n", styler.Muted("detail:"), msg)
}

func formatRelocateLocatorRef(kind string, index int) string {
	k := sanitizeAutomationDisplayText(kind)
	if k == "" {
		return "-"
	}
	if index < 0 {
		return k
	}
	return fmt.Sprintf("%s#%d", k, index)
}

func formatRelocateActionBadge(raw string, styler termstyle.Styler) string {
	act := strings.ToLower(sanitizeAutomationDisplayText(raw))
	switch act {
	case "relocated":
		return styler.Success(act)
	case "dry_run":
		return styler.Info(act)
	case "ambiguous", "settling":
		return styler.Warn(act)
	case "error":
		return styler.Error(act)
	case "":
		return styler.Muted("-")
	default:
		return styler.Info(act)
	}
}

func formatRelocateDecisionBadge(raw string, styler termstyle.Styler) string {
	d := strings.ToLower(sanitizeAutomationDisplayText(raw))
	switch d {
	case "would_relocate":
		return styler.Success("[" + d + "]")
	case "ambiguous":
		return styler.Warn("[" + d + "]")
	case "error":
		return styler.Error("[" + d + "]")
	case "not_found", "skipped":
		return styler.Muted("[" + d + "]")
	case "":
		return styler.Muted("[-]")
	default:
		return styler.Info("[" + d + "]")
	}
}
