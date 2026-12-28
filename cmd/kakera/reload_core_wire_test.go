package main

import (
	"context"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/entry/api"
	"github.com/wentf9/kakera/internal/entry/cli"
	"github.com/wentf9/kakera/internal/entry/httpserver"
	"github.com/wentf9/kakera/internal/host/config"
	"github.com/wentf9/kakera/internal/host/disk"
	"go.uber.org/goleak"
)

func mustByteSize(t *testing.T, raw string) option.ByteSize {
	t.Helper()
	sz, err := option.ParseByteSize(raw)
	if err != nil {
		t.Fatalf("ParseByteSize(%q): %v", raw, err)
	}
	return sz
}

func mustDuration(t *testing.T, raw string) algebraic.Duration {
	t.Helper()
	d, err := algebraic.ParseDuration(raw)
	if err != nil {
		t.Fatalf("ParseDuration(%q): %v", raw, err)
	}
	return d
}

func TestDiffDownloadConfig_All23FieldsAndEdgeCases(t *testing.T) {
	t.Cleanup(func() { goleak.VerifyNone(t) })

	var specKeys []string
	for _, sp := range config.AllFieldSpecs() {
		if strings.HasPrefix(sp.Key, "download.") {
			specKeys = append(specKeys, sp.Key)
		}
	}
	if len(specKeys) != 23 {
		t.Fatalf("download.* FieldSpecs len = %d, want 23", len(specKeys))
	}

	base := config.DefaultConfig()
	if got := diffConfigKeys(base, base); len(got) != 0 {
		t.Fatalf("empty diff = %v, want empty", got)
	}

	st5m, err := option.SeedTimeDuration(mustDuration(t, "5m"))
	if err != nil {
		t.Fatalf("SeedTimeDuration: %v", err)
	}
	type cfgMut = func(*config.Config)
	cases := []struct {
		key string
		mut cfgMut
	}{
		{"download.allow_overwrite", func(c *config.Config) { c.Download.AllowOverwrite = !c.Download.AllowOverwrite }},
		{"download.auto_file_renaming", func(c *config.Config) { c.Download.AutoFileRenaming = !c.Download.AutoFileRenaming }},
		{"download.check_certificate", func(c *config.Config) { c.Download.CheckCertificate = !c.Download.CheckCertificate }},
		{"download.connect_timeout", func(c *config.Config) { c.Download.ConnectTimeout = mustDuration(t, "10s") }},
		{"download.continue", func(c *config.Config) { c.Download.Continue = !c.Download.Continue }},
		{"download.header", func(c *config.Config) { c.Download.Header = []string{"X-A: 1"} }},
		{"download.lowest_speed_limit", func(c *config.Config) { c.Download.LowestSpeedLimit = mustByteRate(t, "1K") }},
		{"download.max_concurrent_downloads", func(c *config.Config) { c.Download.MaxConcurrentDownloads = 11 }},
		{"download.max_connection_per_server", func(c *config.Config) { c.Download.MaxConnectionPerServer = 8 }},
		{"download.max_download_limit", func(c *config.Config) { c.Download.MaxDownloadLimit = mustByteRate(t, "2M") }},
		{"download.max_overall_download_limit", func(c *config.Config) { c.Download.MaxOverallDownloadLimit = mustByteRate(t, "5M") }},
		{"download.max_overall_upload_limit", func(c *config.Config) { c.Download.MaxOverallUploadLimit = mustByteRate(t, "1M") }},
		{"download.max_tries", func(c *config.Config) { c.Download.MaxTries = 9 }},
		{"download.max_upload_limit", func(c *config.Config) { c.Download.MaxUploadLimit = mustByteRate(t, "2K") }},
		{"download.min_split_size", func(c *config.Config) { c.Download.MinSplitSize = mustByteSize(t, "4M") }},
		{"download.referer", func(c *config.Config) { c.Download.Referer = "https://example.com" }},
		{"download.retry_wait", func(c *config.Config) { c.Download.RetryWait = mustDuration(t, "2s") }},
		{"download.seed_ratio", func(c *config.Config) { c.Download.SeedRatio = 1.5 }},
		{"download.seed_time", func(c *config.Config) { c.Download.SeedTime = st5m }},
		{"download.bt_sequential", func(c *config.Config) { c.Download.SequentialDownload = !c.Download.SequentialDownload }},
		{"download.split", func(c *config.Config) { c.Download.Split = 8 }},
		{"download.timeout", func(c *config.Config) { c.Download.Timeout = mustDuration(t, "45s") }},
		{"download.user_agent", func(c *config.Config) { c.Download.UserAgent = "Kakera/2" }},
	}
	if len(cases) != 23 {
		t.Fatalf("expected 23 download.* cases, got %d", len(cases))
	}

	allMut := cloneConfig(base)
	wantAll := make([]string, 0, len(cases))
	for _, tc := range cases {
		wantAll = append(wantAll, tc.key)
		next := cloneConfig(base)
		tc.mut(&next)
		tc.mut(&allMut)
		if got := diffConfigKeys(base, &next); !slices.Equal(got, []string{tc.key}) {
			t.Fatalf("%s diff = %v, want [%s]", tc.key, got, tc.key)
		}
		cloned := cloneConfig(&next)
		if got := diffConfigKeys(&next, &cloned); len(got) != 0 {
			t.Fatalf("%s clone diff = %v, want empty", tc.key, got)
		}
	}
	slices.Sort(wantAll)
	if !slices.Equal(wantAll, specKeys) {
		t.Fatalf("tested download keys = %v, want specs %v", wantAll, specKeys)
	}
	if got := diffConfigKeys(base, &allMut); !slices.Equal(got, wantAll) {
		t.Fatalf("all 23 diff = %v, want %v", got, wantAll)
	}
}

type coreReloaderHarness struct {
	sfs         *osfs.ScopedFS
	cfgFile     string
	store       *stubRuntimeConfigRepo
	sinkFactory *disk.SinkFactory
	schedHolder *scheduleHolder
	reloader    *configReloader
	logBuf      *lockedBuffer

	mu          sync.Mutex
	globalSnaps []engine.GlobalRuntimeSnapshot
	globalErr   func(ctx context.Context, call int, snap engine.GlobalRuntimeSnapshot) error
	openHook    func(logCfg config.LogConfig)
	schedCalls  []algebraic.Option[option.ByteRate]
	schedErr    func(cbCtx context.Context, limit algebraic.Option[option.ByteRate]) error
}

func newCoreReloaderHarness(
	t *testing.T,
	yamlContent string,
	envMap staticEnv,
	withDisk bool,
	withEngine bool,
	withSchedule bool,
	httpServer *httpserver.Server,
) *coreReloaderHarness {
	t.Helper()
	sfs := osfs.NewScopedFS()
	cfgFile := filepath.Join(t.TempDir(), "kakera.yaml")
	writeYAMLFile(t, cfgFile, yamlContent)

	flags := &cli.ServeFlags{ConfigPath: algebraic.Some(cfgFile)}
	boot, err := bootstrapLayeredConfig(sfs, envMap, flags)
	if err != nil {
		t.Fatalf("bootstrapLayeredConfig: %v", err)
	}
	store := newStubRuntimeConfigRepo(nil)
	dbLayer, active, err := loadAndResolveWithDB(context.Background(), store, boot)
	if err != nil {
		t.Fatalf("loadAndResolveWithDB: %v", err)
	}
	paths, err := resolveStoragePaths(sfs, active.Config.Storage)
	if err != nil {
		t.Fatalf("resolveStoragePaths: %v", err)
	}

	clk := newFakeScheduleClock(time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC))
	logger, logBuf := newTestLoggerBuf()
	_, logCtrl, err := setupReloadableLogger(sfs, active.Config.Log, logBuf)
	if err != nil {
		t.Fatalf("setupReloadableLogger: %v", err)
	}
	t.Cleanup(func() { _ = logCtrl.Close() })

	h := &coreReloaderHarness{
		sfs:     sfs,
		cfgFile: cfgFile,
		store:   store,
		logBuf:  logBuf,
	}

	if withDisk {
		h.sinkFactory = newTestSinkFactory(t, sfs, active.Config.Storage)
	}
	var applyGlobal globalConfigApplier
	if withEngine {
		applyGlobal = h.makeGlobalApplier()
	}
	if withSchedule {
		h.schedHolder = newTestScheduleHolder(t, h, clk, logger, active.Config, active.Sources[scheduleDynamicLimitKey])
	}

	reloader, err := newConfigReloader(reloaderDeps{
		sfs:     sfs,
		store:   store,
		clk:     clk,
		cfgPath: boot.cfgPath,
		stderr:  logBuf,
		logger:  logger,
		logCtrl: logCtrl,
		openLog: func(logCfg config.LogConfig) (io.Writer, io.Closer, error) {
			h.mu.Lock()
			hook := h.openHook
			h.mu.Unlock()
			if hook != nil {
				hook(logCfg)
			}
			return openLogOutput(sfs, logCfg, logBuf)
		},
		boundAddr:        "127.0.0.1:6800",
		applyGlobal:      applyGlobal,
		sinkFactory:      h.sinkFactory,
		schedHolder:      h.schedHolder,
		currentTargetDir: paths.targetDir,
		currentTempDir:   paths.tempDir,
		httpServer:       httpServer,
		yamlLayer:        boot.yamlLayer,
		dbLayer:          dbLayer,
		envLayer:         boot.envLayer,
		cliLayer:         boot.cliLayer,
		active:           active,
	})
	if err != nil {
		t.Fatalf("newConfigReloader: %v", err)
	}
	t.Cleanup(reloader.Close)
	h.reloader = reloader
	return h
}

func newTestSinkFactory(t *testing.T, sfs *osfs.ScopedFS, st config.StorageConfig) *disk.SinkFactory {
	t.Helper()
	budget, err := disk.NewGlobalBufferBudget(st.DiskBufferBudget.Bytes())
	if err != nil {
		t.Fatalf("NewGlobalBufferBudget: %v", err)
	}
	bs, err := blockSizeToInt(st.DiskBlockSize)
	if err != nil {
		t.Fatalf("blockSizeToInt: %v", err)
	}
	sf, err := disk.NewSinkFactory(disk.FactoryConfig{FS: sfs, Budget: budget, BlockSize: bs})
	if err != nil {
		t.Fatalf("NewSinkFactory: %v", err)
	}
	return sf
}

func (h *coreReloaderHarness) makeGlobalApplier() globalConfigApplier {
	return func(ctx context.Context, snap engine.GlobalRuntimeSnapshot) error {
		h.mu.Lock()
		h.globalSnaps = append(h.globalSnaps, snap.Clone())
		call := len(h.globalSnaps)
		fn := h.globalErr
		h.mu.Unlock()
		if fn != nil {
			return fn(ctx, call, snap)
		}
		return nil
	}
}

func newTestScheduleHolder(
	t *testing.T,
	h *coreReloaderHarness,
	clk ports.Clock,
	logger *slog.Logger,
	activeCfg *config.Config,
	limitSrc config.LayerSource,
) *scheduleHolder {
	t.Helper()
	sh, err := newScheduleHolder(context.Background(), clk, func(cbCtx context.Context, limit algebraic.Option[option.ByteRate]) error {
		h.mu.Lock()
		h.schedCalls = append(h.schedCalls, limit)
		fn := h.schedErr
		h.mu.Unlock()
		if fn != nil {
			return fn(cbCtx, limit)
		}
		return nil
	}, logger)
	if err != nil {
		t.Fatalf("newScheduleHolder: %v", err)
	}
	t.Cleanup(func() { _ = sh.Close() })
	if err := sh.Apply(activeCfg, limitSrc); err != nil {
		t.Fatalf("initial schedule Apply: %v", err)
	}
	return sh
}

func (h *coreReloaderHarness) lastGlobal() (engine.GlobalRuntimeSnapshot, int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.globalSnaps) == 0 {
		return engine.GlobalRuntimeSnapshot{}, 0
	}
	return h.globalSnaps[len(h.globalSnaps)-1], len(h.globalSnaps)
}

func TestCoreReload_YAMLDownloadAndRelativeDir(t *testing.T) {
	t.Cleanup(func() { goleak.VerifyNone(t) })

	work := t.TempDir()
	t.Chdir(work)
	ctx := context.Background()

	initial := strings.Join([]string{
		"storage:",
		"  dir: ./rel-dl",
		"download:",
		"  split: 4",
		"  user_agent: Initial/1",
		"",
	}, "\n")
	h := newCoreReloaderHarness(t, initial, nil, false, true, false, nil)
	absRelDL := filepath.Join(work, "rel-dl")

	if err := os.RemoveAll(absRelDL); err != nil {
		t.Fatalf("remove rel-dl: %v", err)
	}

	writeYAMLFile(t, h.cfgFile, strings.ReplaceAll(initial, "split: 4", "split: 12"))
	rep, err := h.reloader.ReloadFromYAML(ctx, false, false, true)
	if err != nil {
		t.Fatalf("ReloadFromYAML split: %v", err)
	}
	if !rep.Reloaded || rep.Unchanged || !slices.Equal(rep.Applied, []string{"download.split"}) {
		t.Fatalf("unexpected report: %+v", rep)
	}
	snap, n := h.lastGlobal()
	if n != 1 || snap.Options.Split != 12 || snap.DefaultTargetDir.Raw() != absRelDL {
		t.Fatalf("unexpected global snapshot #%d: split=%d dir=%q", n, snap.Options.Split, snap.DefaultTargetDir.Raw())
	}
	if _, statErr := os.Stat(absRelDL); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("unchanged rel-dl must not be recreated: %v", statErr)
	}

	if _, err := h.reloader.ApplyPatch(ctx, makeSparse(t, map[string]any{"log.level": "debug"}), false, true); err != nil {
		t.Fatalf("patch log.level: %v", err)
	}
	if _, count := h.lastGlobal(); count != 1 {
		t.Fatalf("unrelated log.level patch must not call ApplyGlobalOptions, got %d", count)
	}
	if _, err := h.reloader.ApplyPatch(ctx, makeSparse(t, map[string]any{"storage.duplicate_policy": "skip"}), false, true); err != nil {
		t.Fatalf("patch dup policy: %v", err)
	}
	snap, n = h.lastGlobal()
	if n != 2 || snap.DuplicatePolicy != engine.DuplicateSkip || snap.DefaultTargetDir.Raw() != absRelDL {
		t.Fatalf("dup patch must preserve normalized relative dir: n=%d snap=%+v", n, snap)
	}

	writeYAMLFile(t, h.cfgFile, strings.Join([]string{
		"storage:",
		"  dir: ./rel-dl-2",
		"proxy:",
		"  all_proxy: http://127.0.0.1:9090",
		"download:",
		"  user_agent: Next/2",
		"",
	}, "\n"))
	rep, err = h.reloader.ReloadFromYAML(ctx, false, false, true)
	if err != nil {
		t.Fatalf("ReloadFromYAML dir+proxy: %v", err)
	}
	wantApplied := []string{"download.split", "download.user_agent", "proxy.all_proxy", "storage.dir"}
	if !slices.Equal(rep.Applied, wantApplied) {
		t.Fatalf("Applied = %v, want %v", rep.Applied, wantApplied)
	}
	snap, _ = h.lastGlobal()
	if snap.Options.Split != config.DefaultConfig().Download.Split ||
		snap.Options.UserAgent != "Next/2" ||
		snap.DefaultTargetDir.Raw() != filepath.Join(work, "rel-dl-2") {
		t.Fatalf("unexpected global snapshot after dir change: %+v", snap)
	}
	if _, statErr := os.Stat(filepath.Join(work, "rel-dl-2")); statErr != nil {
		t.Fatalf("changed rel-dl-2 must be created: %v", statErr)
	}
}

func TestCoreReload_StorageDiskPreflightAndTOCTOURollback(t *testing.T) {
	t.Cleanup(func() { goleak.VerifyNone(t) })

	ctx := context.Background()
	tmp := t.TempDir()
	sinkDirPath := filepath.Join(tmp, "sinks")
	sinkDir, err := osfs.ResolveLocalDir(sinkDirPath)
	if err != nil {
		t.Fatalf("ResolveLocalDir: %v", err)
	}
	initial := "storage:\n  dir: " + sinkDirPath + "\n  disk_buffer_budget: 32K\n  disk_block_size: 16K\n"
	h := newCoreReloaderHarness(t, initial, nil, true, true, false, nil)

	dest, err := pathalg.ParseLocalRootedDestFor("active.bin", h.sfs.LocalPathFlavor())
	if err != nil {
		t.Fatalf("ParseLocalRootedDestFor: %v", err)
	}
	sink, err := h.sinkFactory.OpenSink(ctx, ports.DiskSinkConfig{
		Dir: sinkDir, Dest: dest, TotalLength: task.UnknownLength,
	})
	if err != nil {
		t.Fatalf("OpenSink: %v", err)
	}

	unusedDir := filepath.Join(tmp, "must-not-create")
	_, err = h.reloader.ApplyPatch(ctx, makeSparse(t, map[string]any{
		"storage.disk_buffer_budget": "8K",
		"storage.disk_block_size":    "8K",
		"storage.dir":                unusedDir,
		"log.level":                  "debug",
	}), false, true)
	if !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("preflight err = %v, want ErrInvalidConfig", err)
	}
	if _, saves := h.store.snapshot(); saves != 0 {
		t.Fatalf("preflight failure must not write SQLite, saves=%d", saves)
	}
	if _, statErr := os.Stat(unusedDir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("preflight failure must not create storage.dir: %v", statErr)
	}
	if h.sinkFactory.Budget().Limit() != 32<<10 || h.sinkFactory.BlockSize() != 16<<10 {
		t.Fatalf("sinkFactory mutated on preflight failure")
	}
	if err := sink.Close(); err != nil {
		t.Fatalf("sink.Close: %v", err)
	}

	if _, err := h.reloader.ApplyPatch(ctx, makeSparse(t, map[string]any{
		"storage.disk_buffer_budget": "16K",
		"storage.disk_block_size":    "8K",
	}), false, true); err != nil {
		t.Fatalf("shrink 16K/8K: %v", err)
	}
	if h.sinkFactory.Budget().Limit() != 16<<10 || h.sinkFactory.BlockSize() != 8<<10 {
		t.Fatalf("unexpected sinkFactory after shrink: limit=%d block=%d", h.sinkFactory.Budget().Limit(), h.sinkFactory.BlockSize())
	}

	var toctouSink ports.DiskSink
	var hooked atomic.Bool
	h.mu.Lock()
	h.openHook = func(config.LogConfig) {
		if hooked.CompareAndSwap(false, true) {
			s, oErr := h.sinkFactory.OpenSink(ctx, ports.DiskSinkConfig{
				Dir: sinkDir, Dest: dest, TotalLength: task.UnknownLength,
			})
			if oErr == nil {
				toctouSink = s
			}
		}
	}
	h.mu.Unlock()
	t.Cleanup(func() {
		if toctouSink != nil {
			_ = toctouSink.Close()
		}
	})

	_, savesBefore := h.store.snapshot()
	_, err = h.reloader.ApplyPatch(ctx, makeSparse(t, map[string]any{
		"log.file":                   filepath.Join(tmp, "toctou.log"),
		"storage.disk_buffer_budget": "4K",
		"storage.disk_block_size":    "4K",
	}), false, true)
	if !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("TOCTOU commit err = %v, want ErrInvalidConfig", err)
	}
	dbEntries, savesAfter := h.store.snapshot()
	if savesAfter != savesBefore+2 || dbEntries["storage.disk_buffer_budget"] != `"16K"` {
		t.Fatalf("expected DB rollback on TOCTOU: saves %d->%d db=%v", savesBefore, savesAfter, dbEntries)
	}
	if h.reloader.Snapshot().Config.Storage.DiskBufferBudget.Bytes() != 16<<10 {
		t.Fatalf("active budget drifted after TOCTOU")
	}
}

func TestCoreReload_EntryPreflightSkipsEnsureRoot(t *testing.T) {
	t.Cleanup(func() { goleak.VerifyNone(t) })

	tmp := t.TempDir()
	initial := "api:\n  enabled: false\nstorage:\n  dir: " + filepath.Join(tmp, "sinks") + "\n"
	fx := startEntryDaemon(t, "bt:\n  enabled: false\napi:\n  enabled: false\nserver:\n  listen_addr: 127.0.0.1\n  listen_port: 0\n", nil, true)
	hEntry := newCoreReloaderHarness(t, initial, nil, true, true, false, fx.daemon.reloader.httpServer)
	unusedDir := filepath.Join(tmp, "must-not-create-tls")
	_, err := hEntry.reloader.ApplyPatch(context.Background(), makeSparse(t, map[string]any{
		"server.tls_cert": filepath.Join(tmp, "missing.crt"),
		"server.tls_key":  filepath.Join(tmp, "missing.key"),
		"storage.dir":     unusedDir,
	}), false, true)
	if !errors.Is(err, config.ErrInvalidConfig) || !strings.Contains(err.Error(), "tls_cert") {
		t.Fatalf("entry preflight err = %v, want tls_cert ErrInvalidConfig", err)
	}
	if _, statErr := os.Stat(unusedDir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("entry preflight failure must not create storage.dir: %v", statErr)
	}
}

func TestCoreReload_PartialFailureRollbackChains(t *testing.T) {
	t.Cleanup(func() { goleak.VerifyNone(t) })

	tmp := t.TempDir()
	baseDir := filepath.Join(tmp, "dl")
	initial := "storage:\n  dir: " + baseDir + "\n  disk_buffer_budget: 32K\n  disk_block_size: 16K\n  duplicate_policy: reject\nschedule:\n  enabled: false\n"
	schedPatch := func() config.SparseLayer {
		return makeSparse(t, map[string]any{
			"storage.disk_buffer_budget": "64K",
			"storage.disk_block_size":    "32K",
			"storage.duplicate_policy":   "skip",
			"schedule.enabled":           true,
			"schedule.windows": []map[string]any{
				{"start": "00:00", "end": "24:00", "limit": "2M"},
			},
		})
	}

	hA := newCoreReloaderHarness(t, initial, nil, true, true, true, nil)
	errEngine := errors.New("engine boom")
	hA.mu.Lock()
	hA.globalErr = func(context.Context, int, engine.GlobalRuntimeSnapshot) error { return errEngine }
	hA.mu.Unlock()
	if _, err := hA.reloader.ApplyPatch(context.Background(), schedPatch(), false, true); !errors.Is(err, errEngine) {
		t.Fatalf("Case A err = %v, want %v", err, errEngine)
	}
	if hA.sinkFactory.Budget().Limit() != 32<<10 || hA.sinkFactory.BlockSize() != 16<<10 || holderHasCtrl(hA.schedHolder) {
		t.Fatalf("Case A rollback failed: limit=%d block=%d sched=%v", hA.sinkFactory.Budget().Limit(), hA.sinkFactory.BlockSize(), holderHasCtrl(hA.schedHolder))
	}
	if db, _ := hA.store.snapshot(); len(db) != 0 {
		t.Fatalf("Case A DB not rolled back: %v", db)
	}

	hB := newCoreReloaderHarness(t, initial, nil, true, true, true, nil)
	reqCtx, reqCancel := context.WithCancel(context.Background())
	var rbCtxLive, rbHasDeadline atomic.Bool
	hB.mu.Lock()
	hB.globalErr = func(ctx context.Context, call int, _ engine.GlobalRuntimeSnapshot) error {
		if call == 2 {
			rbCtxLive.Store(ctx.Err() == nil)
			_, ok := ctx.Deadline()
			rbHasDeadline.Store(ok)
		}
		return nil
	}
	errSched := errors.New("sched boom")
	hB.schedErr = func(_ context.Context, limit algebraic.Option[option.ByteRate]) error {
		if limit.IsNone() {
			return nil
		}
		reqCancel()
		return errSched
	}
	hB.mu.Unlock()
	if _, err := hB.reloader.ApplyPatch(reqCtx, schedPatch(), false, true); !errors.Is(err, errSched) {
		t.Fatalf("Case B err = %v, want %v", err, errSched)
	}
	hB.mu.Lock()
	if len(hB.globalSnaps) != 2 || hB.globalSnaps[1].DuplicatePolicy != engine.DuplicateReject {
		t.Fatalf("Case B expected 2 global calls reverting to reject, got %+v", hB.globalSnaps)
	}
	hB.mu.Unlock()
	if !rbCtxLive.Load() || !rbHasDeadline.Load() {
		t.Fatalf("Case B rollback ctx must be live with deadline: live=%v deadline=%v", rbCtxLive.Load(), rbHasDeadline.Load())
	}
	if hB.sinkFactory.Budget().Limit() != 32<<10 || hB.sinkFactory.BlockSize() != 16<<10 || holderHasCtrl(hB.schedHolder) {
		t.Fatalf("Case B rollback failed")
	}
	if db, _ := hB.store.snapshot(); len(db) != 0 {
		t.Fatalf("Case B DB not rolled back: %v", db)
	}

	fxC := startEntryDaemon(t, "bt:\n  enabled: false\napi:\n  enabled: false\nserver:\n  listen_addr: 127.0.0.1\n  listen_port: 0\n", nil, true)
	if err := fxC.daemon.reloader.httpServer.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown httpServer: %v", err)
	}
	hC := newCoreReloaderHarness(t, "api:\n  enabled: false\n"+initial, nil, true, true, true, fxC.daemon.reloader.httpServer)
	patchC := makeSparse(t, map[string]any{
		"server.cors_allow_origin":   "https://example.org",
		"storage.disk_buffer_budget": "64K",
		"storage.disk_block_size":    "32K",
		"storage.duplicate_policy":   "allow",
		"schedule.enabled":           true,
		"schedule.windows": []map[string]any{
			{"start": "00:00", "end": "24:00", "limit": "2M"},
		},
	})
	if _, err := hC.reloader.ApplyPatch(context.Background(), patchC, false, true); !errors.Is(err, httpserver.ErrServerClosed) {
		t.Fatalf("Case C err = %v, want httpserver.ErrServerClosed", err)
	}
	if hC.sinkFactory.Budget().Limit() != 32<<10 || hC.sinkFactory.BlockSize() != 16<<10 || holderHasCtrl(hC.schedHolder) {
		t.Fatalf("Case C core rollback failed: limit=%d block=%d sched=%v", hC.sinkFactory.Budget().Limit(), hC.sinkFactory.BlockSize(), holderHasCtrl(hC.schedHolder))
	}
	if last, n := hC.lastGlobal(); n != 2 || last.DuplicatePolicy != engine.DuplicateReject {
		t.Fatalf("Case C engine rollback failed: n=%d last=%+v", n, last)
	}
	if db, _ := hC.store.snapshot(); len(db) != 0 {
		t.Fatalf("Case C DB not rolled back: %v", db)
	}
}

func TestCoreReload_EndToEndWithWireDaemon(t *testing.T) {
	t.Cleanup(func() { goleak.VerifyNone(t) })

	ctx := context.Background()
	tmp := t.TempDir()
	stateDir := filepath.Join(tmp, "state")
	dir1 := filepath.Join(tmp, "dl1")
	dir2 := filepath.Join(tmp, "dl2")
	tmp1 := filepath.Join(tmp, "tmp1")
	cfgPath := filepath.Join(tmp, "kakera.yaml")

	writeYAMLFile(t, cfgPath, strings.Join([]string{
		"bt:",
		"  enabled: false",
		"storage:",
		"  dir: " + dir1,
		"  state_dir: " + stateDir,
		"  db_name: one.db",
		"  part_suffix: .p1",
		"  auto_resume: true",
		"  duplicate_policy: reject",
		"  disk_buffer_budget: 32M",
		"  disk_block_size: 512K",
		"download:",
		"  split: 4",
		"schedule:",
		"  enabled: false",
		"",
	}, "\n"))

	env := staticEnv{config.EnvMaxConcurrentDownloads: "7"}
	flags := &cli.ServeFlags{
		ConfigPath: algebraic.Some(cfgPath),
		ListenAddr: algebraic.Some("127.0.0.1"),
		ListenPort: algebraic.Some(0),
	}
	stack := newShutdownStack(defaultShutdownGrace)
	stderr := &lockedBuffer{}
	daemon, err := wireDaemon(ctx, flags, env, stderr, stack, func(bool) {})
	if err != nil {
		t.Fatalf("wireDaemon: %v", err)
	}
	t.Cleanup(func() {
		_ = stack.Shutdown(ctx)
		if daemon.logCloser != nil {
			_ = daemon.logCloser.Close()
		}
	})

	writeYAMLFile(t, cfgPath, strings.Join([]string{
		"bt:",
		"  enabled: false",
		"storage:",
		"  dir: " + dir2,
		"  temp_dir: " + tmp1,
		"  state_dir: " + filepath.Join(tmp, "state2"),
		"  db_name: two.db",
		"  part_suffix: .p2",
		"  auto_resume: false",
		"  duplicate_policy: skip",
		"  disk_buffer_budget: 16M",
		"  disk_block_size: 256K",
		"download:",
		"  split: 12",
		"  max_concurrent_downloads: 2",
		"  user_agent: Custom/2",
		"schedule:",
		"  enabled: true",
		"  windows:",
		`    - start: "00:00"`,
		`      end: "24:00"`,
		`      limit: "2M"`,
		"",
	}, "\n"))

	rep, err := daemon.reloader.ReloadFromYAML(ctx, false, false, true)
	if err != nil {
		t.Fatalf("ReloadFromYAML: %v", err)
	}
	wantRO := []string{"storage.auto_resume", "storage.db_name", "storage.part_suffix", "storage.state_dir"}
	if !rep.Reloaded || !slices.Equal(rep.RequiresRestart, wantRO) {
		t.Fatalf("unexpected report: %+v", rep)
	}
	if !slices.IsSorted(rep.Applied) {
		t.Fatalf("Applied must be sorted: %v", rep.Applied)
	}
	for _, wantKey := range []string{
		"download.split",
		"download.user_agent",
		"schedule.enabled",
		"schedule.windows",
		"storage.dir",
		"storage.disk_block_size",
		"storage.disk_buffer_budget",
		"storage.duplicate_policy",
		"storage.temp_dir",
	} {
		if !slices.Contains(rep.Applied, wantKey) {
			t.Fatalf("missing %q in Applied=%v", wantKey, rep.Applied)
		}
	}

	if daemon.reloader.sinkFactory.Budget().Limit() != 16<<20 || daemon.reloader.sinkFactory.BlockSize() != 256<<10 {
		t.Fatalf("sinkFactory mismatch: limit=%d block=%d", daemon.reloader.sinkFactory.Budget().Limit(), daemon.reloader.sinkFactory.BlockSize())
	}
	if !holderHasCtrl(daemon.reloader.schedHolder) {
		t.Fatal("expected active scheduleHolder after reload")
	}

	cfgSnap := fetchLiveConfigV1(t, daemon.addr)
	if cfgSnap.Values.Download.Split != 12 || cfgSnap.Values.Download.MaxConcurrentDownloads != 7 ||
		cfgSnap.Values.Download.UserAgent != "Custom/2" ||
		cfgSnap.Values.Storage.Dir != dir2 || cfgSnap.Values.Storage.TempDir != tmp1 {
		t.Fatalf("unexpected live config after reload: dl=%+v storage=%+v", cfgSnap.Values.Download, cfgSnap.Values.Storage)
	}
	stats := fetchLiveStatsV1(t, daemon.addr)
	if stats.EffectiveDownloadLimit != 2<<20 {
		t.Fatalf("effective_download_limit = %d, want %d", stats.EffectiveDownloadLimit, 2<<20)
	}

	if _, err := daemon.reloader.ApplyPatch(ctx, makeSparse(t, map[string]any{
		"schedule.enabled": false,
		"storage.temp_dir": "",
	}), false, true); err != nil {
		t.Fatalf("ApplyPatch disable schedule: %v", err)
	}
	if holderHasCtrl(daemon.reloader.schedHolder) {
		t.Fatal("expected scheduleHolder stopped")
	}
	stats2 := fetchLiveStatsV1(t, daemon.addr)
	if stats2.EffectiveDownloadLimit != 0 {
		t.Fatalf("disabling schedule must clear dynamic download limit to 0, got %d", stats2.EffectiveDownloadLimit)
	}
	cfgSnap2 := fetchLiveConfigV1(t, daemon.addr)
	if cfgSnap2.Values.Storage.TempDir != "" {
		t.Fatalf("expected cleared temp_dir, got %q", cfgSnap2.Values.Storage.TempDir)
	}
	snap := daemon.reloader.Snapshot()
	if snap.Config.Storage.TempDir != "" || snap.Config.Storage.DBName != "one.db" {
		t.Fatalf("unexpected snapshot after patch: %+v", snap.Config.Storage)
	}
}

func fetchLiveConfigV1(t *testing.T, addr string) api.RuntimeConfigSnapshotDTO {
	t.Helper()
	tr := &http.Transport{}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 5 * time.Second}
	st, body := doV1HTTP(t, client, http.MethodGet, "http://"+addr+"/kakera/api/v1/config", "", "")
	if st != http.StatusOK {
		t.Fatalf("GET /kakera/api/v1/config = %d %s", st, body)
	}
	var snap api.RuntimeConfigSnapshotDTO
	if err := jsonv2.Unmarshal([]byte(body), &snap); err != nil {
		t.Fatalf("unmarshal config: %v", err)
	}
	return snap
}

func fetchLiveStatsV1(t *testing.T, addr string) api.StatsResponse {
	t.Helper()
	tr := &http.Transport{}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 5 * time.Second}
	st, body := doV1HTTP(t, client, http.MethodGet, "http://"+addr+"/kakera/api/v1/stats", "", "")
	if st != http.StatusOK {
		t.Fatalf("GET /kakera/api/v1/stats = %d %s", st, body)
	}
	var stats api.StatsResponse
	if err := jsonv2.Unmarshal([]byte(body), &stats); err != nil {
		t.Fatalf("unmarshal stats: %v", err)
	}
	return stats
}
