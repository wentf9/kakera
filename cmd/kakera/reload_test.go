package main

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/entry/cli"
	"github.com/wentf9/kakera/internal/host/automation"
	"github.com/wentf9/kakera/internal/host/config"
	"github.com/wentf9/kakera/internal/host/storage/sqlite"
	"go.uber.org/goleak"
)

type stubClock struct {
	ports.Clock
	now time.Time
}

func (c stubClock) Now() time.Time {
	return c.now
}

type stubRuntimeConfigRepo struct {
	mu      sync.Mutex
	entries map[string]string
	saves   int
	getErr  error
	saveErr []error
}

func newStubRuntimeConfigRepo(initial map[string]string) *stubRuntimeConfigRepo {
	cp := make(map[string]string, len(initial))
	maps.Copy(cp, initial)
	return &stubRuntimeConfigRepo{entries: cp}
}

func (s *stubRuntimeConfigRepo) GetRuntimeConfig(context.Context) (map[string]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.getErr != nil {
		return nil, s.getErr
	}
	return maps.Clone(s.entries), nil
}

func (s *stubRuntimeConfigRepo) SaveRuntimeConfig(_ context.Context, entries map[string]string, _ time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.saves++
	if len(s.saveErr) > 0 {
		err := s.saveErr[0]
		s.saveErr = s.saveErr[1:]
		if err != nil {
			return err
		}
	}
	cp := make(map[string]string, len(entries))
	maps.Copy(cp, entries)
	s.entries = cp
	return nil
}

func (s *stubRuntimeConfigRepo) snapshot() (map[string]string, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.entries), s.saves
}

type reloadHarness struct {
	reloader  *configReloader
	store     *stubRuntimeConfigRepo
	stderr    *lockedBuffer
	logger    *slog.Logger
	logCtrl   *cli.LogController
	openCount *atomic.Int32
	failOpen  *atomic.Bool
	cfgFile   string
}

func newTestReloader(
	t *testing.T,
	yamlContent *string,
	envMap staticEnv,
	flags *cli.ServeFlags,
	dbEntries map[string]string,
) *reloadHarness {
	t.Helper()
	sfs := osfs.NewScopedFS()
	var cfgFile string
	if yamlContent != nil {
		cfgFile = filepath.Join(t.TempDir(), "kakera.yaml")
		if err := os.WriteFile(cfgFile, []byte(*yamlContent), 0o600); err != nil {
			t.Fatalf("write yaml: %v", err)
		}
		if flags == nil {
			flags = &cli.ServeFlags{}
		}
		flags.ConfigPath = algebraic.Some(cfgFile)
	}
	boot, err := bootstrapLayeredConfig(sfs, envMap, flags)
	if err != nil {
		t.Fatalf("bootstrapLayeredConfig: %v", err)
	}
	store := newStubRuntimeConfigRepo(dbEntries)
	dbLayer, active, err := loadAndResolveWithDB(context.Background(), store, boot)
	if err != nil {
		t.Fatalf("loadAndResolveWithDB: %v", err)
	}
	stderr := &lockedBuffer{}
	logger, logCtrl, err := setupReloadableLogger(sfs, active.Config.Log, stderr)
	if err != nil {
		t.Fatalf("setupReloadableLogger: %v", err)
	}
	t.Cleanup(func() { _ = logCtrl.Close() })

	var openCount atomic.Int32
	var failOpen atomic.Bool
	opener := func(logCfg config.LogConfig) (io.Writer, io.Closer, error) {
		openCount.Add(1)
		if failOpen.Load() {
			return nil, nil, errors.New("injected log open failure")
		}
		return openLogOutput(sfs, logCfg, stderr)
	}
	reloader, err := newConfigReloader(reloaderDeps{
		sfs:       sfs,
		store:     store,
		clk:       stubClock{now: time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)},
		cfgPath:   boot.cfgPath,
		stderr:    stderr,
		logger:    logger,
		logCtrl:   logCtrl,
		openLog:   opener,
		boundAddr: "127.0.0.1:6800",
		yamlLayer: boot.yamlLayer,
		dbLayer:   dbLayer,
		envLayer:  boot.envLayer,
		cliLayer:  boot.cliLayer,
		active:    active,
	})
	if err != nil {
		t.Fatalf("newConfigReloader: %v", err)
	}
	t.Cleanup(reloader.Close)
	return &reloadHarness{
		reloader:  reloader,
		store:     store,
		stderr:    stderr,
		logger:    logger,
		logCtrl:   logCtrl,
		openCount: &openCount,
		failOpen:  &failOpen,
		cfgFile:   cfgFile,
	}
}

func makeSparse(t *testing.T, kvs map[string]any) config.SparseLayer {
	t.Helper()
	layer := config.NewSparseLayer()
	for k, v := range kvs {
		raw, err := jsonv2.Marshal(v, jsonv2.Deterministic(true))
		if err != nil {
			t.Fatalf("marshal %s: %v", k, err)
		}
		if err := layer.Set(k, jsontext.Value(raw)); err != nil {
			t.Fatalf("set %s: %v", k, err)
		}
	}
	return layer
}

func writeYAMLFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write yaml %s: %v", path, err)
	}
}

func TestResetScopeAndFailClosedReloader(t *testing.T) {
	defer goleak.VerifyNone(t)

	cases := []struct {
		scope ResetScope
		valid bool
		str   string
	}{
		{ResetScopeInvalid, false, "invalid"},
		{ResetScopeAll, true, "all"},
		{ResetScopeDB, true, "db"},
		{ResetScopeRuntime, true, "runtime"},
		{ResetScope(99), false, "invalid"},
	}
	for _, tc := range cases {
		if tc.scope.IsValid() != tc.valid || tc.scope.String() != tc.str {
			t.Fatalf("scope %d: got valid=%v str=%q, want %v %q", tc.scope, tc.scope.IsValid(), tc.scope.String(), tc.valid, tc.str)
		}
	}

	var zero configReloader
	var nilReloader *configReloader
	for _, r := range []*configReloader{&zero, nilReloader} {
		if r.IsValid() {
			t.Fatal("expected IsValid() == false for invalid/nil reloader")
		}
		if _, err := r.ReloadFromYAML(context.Background(), false, false, false); !errors.Is(err, errReloaderClosed) {
			t.Fatalf("ReloadFromYAML err = %v, want errReloaderClosed", err)
		}
		if _, err := r.ApplyPatch(context.Background(), config.NewSparseLayer(), false, false); !errors.Is(err, errReloaderClosed) {
			t.Fatalf("ApplyPatch err = %v, want errReloaderClosed", err)
		}
		if _, err := r.ResetKeys(context.Background(), []string{"log.level"}, ResetScopeAll, false); !errors.Is(err, errReloaderClosed) {
			t.Fatalf("ResetKeys err = %v, want errReloaderClosed", err)
		}
		if snap := r.Snapshot(); snap.Sources != nil || snap.BoundAddr != "" {
			t.Fatalf("expected zero snapshot, got %+v", snap)
		}
		r.Close()
		r.Close()
	}

	if _, err := newConfigReloader(reloaderDeps{}); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("newConfigReloader(empty) err = %v, want ErrInvalidConfig", err)
	}
}

func TestReloadFromYAML_LogFieldsAndSIGHUP(t *testing.T) {
	defer goleak.VerifyNone(t)
	tmp := t.TempDir()
	logA := filepath.Join(tmp, "a.log")
	logB := filepath.Join(tmp, "b.log")
	initial := "log:\n  level: info\n  format: text\n  file: " + logA + "\n  max_size: 10M\n  max_backups: 2\n"
	h := newTestReloader(t, &initial, nil, nil, nil)
	ctx := context.Background()

	writeYAMLFile(t, h.cfgFile, "log:\n  level: debug\n  format: text\n  file: "+logA+"\n  max_size: 10M\n  max_backups: 2\n")
	rep, err := h.reloader.ReloadFromYAML(ctx, false, false, true)
	if err != nil {
		t.Fatalf("level reload: %v", err)
	}
	if !rep.Reloaded || rep.Unchanged || !slices.Equal(rep.Applied, []string{"log.level"}) {
		t.Fatalf("unexpected level report: %+v", rep)
	}
	if h.openCount.Load() != 0 {
		t.Fatalf("expected 0 log reopens for level-only change, got %d", h.openCount.Load())
	}
	h.logger.Debug("debug-visible")
	if !strings.Contains(h.stderr.String(), "debug-visible") {
		t.Fatalf("expected debug message after SetLevel, stderr=%s", h.stderr.String())
	}

	rep, err = h.reloader.ReloadFromYAML(ctx, true, false, true)
	if err != nil {
		t.Fatalf("reopen reload: %v", err)
	}
	if !rep.Reloaded || rep.Unchanged || len(rep.Applied) != 0 {
		t.Fatalf("unexpected reopen report: %+v", rep)
	}
	if h.openCount.Load() != 1 {
		t.Fatalf("expected 1 log reopen on reopenLog=true, got %d", h.openCount.Load())
	}

	writeYAMLFile(t, h.cfgFile, "log:\n  level: warn\n  format: json\n  file: "+logB+"\n  max_size: 1M\n  max_backups: 5\n")
	sigCh := make(chan os.Signal, 1)
	reloadCh := make(chan os.Signal, 1)
	router, gracefulCtx, _, err := newSigIntRouterWithReload(ctx, sigCh, nil, reloadCh, nil)
	if err != nil {
		t.Fatalf("newSigIntRouterWithReload: %v", err)
	}
	defer func() { _ = router.Close() }()

	done := make(chan struct{}, 1)
	baseHandler := makeSIGHUPHandler(h.reloader, h.logger, h.stderr, gracefulCtx)
	router.SetReloadHandler(func() {
		baseHandler()
		select {
		case done <- struct{}{}:
		default:
		}
	})
	sendTestSignal(reloadCh, false)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for SIGHUP reload")
	}

	snap := h.reloader.Snapshot()
	wantSize, _ := option.NewByteSize(1 << 20)
	if snap.Config.Log.Level != "warn" || snap.Config.Log.Format != "json" ||
		snap.Config.Log.File != logB || snap.Config.Log.MaxSize != wantSize ||
		snap.Config.Log.MaxBackups != 5 {
		t.Fatalf("unexpected log config after SIGHUP: %+v", snap.Config.Log)
	}
	h.logger.Warn("json-line-check")
	data, err := os.ReadFile(logB)
	if err != nil {
		t.Fatalf("read logB: %v", err)
	}
	if !strings.Contains(string(data), `"msg":"json-line-check"`) {
		t.Fatalf("expected JSON record in logB, got %s", string(data))
	}
}

func TestReloadFromYAML_NoConfigPath(t *testing.T) {
	defer goleak.VerifyNone(t)
	h := newTestReloader(t, nil, nil, nil, nil)
	ctx := context.Background()

	rep, err := h.reloader.ReloadFromYAML(ctx, true, false, true)
	if err != nil || rep.Reloaded || !rep.Unchanged {
		t.Fatalf("expected unchanged no-op, got rep=%+v err=%v", rep, err)
	}
	if h.openCount.Load() != 0 {
		t.Fatalf("stderr logger must not reopen, got %d", h.openCount.Load())
	}

	logPath := filepath.Join(t.TempDir(), "nf.log")
	if _, err := h.reloader.ApplyPatch(ctx, makeSparse(t, map[string]any{"log.file": logPath}), false, true); err != nil {
		t.Fatalf("apply log.file: %v", err)
	}
	if _, err := h.reloader.ApplyPatch(ctx, makeSparse(t, map[string]any{"log.level": "debug"}), true, false); err != nil {
		t.Fatalf("apply runtime log.level: %v", err)
	}
	before := h.openCount.Load()
	rep, err = h.reloader.ReloadFromYAML(ctx, true, true, false)
	if err != nil {
		t.Fatalf("reload forceClearRuntime: %v", err)
	}
	if !rep.Reloaded || rep.Unchanged || !slices.Equal(rep.Applied, []string{"log.level"}) {
		t.Fatalf("unexpected report: %+v", rep)
	}
	if h.openCount.Load() != before+1 {
		t.Fatalf("expected reopen count %d, got %d", before+1, h.openCount.Load())
	}
	snap := h.reloader.Snapshot()
	if snap.Config.Log.Level != "info" || len(snap.RuntimeOverrides) != 0 || snap.Config.Log.File != logPath {
		t.Fatalf("unexpected snapshot after force clear: %+v", snap)
	}
}

func TestReloadFromYAML_ReadOnlyAndInvalidRollback(t *testing.T) {
	defer goleak.VerifyNone(t)
	tmp := t.TempDir()
	initial := "storage:\n  state_dir: " + filepath.Join(tmp, "s1") + "\n  db_name: one.db\n  part_suffix: .p1\n  auto_resume: true\nlog:\n  level: info\n"
	h := newTestReloader(t, &initial, nil, nil, nil)
	ctx := context.Background()

	updated := "storage:\n  state_dir: " + filepath.Join(tmp, "s2") + "\n  db_name: two.db\n  part_suffix: .p2\n  auto_resume: false\nlog:\n  level: debug\n"
	writeYAMLFile(t, h.cfgFile, updated)
	rep, err := h.reloader.ReloadFromYAML(ctx, false, false, true)
	if err != nil {
		t.Fatalf("reload with readonly changes: %v", err)
	}
	wantRO := []string{"storage.auto_resume", "storage.db_name", "storage.part_suffix", "storage.state_dir"}
	if !rep.Reloaded || rep.Unchanged || !slices.Equal(rep.Applied, []string{"log.level"}) || !slices.Equal(rep.RequiresRestart, wantRO) {
		t.Fatalf("unexpected report: %+v", rep)
	}
	if !strings.Contains(h.stderr.String(), "level=WARN") || !strings.Contains(h.stderr.String(), "restart required") {
		t.Fatalf("expected WARN log for read-only fields, got %s", h.stderr.String())
	}
	snap := h.reloader.Snapshot()
	if snap.Config.Storage.DBName != "one.db" || snap.Config.Storage.PartSuffix != ".p1" || !snap.Config.Storage.AutoResume {
		t.Fatalf("startup read-only values overwritten: %+v", snap.Config.Storage)
	}
	if snap.Sources["storage.db_name"] != config.SourceYAML {
		t.Fatalf("expected startup source yaml, got %v", snap.Sources["storage.db_name"])
	}

	if _, err := h.reloader.ApplyPatch(ctx, makeSparse(t, map[string]any{"log.level": "warn"}), false, false); err != nil {
		t.Fatalf("ApplyPatch after readonly reload: %v", err)
	}
	if got := h.reloader.Snapshot().Config.Storage.DBName; got != "one.db" {
		t.Fatalf("ApplyPatch drifted read-only db_name to %q", got)
	}

	for _, bad := range []string{
		"log:\n  format: not-a-format\n",
		"unknown_top_level: true\n",
		"log: [unclosed\n",
	} {
		writeYAMLFile(t, h.cfgFile, bad)
		if _, err := h.reloader.ReloadFromYAML(ctx, false, false, true); err == nil {
			t.Fatalf("expected error for invalid YAML %q", bad)
		}
		snap = h.reloader.Snapshot()
		if snap.Config.Log.Level != "warn" || snap.Config.Log.Format != "text" {
			t.Fatalf("expected active log preserved after rollback, got %+v", snap.Config.Log)
		}
	}
}

func TestApplyPatch_TiersLocksAndPrivilege(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()
	yaml := "log:\n  level: info\n"
	env := staticEnv{
		config.EnvLogFormat: "text",
		config.EnvAllProxy:  "http://alice:topsecret@127.0.0.1:8080",
	}
	flags := &cli.ServeFlags{
		LogFile: algebraic.Some(filepath.Join(t.TempDir(), "cli.log")),
	}
	h := newTestReloader(t, &yaml, env, flags, nil)

	_, err := h.reloader.ApplyPatch(ctx, makeSparse(t, map[string]any{"storage.db_name": "x.db"}), false, true)
	if !errors.Is(err, errConfigReadOnly) || !errors.Is(err, config.ErrReadOnlyField) || !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("readonly err = %v", err)
	}

	// Unauthenticated caller cannot mutate privileged server.secret.
	_, err = h.reloader.ApplyPatch(ctx, makeSparse(t, map[string]any{"server.secret": "newtok"}), false, false)
	if !errors.Is(err, errConfigForbidden) {
		t.Fatalf("expected errConfigForbidden for unauthenticated server.secret, got %v", err)
	}
	_, err = h.reloader.ApplyPatch(ctx, makeSparse(t, map[string]any{"server.secret": "[REDACTED]"}), false, false)
	if !errors.Is(err, config.ErrInvalidConfig) || errors.Is(err, errConfigForbidden) {
		t.Fatalf("expected ErrInvalidConfig (not forbidden) for unresolved redacted secret, got %v", err)
	}

	redactedProxy := h.reloader.Snapshot().Config.Proxy.Target.String()
	rep, err := h.reloader.ApplyPatch(ctx, makeSparse(t, map[string]any{"proxy.all_proxy": redactedProxy}), false, false)
	if err != nil || !rep.Unchanged {
		t.Fatalf("expected unchanged for redacted proxy, got rep=%+v err=%v", rep, err)
	}

	rep, err = h.reloader.ApplyPatch(ctx, makeSparse(t, map[string]any{"server.listen_port": 7000}), false, true)
	if err != nil || !rep.Reloaded {
		t.Fatalf("tier 1 patch: rep=%+v err=%v", rep, err)
	}
	dbEntries, saves := h.store.snapshot()
	if saves != 0 || len(dbEntries) != 0 {
		t.Fatalf("tier 1 must not save to DB: saves=%d entries=%v", saves, dbEntries)
	}
	if !slices.Equal(h.reloader.Snapshot().RuntimeOverrides, []string{"server.listen_port"}) {
		t.Fatalf("unexpected runtime overrides: %v", h.reloader.Snapshot().RuntimeOverrides)
	}

	// Unauthenticated forceClearRuntime clearing a privileged runtime override (api.enable_pprof) fails closed.
	if _, err := h.reloader.ApplyPatch(ctx, makeSparse(t, map[string]any{"api.enable_pprof": true}), true, true); err != nil {
		t.Fatalf("seed privileged runtime override: %v", err)
	}
	if _, err := h.reloader.ReloadFromYAML(ctx, false, true, false); !errors.Is(err, errConfigForbidden) {
		t.Fatalf("expected errConfigForbidden for unauthenticated forceClearRuntime clearing api.enable_pprof, got %v", err)
	}
	if _, err := h.reloader.ResetKeys(ctx, []string{"api.enable_pprof"}, ResetScopeRuntime, true); err != nil {
		t.Fatalf("cleanup privileged runtime override: %v", err)
	}

	if _, err := h.reloader.ApplyPatch(ctx, makeSparse(t, map[string]any{"log.format": "json"}), true, false); err != nil {
		t.Fatalf("temporary override of locked env key failed: %v", err)
	}
	if _, err := h.reloader.ApplyPatch(ctx, makeSparse(t, map[string]any{"log.format": "json"}), false, false); !errors.Is(err, errConfigLocked) {
		t.Fatalf("expected errConfigLocked for shadowed env key, got %v", err)
	}
	if _, err := h.reloader.ApplyPatch(ctx, makeSparse(t, map[string]any{"log.file": ""}), false, true); !errors.Is(err, errConfigLocked) {
		t.Fatalf("expected errConfigLocked for cli key, got %v", err)
	}
}

func TestApplyPatch_StaleRuntimeAndRollback(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()
	h := newTestReloader(t, nil, nil, nil, map[string]string{"log.level": `"warn"`})

	if _, err := h.reloader.ApplyPatch(ctx, makeSparse(t, map[string]any{"log.level": "debug"}), true, false); err != nil {
		t.Fatalf("temp log.level: %v", err)
	}
	if _, err := h.reloader.ApplyPatch(ctx, makeSparse(t, map[string]any{"log.level": "error"}), false, false); err != nil {
		t.Fatalf("perm log.level: %v", err)
	}
	snap := h.reloader.Snapshot()
	if snap.Config.Log.Level != "error" || snap.Sources["log.level"] != config.SourceDB {
		t.Fatalf("expected error from DB, got level=%s src=%s", snap.Config.Log.Level, snap.Sources["log.level"])
	}
	if slices.Contains(snap.RuntimeOverrides, "log.level") || !slices.Contains(snap.DBOverrides, "log.level") {
		t.Fatalf("expected stale runtime cleared and db persisted: db=%v rt=%v", snap.DBOverrides, snap.RuntimeOverrides)
	}

	_, savesBefore := h.store.snapshot()
	if _, err := h.reloader.ApplyPatch(ctx, makeSparse(t, map[string]any{"log.level": "bogus"}), false, false); err == nil {
		t.Fatal("expected error for invalid log.level")
	}
	if _, savesAfter := h.store.snapshot(); savesAfter != savesBefore {
		t.Fatalf("invalid patch must not save DB: before=%d after=%d", savesBefore, savesAfter)
	}

	h.failOpen.Store(true)
	_, err := h.reloader.ApplyPatch(ctx, makeSparse(t, map[string]any{
		"log.level": "debug",
		"log.file":  filepath.Join(t.TempDir(), "fail.log"),
	}), false, true)
	if err == nil {
		t.Fatal("expected error when log open fails")
	}
	gotDB, savesAfter := h.store.snapshot()
	if savesAfter != savesBefore+2 || gotDB["log.level"] != `"error"` || len(gotDB) != 1 {
		t.Fatalf("expected DB rollback to previous entry: saves=%d db=%v", savesAfter, gotDB)
	}
	if h.reloader.Snapshot().Config.Log.Level != "error" {
		t.Fatalf("expected in-memory rollback to error, got %s", h.reloader.Snapshot().Config.Log.Level)
	}
	rbErr := errors.New("disk full on rollback")
	h.store.saveErr = []error{nil, rbErr}
	_, err = h.reloader.ApplyPatch(ctx, makeSparse(t, map[string]any{
		"log.file": filepath.Join(t.TempDir(), "fail2.log"),
	}), false, true)
	if !errors.Is(err, rbErr) {
		t.Fatalf("expected joined rollback error, got %v", err)
	}
}

func TestResetKeys_ExactWildcardScopeAndPrivilege(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()
	h := newTestReloader(t, nil, nil, nil, map[string]string{
		"log.level":                `"debug"`,
		"log.file":                 `""`,
		"extproto.s3.region":       `"us-east-1"`,
		"storage.duplicate_policy": `"skip"`,
	})
	if _, err := h.reloader.ApplyPatch(ctx, makeSparse(t, map[string]any{
		"log.level":          "error",
		"server.listen_port": 7123,
	}), true, true); err != nil {
		t.Fatalf("seed runtime: %v", err)
	}

	if _, err := h.reloader.ResetKeys(ctx, []string{"log.level"}, ResetScopeInvalid, true); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("invalid scope err = %v", err)
	}
	if _, err := h.reloader.ResetKeys(ctx, []string{"nope.key"}, ResetScopeAll, true); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("unknown key err = %v", err)
	}
	if _, err := h.reloader.ResetKeys(ctx, []string{"nope.*"}, ResetScopeAll, true); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("unknown section err = %v", err)
	}
	if _, err := h.reloader.ResetKeys(ctx, []string{"storage.state_dir"}, ResetScopeAll, true); !errors.Is(err, errConfigReadOnly) {
		t.Fatalf("exact readonly err = %v", err)
	}

	_, savesBefore := h.store.snapshot()
	rep, err := h.reloader.ResetKeys(ctx, []string{"log.max_backups"}, ResetScopeAll, true)
	if err != nil || !rep.Unchanged {
		t.Fatalf("expected unchanged, got rep=%+v err=%v", rep, err)
	}
	if _, savesAfter := h.store.snapshot(); savesAfter != savesBefore {
		t.Fatalf("unchanged reset must not save DB")
	}

	rep, err = h.reloader.ResetKeys(ctx, []string{"log.level"}, ResetScopeRuntime, true)
	if err != nil || !rep.Reloaded || !slices.Equal(rep.Applied, []string{"log.level"}) {
		t.Fatalf("runtime reset: rep=%+v err=%v", rep, err)
	}
	if snap := h.reloader.Snapshot(); snap.Config.Log.Level != "debug" || snap.Sources["log.level"] != config.SourceDB {
		t.Fatalf("expected debug from DB, got %s %s", snap.Config.Log.Level, snap.Sources["log.level"])
	}

	rep, err = h.reloader.ResetKeys(ctx, []string{"storage.*"}, ResetScopeDB, true)
	if err != nil || !slices.Equal(rep.Applied, []string{"storage.duplicate_policy"}) {
		t.Fatalf("storage.* reset: rep=%+v err=%v", rep, err)
	}

	rep, err = h.reloader.ResetKeys(ctx, []string{"*"}, ResetScopeDB, true)
	if err != nil {
		t.Fatalf("* db reset: %v", err)
	}
	snap := h.reloader.Snapshot()
	if len(snap.DBOverrides) != 0 || snap.Config.Server.ListenPort != 7123 {
		t.Fatalf("expected empty DB and preserved runtime port, got db=%v port=%d", snap.DBOverrides, snap.Config.Server.ListenPort)
	}

	privPath := filepath.Join(t.TempDir(), "priv.log")
	if _, err := h.reloader.ApplyPatch(ctx, makeSparse(t, map[string]any{"log.file": privPath}), false, true); err != nil {
		t.Fatalf("set log.file: %v", err)
	}
	if _, err := h.reloader.ResetKeys(ctx, []string{"log.file"}, ResetScopeAll, false); !errors.Is(err, errConfigForbidden) {
		t.Fatalf("expected errConfigForbidden resetting privileged log.file unauthenticated, got %v", err)
	}
	if _, err := h.reloader.ApplyPatch(ctx, makeSparse(t, map[string]any{"log.file": privPath}), true, true); err != nil {
		t.Fatalf("set runtime log.file: %v", err)
	}
	if _, err := h.reloader.ResetKeys(ctx, []string{"log.file"}, ResetScopeDB, false); err != nil {
		t.Fatalf("reset shadowed privileged DB key should succeed: %v", err)
	}
	if _, err := h.reloader.ResetKeys(ctx, []string{"log.file"}, ResetScopeAll, true); err != nil {
		t.Fatalf("reset log.file authenticated: %v", err)
	}
}

func TestSnapshotIsolationAndCloseDrainsInFlight(t *testing.T) {
	defer goleak.VerifyNone(t)
	yaml := "proxy:\n  no_proxy:\n    - localhost\nschedule:\n  windows:\n    - days: [mon]\n      start: \"01:00\"\n      end: \"02:00\"\n      limit: 1M\n"
	h := newTestReloader(t, &yaml, nil, nil, map[string]string{"log.level": `"debug"`})
	snap := h.reloader.Snapshot()
	snap.Config.Proxy.NoProxy[0] = "mutated"
	snap.Config.Schedule.Windows[0].Days[0] = time.Sunday
	snap.Sources["log.level"] = config.SourceCLI
	snap.DBOverrides[0] = "mutated"

	snap2 := h.reloader.Snapshot()
	if snap2.Config.Proxy.NoProxy[0] != "localhost" || snap2.Config.Schedule.Windows[0].Days[0] != time.Monday ||
		snap2.Sources["log.level"] != config.SourceDB || snap2.DBOverrides[0] != "log.level" {
		t.Fatalf("snapshot mutation leaked into reloader: %+v", snap2)
	}

	started := make(chan struct{})
	release := make(chan struct{})
	h.reloader.openLog = func(logCfg config.LogConfig) (io.Writer, io.Closer, error) {
		close(started)
		<-release
		return h.stderr, nil, nil
	}
	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		t.Fatalf("NewNursery: %v", err)
	}
	defer func() { _ = nursery.Close() }()
	reloadDone := make(chan error, 1)
	if err := nursery.Go(func(runCtx context.Context) error {
		_, rErr := h.reloader.ApplyPatch(runCtx, makeSparse(t, map[string]any{"log.format": "json"}), true, false)
		reloadDone <- rErr
		return nil
	}); err != nil {
		t.Fatalf("nursery.Go reload: %v", err)
	}
	<-started
	closeDone := make(chan struct{})
	if err := nursery.Go(func(context.Context) error {
		h.reloader.Close()
		close(closeDone)
		return nil
	}); err != nil {
		t.Fatalf("nursery.Go close: %v", err)
	}
	select {
	case <-closeDone:
		t.Fatal("Close returned while ApplyPatch was still in flight")
	case <-time.After(30 * time.Millisecond):
	}
	close(release)
	if rErr := <-reloadDone; rErr != nil {
		t.Fatalf("in-flight ApplyPatch failed: %v", rErr)
	}
	<-closeDone

	if h.reloader.IsValid() {
		t.Fatal("expected IsValid() == false after Close")
	}
	if _, err := h.reloader.ReloadFromYAML(context.Background(), false, false, true); !errors.Is(err, errReloaderClosed) {
		t.Fatalf("post-close ReloadFromYAML err = %v, want errReloaderClosed", err)
	}
	h.reloader.Close()
}

func TestWireDaemon_DBStartupRestoreDeferDirAndTamperFailClosed(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()
	tmp := t.TempDir()
	stateDir := filepath.Join(tmp, "state")
	yamlDir := filepath.Join(tmp, "yaml-should-not-exist")
	dbDir := filepath.Join(tmp, "db-target")
	dbLog := filepath.Join(tmp, "db.log")

	sfs := osfs.NewScopedFS()
	stDir, dbName, err := resolveStateDBPaths(sfs, config.StorageConfig{StateDir: stateDir, DBName: config.DefaultDBName})
	if err != nil {
		t.Fatalf("resolveStateDBPaths: %v", err)
	}
	store, err := sqlite.Open(ctx, sqlite.Config{FS: sfs, Dir: stDir, DBName: dbName})
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	dirJSON, _ := jsonv2.Marshal(dbDir)
	logJSON, _ := jsonv2.Marshal(dbLog)
	if err := store.SaveRuntimeConfig(ctx, map[string]string{
		"storage.dir": string(dirJSON),
		"log.level":   `"debug"`,
		"log.file":    string(logJSON),
	}, time.Now()); err != nil {
		_ = store.Close()
		t.Fatalf("SaveRuntimeConfig: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("store.Close: %v", err)
	}

	cfgPath := filepath.Join(tmp, "kakera.yaml")
	writeYAMLFile(t, cfgPath, "storage:\n  dir: "+yamlDir+"\n  state_dir: "+stateDir+"\n")
	flags := &cli.ServeFlags{
		ConfigPath: algebraic.Some(cfgPath),
		ListenAddr: algebraic.Some("127.0.0.1"),
		ListenPort: algebraic.Some(0),
	}
	stack := newShutdownStack(defaultShutdownGrace)
	var stages []string
	stack.SetOnStage(func(stage string) { stages = append(stages, stage) })
	stderr := &lockedBuffer{}
	daemon, err := wireDaemon(ctx, flags, staticEnv{}, stderr, stack, func(bool) {})
	if err != nil {
		t.Fatalf("wireDaemon: %v", err)
	}
	defer func() {
		if daemon.logCloser != nil {
			_ = daemon.logCloser.Close()
		}
	}()

	if _, statErr := os.Stat(yamlDir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("YAML storage.dir must not be created when DB overrides it; statErr=%v", statErr)
	}
	if _, statErr := os.Stat(dbDir); statErr != nil {
		t.Fatalf("DB storage.dir must be created: %v", statErr)
	}
	if _, statErr := os.Stat(dbLog); statErr != nil {
		t.Fatalf("DB log.file must be opened: %v", statErr)
	}
	if got := daemon.reloader.Snapshot().Config.Log.Level; got != "debug" {
		t.Fatalf("expected DB log.level=debug, got %q", got)
	}
	if err := stack.Shutdown(ctx); err != nil {
		t.Fatalf("stack.Shutdown: %v", err)
	}
	if len(stages) == 0 || stages[0] != "config-reloader" || stages[len(stages)-1] != "sqlite-store" {
		t.Fatalf("unexpected LIFO shutdown order: %v", stages)
	}

	boot, err := bootstrapLayeredConfig(sfs, staticEnv{}, &cli.ServeFlags{ConfigPath: algebraic.Some(cfgPath)})
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	const rawSecret = "super-sensitive-db-secret-999"
	for name, entries := range map[string]map[string]string{
		"tier1-key":    {"server.secret": `"` + rawSecret + `"`},
		"invalid-json": {"extproto.s3.secret_access_key": `{bad ` + rawSecret},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, loadErr := loadAndResolveWithDB(ctx, newStubRuntimeConfigRepo(entries), boot)
			if loadErr == nil {
				t.Fatal("expected error for tampered runtime_config")
			}
			msg := loadErr.Error()
			if !strings.Contains(msg, "delete the offending row") {
				t.Fatalf("expected recovery hint in error, got %q", msg)
			}
			if strings.Contains(msg, rawSecret) {
				t.Fatalf("error leaked raw secret: %q", msg)
			}
		})
	}
}

func TestBuildCLILayerParityAndHelpers(t *testing.T) {
	defer goleak.VerifyNone(t)
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "kakera.yaml")
	writeYAMLFile(t, cfgPath, "server:\n  secret: yaml-secret\n  cors_allow_origin: https://app.example\n")
	env := staticEnv{config.EnvSecret: "env-secret"}

	flags := &cli.ServeFlags{
		ConfigPath:             algebraic.Some(cfgPath),
		Dir:                    algebraic.Some(filepath.Join(tmp, "dl")),
		TempDir:                algebraic.Some(filepath.Join(tmp, "tmp")),
		StateDir:               algebraic.Some(filepath.Join(tmp, "st")),
		ListenAddr:             algebraic.Some("127.0.0.1"),
		ListenPort:             algebraic.Some(16800),
		Secret:                 secret.None(),
		SecretSet:              true,
		LogLevel:               algebraic.Some("warn"),
		LogFormat:              algebraic.Some("json"),
		LogFile:                algebraic.Some(""),
		MaxConcurrentDownloads: algebraic.Some(7),
		CORSAllowOrigin:        algebraic.Some("https://cli.example"),
		WebUIDir:               algebraic.Some(filepath.Join(tmp, "ui")),
	}
	boot, err := bootstrapLayeredConfig(osfs.NewScopedFS(), env, flags)
	if err != nil {
		t.Fatalf("bootstrapLayeredConfig: %v", err)
	}
	cfg := boot.resolved.Config
	if cfg.Server.Secret.IsValid() || boot.resolved.Sources["server.secret"] != config.SourceCLI {
		t.Fatalf("expected --secret=\"\" to clear YAML/Env and attribute SourceCLI")
	}
	if cfg.Server.CORSAllowOrigin != "https://cli.example" {
		t.Fatalf("expected CLI cors_allow_origin, got %q", cfg.Server.CORSAllowOrigin)
	}
	if !cfg.WebUI.Enabled || cfg.WebUI.Dir != filepath.Join(tmp, "ui") {
		t.Fatalf("expected webui.dir to enable webui: %+v", cfg.WebUI)
	}
	if cfg.Download.MaxConcurrentDownloads != 7 || boot.resolved.Sources["download.max_concurrent_downloads"] != config.SourceCLI {
		t.Fatalf("expected download.max_concurrent_downloads=7 (SourceCLI), got %d (%v)",
			cfg.Download.MaxConcurrentDownloads, boot.resolved.Sources["download.max_concurrent_downloads"])
	}
	if cfg.Server.ListenPort != 16800 || cfg.Log.Level != "warn" || cfg.Log.Format != "json" {
		t.Fatalf("unexpected CLI overlay values: port=%d log=%+v", cfg.Server.ListenPort, cfg.Log)
	}

	assertAllFieldSpecsAndAntiLeechClone(t)

	if same, err := sameLogFilePath(pathalg.LocalPathFlavorPOSIX, "", filepath.Join(tmp, "a.log")); err != nil || same {
		t.Fatalf("empty path: same=%v err=%v", same, err)
	}
	pUpper := filepath.Join(tmp, "App.log")
	pLower := filepath.Join(tmp, "app.log")
	if same, err := sameLogFilePath(pathalg.LocalPathFlavorPOSIX, pUpper, pLower); err != nil || same {
		t.Fatalf("POSIX paths must compare case-sensitively: same=%v err=%v", same, err)
	}
	if same, err := sameLogFilePath(pathalg.LocalPathFlavorWindows, pUpper, pLower); err != nil || !same {
		t.Fatalf("Windows flavor must compare case-insensitively: same=%v err=%v", same, err)
	}
	if _, err := sameLogFilePath(pathalg.LocalPathFlavorPOSIX, pUpper, tmp+string(os.PathSeparator)); err == nil {
		t.Fatal("expected error for trailing-separator log path")
	}
}

func assertAllFieldSpecsAndAntiLeechClone(t *testing.T) {
	t.Helper()
	def := config.DefaultConfig()
	def.BT.AntiLeech.AllowedCIDRs = []string{"1.2.3.4/32"}
	def.BT.AntiLeech.BlockedCIDRs = []string{"5.6.7.8/32"}
	def.BT.AntiLeech.AllowedPeerIDs = []string{"-UT"}
	def.BT.AntiLeech.BlockedPeerIDs = []string{"-XL"}
	def.BT.AntiLeech.AllowedClientNames = []string{"aria2"}
	def.BT.AntiLeech.BlockedClientNames = []string{"Bad"}
	def.BT.AntiLeech.RuleSubscribeURLs = []string{"https://rules.example/a.txt"}
	def.Automation.Relocate.Rules = []automation.RelocateRuleConfig{{
		ID:    "clone-check",
		Match: automation.RelocateMatchConfig{SourcePrefixes: []string{"/dl"}},
		Locators: []automation.RelocateLocatorConfig{{
			Type:         automation.RelocateLocatorHTTPJSON,
			URL:          "https://api.example.local/v1",
			Headers:      map[string]string{"X-Test": "v1"},
			BodyJSON:     map[string]any{"k": "v1"},
			ExtractSpec:  &automation.RelocateJSONExtractSpec{Extract: []automation.RelocateJSONExtractEntry{{Path: "dest"}}},
			AllowedRoots: []string{"/data"},
		}},
	}}
	cloned := cloneConfig(def)
	cloned.BT.AntiLeech.AllowedCIDRs[0] = "9.9.9.9/32"
	cloned.BT.AntiLeech.BlockedCIDRs[0] = "9.9.9.9/32"
	cloned.BT.AntiLeech.AllowedPeerIDs[0] = "mut"
	cloned.BT.AntiLeech.BlockedPeerIDs[0] = "mut"
	cloned.BT.AntiLeech.AllowedClientNames[0] = "mut"
	cloned.BT.AntiLeech.BlockedClientNames[0] = "mut"
	cloned.BT.AntiLeech.RuleSubscribeURLs[0] = "https://mut.example/b.txt"
	cloned.Automation.Relocate.Rules[0].Locators[0].Headers["X-Test"] = "v2"
	sliceKeys := []string{
		"automation.relocate.rules",
		"bt.anti_leech.allowed_cidrs",
		"bt.anti_leech.blocked_cidrs",
		"bt.anti_leech.allowed_peer_ids",
		"bt.anti_leech.blocked_peer_ids",
		"bt.anti_leech.allowed_client_names",
		"bt.anti_leech.blocked_client_names",
		"bt.anti_leech.rule_subscribe_urls",
	}
	for _, spec := range config.AllFieldSpecs() {
		eq, handled := configFieldEqual(def, def, spec.Key)
		if !handled || !eq {
			t.Fatalf("configFieldEqual(%q): eq=%v handled=%v", spec.Key, eq, handled)
		}
		if slices.Contains(sliceKeys, spec.Key) {
			if eq, _ := configFieldEqual(def, &cloned, spec.Key); eq {
				t.Fatalf("cloneConfig failed to isolate %q", spec.Key)
			}
		}
	}
	baseAL := def.BT.AntiLeech
	if !btAntiLeechConfigEqual(baseAL, baseAL) {
		t.Fatal("btAntiLeechConfigEqual(base, base) = false")
	}
	diffPersist := baseAL
	diffPersist.PersistBans = !baseAL.PersistBans
	if btAntiLeechConfigEqual(baseAL, diffPersist) {
		t.Fatal("btAntiLeechConfigEqual ignored PersistBans difference")
	}
	diffInterval := baseAL
	diffInterval.RuleRefreshInterval = algebraic.FromStdDuration(2 * time.Hour)
	if btAntiLeechConfigEqual(baseAL, diffInterval) {
		t.Fatal("btAntiLeechConfigEqual ignored RuleRefreshInterval difference")
	}
	diffURLs := baseAL
	diffURLs.RuleSubscribeURLs = []string{"https://rules.example/other.txt"}
	if btAntiLeechConfigEqual(baseAL, diffURLs) {
		t.Fatal("btAntiLeechConfigEqual ignored RuleSubscribeURLs difference")
	}
}

func TestLogDegradedStateAndStderrFallback(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()
	logPath := filepath.Join(t.TempDir(), "app.log")
	initial := "log:\n  level: info\n  file: " + logPath + "\n"
	h := newTestReloader(t, &initial, nil, nil, nil)

	h.failOpen.Store(true)
	if _, err := h.reloader.ReloadFromYAML(ctx, true, false, true); err == nil {
		t.Fatal("expected error on failed same-path reopen")
	}
	if !h.reloader.isLogDegraded() {
		t.Fatal("expected isLogDegraded() == true after failed same-path reopen")
	}

	if _, err := h.reloader.ReloadFromYAML(ctx, false, false, true); err != nil {
		t.Fatalf("no-op reload: %v", err)
	}
	if _, err := h.reloader.ApplyPatch(ctx, makeSparse(t, map[string]any{"log.level": "debug"}), true, false); err != nil {
		t.Fatalf("SetLevel-only patch: %v", err)
	}
	if !h.reloader.isLogDegraded() {
		t.Fatal("expected logDegraded to persist across no-op and SetLevel-only updates")
	}

	fallbackStderr := &lockedBuffer{}
	makeSIGHUPHandler(h.reloader, h.logger, fallbackStderr, ctx)()
	if !strings.Contains(fallbackStderr.String(), "config reload failed") {
		t.Fatalf("expected stderr fallback message while degraded, got %q", fallbackStderr.String())
	}

	h.failOpen.Store(false)
	if _, err := h.reloader.ReloadFromYAML(ctx, true, false, true); err != nil {
		t.Fatalf("recovery reopen reload: %v", err)
	}
	if h.reloader.isLogDegraded() {
		t.Fatal("expected isLogDegraded() == false after successful reopen")
	}

	h.failOpen.Store(true)
	if _, err := h.reloader.ReloadFromYAML(ctx, true, false, true); err == nil {
		t.Fatal("expected error on second failed reopen")
	}
	h.reloader.Close()
	if h.reloader.isLogDegraded() {
		t.Fatal("expected isLogDegraded() == false after Close")
	}
	var nilReloader *configReloader
	if nilReloader.isLogDegraded() {
		t.Fatal("expected nil reloader isLogDegraded() == false")
	}
}

func TestMakeSIGHUPHandler_LogsDeferredUntilIdle(t *testing.T) {
	t.Cleanup(func() { goleak.VerifyNone(t) })
	ctx := context.Background()
	f := startEntryDaemon(t, `
server:
  listen_addr: 127.0.0.1
  listen_port: 0
bt:
  enabled: true
  listen_port: 0
  enable_dht: false
  enable_pex: false
  enable_lpd: false
  enable_port_forwarding: false
`, nil, true)

	tk, eff := mustNewTestBTMagnetTask(t, 99)
	sess, err := f.daemon.reloader.btWrapper.Start(ctx, tk, eff, nopBTSessionCallbacks{})
	if err != nil {
		t.Fatalf("Start bt session: %v", err)
	}
	t.Cleanup(func() { _ = sess.Cancel(context.Background()) })

	updated := `
server:
  listen_addr: 127.0.0.1
  listen_port: 0
log:
  level: debug
bt:
  enabled: true
  listen_port: 17991
  enable_dht: false
  enable_pex: false
  enable_lpd: false
  enable_port_forwarding: false
`
	if err := os.WriteFile(f.cfgFile, []byte(updated), 0o600); err != nil {
		t.Fatalf("rewrite yaml: %v", err)
	}
	var logBuf bytes.Buffer
	testLogger := slog.New(slog.NewJSONHandler(&logBuf, nil))
	makeSIGHUPHandler(f.daemon.reloader, testLogger, io.Discard, ctx)()

	var entry map[string]any
	if err := jsonv2.Unmarshal(bytes.TrimSpace(logBuf.Bytes()), &entry); err != nil {
		t.Fatalf("unmarshal log line %q: %v", logBuf.String(), err)
	}
	deferredRaw, ok := entry["deferred_until_idle"].([]any)
	if !ok || len(deferredRaw) != 1 || deferredRaw[0] != "bt.listen_port" {
		t.Fatalf("deferred_until_idle = %#v, want [bt.listen_port] (raw=%s)", entry["deferred_until_idle"], logBuf.String())
	}
}
