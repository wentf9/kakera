package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/entry/api"
	"github.com/wentf9/kakera/internal/entry/aria2rpc"
	"github.com/wentf9/kakera/internal/entry/cli"
	"github.com/wentf9/kakera/internal/entry/webui"
	"github.com/wentf9/kakera/internal/host/config"
	"github.com/wentf9/kakera/internal/host/disk"
	"github.com/wentf9/kakera/internal/host/engine/dash"
	"github.com/wentf9/kakera/internal/host/engine/extproto"
	"github.com/wentf9/kakera/internal/host/engine/hls"
	hosthttp "github.com/wentf9/kakera/internal/host/engine/http"
	"github.com/wentf9/kakera/internal/host/httpauth"
	"github.com/wentf9/kakera/internal/host/storage/sqlite"
)

const dbRollbackTimeout = 5 * time.Second

var (
	errConfigReadOnly  = fmt.Errorf("%w: cannot modify at runtime", config.ErrReadOnlyField)
	errConfigForbidden = errors.New("config reload: privileged field requires rpc secret")
	errConfigLocked    = errors.New("config reload: field is locked by env or cli")
	errReloaderClosed  = errors.New("config reload: reloader is closed")
)

//kakera:failclosed
type ResetScope uint8

const (
	ResetScopeInvalid ResetScope = iota
	ResetScopeAll
	ResetScopeDB
	ResetScopeRuntime
)

func (s ResetScope) IsValid() bool {
	return s == ResetScopeAll || s == ResetScopeDB || s == ResetScopeRuntime
}

func (s ResetScope) String() string {
	switch s {
	case ResetScopeAll:
		return "all"
	case ResetScopeDB:
		return "db"
	case ResetScopeRuntime:
		return "runtime"
	default:
		return "invalid"
	}
}

type runtimeConfigRepo interface {
	GetRuntimeConfig(ctx context.Context) (map[string]string, error)
	SaveRuntimeConfig(ctx context.Context, entries map[string]string, updatedAt time.Time) error
}

var _ runtimeConfigRepo = (*sqlite.Store)(nil)

type ReloadReport struct {
	Reloaded           bool
	Unchanged          bool
	Applied            []string
	DeferredUntilIdle  []string
	RequiresRestart    []string
	AfterResponseFlush func()
}

type ConfigSnapshot struct {
	Config           config.Config
	Sources          map[string]config.LayerSource
	DBOverrides      []string
	RuntimeOverrides []string
	PendingFields    []string
	BoundAddr        string
	ConfigFile       string
	HasRPCSecret     bool
}

type logOutputOpener func(logCfg config.LogConfig) (io.Writer, io.Closer, error)

type reloaderDeps struct {
	sfs               *osfs.ScopedFS
	store             runtimeConfigRepo
	clk               ports.Clock
	env               ports.EnvPort
	cfgPath           algebraic.Option[string]
	stderr            io.Writer
	logger            *slog.Logger
	logCtrl           *cli.LogController
	openLog           logOutputOpener
	boundAddr         string
	eng               *engine.Engine
	reloadStatic      staticConfigReloader
	sinkFactory       *disk.SinkFactory
	schedHolder       *scheduleHolder
	maintHolder       *maintenanceHolder
	autoHolder        *automationHolder
	dnsWrapper        *swappableDNSResolver
	proxyWrapper      *swappableProxyRouter
	fetcher           *hosthttp.Fetcher
	cookieStore       *httpauth.CookieStore
	netrcStore        *httpauth.NetrcStore
	netrcResolvedPath string
	hookWrapper       *swappableHookDispatcher
	hlsEngine         *hls.Engine
	dashEngine        *dash.Engine
	s3Engine          *extproto.S3Engine
	sftpEngine        *extproto.SFTPEngine
	btWrapper         *toggleableBTEngine
	currentTargetDir  pathalg.LocalDir
	currentTempDir    algebraic.Option[pathalg.LocalDir]
	rpcServer         *aria2rpc.Server
	apiHandler        *api.Handler
	uiHandler         *webui.ReloadableHandler
	buildAPI          nativeAPIBuilder
	compat            compatReloaderDeps
	fileDigests       map[string][32]byte
	yamlLayer         config.SparseLayer
	dbLayer           config.SparseLayer
	envLayer          config.SparseLayer
	cliLayer          config.SparseLayer
	runtimeLayer      config.SparseLayer
	yamlDownload      option.GlobalOptionLayer
	envDownload       option.GlobalOptionLayer
	cliDownload       option.GlobalOptionLayer
	active            config.ResolvedConfig
}

//kakera:opaque
//kakera:failclosed
type configReloader struct {
	mu          sync.Mutex
	valid       bool
	closed      bool
	logDegraded bool
	closeCtx    context.Context
	closeCancel context.CancelFunc

	sfs       *osfs.ScopedFS
	store     runtimeConfigRepo
	clk       ports.Clock
	env       ports.EnvPort
	cfgPath   algebraic.Option[string]
	stderr    io.Writer
	logger    *slog.Logger
	logCtrl   *cli.LogController
	openLog   logOutputOpener
	boundAddr string

	yamlLayer    config.SparseLayer
	dbLayer      config.SparseLayer
	envLayer     config.SparseLayer
	cliLayer     config.SparseLayer
	runtimeLayer config.SparseLayer

	yamlDownload option.GlobalOptionLayer
	envDownload  option.GlobalOptionLayer
	cliDownload  option.GlobalOptionLayer

	startupReadOnly        map[string]string
	startupReadOnlySources map[string]config.LayerSource
	active                 config.ResolvedConfig

	rpcServer         *aria2rpc.Server
	apiHandler        *api.Handler
	uiHandler         *webui.ReloadableHandler
	buildAPI          nativeAPIBuilder
	compat            compatReloaderState
	drainMu           sync.Mutex // Leaf lock: drainMu -> nursery.mu; never acquire r.mu under drainMu.
	drainClosed       bool
	drainNursery      *conc.Nursery
	retiredAPIs       []*api.Handler
	fileDigests       map[string][32]byte
	rpcDisableIPv6    bool
	rpcReadOnlyOpts   map[string]string
	reloadStatic      staticConfigReloader
	sinkFactory       *disk.SinkFactory
	schedHolder       *scheduleHolder
	maintHolder       *maintenanceHolder
	autoHolder        *automationHolder
	currentTargetDir  pathalg.LocalDir
	currentTempDir    algebraic.Option[pathalg.LocalDir]
	dnsWrapper        *swappableDNSResolver
	proxyWrapper      *swappableProxyRouter
	fetcher           *hosthttp.Fetcher
	cookieStore       *httpauth.CookieStore
	netrcStore        *httpauth.NetrcStore
	netrcResolvedPath string
	hookWrapper       *swappableHookDispatcher
	hlsEngine         *hls.Engine
	dashEngine        *dash.Engine
	s3Engine          *extproto.S3Engine
	sftpEngine        *extproto.SFTPEngine
	btWrapper         *toggleableBTEngine
}

func newConfigReloader(deps reloaderDeps) (*configReloader, error) {
	if deps.sfs == nil || deps.store == nil || deps.clk == nil || deps.logCtrl == nil || !deps.logCtrl.IsValid() || deps.active.Config == nil {
		return nil, fmt.Errorf("%w: incomplete configReloader dependencies", config.ErrInvalidConfig)
	}
	stderr := deps.stderr
	if stderr == nil {
		stderr = io.Discard
	}
	openLog := deps.openLog
	if openLog == nil {
		openLog = func(logCfg config.LogConfig) (io.Writer, io.Closer, error) {
			return openLogOutput(deps.sfs, logCfg, stderr)
		}
	}
	activeCfg := cloneConfig(deps.active.Config)
	active := config.ResolvedConfig{
		Config:       &activeCfg,
		Sources:      maps.Clone(deps.active.Sources),
		YAMLDownload: deps.active.YAMLDownload.Clone(),
	}
	reloadStatic := deps.reloadStatic
	if reloadStatic == nil && deps.eng != nil {
		eng := deps.eng
		reloadStatic = func(ctx context.Context, upd engine.StaticConfigUpdate) error {
			return eng.Options().ReloadStaticConfig(ctx, upd)
		}
	}
	curTargetDir := deps.currentTargetDir
	curTempDir := deps.currentTempDir
	if reloadStatic != nil {
		if err := normalizeOptionLayerDirs(deps.sfs, &active.Config.YAMLLayer, false); err != nil {
			return nil, wrapCorePreflightErr(err)
		}
		if !curTargetDir.IsValid() {
			var err error
			if curTargetDir, err = resolveLocalTargetDir(active.Config.Storage.Dir); err != nil {
				return nil, wrapCorePreflightErr(err)
			}
		}
		if curTempDir.IsNone() && strings.TrimSpace(active.Config.Storage.TempDir) != "" {
			var err error
			if curTempDir, err = resolveLocalTempDir(active.Config.Storage.TempDir); err != nil {
				return nil, wrapCorePreflightErr(err)
			}
		}
	}
	drainNursery, err := conc.NewNursery(context.Background())
	if err != nil {
		return nil, fmt.Errorf("init reload drain nursery: %w", err)
	}
	digests := maps.Clone(deps.fileDigests)
	if digests == nil {
		digests = make(map[string][32]byte)
	}
	roVals, roSources := captureReadOnlySnapshot(active)
	closeCtx, closeCancel := context.WithCancel(context.Background())
	return &configReloader{
		valid:                  true,
		closeCtx:               closeCtx,
		closeCancel:            closeCancel,
		sfs:                    deps.sfs,
		store:                  deps.store,
		clk:                    deps.clk,
		env:                    deps.env,
		cfgPath:                deps.cfgPath,
		stderr:                 stderr,
		logger:                 deps.logger,
		logCtrl:                deps.logCtrl,
		openLog:                openLog,
		boundAddr:              deps.boundAddr,
		yamlLayer:              deps.yamlLayer.Clone(),
		dbLayer:                deps.dbLayer.Clone(),
		envLayer:               deps.envLayer.Clone(),
		cliLayer:               deps.cliLayer.Clone(),
		runtimeLayer:           deps.runtimeLayer.Clone(),
		yamlDownload:           deps.yamlDownload.Clone(),
		envDownload:            deps.envDownload.Clone(),
		cliDownload:            deps.cliDownload.Clone(),
		startupReadOnly:        roVals,
		startupReadOnlySources: roSources,
		active:                 active,
		rpcServer:              deps.rpcServer,
		apiHandler:             deps.apiHandler,
		uiHandler:              deps.uiHandler,
		buildAPI:               deps.buildAPI,
		compat:                 compatReloaderState{deps: deps.compat},
		drainNursery:           drainNursery,
		fileDigests:            digests,
		rpcDisableIPv6:         isIPv6Disabled(active.Config),
		rpcReadOnlyOpts:        initialReadOnlyGlobalOptions(active.Config, deps.btWrapper),
		reloadStatic:           reloadStatic,
		sinkFactory:            deps.sinkFactory,
		schedHolder:            deps.schedHolder,
		maintHolder:            deps.maintHolder,
		autoHolder:             deps.autoHolder,
		currentTargetDir:       curTargetDir,
		currentTempDir:         curTempDir,
		dnsWrapper:             deps.dnsWrapper,
		proxyWrapper:           deps.proxyWrapper,
		fetcher:                deps.fetcher,
		cookieStore:            deps.cookieStore,
		netrcStore:             deps.netrcStore,
		netrcResolvedPath:      deps.netrcResolvedPath,
		hookWrapper:            deps.hookWrapper,
		hlsEngine:              deps.hlsEngine,
		dashEngine:             deps.dashEngine,
		s3Engine:               deps.s3Engine,
		sftpEngine:             deps.sftpEngine,
		btWrapper:              deps.btWrapper,
	}, nil
}

func (r *configReloader) IsValid() bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.valid && !r.closed
}

func (r *configReloader) isLogDegraded() bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.valid && !r.closed && r.logDegraded
}

func (r *configReloader) Close() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.closed = true
	closeCancel := r.closeCancel
	r.mu.Unlock()

	if closeCancel != nil {
		closeCancel()
	}

	r.drainMu.Lock()
	r.drainClosed = true
	nursery := r.drainNursery
	r.drainNursery = nil
	r.drainMu.Unlock()

	if nursery != nil {
		_ = nursery.Close()
	}
}

func (r *configReloader) Snapshot() ConfigSnapshot {
	if r == nil {
		return ConfigSnapshot{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.valid || r.closed || r.active.Config == nil {
		return ConfigSnapshot{}
	}
	cfgFile, _ := r.cfgPath.Get()
	return ConfigSnapshot{
		Config:           cloneConfig(r.active.Config),
		Sources:          maps.Clone(r.active.Sources),
		DBOverrides:      r.dbLayer.Keys(),
		RuntimeOverrides: r.runtimeLayer.Keys(),
		PendingFields:    r.btPendingFieldsLocked(),
		BoundAddr:        r.boundAddr,
		ConfigFile:       cfgFile,
		HasRPCSecret:     r.active.Config.Server.RPCSecret.IsValid(),
	}
}

func (r *configReloader) ReloadFromYAML(ctx context.Context, reopenLog, forceClearRuntime bool) (ReloadReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if r == nil {
		return ReloadReport{}, errReloaderClosed
	}
	r.mu.Lock()
	report, postSync, err := r.reloadFromYAMLLocked(ctx, reopenLog, forceClearRuntime)
	r.mu.Unlock()
	if err == nil {
		r.executeBTPostReloadSync(ctx, postSync)
	}
	return report, err
}

func (r *configReloader) reloadFromYAMLLocked(ctx context.Context, reopenLog, forceClearRuntime bool) (ReloadReport, btPostReloadSync, error) {
	if !r.valid || r.closed {
		return ReloadReport{}, btPostReloadSync{}, errReloaderClosed
	}
	if err := ctx.Err(); err != nil {
		return ReloadReport{}, btPostReloadSync{}, err
	}
	if r.canSkipYAMLReloadLocked(reopenLog, forceClearRuntime) {
		return ReloadReport{Unchanged: true}, btPostReloadSync{}, nil
	}

	newYAML := config.NewSparseLayer()
	var newYAMLDownload option.GlobalOptionLayer
	if r.cfgPath.IsSome() {
		var err error
		newYAML, newYAMLDownload, err = loadYAMLSparse(r.sfs, r.cfgPath)
		if err != nil {
			return ReloadReport{}, btPostReloadSync{}, err
		}
	}

	nextRuntime := r.runtimeLayer
	runtimeCleared := false
	if forceClearRuntime && r.runtimeLayer.Len() > 0 {
		nextRuntime = config.NewSparseLayer()
		runtimeCleared = true
	}

	candidate, err := r.resolveStackLocked(newYAML, r.dbLayer, nextRuntime, newYAMLDownload)
	if err != nil {
		return ReloadReport{}, btPostReloadSync{}, err
	}
	requiresRestart := r.enforceReadOnlyLocked(&candidate)
	yamlChanged := diffOptionLayers(r.active.YAMLDownload, candidate.YAMLDownload)
	applied := mergeAppliedKeys(diffConfigKeys(r.active.Config, candidate.Config), yamlChanged)

	staged, stagedCore, stagedNet, stagedProto, err := r.prepareAllReloadLocked(ctx, candidate, yamlChanged, true, true, true)
	if err != nil {
		return ReloadReport{}, btPostReloadSync{}, err
	}
	logReopened, err := r.applyLogLocked(r.active.Config.Log, candidate.Config.Log, reopenLog)
	if err != nil {
		abortStagedReloads(stagedProto, stagedNet, stagedCore, staged)
		return ReloadReport{}, btPostReloadSync{}, err
	}
	if err := r.commitCoreReloadLocked(ctx, stagedCore); err != nil {
		abortStagedReloads(stagedProto, stagedNet, nil, staged)
		return ReloadReport{}, btPostReloadSync{}, err
	}
	deferred, sftpRotated, btSubStartDeferred, err := r.commitProtocolReloadLocked(ctx, stagedProto)
	if err != nil {
		abortStagedReloads(nil, stagedNet, nil, staged)
		r.rollbackDeferredBTSubscribersLocked(ctx, btSubStartDeferred)
		r.rollbackCoreReloadLocked(ctx, stagedCore)
		return ReloadReport{}, btPostReloadSync{}, err
	}
	postWrite, tlsReloaded, err := r.commitEntryReloadLocked(staged, candidate.Config)
	if err != nil {
		stagedNet.abort()
		r.rollbackDeferredBTSubscribersLocked(ctx, btSubStartDeferred)
		r.rollbackCoreReloadLocked(ctx, stagedCore)
		return ReloadReport{}, btPostReloadSync{}, err
	}
	authRotated, err := r.commitNetworkReloadLocked(stagedNet)
	if err != nil {
		r.rollbackDeferredBTSubscribersLocked(ctx, btSubStartDeferred)
		r.rollbackCoreReloadLocked(ctx, stagedCore)
		return ReloadReport{AfterResponseFlush: postWrite}, btPostReloadSync{}, err
	}
	r.startDeferredBTSubscribersLocked(btSubStartDeferred)

	postSync := r.classifyBTPostReloadSyncLocked(r.active.Config, candidate.Config)
	r.applyCommittedCoreStateLocked(stagedCore, &candidate)
	r.yamlLayer = newYAML
	r.yamlDownload = newYAMLDownload
	r.runtimeLayer = nextRuntime
	r.active = candidate

	if len(requiresRestart) > 0 && r.logger != nil {
		r.logger.Warn("config reload skipped read-only fields; restart required", slog.Any("fields", requiresRestart))
	}

	applied, deferred = partitionAppliedAndDeferred(applied, deferred, requiresRestart)
	reloaded := len(applied) > 0 || len(deferred) > 0 || logReopened || runtimeCleared || tlsReloaded || sftpRotated || authRotated
	return ReloadReport{
		Reloaded:           reloaded,
		Unchanged:          !reloaded && len(requiresRestart) == 0,
		Applied:            applied,
		DeferredUntilIdle:  deferred,
		RequiresRestart:    requiresRestart,
		AfterResponseFlush: postWrite,
	}, postSync, nil
}

func (r *configReloader) ApplyPatch(ctx context.Context, rawPatch config.SparseLayer, temporary, checkPrivilege bool) (ReloadReport, error) {
	return r.applyPatchWithHook(ctx, rawPatch, temporary, checkPrivilege, nil)
}

func (r *configReloader) applyPatchWithHook(ctx context.Context, rawPatch config.SparseLayer, temporary, checkPrivilege bool, onStaged patchStageHook) (ReloadReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if r == nil {
		return ReloadReport{}, errReloaderClosed
	}
	r.mu.Lock()
	report, postSync, err := r.applyPatchLocked(ctx, rawPatch, temporary, checkPrivilege, onStaged)
	r.mu.Unlock()
	if err == nil {
		r.executeBTPostReloadSync(ctx, postSync)
	}
	return report, err
}

func (r *configReloader) applyPatchLocked(ctx context.Context, rawPatch config.SparseLayer, temporary, checkPrivilege bool, onStaged patchStageHook) (ReloadReport, btPostReloadSync, error) {
	if !r.valid || r.closed {
		return ReloadReport{}, btPostReloadSync{}, errReloaderClosed
	}
	if err := ctx.Err(); err != nil {
		return ReloadReport{}, btPostReloadSync{}, err
	}

	resolved, err := config.ResolveRedactedPatch(r.active.Config, rawPatch)
	if err != nil {
		return ReloadReport{}, btPostReloadSync{}, err
	}
	keys, err := r.validatePatchKeysLocked(resolved, temporary, checkPrivilege)
	if err != nil {
		return ReloadReport{}, btPostReloadSync{}, err
	}
	if len(keys) == 0 {
		return ReloadReport{Unchanged: true}, btPostReloadSync{}, nil
	}

	nextDB, nextRuntime, err := r.stagePatchLayersLocked(resolved, keys, temporary)
	if err != nil {
		return ReloadReport{}, btPostReloadSync{}, err
	}
	candidate, err := r.resolveStackLocked(r.yamlLayer, nextDB, nextRuntime, r.yamlDownload)
	if err != nil {
		return ReloadReport{}, btPostReloadSync{}, err
	}
	r.enforceReadOnlyLocked(&candidate)

	if onStaged != nil {
		if err := onStaged(r.dbLayer, r.runtimeLayer, nextDB, nextRuntime); err != nil {
			return ReloadReport{}, btPostReloadSync{}, err
		}
	}
	explicitTLSProbe := resolved.Has("server.tls_cert") || resolved.Has("server.tls_key")
	explicitSFTPProbe := resolved.Has("extproto.sftp.known_hosts_file") || resolved.Has("extproto.sftp.private_key_file")
	explicitAuthProbe := resolved.Has("network.cookies_file") || resolved.Has("network.netrc_enabled") || resolved.Has("network.netrc_path")
	return r.commitLayerChangeLocked(ctx, nextDB, nextRuntime, candidate, explicitTLSProbe, explicitSFTPProbe, explicitAuthProbe)
}

func (r *configReloader) ResetKeys(ctx context.Context, keys []string, scope ResetScope, checkPrivilege bool) (ReloadReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if r == nil {
		return ReloadReport{}, errReloaderClosed
	}
	r.mu.Lock()
	report, postSync, err := r.resetKeysLocked(ctx, keys, scope, checkPrivilege)
	r.mu.Unlock()
	if err == nil {
		r.executeBTPostReloadSync(ctx, postSync)
	}
	return report, err
}

func (r *configReloader) resetKeysLocked(ctx context.Context, keys []string, scope ResetScope, checkPrivilege bool) (ReloadReport, btPostReloadSync, error) {
	if !r.valid || r.closed {
		return ReloadReport{}, btPostReloadSync{}, errReloaderClosed
	}
	if !scope.IsValid() {
		return ReloadReport{}, btPostReloadSync{}, fmt.Errorf("%w: invalid reset scope %q", config.ErrInvalidConfig, scope.String())
	}
	if err := ctx.Err(); err != nil {
		return ReloadReport{}, btPostReloadSync{}, err
	}

	expanded, err := expandResetKeys(keys, scope)
	if err != nil {
		return ReloadReport{}, btPostReloadSync{}, err
	}
	nextDB := r.dbLayer.Clone()
	nextRuntime := r.runtimeLayer.Clone()
	for _, key := range expanded {
		if scope == ResetScopeAll || scope == ResetScopeDB {
			nextDB.Delete(key)
		}
		if scope == ResetScopeAll || scope == ResetScopeRuntime {
			nextRuntime.Delete(key)
		}
	}
	if nextDB.Len() == r.dbLayer.Len() && nextRuntime.Len() == r.runtimeLayer.Len() {
		return ReloadReport{Unchanged: true}, btPostReloadSync{}, nil
	}

	candidate, err := r.resolveStackLocked(r.yamlLayer, nextDB, nextRuntime, r.yamlDownload)
	if err != nil {
		return ReloadReport{}, btPostReloadSync{}, err
	}
	r.enforceReadOnlyLocked(&candidate)

	if checkPrivilege && !r.active.Config.Server.RPCSecret.IsValid() {
		if err := checkPrivilegedChanges(diffConfigKeys(r.active.Config, candidate.Config)); err != nil {
			return ReloadReport{}, btPostReloadSync{}, err
		}
	}
	explicitTLSProbe := slices.Contains(expanded, "server.tls_cert") || slices.Contains(expanded, "server.tls_key")
	explicitSFTPProbe := slices.Contains(expanded, "extproto.sftp.known_hosts_file") || slices.Contains(expanded, "extproto.sftp.private_key_file")
	explicitAuthProbe := slices.Contains(expanded, "network.cookies_file") || slices.Contains(expanded, "network.netrc_enabled") || slices.Contains(expanded, "network.netrc_path")
	return r.commitLayerChangeLocked(ctx, nextDB, nextRuntime, candidate, explicitTLSProbe, explicitSFTPProbe, explicitAuthProbe)
}

func (r *configReloader) resolveStackLocked(
	yamlLayer, dbLayer, runtimeLayer config.SparseLayer,
	yamlDownload option.GlobalOptionLayer,
) (config.ResolvedConfig, error) {
	return config.ResolveLayers(config.LayerStack{
		YAML:         yamlLayer,
		DB:           dbLayer,
		Env:          r.envLayer,
		CLI:          r.cliLayer,
		Runtime:      runtimeLayer,
		YAMLDownload: yamlDownload,
		EnvDownload:  r.envDownload,
		CLIDownload:  r.cliDownload,
	})
}

func (r *configReloader) validatePatchKeysLocked(patch config.SparseLayer, temporary, checkPrivilege bool) ([]string, error) {
	keys := patch.Keys()
	var locked []string
	var forbidden []string
	needSecret := checkPrivilege && !r.active.Config.Server.RPCSecret.IsValid()

	for _, key := range keys {
		spec, ok := config.LookupFieldSpec(key)
		if !ok {
			return nil, fmt.Errorf("%w: unknown config key %q", config.ErrInvalidConfig, redact.Text(key))
		}
		if spec.ReadOnly {
			return nil, fmt.Errorf("%w: %s", errConfigReadOnly, spec.Key)
		}
		if !temporary && spec.Tier == config.FieldTier2App && (r.envLayer.Has(key) || r.cliLayer.Has(key)) {
			locked = append(locked, key)
		}
		if needSecret && spec.Privileged {
			forbidden = append(forbidden, key)
		}
	}
	if len(locked) > 0 {
		return nil, fmt.Errorf("%w: %s", errConfigLocked, strings.Join(locked, ", "))
	}
	if len(forbidden) > 0 {
		return nil, fmt.Errorf("%w: %s", errConfigForbidden, strings.Join(forbidden, ", "))
	}
	return keys, nil
}

func (r *configReloader) stagePatchLayersLocked(
	patch config.SparseLayer,
	keys []string,
	temporary bool,
) (config.SparseLayer, config.SparseLayer, error) {
	var zero config.SparseLayer
	nextDB := r.dbLayer.Clone()
	nextRuntime := r.runtimeLayer.Clone()
	for _, key := range keys {
		spec, _ := config.LookupFieldSpec(key)
		val, _ := patch.Get(key)
		if temporary || spec.Tier == config.FieldTier1Ops {
			if err := nextRuntime.Set(key, val); err != nil {
				return zero, zero, err
			}
			continue
		}
		if err := nextDB.Set(key, val); err != nil {
			return zero, zero, err
		}
		nextRuntime.Delete(key)
	}
	if err := reconcileRuntimeCORSPatch(patch, &nextRuntime); err != nil {
		return zero, zero, err
	}
	return nextDB, nextRuntime, nil
}

func (r *configReloader) commitLayerChangeLocked(
	ctx context.Context,
	nextDB, nextRuntime config.SparseLayer,
	candidate config.ResolvedConfig,
	explicitTLSProbe, explicitSFTPProbe, explicitAuthProbe bool,
) (ReloadReport, btPostReloadSync, error) {
	prevDBEncoded, err := config.EncodeDBSparse(r.dbLayer)
	if err != nil {
		return ReloadReport{}, btPostReloadSync{}, err
	}
	nextDBEncoded, err := config.EncodeDBSparse(nextDB)
	if err != nil {
		return ReloadReport{}, btPostReloadSync{}, err
	}
	dbChanged := !maps.Equal(prevDBEncoded, nextDBEncoded)
	runtimeEqual, err := sparseLayerCanonicalEqual(r.runtimeLayer, nextRuntime)
	if err != nil {
		return ReloadReport{}, btPostReloadSync{}, err
	}
	if !dbChanged && runtimeEqual && !explicitTLSProbe && !explicitSFTPProbe && !explicitAuthProbe {
		return ReloadReport{Unchanged: true}, btPostReloadSync{}, nil
	}

	staged, stagedCore, stagedNet, stagedProto, err := r.prepareAllReloadLocked(ctx, candidate, nil, explicitTLSProbe, explicitSFTPProbe, explicitAuthProbe)
	if err != nil {
		return ReloadReport{}, btPostReloadSync{}, err
	}

	if dbChanged {
		if err := r.store.SaveRuntimeConfig(ctx, nextDBEncoded, r.clk.Now()); err != nil {
			abortStagedReloads(stagedProto, stagedNet, stagedCore, staged)
			return ReloadReport{}, btPostReloadSync{}, fmt.Errorf("save runtime_config: %w", err)
		}
	}

	if r.active.Config.Log != candidate.Config.Log {
		if _, err := r.applyLogLocked(r.active.Config.Log, candidate.Config.Log, false); err != nil {
			abortStagedReloads(stagedProto, stagedNet, stagedCore, staged)
			return ReloadReport{}, btPostReloadSync{}, r.failLayerChangeLocked(ctx, dbChanged, prevDBEncoded, err)
		}
	}

	if err := r.commitCoreReloadLocked(ctx, stagedCore); err != nil {
		abortStagedReloads(stagedProto, stagedNet, nil, staged)
		return ReloadReport{}, btPostReloadSync{}, r.failLayerChangeLocked(ctx, dbChanged, prevDBEncoded, err)
	}

	deferred, sftpRotated, btSubStartDeferred, err := r.commitProtocolReloadLocked(ctx, stagedProto)
	if err != nil {
		abortStagedReloads(nil, stagedNet, nil, staged)
		r.rollbackDeferredBTSubscribersLocked(ctx, btSubStartDeferred)
		r.rollbackCoreReloadLocked(ctx, stagedCore)
		return ReloadReport{}, btPostReloadSync{}, r.failLayerChangeLocked(ctx, dbChanged, prevDBEncoded, err)
	}

	postWrite, tlsReloaded, err := r.commitEntryReloadLocked(staged, candidate.Config)
	if err != nil {
		stagedNet.abort()
		r.rollbackDeferredBTSubscribersLocked(ctx, btSubStartDeferred)
		r.rollbackCoreReloadLocked(ctx, stagedCore)
		return ReloadReport{}, btPostReloadSync{}, r.failLayerChangeLocked(ctx, dbChanged, prevDBEncoded, err)
	}
	authRotated, err := r.commitNetworkReloadLocked(stagedNet)
	if err != nil {
		r.rollbackDeferredBTSubscribersLocked(ctx, btSubStartDeferred)
		r.rollbackCoreReloadLocked(ctx, stagedCore)
		return ReloadReport{AfterResponseFlush: postWrite}, btPostReloadSync{}, r.failLayerChangeLocked(ctx, dbChanged, prevDBEncoded, err)
	}
	r.startDeferredBTSubscribersLocked(btSubStartDeferred)

	postSync := r.classifyBTPostReloadSyncLocked(r.active.Config, candidate.Config)
	applied, deferred := partitionAppliedAndDeferred(diffConfigKeys(r.active.Config, candidate.Config), deferred, nil)
	r.applyCommittedCoreStateLocked(stagedCore, &candidate)
	r.dbLayer = nextDB
	r.runtimeLayer = nextRuntime
	r.active = candidate
	layerChanged := dbChanged || !runtimeEqual
	reloaded := len(applied) > 0 || len(deferred) > 0 || tlsReloaded || sftpRotated || authRotated
	return ReloadReport{
		Reloaded:           reloaded,
		Unchanged:          !layerChanged && !reloaded,
		Applied:            applied,
		DeferredUntilIdle:  deferred,
		AfterResponseFlush: postWrite,
	}, postSync, nil
}

func (r *configReloader) prepareAllReloadLocked(
	ctx context.Context,
	candidate config.ResolvedConfig,
	yamlChanged []string,
	probeTLS, probeSFTP, probeAuth bool,
) (*stagedEntryReload, *stagedCoreReload, *stagedNetworkReload, *stagedProtocolReload, error) {
	staged, err := r.prepareEntryReloadLocked(ctx, candidate.Config, probeTLS)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	stagedCore, err := r.prepareCoreReloadLocked(candidate, yamlChanged)
	if err != nil {
		staged.abort()
		return nil, nil, nil, nil, err
	}
	stagedNet, err := r.prepareNetworkReloadLocked(candidate.Config, probeAuth)
	if err != nil {
		stagedCore.abort()
		staged.abort()
		return nil, nil, nil, nil, err
	}
	deferBTSubStart := stagedNet != nil && (stagedNet.dnsChanged || stagedNet.proxyChanged)
	stagedProto, err := r.prepareProtocolReloadLocked(candidate.Config, probeSFTP, deferBTSubStart)
	if err != nil {
		abortStagedReloads(nil, stagedNet, stagedCore, staged)
		return nil, nil, nil, nil, err
	}
	return staged, stagedCore, stagedNet, stagedProto, nil
}

func mergeAppliedKeys(base, extra []string) []string {
	if len(extra) == 0 {
		return base
	}
	merged := append(base, extra...)
	slices.Sort(merged)
	return merged
}

func (r *configReloader) failLayerChangeLocked(
	ctx context.Context,
	dbChanged bool,
	prevDBEncoded map[string]string,
	cause error,
) error {
	if dbChanged {
		return r.rollbackDBLocked(ctx, prevDBEncoded, cause)
	}
	return cause
}

func (r *configReloader) applyLogLocked(oldLog, newLog config.LogConfig, reopenLog bool) (bool, error) {
	reopened, degraded, err := applyLogConfigWithOpener(r.sfs.LocalPathFlavor(), r.logCtrl, r.logger, r.stderr, r.openLog, oldLog, newLog, reopenLog)
	if err != nil {
		if degraded {
			r.logDegraded = true
		}
		return false, err
	}
	if reopened {
		r.logDegraded = false
	}
	return reopened, nil
}
