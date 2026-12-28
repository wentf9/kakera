package cli

import (
	"context"
	jsonv2 "encoding/json/v2"
	"flag"
	"fmt"
	"io"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/internal/termstyle"
)

//kakera:failclosed
type CategoryActionKind uint8

const (
	CategoryActionInvalid CategoryActionKind = iota
	CategoryActionList
	CategoryActionGet
	CategoryActionAdd
	CategoryActionSet
	CategoryActionRemove
	CategoryActionAssign
	CategoryActionClear
)

func (k CategoryActionKind) IsValid() bool {
	return k >= CategoryActionList && k <= CategoryActionClear
}

func (k CategoryActionKind) String() string {
	names := [...]string{"invalid", "ls", "get", "add", "set", "rm", "assign", "clear"}
	if int(k) < len(names) {
		return names[k]
	}
	return "invalid"
}

type CategoryFlags struct {
	Client           ClientFlags
	Action           CategoryActionKind
	Name             string
	ID               string
	Dir              algebraic.Option[string]
	TempDir          algebraic.Option[string]
	ProxyOverride    algebraic.Option[option.ProxyOverride]
	MaxDownloadLimit algebraic.Option[option.ByteRate]
	MaxUploadLimit   algebraic.Option[option.ByteRate]
	SeedRatio        algebraic.Option[float64]
	SeedTime         algebraic.Option[option.SeedTime]
	BTSequential     algebraic.Option[bool]
	Options          option.CategoryOptions
	ClearKeys        []string
}

func FormatCategoryUsage(progName string) string {
	p := normalizeProgName(progName)
	var b strings.Builder
	fmt.Fprintf(&b, "Usage:\n  %s category [ls] [flags]\n  %s category get|add|set|rm [flags] <name>\n  %s category assign [flags] <id> <name>\n  %s category clear [flags] <id>\n\n", p, p, p, p)
	b.WriteString("Rule Flags (add, set):\n" +
		"  -d, --dir <path>                 Category target directory (absolute or relative subpath)\n" +
		"      --temp-dir <path>            Category temporary directory\n" +
		"      --proxy-override <spec>      Category proxy override (\"direct\" or proxy URL)\n" +
		"      --max-download-limit <rate>  Per-task download speed limit (e.g. 5M, 0)\n" +
		"      --max-upload-limit <rate>    Per-task upload speed limit (e.g. 2M, 0)\n" +
		"      --seed-ratio <ratio>         Seed ratio limit (>= 0; 0 disables)\n" +
		"      --seed-time <duration>       Minimum seeding duration (e.g. 0s, 30m, unlimited)\n" +
		"      --bt-sequential[=true|false] Download BitTorrent pieces sequentially\n" +
		"      --option <key=val>           Additional category-scope option (repeatable)\n" +
		"      --clear <key[,key...]>       Clear category option(s) back to unset (set only)\n\n" +
		"Client Flags:\n")
	appendClientFlagsUsage(&b, "category")
	return b.String()
}

func parseCategoryArgs(args []string) (ParsedCommand, error) {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		if len(args) > 0 && isHelpFlag(args[0]) {
			return ParsedCommand{Kind: CommandHelp, HelpTopic: "category"}, nil
		}
		return parseCategoryActionArgs(CategoryActionList, args)
	}
	aliases := map[string]CategoryActionKind{
		"ls": CategoryActionList, "list": CategoryActionList,
		"get": CategoryActionGet, "show": CategoryActionGet,
		"add": CategoryActionAdd, "create": CategoryActionAdd,
		"set": CategoryActionSet, "edit": CategoryActionSet, "patch": CategoryActionSet,
		"rm": CategoryActionRemove, "del": CategoryActionRemove, "delete": CategoryActionRemove,
		"assign": CategoryActionAssign, "clear": CategoryActionClear,
	}
	action, ok := aliases[strings.ToLower(strings.TrimSpace(args[0]))]
	if !ok {
		return ParsedCommand{Kind: CommandInvalid}, fmt.Errorf("%w: unknown category action %q", ErrInvalidArgs, redactFlagError(args[0]))
	}
	return parseCategoryActionArgs(action, args[1:])
}

func parseCategoryActionArgs(action CategoryActionKind, rest []string) (ParsedCommand, error) {
	flags := CategoryFlags{Action: action}
	var deferred clientDeferredErrs
	fs := flag.NewFlagSet("category "+action.String(), flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	registerClientFlags(fs, &flags.Client, &deferred)

	var optErr error
	var optSeen map[string]bool
	if action == CategoryActionAdd || action == CategoryActionSet {
		optSeen = make(map[string]bool)
		registerCategoryRuleFlags(fs, &flags, &deferred, optSeen, &optErr, action == CategoryActionSet)
	}
	posArgs, helpRequested, err := parseClientFlagSet(fs, rest, &deferred)
	if err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	if helpRequested {
		return ParsedCommand{Kind: CommandHelp, HelpTopic: "category"}, nil
	}
	if optErr != nil {
		return ParsedCommand{Kind: CommandInvalid}, optErr
	}
	if err := validateCategoryActionPosArgs(&flags, posArgs); err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	if err := validateCategoryRuleConflicts(&flags, optSeen); err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	return ParsedCommand{Kind: CommandCategory, Category: flags}, nil
}

func registerCategoryRuleFlags(
	fs *flag.FlagSet,
	flags *CategoryFlags,
	deferred *clientDeferredErrs,
	optSeen map[string]bool,
	optErr *error,
	allowClear bool,
) {
	dirFlag := &optStringFlag{dst: &flags.Dir}
	fs.Var(dirFlag, "dir", "category download directory")
	fs.Var(dirFlag, "d", "shorthand for --dir")
	fs.Var(&optStringFlag{dst: &flags.TempDir}, "temp-dir", "category temporary directory")
	fs.Var(&optProxyOverrideFlag{dst: &flags.ProxyOverride, deferredErr: &deferred.proxyErr}, "proxy-override", "category proxy override")
	fs.Var(&optByteRateFlag{dst: &flags.MaxDownloadLimit}, "max-download-limit", "per-task download speed limit")
	fs.Var(&optByteRateFlag{dst: &flags.MaxUploadLimit}, "max-upload-limit", "per-task upload speed limit")
	fs.Var(&optNonNegFloatFlag{dst: &flags.SeedRatio}, "seed-ratio", "seed ratio limit")
	fs.Var(&optSeedTimeFlag{dst: &flags.SeedTime}, "seed-time", "minimum seeding duration")
	fs.Var(&optBoolFlag{dst: &flags.BTSequential}, "bt-sequential", "download BitTorrent pieces sequentially")
	fs.Var(&categoryOptionKVFlag{dst: &flags.Options, seen: optSeen, deferredErr: optErr}, "option", "additional category option key=val")
	if allowClear {
		fs.Var(&categoryClearKeysFlag{dst: &flags.ClearKeys}, "clear", "clear option key(s) back to unset")
	}
}

func validateCategoryActionPosArgs(flags *CategoryFlags, posArgs []string) error {
	switch flags.Action {
	case CategoryActionList:
		if len(posArgs) > 0 {
			return fmt.Errorf("%w: unexpected argument %q for category ls", ErrInvalidArgs, redactFlagError(posArgs[0]))
		}
	case CategoryActionGet, CategoryActionAdd, CategoryActionSet, CategoryActionRemove:
		if len(posArgs) != 1 {
			return fmt.Errorf("%w: category %s requires <name>", ErrInvalidArgs, flags.Action.String())
		}
		cat, err := parseCLICategoryName(posArgs[0])
		if err != nil {
			return err
		}
		flags.Name = cat.String()
	case CategoryActionAssign:
		if len(posArgs) != 2 {
			return fmt.Errorf("%w: category assign requires <id> <name>", ErrInvalidArgs)
		}
		id, err := parseCLIValidTaskID(posArgs[0])
		if err != nil {
			return err
		}
		cat, err := parseCLICategoryName(posArgs[1])
		if err != nil {
			return err
		}
		flags.ID, flags.Name = id, cat.String()
	case CategoryActionClear:
		id, err := validateSingleTaskIDArg("category clear", posArgs)
		if err != nil {
			return err
		}
		flags.ID = id
	default:
		return fmt.Errorf("%w: invalid category action", ErrInvalidArgs)
	}
	return nil
}

func validateCategoryRuleConflicts(flags *CategoryFlags, optSeen map[string]bool) error {
	if flags.Action != CategoryActionAdd && flags.Action != CategoryActionSet {
		return nil
	}
	setKeys := map[string]bool{}
	for k, present := range map[string]bool{
		option.KeyDir:                flags.Dir.IsSome(),
		option.KeyTempDir:            flags.TempDir.IsSome(),
		option.KeyProxyOverride:      flags.ProxyOverride.IsSome(),
		option.KeyMaxDownloadLimit:   flags.MaxDownloadLimit.IsSome(),
		option.KeyMaxUploadLimit:     flags.MaxUploadLimit.IsSome(),
		option.KeySeedRatio:          flags.SeedRatio.IsSome(),
		option.KeySeedTime:           flags.SeedTime.IsSome(),
		option.KeySequentialDownload: flags.BTSequential.IsSome(),
	} {
		if present {
			setKeys[k] = true
		}
	}
	for k := range optSeen {
		if setKeys[k] {
			return fmt.Errorf("%w: option %q specified both as flag and via --option", ErrInvalidFlag, k)
		}
		setKeys[k] = true
	}
	for _, ck := range flags.ClearKeys {
		if setKeys[ck] {
			return fmt.Errorf("%w: option %q cannot be both set and cleared", ErrInvalidFlag, ck)
		}
	}
	if flags.Action == CategoryActionSet && len(setKeys) == 0 && len(flags.ClearKeys) == 0 {
		return fmt.Errorf("%w: category set requires at least one rule flag, --option, or --clear", ErrInvalidFlag)
	}
	merged := buildCategoryOptions(*flags)
	if err := merged.Validate(); err != nil {
		return fmt.Errorf("%w: %s", ErrInvalidFlag, redactFlagError(err.Error()))
	}
	return nil
}

func renderJSONOr(out io.Writer, jsonMode bool, payload any, render func() error) error {
	if jsonMode {
		return RenderJSON(out, payload)
	}
	return render()
}

func runCategoryCommand(ctx context.Context, client *APIClient, flags CategoryFlags, jsonMode bool, out io.Writer, styler termstyle.Styler) error {
	switch flags.Action {
	case CategoryActionList:
		list, err := client.ListCategories(ctx)
		if err != nil {
			return err
		}
		return renderJSONOr(out, jsonMode, list, func() error { return RenderCategoryList(out, list, styler) })
	case CategoryActionGet, CategoryActionAdd, CategoryActionSet:
		return runCategoryDetailAction(ctx, client, flags, jsonMode, out, styler)
	case CategoryActionRemove:
		res, err := client.DeleteCategory(ctx, flags.Name)
		if err != nil {
			return err
		}
		return renderJSONOr(out, jsonMode, res, func() error {
			_, err := fmt.Fprintf(out, "%s category %s (%d task(s) updated)\n", styler.Success("Deleted"), styler.Bold(flags.Name), res.AffectedTasks)
			return err
		})
	case CategoryActionAssign, CategoryActionClear:
		catOpt := algebraic.None[string]()
		msg := fmt.Sprintf("%s category on %s\n", styler.Success("Cleared"), styler.Bold(flags.ID))
		if flags.Action == CategoryActionAssign {
			catOpt = algebraic.Some(flags.Name)
			msg = fmt.Sprintf("%s category %s to %s\n", styler.Success("Assigned"), styler.Bold(flags.Name), styler.Bold(flags.ID))
		}
		updated, err := client.SetTaskCategory(ctx, flags.ID, catOpt)
		if err != nil {
			return err
		}
		return renderJSONOr(out, jsonMode, updated, func() error { _, err := io.WriteString(out, msg); return err })
	default:
		return fmt.Errorf("%w: invalid category action", ErrInvalidArgs)
	}
}

func runCategoryDetailAction(ctx context.Context, client *APIClient, flags CategoryFlags, jsonMode bool, out io.Writer, styler termstyle.Styler) error {
	var (
		cat CategoryDTO
		err error
	)
	switch flags.Action {
	case CategoryActionGet:
		cat, err = client.GetCategory(ctx, flags.Name)
	case CategoryActionAdd:
		cat, err = client.CreateCategory(ctx, buildCategoryUpsertRequest(flags))
	case CategoryActionSet:
		cat, err = client.PatchCategory(ctx, flags.Name, PatchCategoryRequest{
			Options: buildCategoryOptionsPatch(flags),
		})
	}
	if err != nil {
		return err
	}
	return renderJSONOr(out, jsonMode, cat, func() error { return RenderCategoryDetail(out, cat, styler) })
}

func optValPtr[T any](o algebraic.Option[T]) *T {
	if v, ok := o.Get(); ok {
		return &v
	}
	return nil
}

func buildCategoryOptions(flags CategoryFlags) option.CategoryOptions {
	opts := flags.Options.Clone()
	if flags.Dir.IsSome() {
		opts.Dir = flags.Dir
	}
	if flags.TempDir.IsSome() {
		opts.TempDir = flags.TempDir
	}
	if flags.ProxyOverride.IsSome() {
		opts.ProxyOverride = flags.ProxyOverride
	}
	if flags.MaxDownloadLimit.IsSome() {
		opts.MaxDownloadLimit = flags.MaxDownloadLimit
	}
	if flags.MaxUploadLimit.IsSome() {
		opts.MaxUploadLimit = flags.MaxUploadLimit
	}
	if flags.SeedRatio.IsSome() {
		opts.SeedRatio = flags.SeedRatio
	}
	if flags.SeedTime.IsSome() {
		opts.SeedTime = flags.SeedTime
	}
	if flags.BTSequential.IsSome() {
		opts.SequentialDownload = flags.BTSequential
	}
	return opts
}

func buildCategoryUpsertRequest(flags CategoryFlags) UpsertCategoryRequest {
	return UpsertCategoryRequest{
		Name:    flags.Name,
		Options: buildCategoryOptions(flags),
	}
}

func optionToPatch[T any](opt algebraic.Option[T]) algebraic.Patch[T] {
	if v, ok := opt.Get(); ok {
		return algebraic.SetPatch(v)
	}
	return algebraic.UnsetPatch[T]()
}

func buildCategoryOptionsPatch(flags CategoryFlags) option.CategoryOptionsPatch {
	opts := buildCategoryOptions(flags)
	patch := option.CategoryOptionsPatch{
		Dir:                    optionToPatch(opts.Dir),
		TempDir:                optionToPatch(opts.TempDir),
		ProxyOverride:          optionToPatch(opts.ProxyOverride),
		MaxConnectionPerServer: optionToPatch(opts.MaxConnectionPerServer),
		Split:                  optionToPatch(opts.Split),
		MinSplitSize:           optionToPatch(opts.MinSplitSize),
		MaxDownloadLimit:       optionToPatch(opts.MaxDownloadLimit),
		MaxUploadLimit:         optionToPatch(opts.MaxUploadLimit),
		Header:                 optionToPatch(opts.Header),
		UserAgent:              optionToPatch(opts.UserAgent),
		Referer:                optionToPatch(opts.Referer),
		SeedRatio:              optionToPatch(opts.SeedRatio),
		SeedTime:               optionToPatch(opts.SeedTime),
		MaxTries:               optionToPatch(opts.MaxTries),
		RetryWait:              optionToPatch(opts.RetryWait),
		Timeout:                optionToPatch(opts.Timeout),
		ConnectTimeout:         optionToPatch(opts.ConnectTimeout),
		LowestSpeedLimit:       optionToPatch(opts.LowestSpeedLimit),
		AutoFileRenaming:       optionToPatch(opts.AutoFileRenaming),
		AllowOverwrite:         optionToPatch(opts.AllowOverwrite),
		Continue:               optionToPatch(opts.Continue),
		CheckCertificate:       optionToPatch(opts.CheckCertificate),
		SequentialDownload:     optionToPatch(opts.SequentialDownload),
	}
	for _, key := range flags.ClearKeys {
		clearCategoryPatchField(&patch, key)
	}
	return patch
}

func clearCategoryPatchField(p *option.CategoryOptionsPatch, key string) {
	switch key {
	case option.KeyDir:
		p.Dir = algebraic.ClearPatch[string]()
	case option.KeyTempDir:
		p.TempDir = algebraic.ClearPatch[string]()
	case option.KeyProxyOverride:
		p.ProxyOverride = algebraic.ClearPatch[option.ProxyOverride]()
	case option.KeyMaxConnectionPerServer:
		p.MaxConnectionPerServer = algebraic.ClearPatch[int]()
	case option.KeySplit:
		p.Split = algebraic.ClearPatch[int]()
	case option.KeyMinSplitSize:
		p.MinSplitSize = algebraic.ClearPatch[option.ByteSize]()
	case option.KeyMaxDownloadLimit:
		p.MaxDownloadLimit = algebraic.ClearPatch[option.ByteRate]()
	case option.KeyMaxUploadLimit:
		p.MaxUploadLimit = algebraic.ClearPatch[option.ByteRate]()
	case option.KeyHeader:
		p.Header = algebraic.ClearPatch[[]string]()
	case option.KeyUserAgent:
		p.UserAgent = algebraic.ClearPatch[string]()
	case option.KeyReferer:
		p.Referer = algebraic.ClearPatch[string]()
	case option.KeySeedRatio:
		p.SeedRatio = algebraic.ClearPatch[float64]()
	case option.KeySeedTime:
		p.SeedTime = algebraic.ClearPatch[option.SeedTime]()
	case option.KeyMaxTries:
		p.MaxTries = algebraic.ClearPatch[int]()
	case option.KeyRetryWait:
		p.RetryWait = algebraic.ClearPatch[algebraic.Duration]()
	case option.KeyTimeout:
		p.Timeout = algebraic.ClearPatch[algebraic.Duration]()
	case option.KeyConnectTimeout:
		p.ConnectTimeout = algebraic.ClearPatch[algebraic.Duration]()
	case option.KeyLowestSpeedLimit:
		p.LowestSpeedLimit = algebraic.ClearPatch[option.ByteRate]()
	case option.KeyAutoFileRenaming:
		p.AutoFileRenaming = algebraic.ClearPatch[bool]()
	case option.KeyAllowOverwrite:
		p.AllowOverwrite = algebraic.ClearPatch[bool]()
	case option.KeyContinue:
		p.Continue = algebraic.ClearPatch[bool]()
	case option.KeyCheckCertificate:
		p.CheckCertificate = algebraic.ClearPatch[bool]()
	case option.KeySequentialDownload:
		p.SequentialDownload = algebraic.ClearPatch[bool]()
	}
}

func RenderCategoryList(w io.Writer, list CategoryListDTO, styler termstyle.Styler) error {
	if w == nil {
		return nil
	}
	if len(list.Items) == 0 {
		_, err := fmt.Fprintln(w, styler.Muted("No categories found."))
		return err
	}
	const colName, colDir, colLimit, colRatio, colTime, colTasks = 18, 22, 11, 10, 10, 6
	var b strings.Builder
	hdr := padRight("NAME", colName) + " " + padRight("DIR", colDir) + " " +
		padLeft("DL LIMIT", colLimit) + " " + padLeft("UL LIMIT", colLimit) + " " +
		padLeft("SEED RATIO", colRatio) + " " + padLeft("SEED TIME", colTime) + " " + padLeft("TASKS", colTasks)
	b.WriteString(styler.Bold(hdr) + "\n")
	for _, item := range list.Items {
		b.WriteString(padRight(redact.Text(item.Name), colName) + " " +
			padRight(optStrOrDash(item.Options.Dir), colDir) + " " +
			padLeft(optStringerOrDash(item.Options.MaxDownloadLimit), colLimit) + " " +
			padLeft(optStringerOrDash(item.Options.MaxUploadLimit), colLimit) + " " +
			padLeft(optFloatOrDash(item.Options.SeedRatio), colRatio) + " " +
			padLeft(optStringerOrDash(item.Options.SeedTime), colTime) + " " +
			padLeft(strconv.Itoa(item.TaskCount), colTasks) + "\n")
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func RenderCategoryDetail(w io.Writer, cat CategoryDTO, styler termstyle.Styler) error {
	if w == nil {
		return nil
	}
	redOpts := cat.Options.Redacted()
	var b strings.Builder
	fmt.Fprintf(&b, "%s  %s\n", styler.Bold("Category:"), redact.Text(cat.Name))
	for _, row := range [][2]string{
		{"Tasks:       ", strconv.Itoa(cat.TaskCount)},
		{"Dir:         ", optStrOrDash(redOpts.Dir)},
		{"Temp Dir:    ", optStrOrDash(redOpts.TempDir)},
		{"DL Limit:    ", optStringerOrDash(redOpts.MaxDownloadLimit)},
		{"UL Limit:    ", optStringerOrDash(redOpts.MaxUploadLimit)},
		{"Seed Ratio:  ", optFloatOrDash(redOpts.SeedRatio)},
		{"Seed Time:   ", optStringerOrDash(redOpts.SeedTime)},
	} {
		fmt.Fprintf(&b, "%s  %s\n", styler.Muted(row[0]), row[1])
	}
	if seq, ok := redOpts.SequentialDownload.Get(); ok {
		fmt.Fprintf(&b, "%s  %t\n", styler.Muted("BT Seq:      "), seq)
	}
	if proxy, ok := redOpts.ProxyOverride.Get(); ok {
		fmt.Fprintf(&b, "%s  %s\n", styler.Muted("Proxy:       "), redact.Text(proxy))
	}
	extraOpts := extractExtraCategoryOptionsMap(redOpts)
	if len(extraOpts) > 0 {
		fmt.Fprintf(&b, "%s\n", styler.Bold("Options:"))
		for _, k := range slices.Sorted(maps.Keys(extraOpts)) {
			fmt.Fprintf(&b, "  %s = %s\n", redact.Text(k), formatGenericDisplayValue(extraOpts[k]))
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func extractExtraCategoryOptionsMap(redOpts CategoryOptionsViewDTO) map[string]any {
	raw, err := jsonv2.Marshal(redOpts)
	if err != nil {
		return nil
	}
	var m map[string]any
	if err := jsonv2.Unmarshal(raw, &m); err != nil {
		return nil
	}
	for _, primary := range []string{
		option.KeyDir, option.KeyTempDir, option.KeyProxyOverride,
		option.KeyMaxDownloadLimit, option.KeyMaxUploadLimit,
		option.KeySeedRatio, option.KeySeedTime, option.KeySequentialDownload,
	} {
		delete(m, primary)
	}
	return m
}

func optStrOrDash(o algebraic.Option[string]) string {
	v, ok := o.Get()
	if !ok {
		return "-"
	}
	return redact.Text(v)
}

func optStringerOrDash[T fmt.Stringer](o algebraic.Option[T]) string {
	v, ok := o.Get()
	if !ok {
		return "-"
	}
	return redact.Text(v.String())
}

func optFloatOrDash(o algebraic.Option[float64]) string {
	v, ok := o.Get()
	if !ok {
		return "-"
	}
	return strconv.FormatFloat(v, 'f', -1, 64)
}

func normalizeCLICategoryKey(raw string) string {
	k := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(raw)), "-", "_")
	if k == "headers" {
		return option.KeyHeader
	}
	return k
}

type categoryOptionKVFlag struct {
	dst         *option.CategoryOptions
	seen        map[string]bool
	deferredErr *error
}

func (f *categoryOptionKVFlag) String() string { return "" }

func (f *categoryOptionKVFlag) Set(raw string) error {
	setErr := func(err error) {
		if f.deferredErr != nil && *f.deferredErr == nil {
			*f.deferredErr = err
		}
	}
	if strings.ContainsAny(raw, "\x00\r\n") {
		setErr(fmt.Errorf("%w: --option must not contain control characters", ErrInvalidFlag))
		return nil
	}
	rawKey, val, hasEq := strings.Cut(raw, "=")
	key := normalizeCLICategoryKey(rawKey)
	if !hasEq || key == "" {
		setErr(fmt.Errorf("%w: --option must use key=value format", ErrInvalidFlag))
		return nil
	}
	if !slices.Contains(option.CategoryKeys(), key) {
		setErr(fmt.Errorf("%w: option %q is not allowed in category scope", ErrInvalidFlag, redactFlagError(key)))
		return nil
	}
	if f.deferredErr != nil && *f.deferredErr != nil {
		return nil
	}
	if key != option.KeyHeader && f.seen[key] {
		setErr(fmt.Errorf("%w: duplicate --option key %q", ErrInvalidFlag, key))
		return nil
	}
	if err := applyCategoryOptionKV(f.dst, key, val); err != nil {
		setErr(fmt.Errorf("%w: --option %s: %s", ErrInvalidFlag, key, redactFlagError(err.Error())))
		return nil
	}
	f.seen[key] = true
	return nil
}

func applyCategoryOptionKV(dst *option.CategoryOptions, key, val string) error {
	switch key {
	case option.KeyDir:
		dst.Dir = algebraic.Some(val)
	case option.KeyTempDir:
		dst.TempDir = algebraic.Some(val)
	case option.KeyProxyOverride:
		po, err := option.ParseProxyOverride(val)
		if err != nil {
			return err
		}
		dst.ProxyOverride = algebraic.Some(po)
	case option.KeyMaxConnectionPerServer:
		n, err := parseStrictInt(val)
		if err != nil {
			return err
		}
		dst.MaxConnectionPerServer = algebraic.Some(n)
	case option.KeySplit:
		n, err := parseStrictInt(val)
		if err != nil {
			return err
		}
		dst.Split = algebraic.Some(n)
	case option.KeyMinSplitSize:
		sz, err := option.ParseByteSize(strings.TrimSpace(val))
		if err != nil {
			return err
		}
		dst.MinSplitSize = algebraic.Some(sz)
	case option.KeyMaxDownloadLimit:
		r, err := option.ParseByteRate(strings.TrimSpace(val))
		if err != nil {
			return err
		}
		dst.MaxDownloadLimit = algebraic.Some(r)
	case option.KeyMaxUploadLimit:
		r, err := option.ParseByteRate(strings.TrimSpace(val))
		if err != nil {
			return err
		}
		dst.MaxUploadLimit = algebraic.Some(r)
	case option.KeyHeader:
		name, _, hasColon := strings.Cut(val, ":")
		if !hasColon || !isValidHTTPHeaderName(strings.TrimSpace(name)) {
			return fmt.Errorf("header must use \"Name: value\" format")
		}
		existing, _ := dst.Header.Get()
		dst.Header = algebraic.Some(append(existing, val))
	case option.KeyUserAgent:
		dst.UserAgent = algebraic.Some(val)
	case option.KeyReferer:
		dst.Referer = algebraic.Some(val)
	default:
		return applyCategoryOptionKVExtra(dst, key, val)
	}
	return nil
}

func applyCategoryOptionKVExtra(dst *option.CategoryOptions, key, val string) error {
	switch key {
	case option.KeySeedRatio:
		v, err := strconv.ParseFloat(strings.TrimSpace(val), 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || math.Signbit(v) {
			return fmt.Errorf("expected finite non-negative number")
		}
		dst.SeedRatio = algebraic.Some(v)
	case option.KeySeedTime:
		st, err := option.ParseSeedTime(strings.TrimSpace(val))
		if err != nil {
			return err
		}
		dst.SeedTime = algebraic.Some(st)
	case option.KeyMaxTries:
		n, err := parseStrictInt(val)
		if err != nil {
			return err
		}
		dst.MaxTries = algebraic.Some(n)
	case option.KeyRetryWait:
		d, err := algebraic.ParseDuration(strings.TrimSpace(val))
		if err != nil {
			return err
		}
		dst.RetryWait = algebraic.Some(d)
	case option.KeyTimeout:
		d, err := algebraic.ParseDuration(strings.TrimSpace(val))
		if err != nil {
			return err
		}
		dst.Timeout = algebraic.Some(d)
	case option.KeyConnectTimeout:
		d, err := algebraic.ParseDuration(strings.TrimSpace(val))
		if err != nil {
			return err
		}
		dst.ConnectTimeout = algebraic.Some(d)
	case option.KeyLowestSpeedLimit:
		r, err := option.ParseByteRate(strings.TrimSpace(val))
		if err != nil {
			return err
		}
		dst.LowestSpeedLimit = algebraic.Some(r)
	case option.KeyAutoFileRenaming, option.KeyAllowOverwrite, option.KeyContinue, option.KeyCheckCertificate, option.KeySequentialDownload:
		b, err := strconv.ParseBool(strings.TrimSpace(val))
		if err != nil {
			return fmt.Errorf("expected boolean value")
		}
		applyCategoryBoolOption(dst, key, b)
	default:
		return fmt.Errorf("unsupported category option %q", key)
	}
	return nil
}

func applyCategoryBoolOption(dst *option.CategoryOptions, key string, b bool) {
	switch key {
	case option.KeyAutoFileRenaming:
		dst.AutoFileRenaming = algebraic.Some(b)
	case option.KeyAllowOverwrite:
		dst.AllowOverwrite = algebraic.Some(b)
	case option.KeyContinue:
		dst.Continue = algebraic.Some(b)
	case option.KeyCheckCertificate:
		dst.CheckCertificate = algebraic.Some(b)
	case option.KeySequentialDownload:
		dst.SequentialDownload = algebraic.Some(b)
	}
}

func parseStrictInt(raw string) (int, error) {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return 0, fmt.Errorf("expected integer")
	}
	return n, nil
}

type categoryClearKeysFlag struct{ dst *[]string }

func (f *categoryClearKeysFlag) String() string {
	if f == nil || f.dst == nil {
		return ""
	}
	return strings.Join(*f.dst, ",")
}

func (f *categoryClearKeysFlag) Set(raw string) error {
	if strings.TrimSpace(raw) == "" {
		return fmt.Errorf("clear key must not be empty")
	}
	for part := range strings.SplitSeq(raw, ",") {
		k := normalizeCLICategoryKey(part)
		if k == "" {
			return fmt.Errorf("clear key list contains empty element")
		}
		if !slices.Contains(option.CategoryKeys(), k) {
			return fmt.Errorf("option %q is not allowed in category scope", redactFlagError(k))
		}
		if !slices.Contains(*f.dst, k) {
			*f.dst = append(*f.dst, k)
		}
	}
	return nil
}
