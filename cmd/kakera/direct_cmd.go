package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/entry/cli"
	"github.com/wentf9/kakera/internal/host/config"
	"github.com/wentf9/kakera/internal/host/storage/sqlite"
	"github.com/wentf9/kakera/internal/host/sys"
	"github.com/wentf9/kakera/internal/termstyle"
)

const (
	maxDirectTorrentFileBytes  int64 = task.MaxTorrentMetaBytes
	maxDirectMetalinkFileBytes int64 = task.MaxMetalinkBytes
	directTTYTickInterval            = 100 * time.Millisecond
	directNonTTYTickInterval         = 1 * time.Second
	directFinalFetchTimeout          = 2 * time.Second
	directEventChannelBuf            = 64
	directTempDirPattern             = "kakera-direct-*"
)

type directEngineRuntime struct {
	eng        *engine.Engine
	clk        ports.Clock
	stateDir   pathalg.LocalDir
	cleanupDir func() error
	stack      *shutdownStack
}

type directMetaBlobs struct {
	torrent  []byte
	metalink []byte
}

func runDirectDownload(
	ctx context.Context,
	flags *cli.DirectFlags,
	env ports.EnvPort,
	stdout, stderr io.Writer,
) int {
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	if flags == nil || len(flags.Targets) == 0 {
		_, _ = fmt.Fprintln(stderr, "kakera: direct download requires at least one target")
		return exitCodeUsage
	}

	router, gracefulCtx, abortCtx, err := newProcessSignalRouter(ctx)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "kakera: %s\n", redact.Error(err))
		return exitCodeError
	}
	defer func() { _ = router.Close() }()

	return runDirectDownloadWithRouter(ctx, router, gracefulCtx, abortCtx, flags, env, stdout, stderr)
}

func runDirectDownloadWithRouter(
	ctx context.Context,
	router *sigIntRouter,
	gracefulCtx, abortCtx context.Context,
	flags *cli.DirectFlags,
	env ports.EnvPort,
	stdout, stderr io.Writer,
) int {
	sfs := osfs.NewScopedFS()
	blobs, err := loadDirectMetaBlobs(sfs, flags)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "kakera: %s\n", redact.Error(err))
		return exitCodeError
	}

	cfg, err := bootstrapDirectConfig(sfs, env, flags)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "kakera: %s\n", redact.Error(err))
		return exitCodeError
	}

	logger, err := buildDirectLogger(flags, stderr)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "kakera: %s\n", redact.Error(err))
		return exitCodeError
	}

	rt, err := startDirectEngine(gracefulCtx, abortCtx, sfs, env, cfg, logger)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "kakera: %s\n", redact.Error(err))
		return exitCodeError
	}
	// 先注册 cleanupDir，确保 LIFO 先关闭 SQLite 再清理临时状态目录。
	defer func() { _ = rt.cleanupDir() }()
	defer func() { _ = rt.stack.ShutdownWithAbort(ctx, abortCtx) }()

	return executeDirectDownload(gracefulCtx, abortCtx, router, sfs, rt, flags, blobs, env, stdout, stderr)
}

func loadDirectMetaBlobs(sfs *osfs.ScopedFS, flags *cli.DirectFlags) (directMetaBlobs, error) {
	if flags.IsTorrentFile {
		blob, err := loadAndValidateDirectTorrent(sfs, flags.Targets[0])
		if err != nil {
			return directMetaBlobs{}, err
		}
		return directMetaBlobs{torrent: blob}, nil
	}
	if flags.IsMetalinkFile {
		blob, err := loadAndValidateDirectMetalink(sfs, flags.Targets[0])
		if err != nil {
			return directMetaBlobs{}, err
		}
		return directMetaBlobs{metalink: blob}, nil
	}
	return directMetaBlobs{}, nil
}

func executeDirectDownload(
	gracefulCtx, abortCtx context.Context,
	router *sigIntRouter,
	sfs *osfs.ScopedFS,
	rt *directEngineRuntime,
	flags *cli.DirectFlags,
	blobs directMetaBlobs,
	env ports.EnvPort,
	stdout, stderr io.Writer,
) int {
	taskOpts := buildDirectTaskOptionLayer(flags)
	if err := normalizeOptionLayerDirs(sfs, &taskOpts, true); err != nil {
		_, _ = fmt.Fprintf(stderr, "kakera: %s\n", redact.Error(err))
		return exitCodeError
	}

	sub, err := rt.eng.Events().Subscribe(gracefulCtx)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "kakera: subscribe events: %s\n", redact.Error(err))
		return exitCodeError
	}
	defer sub.Close()

	startedAt := rt.clk.Now()
	addedTasks, err := submitDirectTasks(gracefulCtx, rt.eng, flags, blobs, taskOpts)
	if err != nil {
		if router.WasInterrupted() || errors.Is(err, context.Canceled) || errors.Is(gracefulCtx.Err(), context.Canceled) {
			return renderDirectInterrupted(gracefulCtx, router, stderr)
		}
		_, _ = fmt.Fprintf(stderr, "kakera: %s\n", redact.Error(err))
		return exitCodeError
	}

	lookupEnv := envLookupFunc(env)
	stderrIsTTY, statErr := detectTerminalWriter(stderr)
	if statErr != nil {
		stderrIsTTY = false
	}
	stdoutIsTTY, statErr := detectTerminalWriter(stdout)
	if statErr != nil {
		stdoutIsTTY = false
	}
	stdoutStyler := termstyle.NewStyler(flags.ResolveColorEnabled(stdoutIsTTY, lookupEnv))

	var renderer *cli.DirectProgressRenderer
	if !flags.Quiet && !flags.JSON {
		stderrStyler := termstyle.NewStyler(flags.ResolveColorEnabled(stderrIsTTY, lookupEnv))
		renderer = cli.NewDirectProgressRenderer(stderr, stderrIsTTY, stderrStyler)
	}

	// 租用中断通道以支持 HLS 直播首次 Ctrl+C 优雅交付，退出路径前幂等归还。
	intCh, releaseInt := router.AcquireInterruptChannel()
	defer releaseInt()
	watchRes, watchErr := watchDirectDownloads(
		gracefulCtx,
		rt.eng,
		sub,
		rt.clk,
		addedTasks,
		startedAt,
		renderer,
		stderr,
		stderrIsTTY,
		intCh,
		releaseInt,
		router.TriggerInterrupt,
	)
	releaseInt()
	elapsed := max(rt.clk.Now().Sub(startedAt), time.Duration(0))

	finalTasks := fetchDirectFinalTasks(gracefulCtx, rt.eng, addedTasks, watchRes)
	if renderer != nil && !watchRes.rendererFinished {
		if len(finalTasks) == 1 && finalTasks[0] != nil && finalTasks[0].State == task.StateCompleted {
			_ = renderer.Update(taskToProgressSnapshot(finalTasks[0], elapsed))
		}
		_ = renderer.Finish()
	}

	sub.Close()
	shutErr := rt.stack.ShutdownWithAbort(gracefulCtx, abortCtx)
	cleanErr := rt.cleanupDir()

	return renderDirectOutcomes(
		gracefulCtx,
		router,
		flags,
		watchRes,
		watchErr,
		finalTasks,
		elapsed,
		shutErr,
		cleanErr,
		stdout,
		stderr,
		stdoutStyler,
	)
}

func fetchDirectFinalTasks(
	gracefulCtx context.Context,
	eng *engine.Engine,
	addedTasks []*task.Task,
	watchRes directWatchResult,
) []*task.Task {
	if !watchRes.terminal {
		return nil
	}
	fetchCtx, cancelFetch := context.WithTimeout(context.WithoutCancel(gracefulCtx), directFinalFetchTimeout)
	defer cancelFetch()
	out := make([]*task.Task, len(addedTasks))
	for i, added := range addedTasks {
		if added == nil {
			continue
		}
		if fetched, err := eng.Tasks().Get(fetchCtx, added.GID); err == nil && fetched != nil {
			out[i] = fetched
			continue
		}
		if len(addedTasks) == 1 {
			out[i] = fallbackDirectTerminalTask(added, watchRes)
		} else {
			cp := added.Clone()
			out[i] = &cp
		}
	}
	return out
}

func renderDirectOutcomes(
	gracefulCtx context.Context,
	router *sigIntRouter,
	flags *cli.DirectFlags,
	watchRes directWatchResult,
	watchErr error,
	finalTasks []*task.Task,
	elapsed time.Duration,
	shutErr, cleanErr error,
	stdout, stderr io.Writer,
	stdoutStyler termstyle.Styler,
) int {
	if len(finalTasks) <= 1 {
		var finalTask *task.Task
		if len(finalTasks) == 1 {
			finalTask = finalTasks[0]
		}
		return renderDirectOutcome(
			gracefulCtx,
			router,
			flags,
			watchRes,
			watchErr,
			finalTask,
			elapsed,
			shutErr,
			cleanErr,
			stdout,
			stderr,
			stdoutStyler,
		)
	}
	if watchErr != nil {
		_, _ = fmt.Fprintf(stderr, "kakera: %s\n", redact.Error(watchErr))
		return exitCodeError
	}
	if !watchRes.terminal {
		return renderDirectInterrupted(gracefulCtx, router, stderr)
	}
	return renderMultiDirectOutcome(flags, watchRes, finalTasks, elapsed, shutErr, cleanErr, stdout, stderr, stdoutStyler)
}

func renderDirectOutcome(
	gracefulCtx context.Context,
	router *sigIntRouter,
	flags *cli.DirectFlags,
	watchRes directWatchResult,
	watchErr error,
	finalTask *task.Task,
	elapsed time.Duration,
	shutErr, cleanErr error,
	stdout, stderr io.Writer,
	stdoutStyler termstyle.Styler,
) int {
	if watchErr != nil {
		_, _ = fmt.Fprintf(stderr, "kakera: %s\n", redact.Error(watchErr))
		return exitCodeError
	}
	if !watchRes.terminal {
		return renderDirectInterrupted(gracefulCtx, router, stderr)
	}

	state := watchRes.state
	if finalTask != nil && finalTask.State.IsTerminal() {
		state = finalTask.State
	}
	switch state {
	case task.StateCompleted:
		return renderDirectCompletedOutcome(flags, finalTask, elapsed, shutErr, cleanErr, stdout, stderr, stdoutStyler)
	case task.StateError:
		return renderDirectErrorOutcome(watchRes, finalTask, stderr)
	case task.StateRemoved:
		_, _ = fmt.Fprintln(stderr, "kakera: download removed")
		return exitCodeError
	default:
		_, _ = fmt.Fprintf(stderr, "kakera: download ended in unexpected state %q\n", state.String())
		return exitCodeError
	}
}

func renderMultiDirectOutcome(
	flags *cli.DirectFlags,
	watchRes directWatchResult,
	finalTasks []*task.Task,
	elapsed time.Duration,
	shutErr, cleanErr error,
	stdout, stderr io.Writer,
	stdoutStyler termstyle.Styler,
) int {
	for _, ft := range finalTasks {
		if ft == nil {
			continue
		}
		switch ft.State {
		case task.StateCompleted:
			continue
		case task.StateError:
			return renderDirectErrorOutcome(watchRes, ft, stderr)
		case task.StateRemoved:
			_, _ = fmt.Fprintln(stderr, "kakera: download removed")
			return exitCodeError
		default:
			_, _ = fmt.Fprintf(stderr, "kakera: download ended in unexpected state %q\n", ft.State.String())
			return exitCodeError
		}
	}

	dtos := make([]cli.TaskDTO, len(finalTasks))
	for i, ft := range finalTasks {
		dtos[i] = toCLITaskDTO(ft)
	}
	if flags.JSON {
		if err := cli.RenderJSON(stdout, dtos); err != nil {
			_, _ = fmt.Fprintf(stderr, "kakera: write output: %s\n", redact.Error(err))
			return exitCodeError
		}
	} else {
		for _, dto := range dtos {
			if err := cli.RenderDirectCompleted(stdout, dto, elapsed, stdoutStyler); err != nil {
				_, _ = fmt.Fprintf(stderr, "kakera: write output: %s\n", redact.Error(err))
				return exitCodeError
			}
		}
	}
	if err := errors.Join(shutErr, cleanErr); err != nil {
		_, _ = fmt.Fprintf(stderr, "kakera: cleanup failed: %s\n", redact.Error(err))
		return exitCodeError
	}
	return exitCodeOK
}

func fallbackDirectTerminalTask(added *task.Task, watchRes directWatchResult) *task.Task {
	if added == nil {
		return nil
	}
	cp := added.Clone()
	if watchRes.state.IsValid() {
		cp.State = watchRes.state
	}
	if watchRes.errCode != 0 {
		cp.ErrorCode = watchRes.errCode
	}
	if watchRes.errMsg != "" {
		cp.ErrorMessage = watchRes.errMsg
	}
	return &cp
}

func renderDirectInterrupted(gracefulCtx context.Context, router *sigIntRouter, stderr io.Writer) int {
	if router.WasInterrupted() || errors.Is(gracefulCtx.Err(), context.Canceled) {
		_, _ = fmt.Fprintln(stderr, "kakera: download interrupted")
		return exitCodeSIGINT
	}
	if gracefulCtx.Err() != nil {
		_, _ = fmt.Fprintf(stderr, "kakera: download canceled: %s\n", redact.Error(gracefulCtx.Err()))
		return exitCodeError
	}
	_, _ = fmt.Fprintln(stderr, "kakera: download stopped unexpectedly")
	return exitCodeError
}

func renderDirectCompletedOutcome(
	flags *cli.DirectFlags,
	finalTask *task.Task,
	elapsed time.Duration,
	shutErr, cleanErr error,
	stdout, stderr io.Writer,
	stdoutStyler termstyle.Styler,
) int {
	dto := toCLITaskDTO(finalTask)
	var outErr error
	if flags.JSON {
		outErr = cli.RenderJSON(stdout, dto)
	} else {
		outErr = cli.RenderDirectCompleted(stdout, dto, elapsed, stdoutStyler)
	}
	if outErr != nil {
		_, _ = fmt.Fprintf(stderr, "kakera: write output: %s\n", redact.Error(outErr))
		return exitCodeError
	}
	if err := errors.Join(shutErr, cleanErr); err != nil {
		_, _ = fmt.Fprintf(stderr, "kakera: cleanup failed: %s\n", redact.Error(err))
		return exitCodeError
	}
	return exitCodeOK
}

func renderDirectErrorOutcome(watchRes directWatchResult, finalTask *task.Task, stderr io.Writer) int {
	errCode := watchRes.errCode
	errMsg := watchRes.errMsg
	if finalTask != nil {
		if finalTask.ErrorCode != 0 {
			errCode = finalTask.ErrorCode
		}
		if finalTask.ErrorMessage != "" {
			errMsg = finalTask.ErrorMessage
		}
	}
	errMsg = redact.Text(strings.TrimSpace(errMsg))
	switch {
	case errCode != 0 && errMsg != "":
		_, _ = fmt.Fprintf(stderr, "kakera: download failed [%d]: %s\n", errCode, errMsg)
	case errMsg != "":
		_, _ = fmt.Fprintf(stderr, "kakera: download failed: %s\n", errMsg)
	case errCode != 0:
		_, _ = fmt.Fprintf(stderr, "kakera: download failed [%d]\n", errCode)
	default:
		_, _ = fmt.Fprintln(stderr, "kakera: download failed")
	}
	return exitCodeError
}

func loadAndValidateDirectTorrent(sfs *osfs.ScopedFS, rawPath string) ([]byte, error) {
	blob, err := readDirectFileBounded(sfs, rawPath, maxDirectTorrentFileBytes)
	if err != nil {
		return nil, fmt.Errorf("read torrent file: %w", err)
	}
	if _, err := task.ParseTorrentMeta(blob); err != nil {
		return nil, fmt.Errorf("invalid torrent file: %w", err)
	}
	return blob, nil
}

// loadAndValidateDirectMetalink 受限读取并预校验本地 .meta4/.metalink 文档。
func loadAndValidateDirectMetalink(sfs *osfs.ScopedFS, rawPath string) ([]byte, error) {
	blob, err := readDirectFileBounded(sfs, rawPath, maxDirectMetalinkFileBytes)
	if err != nil {
		return nil, fmt.Errorf("read metalink file: %w", err)
	}
	if _, err := task.ParseMetalinkMeta(blob); err != nil {
		return nil, fmt.Errorf("invalid metalink file: %w", err)
	}
	return blob, nil
}

func readDirectFileBounded(sfs *osfs.ScopedFS, rawPath string, maxBytes int64) ([]byte, error) {
	if maxBytes <= 0 || maxBytes == math.MaxInt64 {
		return nil, fmt.Errorf("%w: maxBytes must be positive and below math.MaxInt64", ports.ErrInvalidArgument)
	}
	dir, dest, err := osfs.SplitLocalFile(rawPath)
	if err != nil {
		return nil, fmt.Errorf("resolve file path: %w", err)
	}
	var data []byte
	if err := sfs.WithRoot(dir, func(root ports.RootHandle) error {
		rc, openErr := root.OpenRead(dest)
		if openErr != nil {
			return openErr
		}
		buf, readErr := io.ReadAll(io.LimitReader(rc, maxBytes+1))
		closeErr := rc.Close()
		if readErr != nil {
			return readErr
		}
		if closeErr != nil {
			return closeErr
		}
		if int64(len(buf)) > maxBytes {
			return fmt.Errorf("file exceeds maximum allowed size of %d bytes", maxBytes)
		}
		data = buf
		return nil
	}); err != nil {
		return nil, err
	}
	return data, nil
}

func bootstrapDirectConfig(sfs *osfs.ScopedFS, env ports.EnvPort, flags *cli.DirectFlags) (*config.Config, error) {
	yamlLayer, yamlDownload, err := loadYAMLSparse(sfs, flags.ConfigPath)
	if err != nil {
		return nil, err
	}
	envLayer, envDownload, err := config.ParseEnvToSparse(env)
	if err != nil {
		return nil, err
	}
	resolved, err := config.ResolveLayers(config.LayerStack{
		YAML:         yamlLayer,
		Env:          envLayer,
		YAMLDownload: yamlDownload,
		EnvDownload:  envDownload,
	})
	if err != nil {
		return nil, err
	}
	cfg := resolved.Config

	if d, ok := flags.Dir.Get(); ok {
		cfg.Storage.Dir = d
		cfg.EnvCLILayer.Dir = algebraic.Some(d)
	} else if strings.TrimSpace(cfg.Storage.Dir) == "" {
		cfg.Storage.Dir = defaultDirPath
	}
	if td, ok := flags.TempDir.Get(); ok {
		cfg.Storage.TempDir = td
		cfg.EnvCLILayer.TempDir = algebraic.Some(td)
	}

	applyDirectAuthAndStreamingFlags(cfg, flags)

	if !flags.IsBitTorrentTarget() {
		cfg.BT.Enabled = false
	} else {
		cfg.BT.Enabled = true
		cfg.BT.AntiLeech.PersistBans = false
		if resolved.Sources["bt.listen_port"] == config.SourceDefault {
			cfg.BT.ListenPort = 0
		}
	}

	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// applyDirectAuthAndStreamingFlags 将直下命令行新增的 HTTP 认证与流媒体参数覆盖进运行时配置。
func applyDirectAuthAndStreamingFlags(cfg *config.Config, flags *cli.DirectFlags) {
	if cfg == nil || flags == nil {
		return
	}
	if p, ok := flags.LoadCookies.Get(); ok {
		cfg.Network.CookiesFile = p
	}
	if p, ok := flags.NetrcPath.Get(); ok {
		cfg.Network.NetrcPath = p
		if flags.Netrc.IsNone() {
			cfg.Network.NetrcEnabled = true
		}
	}
	if enabled, ok := flags.Netrc.Get(); ok {
		cfg.Network.NetrcEnabled = enabled
	}
	if mode, ok := flags.TrackSelection.Get(); ok {
		cfg.Streaming.TrackSelection = mode
	}
	if len(flags.AudioLanguages) > 0 {
		cfg.Streaming.AudioLanguages = slices.Clone(flags.AudioLanguages)
	}
	if len(flags.SubtitleLanguages) > 0 {
		cfg.Streaming.SubtitleLanguages = slices.Clone(flags.SubtitleLanguages)
	}
	if dur, ok := flags.HLSLiveDuration.Get(); ok {
		cfg.Streaming.HLSLiveMaxDuration = dur
	}
	if sz, ok := flags.HLSLiveMaxBytes.Get(); ok {
		cfg.Streaming.HLSLiveMaxBytes = sz
	}
	if fromStart, ok := flags.HLSLiveFromStart.Get(); ok {
		cfg.Streaming.HLSLiveFromStart = fromStart
	}
}

func buildDirectLogger(flags *cli.DirectFlags, stderr io.Writer) (*slog.Logger, error) {
	lvlRaw, ok := flags.LogLevel.Get()
	if !ok {
		return slog.New(slog.DiscardHandler), nil
	}
	lvl, err := cli.ParseLogLevel(lvlRaw)
	if err != nil {
		return nil, err
	}
	logger, _, err := cli.NewLogger(stderr, lvl, cli.LogFormatText)
	if err != nil {
		return nil, err
	}
	return logger, nil
}

func startDirectEngine(
	ctx, abortCtx context.Context,
	sfs *osfs.ScopedFS,
	env ports.EnvPort,
	cfg *config.Config,
	logger *slog.Logger,
) (*directEngineRuntime, error) {
	targetDir, err := resolveLocalTargetDir(cfg.Storage.Dir)
	if err != nil {
		return nil, err
	}
	if err := sfs.EnsureRoot(targetDir, defaultDirPerm); err != nil {
		return nil, fmt.Errorf("ensure download dir: %w", err)
	}
	tempDirOpt, err := resolveLocalTempDir(cfg.Storage.TempDir)
	if err != nil {
		return nil, err
	}
	if td, ok := tempDirOpt.Get(); ok {
		if err := sfs.EnsureRoot(td, defaultDirPerm); err != nil {
			return nil, fmt.Errorf("ensure temp dir: %w", err)
		}
	}
	if err := normalizeOptionLayerDirs(sfs, &cfg.EnvCLILayer, true); err != nil {
		return nil, err
	}
	if err := normalizeOptionLayerDirs(sfs, &cfg.YAMLLayer, true); err != nil {
		return nil, err
	}

	dbName, err := pathalg.ParseLocalRootedDestFor(cfg.Storage.DBName, sfs.LocalPathFlavor())
	if err != nil {
		return nil, fmt.Errorf("parse db_name: %w", err)
	}

	stateDir, cleanupTempDir, err := osfs.CreateTempDir(directTempDirPattern)
	if err != nil {
		return nil, fmt.Errorf("create temp state dir: %w", err)
	}

	stack := newShutdownStack(defaultShutdownGrace)
	committed := false
	defer func() {
		if !committed {
			_ = stack.ShutdownWithAbort(ctx, abortCtx)
			_ = cleanupTempDir()
		}
	}()

	store, err := sqlite.Open(ctx, sqlite.Config{
		FS:     sfs,
		Dir:    stateDir,
		DBName: dbName,
	})
	if err != nil {
		return nil, fmt.Errorf("open ephemeral sqlite store: %w", err)
	}
	stack.Add("sqlite-store", func(context.Context) error {
		return store.Close()
	})

	clk := sys.NewRealClock()
	entropy := sys.NewCryptoEntropy()
	reloaderRef := &reloaderSlot{}

	drivers, err := wireDiskAndProtocols(sfs, store, clk, env, cfg, reloaderRef, logger, stack)
	if err != nil {
		return nil, err
	}

	eng, err := engine.New(engine.Config{
		Repo:             store,
		FS:               sfs,
		Clock:            clk,
		Entropy:          entropy,
		DefaultTargetDir: targetDir,
		DefaultTempDir:   tempDirOpt,
		RangeFetcher:     drivers.fetcher,
		DiskSinkFactory:  drivers.sinkFactory,
		ExtraEngines:     drivers.protocols.extraEngines(),
		Hooks:            nil,
		StaticLayers: engine.StaticLayers{
			EnvCLI: cfg.EnvCLILayer,
			YAML:   cfg.YAMLLayer,
		},
		PartSuffix:            cfg.Storage.PartSuffix,
		AutoResumeOnBootstrap: false,
		DuplicatePolicy:       engine.DuplicateAllow,
	})
	if err != nil {
		return nil, fmt.Errorf("create core engine: %w", err)
	}
	stack.Add("core-engine", func(shutCtx context.Context) error {
		return eng.Close(shutCtx)
	})

	if err := eng.Bootstrap(ctx); err != nil {
		return nil, fmt.Errorf("bootstrap core engine: %w", err)
	}

	committed = true
	return &directEngineRuntime{
		eng:        eng,
		clk:        clk,
		stateDir:   stateDir,
		cleanupDir: cleanupTempDir,
		stack:      stack,
	}, nil
}

func buildDirectTaskOptionLayer(flags *cli.DirectFlags) option.TaskOptionLayer {
	var layer option.TaskOptionLayer
	if flags == nil {
		return layer
	}
	layer.Dir = flags.Dir
	layer.Out = flags.Out
	layer.TempDir = flags.TempDir
	if len(flags.Headers) > 0 {
		layer.Header = algebraic.Some(slices.Clone(flags.Headers))
	}
	layer.Split = flags.Split
	layer.MaxConnectionPerServer = flags.MaxConnectionPerServer
	layer.MaxDownloadLimit = flags.MaxDownloadLimit
	layer.MaxUploadLimit = flags.MaxUploadLimit
	layer.AllProxy = flags.AllProxy
	layer.UserAgent = flags.UserAgent
	layer.Referer = flags.Referer
	layer.Checksum = flags.Checksum
	layer.SelectFile = flags.SelectFile
	layer.SequentialDownload = flags.BTSequential
	layer.SeedRatio = flags.SeedRatio
	layer.SeedTime = flags.SeedTime
	layer.CheckCertificate = flags.CheckCertificate
	layer.AllowOverwrite = flags.AllowOverwrite
	layer.AutoFileRenaming = flags.AutoFileRenaming
	layer.Continue = flags.Continue
	layer.MaxTries = flags.MaxTries
	layer.RetryWait = flags.RetryWait
	layer.Timeout = flags.Timeout
	layer.ConnectTimeout = flags.ConnectTimeout

	if !flags.SeedTime.IsSome() && !flags.SeedRatio.IsSome() {
		layer.SeedTime = algebraic.Some(algebraic.ZeroDuration())
	}
	return layer
}

func submitDirectTasks(
	ctx context.Context,
	eng *engine.Engine,
	flags *cli.DirectFlags,
	blobs directMetaBlobs,
	taskOpts option.TaskOptionLayer,
) ([]*task.Task, error) {
	if flags.IsMetalinkFile {
		created, err := eng.Tasks().AddMetalink(ctx, engine.AddMetalinkRequest{
			MetaBlob: blobs.metalink,
			Options:  taskOpts,
		})
		if err != nil {
			return nil, err
		}
		if len(created) == 0 {
			return nil, errors.New("metalink document produced zero tasks")
		}
		return created, nil
	}
	if flags.IsTorrentFile {
		var webSeeds []string
		if len(flags.Targets) > 1 {
			webSeeds = flags.Targets[1:]
		}
		t, err := eng.Tasks().AddTorrent(ctx, engine.AddTorrentRequest{
			MetaBlob: blobs.torrent,
			URIs:     webSeeds,
			Options:  taskOpts,
		})
		if err != nil {
			return nil, err
		}
		return []*task.Task{t}, nil
	}
	t, err := eng.Tasks().AddURI(ctx, engine.AddURIRequest{
		URIs:    flags.Targets,
		Options: taskOpts,
	})
	if err != nil {
		return nil, err
	}
	return []*task.Task{t}, nil
}
