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
	"strconv"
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
	"github.com/wentf9/kakera/internal/entry/aria2rpc"
	"github.com/wentf9/kakera/internal/entry/cli"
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

func TestDiffOptionLayers_All27FieldsAndEdgeCases(t *testing.T) {
	t.Cleanup(func() { goleak.VerifyNone(t) })

	if got := len(option.FirstClassKeys()); got != 29 {
		t.Fatalf("FirstClassKeys() len = %d, want 29 (update diffOptionLayers)", got)
	}

	var empty option.GlobalOptionLayer
	if got := diffOptionLayers(empty, empty); len(got) != 0 {
		t.Fatalf("empty diff = %v, want empty", got)
	}

	type layerMut = func(*option.GlobalOptionLayer)
	optCase := func(key string, set1, set2 layerMut) struct {
		key  string
		set1 layerMut
		set2 layerMut
	} {
		return struct {
			key  string
			set1 layerMut
			set2 layerMut
		}{key: key, set1: set1, set2: set2}
	}
	cases := []struct {
		key  string
		set1 layerMut
		set2 layerMut
	}{
		optCase("download.allow_overwrite",
			func(l *option.GlobalOptionLayer) { l.AllowOverwrite = algebraic.Some(false) },
			func(l *option.GlobalOptionLayer) { l.AllowOverwrite = algebraic.Some(true) }),
		optCase("download.all_proxy",
			func(l *option.GlobalOptionLayer) { l.AllProxy = algebraic.Some("") },
			func(l *option.GlobalOptionLayer) { l.AllProxy = algebraic.Some("http://127.0.0.1:8080") }),
		optCase("download.auto_file_renaming",
			func(l *option.GlobalOptionLayer) { l.AutoFileRenaming = algebraic.Some(true) },
			func(l *option.GlobalOptionLayer) { l.AutoFileRenaming = algebraic.Some(false) }),
		optCase("download.bt_sequential",
			func(l *option.GlobalOptionLayer) { l.SequentialDownload = algebraic.Some(false) },
			func(l *option.GlobalOptionLayer) { l.SequentialDownload = algebraic.Some(true) }),
		optCase("download.check_certificate",
			func(l *option.GlobalOptionLayer) { l.CheckCertificate = algebraic.Some(true) },
			func(l *option.GlobalOptionLayer) { l.CheckCertificate = algebraic.Some(false) }),
		optCase("download.connect_timeout",
			func(l *option.GlobalOptionLayer) { l.ConnectTimeout = algebraic.Some(mustDuration(t, "5s")) },
			func(l *option.GlobalOptionLayer) { l.ConnectTimeout = algebraic.Some(mustDuration(t, "10s")) }),
		optCase("download.continue",
			func(l *option.GlobalOptionLayer) { l.Continue = algebraic.Some(true) },
			func(l *option.GlobalOptionLayer) { l.Continue = algebraic.Some(false) }),
		optCase("download.dir",
			func(l *option.GlobalOptionLayer) { l.Dir = algebraic.Some("/a") },
			func(l *option.GlobalOptionLayer) { l.Dir = algebraic.Some("/b") }),
		optCase("download.header",
			func(l *option.GlobalOptionLayer) { l.Header = algebraic.Some([]string{}) },
			func(l *option.GlobalOptionLayer) { l.Header = algebraic.Some([]string{"X-A: 1"}) }),
		optCase("download.legacy_passthrough",
			func(l *option.GlobalOptionLayer) { l.LegacyPassthrough = map[string]string{"foo": "1"} },
			func(l *option.GlobalOptionLayer) { l.LegacyPassthrough = map[string]string{"foo": "2"} }),
		optCase("download.lowest_speed_limit",
			func(l *option.GlobalOptionLayer) { l.LowestSpeedLimit = algebraic.Some(mustByteRate(t, "0")) },
			func(l *option.GlobalOptionLayer) { l.LowestSpeedLimit = algebraic.Some(mustByteRate(t, "1K")) }),
		optCase("download.max_concurrent_downloads",
			func(l *option.GlobalOptionLayer) { l.MaxConcurrentDownloads = algebraic.Some(1) },
			func(l *option.GlobalOptionLayer) { l.MaxConcurrentDownloads = algebraic.Some(5) }),
		optCase("download.max_connection_per_server",
			func(l *option.GlobalOptionLayer) { l.MaxConnectionPerServer = algebraic.Some(2) },
			func(l *option.GlobalOptionLayer) { l.MaxConnectionPerServer = algebraic.Some(8) }),
		optCase("download.max_download_limit",
			func(l *option.GlobalOptionLayer) { l.MaxDownloadLimit = algebraic.Some(mustByteRate(t, "1M")) },
			func(l *option.GlobalOptionLayer) { l.MaxDownloadLimit = algebraic.Some(mustByteRate(t, "2M")) }),
		optCase("download.max_overall_download_limit",
			func(l *option.GlobalOptionLayer) { l.MaxOverallDownloadLimit = algebraic.Some(mustByteRate(t, "0")) },
			func(l *option.GlobalOptionLayer) { l.MaxOverallDownloadLimit = algebraic.Some(mustByteRate(t, "5M")) }),
		optCase("download.max_overall_upload_limit",
			func(l *option.GlobalOptionLayer) { l.MaxOverallUploadLimit = algebraic.Some(mustByteRate(t, "0")) },
			func(l *option.GlobalOptionLayer) { l.MaxOverallUploadLimit = algebraic.Some(mustByteRate(t, "1M")) }),
		optCase("download.max_tries",
			func(l *option.GlobalOptionLayer) { l.MaxTries = algebraic.Some(0) },
			func(l *option.GlobalOptionLayer) { l.MaxTries = algebraic.Some(3) }),
		optCase("download.max_upload_limit",
			func(l *option.GlobalOptionLayer) { l.MaxUploadLimit = algebraic.Some(mustByteRate(t, "1K")) },
			func(l *option.GlobalOptionLayer) { l.MaxUploadLimit = algebraic.Some(mustByteRate(t, "2K")) }),
		optCase("download.min_split_size",
			func(l *option.GlobalOptionLayer) { l.MinSplitSize = algebraic.Some(mustByteSize(t, "1M")) },
			func(l *option.GlobalOptionLayer) { l.MinSplitSize = algebraic.Some(mustByteSize(t, "4M")) }),
		optCase("download.referer",
			func(l *option.GlobalOptionLayer) { l.Referer = algebraic.Some("") },
			func(l *option.GlobalOptionLayer) { l.Referer = algebraic.Some("https://example.com") }),
		optCase("download.retry_wait",
			func(l *option.GlobalOptionLayer) { l.RetryWait = algebraic.Some(mustDuration(t, "0s")) },
			func(l *option.GlobalOptionLayer) { l.RetryWait = algebraic.Some(mustDuration(t, "2s")) }),
		optCase("download.seed_ratio",
			func(l *option.GlobalOptionLayer) { l.SeedRatio = algebraic.Some(0.0) },
			func(l *option.GlobalOptionLayer) { l.SeedRatio = algebraic.Some(1.5) }),
		optCase("download.seed_time",
			func(l *option.GlobalOptionLayer) { l.SeedTime = algebraic.Some(mustDuration(t, "0s")) },
			func(l *option.GlobalOptionLayer) { l.SeedTime = algebraic.Some(mustDuration(t, "30m")) }),
		optCase("download.split",
			func(l *option.GlobalOptionLayer) { l.Split = algebraic.Some(4) },
			func(l *option.GlobalOptionLayer) { l.Split = algebraic.Some(16) }),
		optCase("download.temp_dir",
			func(l *option.GlobalOptionLayer) { l.TempDir = algebraic.Some("/t1") },
			func(l *option.GlobalOptionLayer) { l.TempDir = algebraic.Some("/t2") }),
		optCase("download.timeout",
			func(l *option.GlobalOptionLayer) { l.Timeout = algebraic.Some(mustDuration(t, "10s")) },
			func(l *option.GlobalOptionLayer) { l.Timeout = algebraic.Some(mustDuration(t, "60s")) }),
		optCase("download.user_agent",
			func(l *option.GlobalOptionLayer) { l.UserAgent = algebraic.Some("") },
			func(l *option.GlobalOptionLayer) { l.UserAgent = algebraic.Some("Kakera/2") }),
	}
	if len(cases) != 27 {
		t.Fatalf("expected 27 test cases, got %d", len(cases))
	}

	var all1, all2 option.GlobalOptionLayer
	wantAll := make([]string, 0, 27)
	for _, tc := range cases {
		wantAll = append(wantAll, tc.key)
		var l1, l2 option.GlobalOptionLayer
		tc.set1(&l1)
		tc.set2(&l2)
		tc.set1(&all1)
		tc.set2(&all2)
		if got := diffOptionLayers(empty, l1); !slices.Equal(got, []string{tc.key}) {
			t.Fatalf("%s None->Some: got %v", tc.key, got)
		}
		if got := diffOptionLayers(l1, l2); !slices.Equal(got, []string{tc.key}) {
			t.Fatalf("%s Some1->Some2: got %v", tc.key, got)
		}
		if got := diffOptionLayers(l2, empty); !slices.Equal(got, []string{tc.key}) {
			t.Fatalf("%s Some2->None: got %v", tc.key, got)
		}
		if got := diffOptionLayers(l1, l1.Clone()); len(got) != 0 {
			t.Fatalf("%s equal: got %v", tc.key, got)
		}
	}
	slices.Sort(wantAll)
	if got := diffOptionLayers(all1, all2); !slices.Equal(got, wantAll) {
		t.Fatalf("all 27 diff = %v, want %v", got, wantAll)
	}

	withEmptyMap := option.GlobalOptionLayer{LegacyPassthrough: map[string]string{}}
	if got := diffOptionLayers(empty, withEmptyMap); len(got) != 0 {
		t.Fatalf("nil vs empty map diff = %v, want empty", got)
	}
	withTaskOnly := option.GlobalOptionLayer{Out: algebraic.Some("file.bin")}
	if got := diffOptionLayers(empty, withTaskOnly); len(got) != 0 {
		t.Fatalf("task-only diff = %v, want empty", got)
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

	mu         sync.Mutex
	staticUpds []engine.StaticConfigUpdate
	staticErr  func(ctx context.Context, call int, upd engine.StaticConfigUpdate) error
	openHook   func(logCfg config.LogConfig)
	schedCalls []int64
	schedErr   func(cbCtx context.Context, limit option.ByteRate) error
}

func newCoreReloaderHarness(
	t *testing.T,
	yamlContent string,
	envMap staticEnv,
	withDisk bool,
	withEngine bool,
	withSchedule bool,
	rpcServer *aria2rpc.Server,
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
	if err := normalizeOptionLayerDirs(sfs, &active.Config.EnvCLILayer, true); err != nil {
		t.Fatalf("normalize env: %v", err)
	}
	if err := normalizeOptionLayerDirs(sfs, &active.Config.YAMLLayer, true); err != nil {
		t.Fatalf("normalize yaml: %v", err)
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
	var reloadStatic staticConfigReloader
	if withEngine {
		reloadStatic = h.makeStaticReloader()
	}
	if withSchedule {
		h.schedHolder = newTestScheduleHolder(t, h, clk, logger, boot.envDownload.MaxOverallDownloadLimit.IsSome(), active.Config)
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
		reloadStatic:     reloadStatic,
		sinkFactory:      h.sinkFactory,
		schedHolder:      h.schedHolder,
		currentTargetDir: paths.targetDir,
		currentTempDir:   paths.tempDir,
		rpcServer:        rpcServer,
		yamlLayer:        boot.yamlLayer,
		dbLayer:          dbLayer,
		envLayer:         boot.envLayer,
		cliLayer:         boot.cliLayer,
		yamlDownload:     boot.yamlDownload,
		envDownload:      boot.envDownload,
		cliDownload:      boot.cliDownload,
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

func (h *coreReloaderHarness) makeStaticReloader() staticConfigReloader {
	return func(ctx context.Context, upd engine.StaticConfigUpdate) error {
		h.mu.Lock()
		h.staticUpds = append(h.staticUpds, engine.StaticConfigUpdate{
			YAMLLayer:        upd.YAMLLayer.Clone(),
			DefaultTargetDir: upd.DefaultTargetDir,
			DefaultTempDir:   upd.DefaultTempDir,
			DuplicatePolicy:  upd.DuplicatePolicy,
		})
		call := len(h.staticUpds)
		fn := h.staticErr
		h.mu.Unlock()
		if fn != nil {
			return fn(ctx, call, upd)
		}
		return nil
	}
}

func newTestScheduleHolder(
	t *testing.T,
	h *coreReloaderHarness,
	clk ports.Clock,
	logger *slog.Logger,
	envLimitSet bool,
	activeCfg *config.Config,
) *scheduleHolder {
	t.Helper()
	sh, err := newScheduleHolder(context.Background(), clk, func(cbCtx context.Context, limit option.ByteRate) error {
		h.mu.Lock()
		h.schedCalls = append(h.schedCalls, limit.BytesPerSec())
		fn := h.schedErr
		h.mu.Unlock()
		if fn != nil {
			return fn(cbCtx, limit)
		}
		return nil
	}, logger, envLimitSet)
	if err != nil {
		t.Fatalf("newScheduleHolder: %v", err)
	}
	t.Cleanup(func() { _ = sh.Close() })
	if err := sh.Apply(activeCfg); err != nil {
		t.Fatalf("initial schedule Apply: %v", err)
	}
	return sh
}

func (h *coreReloaderHarness) lastStatic() (engine.StaticConfigUpdate, int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.staticUpds) == 0 {
		return engine.StaticConfigUpdate{}, 0
	}
	return h.staticUpds[len(h.staticUpds)-1], len(h.staticUpds)
}

func TestCoreReload_YAMLDownloadReconcileEnvNoProxyAndRelativeDir(t *testing.T) {
	t.Cleanup(func() { goleak.VerifyNone(t) })

	work := t.TempDir()
	t.Chdir(work)
	storeDir := filepath.Join(work, "store")
	ctx := context.Background()

	initial := strings.Join([]string{
		"storage:",
		"  dir: " + storeDir,
		"download:",
		"  dir: ./rel-dl",
		"  split: 4",
		"  all_proxy: http://127.0.0.1:8080",
		"",
	}, "\n")
	h := newCoreReloaderHarness(t, initial, nil, false, true, false, nil)
	absRelDL := filepath.Join(work, "rel-dl")

	if err := os.RemoveAll(absRelDL); err != nil {
		t.Fatalf("remove rel-dl: %v", err)
	}
	if err := os.RemoveAll(storeDir); err != nil {
		t.Fatalf("remove storeDir: %v", err)
	}

	writeYAMLFile(t, h.cfgFile, strings.ReplaceAll(initial, "split: 4", "split: 12"))
	rep, err := h.reloader.ReloadFromYAML(ctx, false, false)
	if err != nil {
		t.Fatalf("ReloadFromYAML split: %v", err)
	}
	if !rep.Reloaded || rep.Unchanged || !slices.Equal(rep.Applied, []string{"download.split"}) {
		t.Fatalf("unexpected report: %+v", rep)
	}
	upd, n := h.lastStatic()
	if n != 1 || upd.YAMLLayer.Split.OrElse(0) != 12 || upd.YAMLLayer.Dir.OrElse("") != absRelDL {
		t.Fatalf("unexpected static update #%d: %+v", n, upd.YAMLLayer)
	}
	if _, statErr := os.Stat(absRelDL); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("unchanged rel-dl must not be recreated: %v", statErr)
	}
	if _, statErr := os.Stat(storeDir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("unchanged storeDir must not be recreated: %v", statErr)
	}

	if _, err := h.reloader.ApplyPatch(ctx, makeSparse(t, map[string]any{"log.level": "debug"}), false, false); err != nil {
		t.Fatalf("patch log.level: %v", err)
	}
	if _, count := h.lastStatic(); count != 1 {
		t.Fatalf("unrelated log.level patch must not call ReloadStaticConfig, got %d", count)
	}
	if _, err := h.reloader.ApplyPatch(ctx, makeSparse(t, map[string]any{"storage.duplicate_policy": "skip"}), false, false); err != nil {
		t.Fatalf("patch dup policy: %v", err)
	}
	upd, n = h.lastStatic()
	if n != 2 || upd.DuplicatePolicy != engine.DuplicateSkip || upd.YAMLLayer.Dir.OrElse("") != absRelDL {
		t.Fatalf("dup patch must preserve normalized relative dir: n=%d upd=%+v", n, upd)
	}

	writeYAMLFile(t, h.cfgFile, strings.Join([]string{
		"storage:",
		"  dir: " + storeDir,
		"proxy:",
		"  all_proxy: http://127.0.0.1:9090",
		"download:",
		"  dir: ./rel-dl-2",
		"  all_proxy: http://127.0.0.1:8080",
		"",
	}, "\n"))
	rep, err = h.reloader.ReloadFromYAML(ctx, false, false)
	if err != nil {
		t.Fatalf("ReloadFromYAML proxy reconcile: %v", err)
	}
	wantApplied := []string{"download.all_proxy", "download.dir", "download.split", "proxy.all_proxy"}
	if !slices.Equal(rep.Applied, wantApplied) {
		t.Fatalf("Applied = %v, want %v", rep.Applied, wantApplied)
	}
	upd, _ = h.lastStatic()
	if upd.YAMLLayer.AllProxy.IsSome() || upd.YAMLLayer.Split.IsSome() || upd.YAMLLayer.Dir.OrElse("") != filepath.Join(work, "rel-dl-2") {
		t.Fatalf("unexpected reconciled static update: %+v", upd.YAMLLayer)
	}
	if _, statErr := os.Stat(filepath.Join(work, "rel-dl-2")); statErr != nil {
		t.Fatalf("changed rel-dl-2 must be created: %v", statErr)
	}

	envNoProxy := staticEnv{config.EnvNoProxy: "localhost"}
	h2 := newCoreReloaderHarness(t, "storage:\n  dir: "+storeDir+"\n", envNoProxy, false, true, false, nil)
	writeYAMLFile(t, h2.cfgFile, "storage:\n  dir: "+storeDir+"\ndownload:\n  all_proxy: http://127.0.0.1:8080\n")
	rep2, err := h2.reloader.ReloadFromYAML(ctx, false, false)
	if err != nil {
		t.Fatalf("ReloadFromYAML EnvNoProxy: %v", err)
	}
	if !slices.Contains(rep2.Applied, "download.all_proxy") {
		t.Fatalf("expected download.all_proxy in Applied, got %v", rep2.Applied)
	}
	upd2, _ := h2.lastStatic()
	if upd2.YAMLLayer.AllProxy.IsSome() {
		t.Fatalf("EnvNoProxy-promoted AllProxy must be stripped from scheduler YAMLLayer, got %v", upd2.YAMLLayer.AllProxy)
	}
	if h2.reloader.Snapshot().Config.YAMLLayer.AllProxy.OrElse("") != "http://127.0.0.1:8080" {
		t.Fatalf("snapshot should keep YAML AllProxy, got %v", h2.reloader.Snapshot().Config.YAMLLayer.AllProxy)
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
	}), false, false)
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
	}), false, false); err != nil {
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
	}), false, false)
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
	hEntry := newCoreReloaderHarness(t, initial, nil, true, true, false, fx.daemon.reloader.rpcServer)
	unusedDir := filepath.Join(tmp, "must-not-create-tls")
	_, err := hEntry.reloader.ApplyPatch(context.Background(), makeSparse(t, map[string]any{
		"server.tls_cert": filepath.Join(tmp, "missing.crt"),
		"server.tls_key":  filepath.Join(tmp, "missing.key"),
		"storage.dir":     unusedDir,
	}), false, false)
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
	hA.staticErr = func(context.Context, int, engine.StaticConfigUpdate) error { return errEngine }
	hA.mu.Unlock()
	if _, err := hA.reloader.ApplyPatch(context.Background(), schedPatch(), false, false); !errors.Is(err, errEngine) {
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
	hB.staticErr = func(ctx context.Context, call int, _ engine.StaticConfigUpdate) error {
		if call == 2 {
			rbCtxLive.Store(ctx.Err() == nil)
			_, ok := ctx.Deadline()
			rbHasDeadline.Store(ok)
		}
		return nil
	}
	errSched := errors.New("sched boom")
	hB.schedErr = func(context.Context, option.ByteRate) error {
		reqCancel()
		return errSched
	}
	hB.mu.Unlock()
	if _, err := hB.reloader.ApplyPatch(reqCtx, schedPatch(), false, false); !errors.Is(err, errSched) {
		t.Fatalf("Case B err = %v, want %v", err, errSched)
	}
	hB.mu.Lock()
	if len(hB.staticUpds) != 2 || hB.staticUpds[1].DuplicatePolicy != engine.DuplicateReject {
		t.Fatalf("Case B expected 2 static calls reverting to reject, got %+v", hB.staticUpds)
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
	if err := fxC.daemon.reloader.rpcServer.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown rpcSrv: %v", err)
	}
	hC := newCoreReloaderHarness(t, "api:\n  enabled: false\n"+initial, nil, true, true, true, fxC.daemon.reloader.rpcServer)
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
	if _, err := hC.reloader.ApplyPatch(context.Background(), patchC, false, false); !errors.Is(err, aria2rpc.ErrServerClosed) {
		t.Fatalf("Case C err = %v, want aria2rpc.ErrServerClosed", err)
	}
	if hC.sinkFactory.Budget().Limit() != 32<<10 || hC.sinkFactory.BlockSize() != 16<<10 || holderHasCtrl(hC.schedHolder) {
		t.Fatalf("Case C core rollback failed: limit=%d block=%d sched=%v", hC.sinkFactory.Budget().Limit(), hC.sinkFactory.BlockSize(), holderHasCtrl(hC.schedHolder))
	}
	if last, n := hC.lastStatic(); n != 2 || last.DuplicatePolicy != engine.DuplicateReject {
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
		ConfigPath:    algebraic.Some(cfgPath),
		RPCListenAddr: algebraic.Some("127.0.0.1"),
		RPCListenPort: algebraic.Some(0),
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

	rep, err := daemon.reloader.ReloadFromYAML(ctx, false, false)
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
		"download.max_concurrent_downloads",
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

	opts := fetchLiveOptions(t, daemon.addr)
	wantRate := strconv.Itoa(2 << 20)
	if opts["split"] != float64(12) || opts["max-concurrent-downloads"] != float64(7) || opts["user-agent"] != "Custom/2" ||
		opts["max-overall-download-limit"] != wantRate || opts["dir"] != dir2 || opts["temp-dir"] != tmp1 {
		t.Fatalf("unexpected live options after reload: %v", opts)
	}

	if _, err := daemon.reloader.ApplyPatch(ctx, makeSparse(t, map[string]any{
		"schedule.enabled": false,
		"storage.temp_dir": "",
	}), false, false); err != nil {
		t.Fatalf("ApplyPatch disable schedule: %v", err)
	}
	if holderHasCtrl(daemon.reloader.schedHolder) {
		t.Fatal("expected scheduleHolder stopped")
	}
	opts2 := fetchLiveOptions(t, daemon.addr)
	if opts2["max-overall-download-limit"] != wantRate {
		t.Fatalf("D-08: expected retained limit %s, got %v", wantRate, opts2["max-overall-download-limit"])
	}
	if td, exists := opts2["temp-dir"]; exists && td != "" {
		t.Fatalf("expected cleared temp-dir, got %v", td)
	}
	snap := daemon.reloader.Snapshot()
	if snap.Config.Storage.TempDir != "" || snap.Config.Storage.DBName != "one.db" {
		t.Fatalf("unexpected snapshot after patch: %+v", snap.Config.Storage)
	}
}

func fetchLiveOptions(t *testing.T, addr string) map[string]any {
	t.Helper()
	tr := &http.Transport{}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 5 * time.Second}
	st, body := doV2HTTP(t, client, http.MethodGet, "http://"+addr+"/api/v2/options", "", "")
	if st != http.StatusOK {
		t.Fatalf("GET /api/v2/options = %d %s", st, body)
	}
	var opts map[string]any
	if err := jsonv2.Unmarshal([]byte(body), &opts); err != nil {
		t.Fatalf("unmarshal options: %v", err)
	}
	return opts
}
