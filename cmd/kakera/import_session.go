package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/entry/aria2rpc"
	"github.com/wentf9/kakera/internal/entry/cli"
	"github.com/wentf9/kakera/internal/host/config"
	"github.com/wentf9/kakera/internal/host/storage/sqlite"
	"github.com/wentf9/kakera/internal/host/sys"
)

type preparedSessionEntry struct {
	line   int
	uris   []string
	opts   option.TaskOptionLayer
	paused bool
}

type importSessionSummary struct {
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
	cfg, err := loadImportSessionConfig(sfs, env, flags)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "kakera: import-session: %s\n", redact.Error(err))
		return exitCodeError
	}

	entries, err := loadSessionEntries(sfs, flags.SessionPath)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "kakera: import-session: %s\n", redact.Error(err))
		return exitCodeError
	}

	prepared, err := prepareSessionEntries(sfs, entries, cfg.BT.Enabled, cfg.Storage.PartSuffix)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "kakera: import-session: %s\n", redact.Error(err))
		return exitCodeError
	}

	if flags.DryRun {
		queued, paused := countQueuedAndPaused(prepared)
		_, _ = fmt.Fprintf(stdout, "dry-run: validated %d task(s) (%d queued, %d paused) from %s (no changes written)\n",
			len(prepared), queued, paused, redact.Text(flags.SessionPath))
		return exitCodeOK
	}

	summary, err := executeSessionImport(ctx, sfs, cfg, prepared)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "kakera: import-session: %s\n", redact.Error(err))
		return exitCodeError
	}
	_, _ = fmt.Fprintf(stdout, "imported %d task(s) (%d queued, %d paused, %d skipped duplicates) from %s\n",
		summary.imported, summary.queued, summary.paused, summary.skippedDuplicates, redact.Text(flags.SessionPath))
	return exitCodeOK
}

func loadImportSessionConfig(
	sfs *osfs.ScopedFS,
	env ports.EnvPort,
	flags *cli.ImportSessionFlags,
) (*config.Config, error) {
	cfg, err := loadConfigFileOrEnv(sfs, env, flags.ConfigPath)
	if err != nil {
		return nil, err
	}
	applyCommonStorageAndLogFlags(cfg, flags.Dir, flags.TempDir, flags.StateDir, flags.LogLevel, flags.LogFormat)
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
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

func prepareSessionEntries(
	sfs *osfs.ScopedFS,
	entries []cli.SessionEntry,
	btEnabled bool,
	partSuffix string,
) ([]preparedSessionEntry, error) {
	prepared := make([]preparedSessionEntry, 0, len(entries))
	flavor := sfs.LocalPathFlavor()
	for _, entry := range entries {
		if err := validateImportURIs(entry.URIs, btEnabled); err != nil {
			return nil, fmt.Errorf("line %d: %w", entry.Line, err)
		}
		opts, err := aria2rpc.MapAria2ToTaskOptionLayer(entry.ToAria2OptionMap())
		if err != nil {
			return nil, fmt.Errorf("line %d: invalid options: %w", entry.Line, err)
		}
		if err := normalizeOptionLayerDirs(sfs, &opts, false); err != nil {
			return nil, fmt.Errorf("line %d: %w", entry.Line, err)
		}
		if outRaw, ok := opts.Out.Get(); ok {
			dest, destErr := pathalg.ParseLocalRootedDestFor(outRaw, flavor)
			if destErr != nil {
				return nil, fmt.Errorf("line %d: invalid out path: %w", entry.Line, destErr)
			}
			if _, sufErr := dest.WithSuffix(partSuffix); sufErr != nil {
				return nil, fmt.Errorf("line %d: invalid out path: %w", entry.Line, sufErr)
			}
		}
		prepared = append(prepared, preparedSessionEntry{
			line:   entry.Line,
			uris:   entry.URIs,
			opts:   opts,
			paused: entry.Paused,
		})
	}
	return prepared, nil
}

func validateImportURIs(uris []string, btEnabled bool) error {
	if len(uris) == 0 {
		return fmt.Errorf("%w: empty URI list", engine.ErrInvalidURI)
	}
	proto := classifyImportURI(uris[0], btEnabled)
	if !proto.IsValid() {
		return fmt.Errorf("%w: %s", engine.ErrUnsupportedProtocol, redact.URL(uris[0]))
	}
	for i := 1; i < len(uris); i++ {
		if classifyImportURI(uris[i], btEnabled) != proto {
			return fmt.Errorf("%w: uris[%d] is incompatible with protocol %s", engine.ErrInvalidURI, i, proto)
		}
	}
	return nil
}

func classifyImportURI(uri string, btEnabled bool) task.Protocol {
	if isImportHTTPURI(uri) {
		return task.ProtocolHTTP
	}
	if btEnabled && isImportMagnetURI(uri) {
		return task.ProtocolBitTorrent
	}
	return task.ProtocolInvalid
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

func ensureImportDirectories(
	sfs *osfs.ScopedFS,
	cfg *config.Config,
	prepared []preparedSessionEntry,
) (storagePaths, error) {
	paths, err := resolveStoragePaths(sfs, cfg.Storage)
	if err != nil {
		return storagePaths{}, err
	}
	if err := normalizeOptionLayerDirs(sfs, &cfg.EnvCLILayer, true); err != nil {
		return storagePaths{}, err
	}
	if err := normalizeOptionLayerDirs(sfs, &cfg.YAMLLayer, true); err != nil {
		return storagePaths{}, err
	}
	for i := range prepared {
		if err := normalizeOptionLayerDirs(sfs, &prepared[i].opts, true); err != nil {
			return storagePaths{}, fmt.Errorf("line %d: %w", prepared[i].line, err)
		}
	}
	return paths, nil
}

func importPreparedEntries(
	ctx context.Context,
	eng *engine.Engine,
	prepared []preparedSessionEntry,
) (importSessionSummary, error) {
	summary := importSessionSummary{total: len(prepared)}
	for _, item := range prepared {
		_, addErr := eng.Tasks().AddURI(ctx, engine.AddURIRequest{
			URIs:    item.uris,
			Options: item.opts,
			Paused:  item.paused,
		})
		if addErr != nil {
			if errors.Is(addErr, engine.ErrDuplicateTask) {
				summary.skippedDuplicates++
				continue
			}
			return summary, fmt.Errorf("line %d: add task: %w", item.line, addErr)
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

func executeSessionImport(
	ctx context.Context,
	sfs *osfs.ScopedFS,
	cfg *config.Config,
	prepared []preparedSessionEntry,
) (importSessionSummary, error) {
	paths, err := ensureImportDirectories(sfs, cfg, prepared)
	if err != nil {
		return importSessionSummary{}, err
	}

	dupPolicy, err := parseDuplicatePolicy(cfg.Storage.DuplicatePolicy)
	if err != nil {
		return importSessionSummary{}, err
	}
	importDupPolicy := engine.DuplicateReject
	if dupPolicy == engine.DuplicateAllow {
		importDupPolicy = engine.DuplicateAllow
	}

	stack := newShutdownStack(defaultShutdownGrace)
	store, err := sqlite.Open(ctx, sqlite.Config{
		FS:     sfs,
		Dir:    paths.stateDir,
		DBName: paths.dbName,
	})
	if err != nil {
		return importSessionSummary{}, fmt.Errorf("open sqlite store: %w", err)
	}
	stack.Add("sqlite-store", func(context.Context) error {
		return store.Close()
	})

	eng, err := engine.New(engine.Config{
		Repo:             store,
		FS:               sfs,
		Clock:            sys.NewRealClock(),
		Entropy:          sys.NewCryptoEntropy(),
		DefaultTargetDir: paths.targetDir,
		DefaultTempDir:   paths.tempDir,
		StaticLayers:     engine.StaticLayers{EnvCLI: cfg.EnvCLILayer, YAML: cfg.YAMLLayer},
		PartSuffix:       cfg.Storage.PartSuffix,
		OfflineImport:    true,
		DuplicatePolicy:  importDupPolicy,
	})
	if err != nil {
		return importSessionSummary{}, errors.Join(fmt.Errorf("create import engine: %w", err), stack.Shutdown(ctx))
	}
	stack.Add("core-engine", func(shutCtx context.Context) error {
		return eng.Close(shutCtx)
	})

	if err := eng.Bootstrap(ctx); err != nil {
		return importSessionSummary{}, errors.Join(fmt.Errorf("bootstrap import engine: %w", err), stack.Shutdown(ctx))
	}

	summary, err := importPreparedEntries(ctx, eng, prepared)
	if err != nil {
		return summary, errors.Join(err, stack.Shutdown(ctx))
	}

	if err := stack.Shutdown(ctx); err != nil {
		return summary, fmt.Errorf("finalize session import: %w", err)
	}
	return summary, nil
}

func isImportHTTPURI(uri string) bool {
	if uri == "" || hasImportControlOrSpace(uri) {
		return false
	}
	var rest string
	switch {
	case len(uri) > len("http://") && strings.EqualFold(uri[:len("http://")], "http://"):
		rest = uri[len("http://"):]
	case len(uri) > len("https://") && strings.EqualFold(uri[:len("https://")], "https://"):
		rest = uri[len("https://"):]
	default:
		return false
	}
	end := strings.IndexAny(rest, "/?#")
	if end >= 0 {
		rest = rest[:end]
	}
	if at := strings.LastIndexByte(rest, '@'); at >= 0 {
		rest = rest[at+1:]
	}
	if rest == "" {
		return false
	}
	if rest[0] == '[' {
		return strings.IndexByte(rest, ']') > 1
	}
	host, _, _ := strings.Cut(rest, ":")
	return host != ""
}

func hasImportControlOrSpace(s string) bool {
	for i := range len(s) {
		if s[i] <= 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func isImportMagnetURI(uri string) bool {
	const prefix = "magnet:"
	if len(uri) <= len(prefix) || strings.ContainsAny(uri, "\x00\r\n") {
		return false
	}
	return strings.EqualFold(uri[:len(prefix)], prefix)
}
