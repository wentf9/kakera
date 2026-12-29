package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/internal/termstyle"
)

func FormatOpenListBridgeUsage(progName string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Usage:\n  %s openlist-bridge [flags]\n\nFlags:\n"+
		"      --temp-prefix <paths>    Temp prefixes, repeatable or comma-separated (default %s)\n"+
		"      --scan-root <paths>      Local roots to scan, repeatable or comma-separated\n"+
		"      --openlist-url <url>     OpenList server base URL for O(1) transfer lookup\n"+
		"      --openlist-token <tok>   OpenList API token (env %s)\n"+
		"      --storage-map <spec>     virtualPrefix=localDir mappings, repeatable or comma-separated\n"+
		"      --interval <duration>    Reconciliation polling interval (default %s)\n"+
		"      --max-depth <n>          Maximum walk depth under --scan-root (default %d)\n"+
		"      --once                   Run one reconciliation pass and exit\n"+
		"      --dry-run                Report matched relocations without relocating\n",
		normalizeProgName(progName), DefaultOpenListTempPrefix, EnvOpenListToken, DefaultOpenListInterval, DefaultOpenListMaxDepth)
	appendClientFlagsUsage(&b, "openlist-bridge")
	return b.String()
}

type bridgeMultiCSVFlag struct {
	values       []string
	defaultValue string
	set          bool
}

func (f *bridgeMultiCSVFlag) String() string {
	if f == nil {
		return ""
	}
	if !f.set {
		return f.defaultValue
	}
	return strings.Join(f.values, ",")
}

func (f *bridgeMultiCSVFlag) Set(raw string) error {
	f.set = true
	f.values = append(f.values, raw)
	return nil
}

func (f *bridgeMultiCSVFlag) rawEntries() []string {
	if !f.set {
		if f.defaultValue == "" {
			return nil
		}
		return []string{f.defaultValue}
	}
	return f.values
}

func parseOpenListBridgeArgs(args []string) (ParsedCommand, error) {
	var f OpenListBridgeFlags
	var deferred clientDeferredErrs
	tempFlag := &bridgeMultiCSVFlag{defaultValue: DefaultOpenListTempPrefix}
	scanFlag := &bridgeMultiCSVFlag{}
	mapFlag := &bridgeMultiCSVFlag{}
	fs := flag.NewFlagSet("openlist-bridge", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	registerClientFlags(fs, &f.Client, &deferred)
	fs.Var(tempFlag, "temp-prefix", "")
	fs.Var(scanFlag, "scan-root", "")
	fs.StringVar(&f.OpenListURL, "openlist-url", "", "")
	fs.StringVar(&f.OpenListToken, "openlist-token", "", "")
	fs.Var(mapFlag, "storage-map", "")
	fs.DurationVar(&f.Interval, "interval", DefaultOpenListInterval, "")
	fs.IntVar(&f.MaxDepth, "max-depth", DefaultOpenListMaxDepth, "")
	fs.BoolVar(&f.Once, "once", false, "")
	fs.BoolVar(&f.DryRun, "dry-run", false, "")
	posArgs, helpReq, err := parseClientFlagSet(fs, args, &deferred)
	if err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	if helpReq {
		return ParsedCommand{Kind: CommandHelp, HelpTopic: "openlist-bridge"}, nil
	}
	if err := validateBridgeFlags(&f, posArgs, tempFlag.rawEntries(), scanFlag.rawEntries(), mapFlag.rawEntries()); err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	return ParsedCommand{Kind: CommandOpenListBridge, OpenListBridge: f}, nil
}

func hasBridgeControlChars(openListURL, openListToken string, groups ...[]string) bool {
	if strings.ContainsAny(openListURL+openListToken, "\x00\r\n") {
		return true
	}
	for _, g := range groups {
		for _, raw := range g {
			if strings.ContainsAny(raw, "\x00\r\n") {
				return true
			}
		}
	}
	return false
}

func validateBridgeFlags(f *OpenListBridgeFlags, posArgs, tempRaw, scanRaw, mapRaw []string) error {
	if len(posArgs) > 0 {
		return fmt.Errorf("%w: unexpected positional argument %q for openlist-bridge", ErrInvalidArgs, redactFlagError(posArgs[0]))
	}
	if hasBridgeControlChars(f.OpenListURL, f.OpenListToken, tempRaw, scanRaw, mapRaw) || f.Interval < minAPITimeout || f.Interval > 24*time.Hour || f.MaxDepth < 0 || f.MaxDepth > 32 {
		return fmt.Errorf("%w: invalid openlist-bridge flag value", ErrInvalidFlag)
	}
	if f.OpenListURL != "" {
		u, err := normalizeAPIURL(f.OpenListURL)
		if err != nil {
			return fmt.Errorf("%w: %s", ErrInvalidFlag, strings.ReplaceAll(err.Error(), "--api-url", "--openlist-url"))
		}
		f.OpenListURL = u
	}
	var err error
	if f.TempPrefixes, err = parseBridgeLocalDirList("--temp-prefix", tempRaw); err != nil {
		return err
	}
	if f.ScanRoots, err = parseBridgeLocalDirList("--scan-root", scanRaw); err != nil {
		return err
	}
	if err := parseStorageMapFlag(f, mapRaw); err != nil {
		return err
	}
	if (f.OpenListURL != "") != (len(f.StorageMap) > 0) {
		return fmt.Errorf("%w: --openlist-url and --storage-map must be set together", ErrInvalidArgs)
	}
	if len(f.TempPrefixes) == 0 || (len(f.ScanRoots) == 0 && len(f.StorageMap) == 0) {
		return fmt.Errorf("%w: openlist-bridge requires --temp-prefix and (--scan-root or --openlist-url + --storage-map)", ErrInvalidArgs)
	}
	return nil
}

func parseStorageMapFlag(f *OpenListBridgeFlags, rawValues []string) error {
	for _, mapRaw := range rawValues {
		for entry := range strings.SplitSeq(mapRaw, ",") {
			if strings.TrimSpace(entry) == "" {
				continue
			}
			v, l, ok := strings.Cut(entry, "=")
			vp, vErr := parseBridgeVirtualPrefix(v)
			lp, lErr := parseBridgeLocalDir(l)
			if !ok || vErr != nil || lErr != nil {
				return fmt.Errorf("%w: --storage-map entry %q must use /virtualPrefix=/absoluteLocalDir", ErrInvalidFlag, redactFlagError(strings.TrimSpace(entry)))
			}
			f.StorageMap = append(f.StorageMap, StorageMapping{VirtualPrefix: vp, LocalDir: lp})
		}
	}
	slices.SortStableFunc(f.StorageMap, func(a, b StorageMapping) int { return len(b.VirtualPrefix) - len(a.VirtualPrefix) })
	return nil
}

func runOpenListBridgeCommand(ctx context.Context, client *APIClient, f OpenListBridgeFlags, jsonMode bool, opts ClientExecOptions, out, errOut io.Writer, styler termstyle.Styler) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if opts.OpenDirFS == nil {
		return fmt.Errorf("%w: filesystem reader is not configured for openlist-bridge", ErrInvalidAPIConfig)
	}
	tok := f.OpenListToken
	if tok == "" && opts.LookupEnv != nil {
		tok, _ = opts.LookupEnv(EnvOpenListToken)
	}
	if strings.ContainsAny(tok, "\x00\r\n") {
		return fmt.Errorf("%w: %s must not contain control characters", ErrInvalidAPIConfig, EnvOpenListToken)
	}
	r := &bridgeRunner{client: client, f: f, olToken: tok, openDirFS: opts.OpenDirFS, errOut: errOut}
	if f.Once {
		return r.runPass(ctx, jsonMode, true, out, styler)
	}
	tk := time.NewTicker(f.Interval)
	defer tk.Stop()
	for ctx.Err() == nil {
		if err := r.runPass(ctx, jsonMode, false, out, styler); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			_, _ = fmt.Fprintf(errOut, "openlist-bridge: %s\n", r.redactOL(err.Error()))
		}
		select {
		case <-ctx.Done():
			return nil
		case <-tk.C:
		}
	}
	return nil
}

func (r *bridgeRunner) runPass(ctx context.Context, jsonMode, failOnActionError bool, out io.Writer, styler termstyle.Styler) error {
	actions, err := r.reconcileOpenListOnce(ctx)
	if err != nil {
		if len(actions) > 0 {
			if rErr := renderBridgeActions(out, actions, jsonMode, failOnActionError, styler); rErr != nil {
				return errors.Join(err, rErr)
			}
		}
		return err
	}
	if err := renderBridgeActions(out, actions, jsonMode, failOnActionError, styler); err != nil {
		return err
	}
	if failOnActionError {
		failed := 0
		for _, a := range actions {
			if a.Action == "error" {
				failed++
			}
		}
		if failed > 0 {
			return fmt.Errorf("openlist-bridge: %d relocation(s) failed", failed)
		}
	}
	return nil
}

func renderBridgeActions(out io.Writer, actions []BridgeAction, jsonMode, alwaysJSON bool, styler termstyle.Styler) error {
	if jsonMode {
		if alwaysJSON || len(actions) > 0 {
			return RenderJSON(out, actions)
		}
		return nil
	}
	for _, a := range actions {
		var lbl string
		switch a.Action {
		case "relocated":
			lbl = styler.Success("Relocated")
		case "dry_run":
			lbl = styler.Info("Dry-run")
		default:
			continue
		}
		if _, err := fmt.Fprintf(out, "%s %s %s -> %s\n", lbl, styler.Bold(a.TaskID), redact.Text(a.FromDir), redact.Text(a.ToDir)); err != nil {
			return err
		}
	}
	return nil
}

func (r *bridgeRunner) reconcileOpenListOnce(ctx context.Context) ([]BridgeAction, error) {
	tasks, err := r.listTasks(ctx)
	if err != nil {
		return nil, err
	}
	actions, olDirs, olLoaded := []BridgeAction{}, []openListDir(nil), false
	for _, tk := range tasks {
		if err := ctx.Err(); err != nil {
			return actions, err
		}
		selected, ready, rErr := r.prepareTask(ctx, &tk)
		if rErr != nil {
			if ctx.Err() != nil {
				return actions, ctx.Err()
			}
			_, _ = fmt.Fprintf(r.errOut, "openlist-bridge: skip %s: %s\n", tk.ID, r.redactOL(rErr.Error()))
			continue
		}
		if !ready {
			continue
		}
		if err := r.ensureOpenListDirs(ctx, &olLoaded, &olDirs); err != nil {
			return actions, err
		}
		act, applyErr := r.applyMatch(ctx, tk, selected, olDirs)
		if applyErr != nil {
			return actions, applyErr
		}
		if act != nil {
			actions = append(actions, *act)
		}
	}
	return actions, nil
}

func (r *bridgeRunner) ensureOpenListDirs(ctx context.Context, olLoaded *bool, olDirs *[]openListDir) error {
	if *olLoaded || r.f.OpenListURL == "" || len(r.f.StorageMap) == 0 {
		return nil
	}
	*olLoaded = true
	dirs, err := r.fetchOpenListDirs(ctx)
	if err != nil {
		if ctx.Err() != nil || len(r.f.ScanRoots) == 0 {
			return err
		}
		_, _ = fmt.Fprintf(r.errOut, "openlist-bridge: openlist query failed: %s\n", r.redactOL(err.Error()))
		return nil
	}
	*olDirs = dirs
	return nil
}

func (r *bridgeRunner) listTasks(ctx context.Context) ([]TaskDTO, error) {
	seen, out := make(map[string]struct{}), []TaskDTO(nil)
	for _, st := range []string{"seeding", "error"} {
		for off := 0; ; {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			page, err := r.client.ListTasks(ctx, ListTasksFilter{Protocol: "bt", State: st, Offset: off, Limit: maxListLimit})
			if err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				return nil, err
			}
			for _, tk := range page.Items {
				if _, dup := seen[tk.ID]; !dup && isBridgeEligibleTask(tk, r.f.TempPrefixes) {
					seen[tk.ID] = struct{}{}
					out = append(out, tk)
				}
			}
			if off += len(page.Items); len(page.Items) == 0 || off >= page.Total {
				break
			}
		}
	}
	return out, nil
}

func (r *bridgeRunner) prepareTask(ctx context.Context, tk *TaskDTO) ([]TaskFileDTO, bool, error) {
	if len(tk.Files) == 0 {
		full, err := r.client.GetTask(ctx, tk.ID)
		if err != nil {
			return nil, false, err
		}
		*tk = full
		if !isBridgeEligibleTask(*tk, r.f.TempPrefixes) {
			return nil, false, nil
		}
	}
	selected := extractSelectedFiles(*tk)
	if len(selected) == 0 || (tk.State == "error" && tk.ErrorKind == "not_found") {
		return selected, len(selected) > 0, nil
	}
	rofs, closer, err := r.openDirFS(tk.Dir)
	if err != nil {
		if isNotExistOrNonDirFSErr(err) {
			return selected, true, nil
		}
		return selected, false, err
	}
	defer func() { _ = closer.Close() }()
	for _, sf := range selected {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		if fi, err := lstatNoFollow(rofs, ".", sf.Path); isNotExistOrNonDirFSErr(err) || (err == nil && !fi.Mode().IsRegular()) {
			return selected, true, nil
		} else if err != nil {
			return selected, false, err
		}
	}
	return selected, false, nil
}

func (r *bridgeRunner) applyMatch(ctx context.Context, tk TaskDTO, selected []TaskFileDTO, olDirs []openListDir) (*BridgeAction, error) {
	matches, err := r.findMatches(ctx, tk.Dir, selected, olDirs)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		_, _ = fmt.Fprintf(r.errOut, "openlist-bridge: scan failed for %s: %s\n", tk.ID, r.redactOL(err.Error()))
		return nil, nil
	}
	if len(matches) == 0 {
		return nil, nil
	}
	if len(matches) > 1 {
		_, _ = fmt.Fprintf(r.errOut, "openlist-bridge: ambiguous destination for %s (%d matches), skipping\n", tk.ID, len(matches))
		return &BridgeAction{TaskID: tk.ID, FromDir: tk.Dir, Action: "ambiguous", Detail: fmt.Sprintf("%d matching directories", len(matches))}, nil
	}
	if r.f.DryRun {
		return &BridgeAction{TaskID: tk.ID, FromDir: tk.Dir, ToDir: matches[0], Action: "dry_run"}, nil
	}
	if _, err := r.client.MoveTaskLocation(ctx, tk.ID, MoveTaskLocationRequest{Dir: matches[0], MoveFiles: false, AutoResume: true, Resume: true}); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		detail := r.redactOL(err.Error())
		_, _ = fmt.Fprintf(r.errOut, "openlist-bridge: relocate %s failed: %s\n", tk.ID, detail)
		return &BridgeAction{TaskID: tk.ID, FromDir: tk.Dir, ToDir: matches[0], Action: "error", Detail: detail}, nil
	}
	return &BridgeAction{TaskID: tk.ID, FromDir: tk.Dir, ToDir: matches[0], Action: "relocated"}, nil
}
