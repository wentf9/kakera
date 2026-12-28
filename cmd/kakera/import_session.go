package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/entry/api"
	"github.com/wentf9/kakera/internal/entry/aria2rpc"
	"github.com/wentf9/kakera/internal/entry/cli"
	"github.com/wentf9/kakera/internal/host/config"
	"github.com/wentf9/kakera/internal/host/storage/sqlite"
	"github.com/wentf9/kakera/internal/host/sys"
)

const httpStatusConflict = 409

type preparedSessionEntry struct {
	line   int
	proto  task.Protocol
	uris   []string
	opts   option.TaskOptions
	paused bool
}

type importSessionSummary struct {
	mode              string
	total             int
	imported          int
	queued            int
	paused            int
	skippedDuplicates int
}

func runImportSession(
	ctx context.Context,
	flags *cli.ImportSessionFlags,
	env ports.EnvPort,
	stdout, stderr io.Writer,
) int {
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	if flags == nil || strings.TrimSpace(flags.SessionPath) == "" {
		_, _ = fmt.Fprintln(stderr, "kakera: import-session requires a session file path")
		return exitCodeUsage
	}

	sfs := osfs.NewScopedFS()
	entries, err := loadSessionEntries(sfs, flags.SessionPath)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "kakera: import-session: %s\n", redact.Error(err))
		return exitCodeError
	}

	if flags.IsDaemonMode() {
		return runImportSessionDaemon(ctx, sfs, flags, env, entries, stdout, stderr)
	}
	return runImportSessionOffline(ctx, sfs, flags, env, entries, stdout, stderr)
}

func runImportSessionDaemon(
	ctx context.Context,
	sfs *osfs.ScopedFS,
	flags *cli.ImportSessionFlags,
	env ports.EnvPort,
	entries []cli.SessionEntry,
	stdout, stderr io.Writer,
) int {
	prepared, err := prepareSessionEntries(sfs, entries, true, config.DefaultPartSuffix, false)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "kakera: import-session: %s\n", redact.Error(err))
		return exitCodeError
	}
	if flags.DryRun {
		return renderImportSessionDryRun(stdout, stderr, flags, "daemon", prepared)
	}

	apiURL, _ := flags.APIURL.Get()
	token, err := flags.ResolveToken(envLookupFunc(env))
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "kakera: import-session: %s\n", redact.Error(err))
		return exitCodeUsage
	}
	client, err := cli.NewAPIClient(cli.APIClientConfig{
		BaseURL: apiURL,
		Token:   token,
		Timeout: flags.ResolveTimeout(),
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "kakera: import-session: %s\n", redact.Error(err))
		return exitCodeUsage
	}
	defer client.Close()

	summary, err := executeSessionImportDaemon(ctx, client, prepared)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "kakera: import-session: %s\n", redact.Error(err))
		return exitCodeError
	}
	return renderImportSessionResult(stdout, stderr, flags, summary)
}

func runImportSessionOffline(
	ctx context.Context,
	sfs *osfs.ScopedFS,
	flags *cli.ImportSessionFlags,
	env ports.EnvPort,
	entries []cli.SessionEntry,
	stdout, stderr io.Writer,
) int {
	boot, err := bootstrapImportSessionConfig(sfs, env, flags)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "kakera: import-session: %s\n", redact.Error(err))
		return exitCodeError
	}
	cfg := boot.resolved.Config

	prepared, err := prepareSessionEntries(sfs, entries, cfg.BT.Enabled, cfg.Storage.PartSuffix, true)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "kakera: import-session: %s\n", redact.Error(err))
		return exitCodeError
	}
	if flags.DryRun {
		return renderImportSessionDryRun(stdout, stderr, flags, "offline", prepared)
	}

	summary, err := executeSessionImportOffline(ctx, sfs, boot, entries)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "kakera: import-session: %s\n", redact.Error(err))
		return exitCodeError
	}
	return renderImportSessionResult(stdout, stderr, flags, summary)
}

func renderImportSessionDryRun(
	stdout, stderr io.Writer,
	flags *cli.ImportSessionFlags,
	mode string,
	prepared []preparedSessionEntry,
) int {
	if flags.JSON {
		if err := cli.RenderJSON(stdout, cli.ImportSessionSummaryDTO{
			Mode:         mode,
			DryRun:       true,
			TotalEntries: len(prepared),
		}); err != nil {
			_, _ = fmt.Fprintf(stderr, "kakera: import-session: %s\n", redact.Error(err))
			return exitCodeError
		}
		return exitCodeOK
	}
	queued, paused := countQueuedAndPaused(prepared)
	_, _ = fmt.Fprintf(stdout, "dry-run: validated %d task(s) (%d queued, %d paused) from %s (no changes written)\n",
		len(prepared), queued, paused, redact.Text(flags.SessionPath))
	return exitCodeOK
}

func renderImportSessionResult(
	stdout, stderr io.Writer,
	flags *cli.ImportSessionFlags,
	summary importSessionSummary,
) int {
	if flags.JSON {
		if err := cli.RenderJSON(stdout, cli.ImportSessionSummaryDTO{
			Mode:              summary.mode,
			DryRun:            false,
			TotalEntries:      summary.total,
			Imported:          summary.imported,
			SkippedDuplicates: summary.skippedDuplicates,
		}); err != nil {
			_, _ = fmt.Fprintf(stderr, "kakera: import-session: %s\n", redact.Error(err))
			return exitCodeError
		}
		return exitCodeOK
	}
	_, _ = fmt.Fprintf(stdout, "imported %d task(s) (%d queued, %d paused, %d skipped duplicates) from %s\n",
		summary.imported, summary.queued, summary.paused, summary.skippedDuplicates, redact.Text(flags.SessionPath))
	return exitCodeOK
}

func bootstrapImportSessionConfig(
	sfs *osfs.ScopedFS,
	env ports.EnvPort,
	flags *cli.ImportSessionFlags,
) (layeredBootstrap, error) {
	yamlLayer, err := loadYAMLSparse(sfs, flags.ConfigPath)
	if err != nil {
		return layeredBootstrap{}, err
	}
	envLayer, err := config.ParseEnvToSparse(env)
	if err != nil {
		return layeredBootstrap{}, err
	}
	cliLayer, err := buildImportSessionCLILayer(flags)
	if err != nil {
		return layeredBootstrap{}, err
	}
	resolved, err := config.ResolveLayers(config.LayerStack{
		YAML: yamlLayer,
		Env:  envLayer,
		CLI:  cliLayer,
	})
	if err != nil {
		return layeredBootstrap{}, err
	}
	return layeredBootstrap{
		cfgPath:   flags.ConfigPath,
		yamlLayer: yamlLayer,
		envLayer:  envLayer,
		cliLayer:  cliLayer,
		resolved:  resolved,
	}, nil
}

func buildImportSessionCLILayer(flags *cli.ImportSessionFlags) (config.SparseLayer, error) {
	var zero config.SparseLayer
	layer := config.NewSparseLayer()
	if flags == nil {
		return layer, nil
	}
	strFlags := []struct {
		key string
		opt algebraic.Option[string]
	}{
		{"storage.dir", flags.Dir},
		{"storage.temp_dir", flags.TempDir},
		{"storage.state_dir", flags.StateDir},
		{"log.level", flags.LogLevel},
		{"log.format", flags.LogFormat},
	}
	for _, f := range strFlags {
		if err := setOptionalSparseJSON(&layer, f.key, f.opt); err != nil {
			return zero, err
		}
	}
	return layer, nil
}

func loadSessionEntries(sfs *osfs.ScopedFS, sessionPath string) ([]cli.SessionEntry, error) {
	dir, dest, err := osfs.SplitLocalFile(sessionPath)
	if err != nil {
		return nil, fmt.Errorf("resolve session path: %w", err)
	}
	var entries []cli.SessionEntry
	if err := sfs.WithRoot(dir, func(root ports.RootHandle) error {
		rc, openErr := root.OpenRead(dest)
		if openErr != nil {
			return openErr
		}
		parsed, parseErr := cli.ParseAria2Session(rc)
		closeErr := rc.Close()
		if parseErr != nil {
			return parseErr
		}
		if closeErr != nil {
			return closeErr
		}
		entries = parsed
		return nil
	}); err != nil {
		return nil, fmt.Errorf("read session file: %w", err)
	}
	return entries, nil
}

// isIgnoredAria2SessionOption matches harmless Aria2 session-file metadata keys
// that carry no transfer semantics in Kakera; unknown or credential keys still fail closed.
func isIgnoredAria2SessionOption(key string) bool {
	switch key {
	case "gid",
		"bt-tracker",
		"enable-mmap",
		"file-allocation",
		"force-save",
		"auto-save-interval",
		"bt-save-metadata",
		"bt-load-saved-metadata",
		"pause-metadata":
		return true
	default:
		return false
	}
}

func filterAria2SessionOptions(raw map[string]any) map[string]any {
	if len(raw) == 0 {
		return nil
	}
	filtered := make(map[string]any, len(raw))
	for k, v := range raw {
		if isIgnoredAria2SessionOption(k) {
			continue
		}
		filtered[k] = v
	}
	return filtered
}

func prepareSessionEntries(
	sfs *osfs.ScopedFS,
	entries []cli.SessionEntry,
	btEnabled bool,
	partSuffix string,
	normalizeDirs bool,
) ([]preparedSessionEntry, error) {
	prepared := make([]preparedSessionEntry, 0, len(entries))
	flavor := sfs.LocalPathFlavor()
	for _, entry := range entries {
		proto, err := task.SelectProtocolForURIs(entry.URIs)
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", entry.Line, err)
		}
		if !btEnabled && proto == task.ProtocolBitTorrent {
			return nil, fmt.Errorf("line %d: %w: bittorrent is disabled", entry.Line, engine.ErrUnsupportedProtocol)
		}
		opts, err := aria2rpc.MapAria2ToTaskOptions(filterAria2SessionOptions(entry.ToAria2OptionMap()))
		if err != nil {
			return nil, fmt.Errorf("line %d: invalid options: %w", entry.Line, err)
		}
		if normalizeDirs {
			if err := normalizeTaskOptionsDirs(sfs, &opts, false); err != nil {
				return nil, fmt.Errorf("line %d: %w", entry.Line, err)
			}
		}
		if outRaw, ok := opts.Out.Get(); ok {
			if _, destErr := task.ValidateOutputPath(outRaw, partSuffix, flavor); destErr != nil {
				return nil, fmt.Errorf("line %d: invalid out path: %w", entry.Line, destErr)
			}
		}
		prepared = append(prepared, preparedSessionEntry{
			line:   entry.Line,
			proto:  proto,
			uris:   entry.URIs,
			opts:   opts,
			paused: entry.Paused,
		})
	}
	return prepared, nil
}

func countQueuedAndPaused(prepared []preparedSessionEntry) (queued, paused int) {
	for _, item := range prepared {
		if item.paused {
			paused++
		} else {
			queued++
		}
	}
	return queued, paused
}

func executeSessionImportDaemon(
	ctx context.Context,
	client *cli.APIClient,
	prepared []preparedSessionEntry,
) (importSessionSummary, error) {
	summary := importSessionSummary{mode: "daemon", total: len(prepared)}
	for _, item := range prepared {
		req := cli.AddTaskRequest{
			URIs:   item.uris,
			Paused: item.paused,
		}
		if !item.opts.IsEmpty() {
			optsCopy := item.opts.Clone()
			req.Options = &optsCopy
		}
		if _, err := client.AddTask(ctx, req); err != nil {
			if apiErr, ok := errors.AsType[*cli.APIError](err); ok &&
				apiErr.StatusCode == httpStatusConflict &&
				apiErr.Code == api.CodeDuplicateTask {
				summary.skippedDuplicates++
				continue
			}
			return summary, fmt.Errorf("line %d: add task: %w", item.line, err)
		}
		if item.paused {
			summary.paused++
		} else {
			summary.queued++
		}
		summary.imported++
	}
	return summary, nil
}

func executeSessionImportOffline(
	ctx context.Context,
	sfs *osfs.ScopedFS,
	boot layeredBootstrap,
	entries []cli.SessionEntry,
) (importSessionSummary, error) {
	stateDir, dbName, err := resolveStateDBPaths(sfs, boot.resolved.Config.Storage)
	if err != nil {
		return importSessionSummary{}, err
	}
	store, err := sqlite.OpenExclusive(ctx, sqlite.Config{
		FS:     sfs,
		Dir:    stateDir,
		DBName: dbName,
	})
	if err != nil {
		return importSessionSummary{}, fmt.Errorf("open exclusive sqlite store: %w", err)
	}
	closed := false
	defer func() {
		if !closed {
			_ = store.Close()
		}
	}()

	_, active, err := loadAndResolveWithDB(ctx, store, boot)
	if err != nil {
		return importSessionSummary{}, err
	}
	cfg := active.Config

	prepared, err := prepareSessionEntries(sfs, entries, cfg.BT.Enabled, cfg.Storage.PartSuffix, true)
	if err != nil {
		return importSessionSummary{}, err
	}
	paths, err := ensureImportOfflineDirs(sfs, cfg, prepared)
	if err != nil {
		return importSessionSummary{}, err
	}
	dupPolicy, err := parseDuplicatePolicy(cfg.Storage.DuplicatePolicy)
	if err != nil {
		return importSessionSummary{}, err
	}

	summary, err := persistOfflineImportedEntries(ctx, sfs, store, cfg, paths, dupPolicy, prepared)
	if err != nil {
		return summary, err
	}

	closed = true
	if err := store.Close(); err != nil {
		return summary, fmt.Errorf("finalize session import: %w", err)
	}
	return summary, nil
}

func ensureImportOfflineDirs(
	sfs *osfs.ScopedFS,
	cfg *config.Config,
	prepared []preparedSessionEntry,
) (storagePaths, error) {
	paths, err := resolveStoragePaths(sfs, cfg.Storage)
	if err != nil {
		return storagePaths{}, err
	}
	for i := range prepared {
		if err := normalizeTaskOptionsDirs(sfs, &prepared[i].opts, true); err != nil {
			return storagePaths{}, fmt.Errorf("line %d: %w", prepared[i].line, err)
		}
	}
	return paths, nil
}

func persistOfflineImportedEntries(
	ctx context.Context,
	sfs *osfs.ScopedFS,
	store *sqlite.ExclusiveStore,
	cfg *config.Config,
	paths storagePaths,
	dupPolicy engine.DuplicatePolicy,
	prepared []preparedSessionEntry,
) (importSessionSummary, error) {
	summary := importSessionSummary{mode: "offline", total: len(prepared)}
	if len(prepared) == 0 {
		return summary, nil
	}

	idGen := task.NewTaskIDGenerator()
	maxID, err := store.MaxTaskID(ctx)
	if err != nil {
		return summary, fmt.Errorf("query max task id: %w", err)
	}
	if maxID.IsValid() {
		idGen.Observe(maxID)
	}

	nextQueueOrder, err := nextOfflineQueueOrder(ctx, store)
	if err != nil {
		return summary, err
	}

	clk := sys.NewRealClock()
	entropy := sys.NewCryptoEntropy()
	globalOpts := cfg.GlobalOptions()
	flavor := sfs.LocalPathFlavor()

	for _, item := range prepared {
		if dupPolicy != engine.DuplicateAllow {
			dup, dupErr := hasActiveDuplicateTask(ctx, store, item.uris)
			if dupErr != nil {
				return summary, fmt.Errorf("line %d: check duplicate task: %w", item.line, dupErr)
			}
			if dup {
				summary.skippedDuplicates++
				continue
			}
		}

		now := clk.Now()
		id, idErr := idGen.Next(now, entropy)
		if idErr != nil {
			return summary, fmt.Errorf("line %d: generate task id: %w", item.line, idErr)
		}
		built, buildErr := task.BuildInitialURITask(task.InitialURITaskSpec{
			ID:               id,
			Protocol:         item.proto,
			QueueOrder:       nextQueueOrder,
			URIs:             item.uris,
			Options:          item.opts,
			GlobalOptions:    globalOpts,
			DefaultTargetDir: paths.targetDir,
			DefaultTempDir:   paths.tempDir,
			Flavor:           flavor,
			PartSuffix:       cfg.Storage.PartSuffix,
			Paused:           item.paused,
			Now:              now,
		})
		if buildErr != nil {
			return summary, fmt.Errorf("line %d: build task: %w", item.line, buildErr)
		}
		if createErr := store.CreateTask(ctx, &built); createErr != nil {
			return summary, fmt.Errorf("line %d: create task: %w", item.line, createErr)
		}
		nextQueueOrder++
		if item.paused {
			summary.paused++
		} else {
			summary.queued++
		}
		summary.imported++
	}
	return summary, nil
}

func nextOfflineQueueOrder(ctx context.Context, store *sqlite.ExclusiveStore) (int64, error) {
	nonTerminalStates := []task.TaskStateKind{
		task.StatePending,
		task.StateResolving,
		task.StateActive,
		task.StatePaused,
		task.StateVerifying,
		task.StateFinalizing,
		task.StateSeeding,
	}
	existing, err := store.ListTasks(ctx, ports.TaskQuery{
		States: nonTerminalStates,
		Order:  ports.TaskOrderQueueAsc,
	})
	if err != nil {
		return 0, fmt.Errorf("list existing tasks: %w", err)
	}
	var maxOrder int64
	for _, t := range existing {
		if t != nil && t.QueueOrder > maxOrder {
			maxOrder = t.QueueOrder
		}
	}
	return maxOrder + 1, nil
}

func hasActiveDuplicateTask(ctx context.Context, store *sqlite.ExclusiveStore, uris []string) (bool, error) {
	if len(uris) == 0 {
		return false, nil
	}
	if ih, ok := task.ParseMagnetInfoHash(uris[0]); ok {
		matches, err := store.FindByInfoHash(ctx, ih)
		if err != nil {
			return false, err
		}
		for _, m := range matches {
			if m != nil && !m.State.IsTerminal() {
				return true, nil
			}
		}
	}
	for _, u := range uris {
		matches, err := store.FindByURI(ctx, u)
		if err != nil {
			return false, err
		}
		for _, m := range matches {
			if m != nil && !m.State.IsTerminal() {
				return true, nil
			}
		}
	}
	return false, nil
}
