package main

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/entry/cli"
	"github.com/wentf9/kakera/internal/host/config"
)

type layeredBootstrap struct {
	cfgPath      algebraic.Option[string]
	yamlLayer    config.SparseLayer
	envLayer     config.SparseLayer
	cliLayer     config.SparseLayer
	yamlDownload option.GlobalOptionLayer
	envDownload  option.GlobalOptionLayer
	cliDownload  option.GlobalOptionLayer
	resolved     config.ResolvedConfig
}

func loadYAMLSparse(sfs *osfs.ScopedFS, cfgPath algebraic.Option[string]) (config.SparseLayer, option.GlobalOptionLayer, error) {
	var zeroLayer config.SparseLayer
	path, ok := cfgPath.Get()
	if !ok {
		return config.NewSparseLayer(), option.GlobalOptionLayer{}, nil
	}
	dir, dest, err := osfs.SplitLocalFile(path)
	if err != nil {
		return zeroLayer, option.GlobalOptionLayer{}, fmt.Errorf("resolve config path: %w", err)
	}
	return config.LoadSparseFromScopedFS(sfs, dir, dest)
}

func bootstrapLayeredConfig(sfs *osfs.ScopedFS, env ports.EnvPort, flags *cli.ServeFlags) (layeredBootstrap, error) {
	var cfgPath algebraic.Option[string]
	if flags != nil {
		cfgPath = flags.ConfigPath
	}
	yamlLayer, yamlDownload, err := loadYAMLSparse(sfs, cfgPath)
	if err != nil {
		return layeredBootstrap{}, err
	}
	envLayer, envDownload, err := config.ParseEnvToSparse(env)
	if err != nil {
		return layeredBootstrap{}, err
	}
	cliLayer, cliDownload, err := buildCLILayer(flags)
	if err != nil {
		return layeredBootstrap{}, err
	}
	resolved, err := config.ResolveLayers(config.LayerStack{
		YAML:         yamlLayer,
		Env:          envLayer,
		CLI:          cliLayer,
		YAMLDownload: yamlDownload,
		EnvDownload:  envDownload,
		CLIDownload:  cliDownload,
	})
	if err != nil {
		return layeredBootstrap{}, err
	}
	return layeredBootstrap{
		cfgPath:      cfgPath,
		yamlLayer:    yamlLayer,
		envLayer:     envLayer,
		cliLayer:     cliLayer,
		yamlDownload: yamlDownload,
		envDownload:  envDownload,
		cliDownload:  cliDownload,
		resolved:     resolved,
	}, nil
}

func loadAndResolveWithDB(
	ctx context.Context,
	store runtimeConfigRepo,
	boot layeredBootstrap,
) (config.SparseLayer, config.ResolvedConfig, error) {
	var zeroLayer config.SparseLayer
	entries, err := store.GetRuntimeConfig(ctx)
	if err != nil {
		return zeroLayer, config.ResolvedConfig{}, fmt.Errorf("read runtime_config: %w", err)
	}
	dbLayer, err := config.DecodeDBSparse(entries)
	if err != nil {
		return zeroLayer, config.ResolvedConfig{}, fmt.Errorf(
			"invalid runtime_config in sqlite (delete the offending row from runtime_config to recover): %w",
			err,
		)
	}
	resolved, err := config.ResolveLayers(config.LayerStack{
		YAML:         boot.yamlLayer,
		DB:           dbLayer,
		Env:          boot.envLayer,
		CLI:          boot.cliLayer,
		YAMLDownload: boot.yamlDownload,
		EnvDownload:  boot.envDownload,
		CLIDownload:  boot.cliDownload,
	})
	if err != nil {
		return zeroLayer, config.ResolvedConfig{}, fmt.Errorf(
			"resolve runtime_config from sqlite (delete the offending row from runtime_config to recover): %w",
			err,
		)
	}
	return dbLayer, resolved, nil
}

func buildCLILayer(flags *cli.ServeFlags) (config.SparseLayer, option.GlobalOptionLayer, error) {
	var zeroLayer config.SparseLayer
	layer := config.NewSparseLayer()
	var dl option.GlobalOptionLayer
	if flags == nil {
		return layer, dl, nil
	}
	if d, ok := flags.Dir.Get(); ok {
		dl.Dir = algebraic.Some(d)
	}
	if td, ok := flags.TempDir.Get(); ok {
		dl.TempDir = algebraic.Some(td)
	}
	if n, ok := flags.MaxConcurrentDownloads.Get(); ok {
		dl.MaxConcurrentDownloads = algebraic.Some(n)
	}
	strFlags := []struct {
		key string
		opt algebraic.Option[string]
	}{
		{"storage.dir", flags.Dir},
		{"storage.temp_dir", flags.TempDir},
		{"storage.state_dir", flags.StateDir},
		{"server.listen_addr", flags.RPCListenAddr},
		{"log.level", flags.LogLevel},
		{"log.format", flags.LogFormat},
		{"log.file", flags.LogFile},
		{"webui.dir", flags.WebUIDir},
	}
	for _, f := range strFlags {
		if err := setOptionalSparseJSON(&layer, f.key, f.opt); err != nil {
			return zeroLayer, option.GlobalOptionLayer{}, err
		}
	}
	if err := setOptionalSparseJSON(&layer, "server.listen_port", flags.RPCListenPort); err != nil {
		return zeroLayer, option.GlobalOptionLayer{}, err
	}
	if err := setOptionalSparseJSON(&layer, "server.allow_origin_all", flags.AllowOriginAll); err != nil {
		return zeroLayer, option.GlobalOptionLayer{}, err
	}
	if err := setOptionalSparseJSON(&layer, "webui.enabled", flags.WebUI); err != nil {
		return zeroLayer, option.GlobalOptionLayer{}, err
	}
	if flags.RPCSecretSet {
		if err := layer.SetSecret("server.rpc_secret", flags.RPCSecret); err != nil {
			return zeroLayer, option.GlobalOptionLayer{}, err
		}
	}
	return layer, dl, nil
}

func setOptionalSparseJSON[T any](layer *config.SparseLayer, key string, opt algebraic.Option[T]) error {
	val, ok := opt.Get()
	if !ok {
		return nil
	}
	encoded, err := jsonv2.Marshal(val, jsonv2.Deterministic(true))
	if err != nil {
		return fmt.Errorf("%w: encode CLI flag %s", config.ErrInvalidConfig, key)
	}
	return layer.Set(key, jsontext.Value(encoded))
}

func resolveStateDBPaths(sfs *osfs.ScopedFS, st config.StorageConfig) (pathalg.LocalDir, pathalg.LocalRootedDest, error) {
	var zeroDir pathalg.LocalDir
	var zeroDest pathalg.LocalRootedDest
	stateRaw := strings.TrimSpace(st.StateDir)
	if stateRaw == "" {
		stateRaw = defaultStateDirPath
	}
	stateDir, err := osfs.ResolveLocalDir(stateRaw)
	if err != nil {
		return zeroDir, zeroDest, fmt.Errorf("resolve state dir: %w", err)
	}
	dbName, err := pathalg.ParseLocalRootedDestFor(st.DBName, sfs.LocalPathFlavor())
	if err != nil {
		return zeroDir, zeroDest, fmt.Errorf("parse db_name: %w", err)
	}
	return stateDir, dbName, nil
}

func setupReloadableLogger(sfs *osfs.ScopedFS, logCfg config.LogConfig, stderr io.Writer) (*slog.Logger, *cli.LogController, error) {
	level, err := cli.ParseLogLevel(logCfg.Level)
	if err != nil {
		return nil, nil, err
	}
	format, err := cli.ParseLogFormat(logCfg.Format)
	if err != nil {
		return nil, nil, err
	}
	out, closer, err := openLogOutput(sfs, logCfg, stderr)
	if err != nil {
		return nil, nil, err
	}
	logger, ctrl, err := cli.NewReloadableLogger(out, closer, level, format)
	if err != nil {
		if closer != nil {
			_ = closer.Close()
		}
		return nil, nil, err
	}
	return logger, ctrl, nil
}

func openLogOutput(sfs *osfs.ScopedFS, logCfg config.LogConfig, stderr io.Writer) (io.Writer, io.Closer, error) {
	if stderr == nil {
		stderr = io.Discard
	}
	if logCfg.File == "" {
		return stderr, nil, nil
	}
	logDir, logDest, err := osfs.SplitLocalFile(logCfg.File)
	if err != nil {
		return nil, nil, fmt.Errorf("resolve log file: %w", err)
	}
	rotWriter, err := osfs.NewRotatingLogWriter(sfs, logDir, logDest, logCfg.MaxSize.Bytes(), logCfg.MaxBackups)
	if err != nil {
		return nil, nil, fmt.Errorf("open rotating log writer: %w", err)
	}
	return io.MultiWriter(stderr, rotWriter), rotWriter, nil
}

func applyStartupLogDiff(
	sfs *osfs.ScopedFS,
	logCtrl *cli.LogController,
	logger *slog.Logger,
	stderr io.Writer,
	oldLog, newLog config.LogConfig,
) error {
	openLog := func(cfg config.LogConfig) (io.Writer, io.Closer, error) {
		return openLogOutput(sfs, cfg, stderr)
	}
	_, _, err := applyLogConfigWithOpener(sfs.LocalPathFlavor(), logCtrl, logger, stderr, openLog, oldLog, newLog, false)
	return err
}

func applyLogConfigWithOpener(
	flavor pathalg.LocalPathFlavor,
	logCtrl *cli.LogController,
	logger *slog.Logger,
	stderr io.Writer,
	openLog logOutputOpener,
	oldLog, newLog config.LogConfig,
	reopenLog bool,
) (reopened, degraded bool, err error) {
	if oldLog == newLog && (!reopenLog || newLog.File == "") {
		return false, false, nil
	}
	level, err := cli.ParseLogLevel(newLog.Level)
	if err != nil {
		return false, false, err
	}
	format, err := cli.ParseLogFormat(newLog.Format)
	if err != nil {
		return false, false, err
	}
	onlyLevel := oldLog.Format == newLog.Format &&
		oldLog.File == newLog.File &&
		oldLog.MaxSize == newLog.MaxSize &&
		oldLog.MaxBackups == newLog.MaxBackups
	if onlyLevel && (!reopenLog || newLog.File == "") {
		logCtrl.SetLevel(level)
		return false, false, nil
	}

	samePath, err := sameLogFilePath(flavor, oldLog.File, newLog.File)
	if err != nil {
		return false, false, err
	}
	openSucceeded := false
	err = logCtrl.Reconfigure(samePath, func() (io.Writer, io.Closer, error) {
		w, c, openErr := openLog(newLog)
		if openErr == nil && w != nil {
			openSucceeded = true
		}
		return w, c, openErr
	}, level, format)
	if err != nil {
		if openSucceeded {
			redacted := redact.Error(err)
			if logger != nil {
				logger.Warn("close previous log writer failed", slog.String("error", redacted))
			} else if stderr != nil {
				_, _ = fmt.Fprintf(stderr, "kakera: close previous log writer: %s\n", redacted)
			}
			return true, false, nil
		}
		return false, samePath, err
	}
	return true, false, nil
}

func sameLogFilePath(flavor pathalg.LocalPathFlavor, oldPath, newPath string) (bool, error) {
	if oldPath == "" || newPath == "" {
		return false, nil
	}
	oldDir, oldDest, err := osfs.SplitLocalFile(oldPath)
	if err != nil {
		return false, fmt.Errorf("resolve previous log file: %w", err)
	}
	newDir, newDest, err := osfs.SplitLocalFile(newPath)
	if err != nil {
		return false, fmt.Errorf("resolve log file: %w", err)
	}
	if flavor == pathalg.LocalPathFlavorWindows {
		return strings.EqualFold(oldDir.Raw(), newDir.Raw()) &&
			strings.EqualFold(oldDest.SlashPath(), newDest.SlashPath()), nil
	}
	return oldDir.Raw() == newDir.Raw() && oldDest.SlashPath() == newDest.SlashPath(), nil
}

func makeSIGHUPHandler(reloader *configReloader, logger *slog.Logger, stderr io.Writer, ctx context.Context) func() {
	if reloader == nil {
		return nil
	}
	return func() {
		report, err := reloader.ReloadFromYAML(ctx, true, false)
		if err != nil {
			if errors.Is(err, errReloaderClosed) || (ctx != nil && ctx.Err() != nil && errors.Is(err, ctx.Err())) {
				return
			}
			redacted := redact.Error(err)
			if logger != nil {
				logger.Error("config reload failed", slog.String("error", redacted))
			}
			if stderr != nil && (logger == nil || reloader.isLogDegraded()) {
				_, _ = fmt.Fprintf(stderr, "kakera: config reload failed: %s\n", redacted)
			}
			return
		}
		if report.AfterResponseFlush != nil {
			report.AfterResponseFlush()
		}
		if report.Reloaded && logger != nil {
			logger.Info("config reloaded",
				slog.Any("applied", report.Applied),
				slog.Any("deferred_until_idle", report.DeferredUntilIdle),
				slog.Any("requires_restart", report.RequiresRestart),
			)
		}
	}
}

func captureReadOnlySnapshot(resolved config.ResolvedConfig) (map[string]string, map[string]config.LayerSource) {
	st := resolved.Config.Storage
	vals := map[string]string{
		"storage.auto_resume": strconv.FormatBool(st.AutoResume),
		"storage.db_name":     st.DBName,
		"storage.part_suffix": st.PartSuffix,
		"storage.state_dir":   st.StateDir,
	}
	sources := map[string]config.LayerSource{
		"storage.auto_resume": resolved.Sources["storage.auto_resume"],
		"storage.db_name":     resolved.Sources["storage.db_name"],
		"storage.part_suffix": resolved.Sources["storage.part_suffix"],
		"storage.state_dir":   resolved.Sources["storage.state_dir"],
	}
	return vals, sources
}

func (r *configReloader) enforceReadOnlyLocked(candidate *config.ResolvedConfig) []string {
	var changed []string
	st := &candidate.Config.Storage
	checks := []struct {
		key     string
		current string
		restore func(string)
	}{
		{
			key:     "storage.auto_resume",
			current: strconv.FormatBool(st.AutoResume),
			restore: func(v string) { st.AutoResume = v == "true" },
		},
		{
			key:     "storage.db_name",
			current: st.DBName,
			restore: func(v string) { st.DBName = v },
		},
		{
			key:     "storage.part_suffix",
			current: st.PartSuffix,
			restore: func(v string) { st.PartSuffix = v },
		},
		{
			key:     "storage.state_dir",
			current: st.StateDir,
			restore: func(v string) { st.StateDir = v },
		},
	}
	for _, c := range checks {
		want := r.startupReadOnly[c.key]
		if c.current != want {
			changed = append(changed, c.key)
			c.restore(want)
			if candidate.Sources != nil {
				candidate.Sources[c.key] = r.startupReadOnlySources[c.key]
			}
		}
	}
	return changed
}

func expandResetKeys(patterns []string, scope ResetScope) ([]string, error) {
	allSpecs := config.AllFieldSpecs()
	expanded := make(map[string]struct{})
	for _, pattern := range patterns {
		if err := expandResetPattern(pattern, scope, allSpecs, expanded); err != nil {
			return nil, err
		}
	}
	return slices.Sorted(maps.Keys(expanded)), nil
}

func expandResetPattern(pattern string, scope ResetScope, allSpecs []config.FieldSpec, out map[string]struct{}) error {
	if pattern == "*" {
		addMatchingResetSpecs(allSpecs, "", scope, out)
		return nil
	}
	if prefix, isWild := strings.CutSuffix(pattern, ".*"); isWild {
		if prefix == "" || !addMatchingResetSpecs(allSpecs, prefix+".", scope, out) {
			return fmt.Errorf("%w: unknown config section %q", config.ErrInvalidConfig, redact.Text(pattern))
		}
		return nil
	}
	spec, ok := config.LookupFieldSpec(pattern)
	if !ok {
		return fmt.Errorf("%w: unknown config key %q", config.ErrInvalidConfig, redact.Text(pattern))
	}
	if spec.ReadOnly {
		return fmt.Errorf("%w: %s", errConfigReadOnly, spec.Key)
	}
	out[spec.Key] = struct{}{}
	return nil
}

func addMatchingResetSpecs(allSpecs []config.FieldSpec, prefix string, scope ResetScope, out map[string]struct{}) bool {
	matchedAny := false
	for _, spec := range allSpecs {
		if prefix != "" && !strings.HasPrefix(spec.Key, prefix) {
			continue
		}
		matchedAny = true
		if spec.ReadOnly {
			continue
		}
		if scope == ResetScopeDB && spec.Tier != config.FieldTier2App {
			continue
		}
		out[spec.Key] = struct{}{}
	}
	return matchedAny
}

func checkPrivilegedChanges(changed []string) error {
	var forbidden []string
	for _, key := range changed {
		if spec, ok := config.LookupFieldSpec(key); ok && spec.Privileged {
			forbidden = append(forbidden, key)
		}
	}
	if len(forbidden) > 0 {
		return fmt.Errorf("%w: %s", errConfigForbidden, strings.Join(forbidden, ", "))
	}
	return nil
}

func sparseLayerCanonicalEqual(a, b config.SparseLayer) (bool, error) {
	if a.Len() != b.Len() {
		return false, nil
	}
	for _, key := range a.Keys() {
		av, ok := a.Get(key)
		if !ok {
			return false, nil
		}
		bv, ok := b.Get(key)
		if !ok {
			return false, nil
		}
		eq, err := canonicalJSONEqual(key, av, bv)
		if err != nil {
			return false, err
		}
		if !eq {
			return false, nil
		}
	}
	return true, nil
}

func canonicalJSONEqual(key string, a, b jsontext.Value) (bool, error) {
	if err := a.Canonicalize(jsontext.CanonicalizeRawInts(false), jsonv2.Deterministic(true)); err != nil {
		return false, fmt.Errorf("%w: canonicalize config key %q", config.ErrInvalidConfig, key)
	}
	if err := b.Canonicalize(jsontext.CanonicalizeRawInts(false), jsonv2.Deterministic(true)); err != nil {
		return false, fmt.Errorf("%w: canonicalize config key %q", config.ErrInvalidConfig, key)
	}
	return bytes.Equal(a, b), nil
}
