package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"maps"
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
	GID              string
	Dir              algebraic.Option[string]
	TempDir          algebraic.Option[string]
	MaxDownloadLimit algebraic.Option[option.ByteRate]
	MaxUploadLimit   algebraic.Option[option.ByteRate]
	SeedRatio        algebraic.Option[float64]
	SeedTime         algebraic.Option[algebraic.Duration]
	BTSequential     algebraic.Option[bool]
	Options          map[string]any
	ClearKeys        []string
}

func FormatCategoryUsage(progName string) string {
	p := normalizeProgName(progName)
	var b strings.Builder
	fmt.Fprintf(&b, "Usage:\n  %s category [ls] [flags]\n  %s category get|add|set|rm [flags] <name>\n  %s category assign [flags] <gid> <name>\n  %s category clear [flags] <gid>\n\n", p, p, p, p)
	b.WriteString("Rule Flags (add, set):\n" +
		"  -d, --dir <path>                 Category target directory (absolute or relative subpath)\n" +
		"      --temp-dir <path>            Category temporary directory\n" +
		"      --max-download-limit <rate>  Per-task download speed limit (e.g. 5M, 0)\n" +
		"      --max-upload-limit <rate>    Per-task upload speed limit (e.g. 2M, 0)\n" +
		"      --seed-ratio <ratio>         Seed ratio limit (>= 0; 0 disables)\n" +
		"      --seed-time <duration>       Minimum seeding duration (e.g. 0s, 30m)\n" +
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
	if action == CategoryActionAdd || action == CategoryActionSet {
		registerCategoryRuleFlags(fs, &flags, &optErr, action == CategoryActionSet)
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
	if err := validateCategoryRuleConflicts(&flags); err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	return ParsedCommand{Kind: CommandCategory, Category: flags}, nil
}

func registerCategoryRuleFlags(fs *flag.FlagSet, flags *CategoryFlags, optErr *error, allowClear bool) {
	dirFlag := &optStringFlag{dst: &flags.Dir}
	fs.Var(dirFlag, "dir", "category save directory")
	fs.Var(dirFlag, "d", "shorthand for --dir")
	fs.Var(&optStringFlag{dst: &flags.TempDir}, "temp-dir", "category temporary directory")
	fs.Var(&optByteRateFlag{dst: &flags.MaxDownloadLimit}, "max-download-limit", "per-task download speed limit")
	fs.Var(&optByteRateFlag{dst: &flags.MaxUploadLimit}, "max-upload-limit", "per-task upload speed limit")
	fs.Var(&optNonNegFloatFlag{dst: &flags.SeedRatio}, "seed-ratio", "seed ratio limit")
	fs.Var(&optNonNegDurationFlag{dst: &flags.SeedTime}, "seed-time", "minimum seeding duration")
	fs.Var(&optBoolFlag{dst: &flags.BTSequential}, "bt-sequential", "download BitTorrent pieces sequentially")
	fs.Var(&categoryOptionKVFlag{dst: &flags.Options, deferredErr: optErr}, "option", "additional category option key=val")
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
			return fmt.Errorf("%w: category assign requires <gid> <name>", ErrInvalidArgs)
		}
		gid, err := parseCLIValidGID(posArgs[0])
		if err != nil {
			return err
		}
		cat, err := parseCLICategoryName(posArgs[1])
		if err != nil {
			return err
		}
		flags.GID, flags.Name = gid, cat.String()
	case CategoryActionClear:
		gid, err := validateSingleGIDArg("category clear", posArgs)
		if err != nil {
			return err
		}
		flags.GID = gid
	default:
		return fmt.Errorf("%w: invalid category action", ErrInvalidArgs)
	}
	return nil
}

func validateCategoryRuleConflicts(flags *CategoryFlags) error {
	if flags.Action != CategoryActionAdd && flags.Action != CategoryActionSet {
		return nil
	}
	setKeys := map[string]bool{}
	for k, present := range map[string]bool{
		option.KeyDir: flags.Dir.IsSome(), option.KeyTempDir: flags.TempDir.IsSome(),
		option.KeyMaxDownloadLimit: flags.MaxDownloadLimit.IsSome(), option.KeyMaxUploadLimit: flags.MaxUploadLimit.IsSome(),
		option.KeySeedRatio: flags.SeedRatio.IsSome(), option.KeySeedTime: flags.SeedTime.IsSome(),
		option.KeySequentialDownload: flags.BTSequential.IsSome(),
	} {
		if present {
			setKeys[k] = true
		}
	}
	for k := range flags.Options {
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
		msg := fmt.Sprintf("%s category on %s\n", styler.Success("Cleared"), styler.Bold(flags.GID))
		if flags.Action == CategoryActionAssign {
			catOpt = algebraic.Some(flags.Name)
			msg = fmt.Sprintf("%s category %s to %s\n", styler.Success("Assigned"), styler.Bold(flags.Name), styler.Bold(flags.GID))
		}
		updated, err := client.SetTaskCategory(ctx, flags.GID, catOpt)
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
		up := buildCategoryUpsertRequest(flags)
		cat, err = client.PatchCategory(ctx, flags.Name, PatchCategoryRequest{
			SaveDir: up.SaveDir, TempDir: up.TempDir, MaxDownloadLimit: up.MaxDownloadLimit,
			MaxUploadLimit: up.MaxUploadLimit, SeedRatio: up.SeedRatio, SeedTime: up.SeedTime,
			BTSequential: up.BTSequential, Options: up.Options, ClearKeys: slices.Clone(flags.ClearKeys),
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

func optStringerPtr[T fmt.Stringer](o algebraic.Option[T]) *string {
	if v, ok := o.Get(); ok {
		s := v.String()
		return &s
	}
	return nil
}

func buildCategoryUpsertRequest(flags CategoryFlags) UpsertCategoryRequest {
	return UpsertCategoryRequest{
		Name: flags.Name, SaveDir: optValPtr(flags.Dir), TempDir: optValPtr(flags.TempDir),
		MaxDownloadLimit: optStringerPtr(flags.MaxDownloadLimit), MaxUploadLimit: optStringerPtr(flags.MaxUploadLimit),
		SeedRatio: optValPtr(flags.SeedRatio), SeedTime: optStringerPtr(flags.SeedTime),
		BTSequential: optValPtr(flags.BTSequential), Options: maps.Clone(flags.Options),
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
	hdr := padRight("NAME", colName) + " " + padRight("SAVE DIR", colDir) + " " +
		padLeft("DL LIMIT", colLimit) + " " + padLeft("UL LIMIT", colLimit) + " " +
		padLeft("SEED RATIO", colRatio) + " " + padLeft("SEED TIME", colTime) + " " + padLeft("TASKS", colTasks)
	b.WriteString(styler.Bold(hdr) + "\n")
	for _, item := range list.Items {
		b.WriteString(padRight(redact.Text(item.Name), colName) + " " +
			padRight(ptrStrOrDash(item.SaveDir), colDir) + " " +
			padLeft(ptrStrOrDash(item.MaxDownloadLimit), colLimit) + " " +
			padLeft(ptrStrOrDash(item.MaxUploadLimit), colLimit) + " " +
			padLeft(ptrFloatOrDash(item.SeedRatio), colRatio) + " " +
			padLeft(ptrStrOrDash(item.SeedTime), colTime) + " " +
			padLeft(strconv.Itoa(item.TaskCount), colTasks) + "\n")
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func RenderCategoryDetail(w io.Writer, cat CategoryDTO, styler termstyle.Styler) error {
	if w == nil {
		return nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s  %s\n", styler.Bold("Category:"), redact.Text(cat.Name))
	for _, row := range [][2]string{
		{"Tasks:       ", strconv.Itoa(cat.TaskCount)},
		{"Save Dir:    ", ptrStrOrDash(cat.SaveDir)},
		{"Temp Dir:    ", ptrStrOrDash(cat.TempDir)},
		{"DL Limit:    ", ptrStrOrDash(cat.MaxDownloadLimit)},
		{"UL Limit:    ", ptrStrOrDash(cat.MaxUploadLimit)},
		{"Seed Ratio:  ", ptrFloatOrDash(cat.SeedRatio)},
		{"Seed Time:   ", ptrStrOrDash(cat.SeedTime)},
	} {
		fmt.Fprintf(&b, "%s  %s\n", styler.Muted(row[0]), row[1])
	}
	if cat.BTSequential != nil {
		fmt.Fprintf(&b, "%s  %t\n", styler.Muted("BT Seq:      "), *cat.BTSequential)
	}
	if len(cat.Options) > 0 {
		fmt.Fprintf(&b, "%s\n", styler.Bold("Options:"))
		for _, k := range slices.Sorted(maps.Keys(cat.Options)) {
			fmt.Fprintf(&b, "  %s = %s\n", redact.Text(k), redact.Text(fmt.Sprint(cat.Options[k])))
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func ptrStrOrDash(p *string) string {
	if p == nil {
		return "-"
	}
	return redact.Text(*p)
}

func ptrFloatOrDash(p *float64) string {
	if p == nil {
		return "-"
	}
	return strconv.FormatFloat(*p, 'f', -1, 64)
}

func normalizeCLICategoryKey(raw string) string {
	k := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(raw)), "_", "-")
	if k == "save-dir" {
		return option.KeyDir
	}
	if k == "headers" {
		return option.KeyHeader
	}
	return k
}

type categoryOptionKVFlag struct {
	dst         *map[string]any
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
	if option.IsFirstClassKey(key) && !option.IsCategoryScopeKey(key) {
		setErr(fmt.Errorf("%w: option %q is not allowed in category scope", ErrInvalidFlag, key))
		return nil
	}
	if f.deferredErr != nil && *f.deferredErr != nil {
		return nil
	}
	if *f.dst == nil {
		*f.dst = make(map[string]any)
	}
	if key == option.KeyHeader {
		existing, _ := (*f.dst)[key].([]string)
		(*f.dst)[key] = append(existing, val)
		return nil
	}
	if _, dup := (*f.dst)[key]; dup {
		setErr(fmt.Errorf("%w: duplicate --option key %q", ErrInvalidFlag, key))
		return nil
	}
	(*f.dst)[key] = val
	return nil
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
		if option.IsFirstClassKey(k) && !option.IsCategoryScopeKey(k) {
			return fmt.Errorf("option %q is not allowed in category scope", k)
		}
		if !slices.Contains(*f.dst, k) {
			*f.dst = append(*f.dst, k)
		}
	}
	return nil
}
