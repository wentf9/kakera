package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"strconv"
	"strings"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/entry/api"
	"github.com/wentf9/kakera/internal/entry/cli"
	"github.com/wentf9/kakera/internal/entry/httpserver"
	"github.com/wentf9/kakera/internal/entry/webui"
	"github.com/wentf9/kakera/internal/host/config"
	"github.com/wentf9/kakera/internal/host/disk"
	hosthttp "github.com/wentf9/kakera/internal/host/engine/http"
	"github.com/wentf9/kakera/internal/host/hook"
	"github.com/wentf9/kakera/internal/host/httpauth"
	"github.com/wentf9/kakera/internal/host/storage/sqlite"
	"github.com/wentf9/kakera/internal/host/sys"
)

const (
	exitCodeOK    = 0
	exitCodeError = 1
	exitCodeUsage = 2

	defaultDirPath      = "."
	defaultStateDirPath = ".kakera"
	defaultDirPerm      = fs.FileMode(0o755)
)

type serveHooks struct {
	onReady func(addr string)
}

type storagePaths struct {
	targetDir pathalg.LocalDir
	tempDir   algebraic.Option[pathalg.LocalDir]
	stateDir  pathalg.LocalDir
	dbName    pathalg.LocalRootedDest
}

type wiredDaemon struct {
	logger            *slog.Logger
	logCloser         io.Closer
	reloader          *configReloader
	addr              string
	targetDir         string
	stateDir          string
	authEnabled       bool
	tlsEnabled        bool
	webUIEnabled      bool
	apiEnabled        bool
	aria2Enabled      bool
	qbEnabled         bool
	trEnabled         bool
	btEnabled         bool
	http3Enabled      bool
	automationEnabled bool
	watchEnabled      bool
	rssEnabled        bool
	relocateEnabled   bool
}

type outboundDrivers struct {
	sinkFactory       *disk.SinkFactory
	fetcher           *hosthttp.Fetcher
	dnsWrapper        *swappableDNSResolver
	proxyWrapper      *swappableProxyRouter
	cookieStore       *httpauth.CookieStore
	netrcStore        *httpauth.NetrcStore
	authDigests       map[string][32]byte
	netrcResolvedPath string
	protocols         protocolEnginesBundle
}

type engineWireArgs struct {
	cfg         *config.Config
	sfs         *osfs.ScopedFS
	store       *sqlite.Store
	clk         ports.Clock
	entropy     ports.Entropy
	env         ports.EnvPort
	drivers     outboundDrivers
	hooks       ports.HookDispatcher
	paths       storagePaths
	dupPolicy   engine.DuplicatePolicy
	logger      *slog.Logger
	onShutdown  func(force bool)
	reloaderRef *reloaderSlot
	limitSrc    config.LayerSource
}

type entryWireInfo struct {
	addr         string
	hasAuth      bool
	hasTLS       bool
	webUIEnabled bool
	apiEnabled   bool
	aria2Enabled bool
	qbEnabled    bool
	trEnabled    bool
	eng          *engine.Engine
	schedHolder  *scheduleHolder
	maintHolder  *maintenanceHolder
	autoHolder   *automationHolder
	httpServer   *httpserver.Server
	apiHandler   *api.Handler
	uiHandler    *webui.ReloadableHandler
	buildAPI     nativeAPIBuilder
	compat       compatReloaderDeps
	tlsDigests   map[string][32]byte
}

func runServe(
	ctx context.Context,
	flags *cli.ServeFlags,
	env ports.EnvPort,
	stderr io.Writer,
	hooks *serveHooks,
) int {
	if stderr == nil {
		stderr = io.Discard
	}
	router, gracefulCtx, abortCtx, err := newProcessSignalRouter(ctx)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "kakera: %s\n", redact.Error(err))
		return exitCodeError
	}
	defer func() { _ = router.Close() }()

	stack := newShutdownStack(defaultShutdownGrace)
	daemon, err := wireDaemon(gracefulCtx, flags, env, stderr, stack, router.TriggerShutdown)
	if err != nil {
		rollbackErr := stack.ShutdownWithAbort(ctx, abortCtx)
		reportStartupFailure(stderr, err, rollbackErr)
		return exitCodeError
	}
	defer func() {
		if daemon.logCloser != nil {
			_ = daemon.logCloser.Close()
		}
	}()
	router.SetReloadHandler(makeSIGHUPHandler(daemon.reloader, daemon.logger, stderr, gracefulCtx))

	daemon.logger.Info("kakera listening",
		slog.String("addr", daemon.addr),
		slog.String("dir", daemon.targetDir),
		slog.String("state_dir", daemon.stateDir),
		slog.Bool("auth_enabled", daemon.authEnabled),
		slog.Bool("tls_enabled", daemon.tlsEnabled),
		slog.Bool("webui_enabled", daemon.webUIEnabled),
		slog.Bool("api_enabled", daemon.apiEnabled),
		slog.Bool("aria2_enabled", daemon.aria2Enabled),
		slog.Bool("qbittorrent_enabled", daemon.qbEnabled),
		slog.Bool("transmission_enabled", daemon.trEnabled),
		slog.Bool("bt_enabled", daemon.btEnabled),
		slog.Bool("http3_enabled", daemon.http3Enabled),
		slog.Bool("automation_enabled", daemon.automationEnabled),
		slog.Bool("watch_enabled", daemon.watchEnabled),
		slog.Bool("rss_enabled", daemon.rssEnabled),
		slog.Bool("relocate_enabled", daemon.relocateEnabled),
	)
	if hooks != nil && hooks.onReady != nil {
		hooks.onReady(daemon.addr)
	}

	<-gracefulCtx.Done()
	router.SetReloadHandler(nil)
	daemon.logger.Info("kakera shutting down",
		slog.Bool("signal", router.WasInterrupted()),
		slog.Bool("rpc", router.WasRPCShutdown()),
	)

	shutErr := stack.ShutdownWithAbort(gracefulCtx, abortCtx)
	if code := evaluateShutdownExitCode(daemon.logger, router, shutErr); code != exitCodeOK {
		return code
	}
	daemon.logger.Info("kakera stopped")
	if daemon.logCloser != nil {
		if closeErr := daemon.logCloser.Close(); closeErr != nil {
			_, _ = fmt.Fprintf(stderr, "kakera: close log file: %s\n", redact.Error(closeErr))
			return exitCodeError
		}
		daemon.logCloser = nil
	}
	return exitCodeOK
}

func evaluateShutdownExitCode(logger *slog.Logger, router *sigIntRouter, shutErr error) int {
	if router.WasForceAborted() {
		if router.WasInterrupted() {
			logger.Error("kakera shutdown force-aborted", slog.Any("error", shutErr))
			return exitCodeSIGINT
		}
		if nonCancelErr := filterForceShutdownErrors(shutErr); nonCancelErr != nil {
			logger.Error("kakera force-shutdown failed", slog.Any("error", nonCancelErr))
			return exitCodeError
		}
		logger.Warn("kakera force-shutdown completed", slog.Any("error", shutErr))
		return exitCodeOK
	}
	if shutErr != nil {
		logger.Error("kakera shutdown failed", slog.Any("error", shutErr))
		return exitCodeError
	}
	return exitCodeOK
}

type multiUnwrapError interface {
	error
	Unwrap() []error
}

func filterForceShutdownErrors(err error) error {
	if err == nil {
		return nil
	}
	if multi, ok := errors.AsType[multiUnwrapError](err); ok {
		var kept []error
		for _, child := range multi.Unwrap() {
			if nonCancel := filterForceShutdownErrors(child); nonCancel != nil {
				kept = append(kept, nonCancel)
			}
		}
		return errors.Join(kept...)
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return nil
	}
	return err
}

func reportStartupFailure(stderr io.Writer, startErr, rollbackErr error) {
	_, _ = fmt.Fprintf(stderr, "kakera: startup failed: %s\n", redact.Error(startErr))
	if rollbackErr != nil {
		_, _ = fmt.Fprintf(stderr, "kakera: rollback failed: %s\n", redact.Error(rollbackErr))
	}
}

func wireDaemon(
	ctx context.Context,
	flags *cli.ServeFlags,
	env ports.EnvPort,
	stderr io.Writer,
	stack *shutdownStack,
	onShutdown func(force bool),
) (*wiredDaemon, error) {
	sfs := osfs.NewScopedFS()
	boot, err := bootstrapLayeredConfig(sfs, env, flags)
	if err != nil {
		return nil, err
	}

	logger, logCtrl, err := setupReloadableLogger(sfs, boot.resolved.Config.Log, stderr)
	if err != nil {
		return nil, err
	}
	committed := false
	defer func() {
		if !committed && logCtrl != nil {
			_ = logCtrl.Close()
		}
	}()

	stateDir, dbName, err := resolveStateDBPaths(sfs, boot.resolved.Config.Storage)
	if err != nil {
		return nil, err
	}

	store, err := sqlite.Open(ctx, sqlite.Config{
		FS:     sfs,
		Dir:    stateDir,
		DBName: dbName,
	})
	if err != nil {
		logger.Error("open sqlite store failed", slog.String("error", redact.Error(err)))
		return nil, fmt.Errorf("open sqlite store: %w", err)
	}
	stack.Add("sqlite-store", func(context.Context) error {
		return store.Close()
	})

	dbLayer, active, err := loadAndResolveWithDB(ctx, store, boot)
	if err != nil {
		return nil, err
	}
	if active.Config.Log != boot.resolved.Config.Log {
		if err := applyStartupLogDiff(sfs, logCtrl, logger, stderr, boot.resolved.Config.Log, active.Config.Log); err != nil {
			return nil, err
		}
	}
	cfg := active.Config

	paths, err := resolveStoragePaths(sfs, cfg.Storage)
	if err != nil {
		return nil, err
	}
	dupPolicy, err := parseDuplicatePolicy(cfg.Storage.DuplicatePolicy)
	if err != nil {
		return nil, err
	}

	clk := sys.NewRealClock()
	entropy := sys.NewCryptoEntropy()

	reloaderRef := &reloaderSlot{}

	drivers, err := wireDiskAndProtocols(sfs, store, clk, env, cfg, reloaderRef, logger, stack)
	if err != nil {
		return nil, err
	}

	hooksPort, err := wireHooks(cfg, clk, env, logger, stack)
	if err != nil {
		return nil, err
	}

	entryInfo, err := wireEngineAndServers(ctx, engineWireArgs{
		cfg:         cfg,
		sfs:         sfs,
		store:       store,
		clk:         clk,
		entropy:     entropy,
		env:         env,
		drivers:     drivers,
		hooks:       hooksPort,
		paths:       paths,
		dupPolicy:   dupPolicy,
		logger:      logger,
		onShutdown:  onShutdown,
		reloaderRef: reloaderRef,
		limitSrc:    active.Sources[scheduleDynamicLimitKey],
	}, stack)
	if err != nil {
		return nil, err
	}

	reloader, err := newConfigReloader(reloaderDeps{
		sfs:               sfs,
		store:             store,
		clk:               clk,
		env:               env,
		cfgPath:           boot.cfgPath,
		stderr:            stderr,
		logger:            logger,
		logCtrl:           logCtrl,
		boundAddr:         entryInfo.addr,
		eng:               entryInfo.eng,
		sinkFactory:       drivers.sinkFactory,
		schedHolder:       entryInfo.schedHolder,
		maintHolder:       entryInfo.maintHolder,
		autoHolder:        entryInfo.autoHolder,
		dnsWrapper:        drivers.dnsWrapper,
		proxyWrapper:      drivers.proxyWrapper,
		fetcher:           drivers.fetcher,
		cookieStore:       drivers.cookieStore,
		netrcStore:        drivers.netrcStore,
		netrcResolvedPath: drivers.netrcResolvedPath,
		hookWrapper:       hooksPort,
		hlsEngine:         drivers.protocols.hlsEngine,
		dashEngine:        drivers.protocols.dashEngine,
		s3Engine:          drivers.protocols.s3Engine,
		sftpEngine:        drivers.protocols.sftpEngine,
		btWrapper:         drivers.protocols.btWrapper,
		currentTargetDir:  paths.targetDir,
		currentTempDir:    paths.tempDir,
		httpServer:        entryInfo.httpServer,
		apiHandler:        entryInfo.apiHandler,
		uiHandler:         entryInfo.uiHandler,
		buildAPI:          entryInfo.buildAPI,
		compat:            entryInfo.compat,
		fileDigests:       mergeFileDigests(entryInfo.tlsDigests, drivers.protocols.sftpDigests, drivers.authDigests),
		yamlLayer:         boot.yamlLayer,
		dbLayer:           dbLayer,
		envLayer:          boot.envLayer,
		cliLayer:          boot.cliLayer,
		active:            active,
	})
	if err != nil {
		return nil, err
	}
	reloaderRef.store(reloader)
	// Register last so LIFO closes config-reloader first, draining in-flight reloads before downstream teardown.
	stack.Add("config-reloader", func(context.Context) error {
		reloader.Close()
		return nil
	})

	committed = true

	return &wiredDaemon{
		logger:            logger,
		logCloser:         logCtrl,
		reloader:          reloader,
		addr:              entryInfo.addr,
		targetDir:         paths.targetDir.Raw(),
		stateDir:          paths.stateDir.Raw(),
		authEnabled:       entryInfo.hasAuth,
		tlsEnabled:        entryInfo.hasTLS,
		webUIEnabled:      entryInfo.webUIEnabled,
		apiEnabled:        entryInfo.apiEnabled,
		aria2Enabled:      entryInfo.aria2Enabled,
		qbEnabled:         entryInfo.qbEnabled,
		trEnabled:         entryInfo.trEnabled,
		btEnabled:         cfg.BT.Enabled,
		http3Enabled:      cfg.Network.EnableHTTP3,
		automationEnabled: cfg.Automation.Enabled,
		watchEnabled:      cfg.Automation.Enabled && cfg.Automation.Watch.Enabled,
		rssEnabled:        cfg.Automation.Enabled && cfg.Automation.RSS.Enabled,
		relocateEnabled:   cfg.Automation.Enabled && cfg.Automation.Relocate.Enabled,
	}, nil
}

func wireDiskAndProtocols(
	sfs *osfs.ScopedFS,
	store *sqlite.Store,
	clk ports.Clock,
	env ports.EnvPort,
	cfg *config.Config,
	reloaderRef *reloaderSlot,
	logger *slog.Logger,
	stack *shutdownStack,
) (outboundDrivers, error) {
	budget, err := disk.NewGlobalBufferBudget(cfg.Storage.DiskBufferBudget.Bytes())
	if err != nil {
		return outboundDrivers{}, fmt.Errorf("init disk buffer budget: %w", err)
	}
	blockSize, err := blockSizeToInt(cfg.Storage.DiskBlockSize)
	if err != nil {
		return outboundDrivers{}, fmt.Errorf("init disk sink factory: %w", err)
	}
	sinkFactory, err := disk.NewSinkFactory(disk.FactoryConfig{
		FS:        sfs,
		Clock:     clk,
		Budget:    budget,
		BlockSize: blockSize,
	})
	if err != nil {
		return outboundDrivers{}, fmt.Errorf("init disk sink factory: %w", err)
	}

	authBundle, err := initHTTPAuthStores(sfs, env, cfg.Network, clk, logger)
	if err != nil {
		return outboundDrivers{}, err
	}

	initialDNS, err := cfg.NewDNSResolver()
	if err != nil {
		return outboundDrivers{}, fmt.Errorf("init dns resolver: %w", err)
	}
	dnsWrapper, err := newSwappableDNSResolver(initialDNS)
	if err != nil {
		_ = initialDNS.Close()
		return outboundDrivers{}, fmt.Errorf("init dns resolver wrapper: %w", err)
	}
	proxyWrapper, err := wireProxyRouter(cfg, dnsWrapper)
	if err != nil {
		_ = dnsWrapper.Close()
		return outboundDrivers{}, fmt.Errorf("init proxy router: %w", err)
	}
	fetcher, err := hosthttp.NewFetcher(hosthttp.Config{
		DNS:          dnsWrapper,
		ProxyRouter:  proxyWrapper,
		SOCKS5Dialer: sys.DialSOCKS5,
		EnableHTTP3:  cfg.Network.EnableHTTP3,
		Cookies:      authBundle.cookieStore,
		Netrc:        authBundle.netrcStore,
	})
	if err != nil {
		_ = proxyWrapper.Close()
		_ = dnsWrapper.Close()
		return outboundDrivers{}, fmt.Errorf("init http fetcher: %w", err)
	}

	protocols, err := wireProtocolEngines(sfs, store, clk, cfg, sinkFactory, fetcher, authBundle.netrcStore, reloaderRef, logger)
	if err != nil {
		_ = fetcher.Close()
		_ = proxyWrapper.Close()
		_ = dnsWrapper.Close()
		return outboundDrivers{}, err
	}

	stack.Add("disk-pipeline", func(shutCtx context.Context) error {
		return errors.Join(
			protocols.closeAll(shutCtx),
			fetcher.Close(),
			proxyWrapper.Close(),
			dnsWrapper.Close(),
		)
	})
	return outboundDrivers{
		sinkFactory:       sinkFactory,
		fetcher:           fetcher,
		dnsWrapper:        dnsWrapper,
		proxyWrapper:      proxyWrapper,
		cookieStore:       authBundle.cookieStore,
		netrcStore:        authBundle.netrcStore,
		authDigests:       authBundle.digests,
		netrcResolvedPath: authBundle.netrcResolvedPath,
		protocols:         protocols,
	}, nil
}

func wireHooks(
	cfg *config.Config,
	clk ports.Clock,
	env ports.EnvPort,
	logger *slog.Logger,
	stack *shutdownStack,
) (*swappableHookDispatcher, error) {
	wrapper, err := newSwappableHookDispatcher(clk, env, logger)
	if err != nil {
		return nil, fmt.Errorf("init hook dispatcher wrapper: %w", err)
	}
	if cfg.Hooks.HasTargets() {
		if err := wrapper.Apply(cfg); err != nil {
			_ = wrapper.Close()
			return nil, fmt.Errorf("init hook dispatcher: %w", err)
		}
	}

	stack.Add("events-and-hooks", func(shutCtx context.Context) error {
		var errs []error
		if wrapper.IsValid() {
			if flushErr := wrapper.Flush(shutCtx); flushErr != nil && !errors.Is(flushErr, hook.ErrDispatcherClosed) {
				errs = append(errs, flushErr)
			}
		}
		if closeErr := wrapper.Close(); closeErr != nil {
			errs = append(errs, closeErr)
		}
		return errors.Join(errs...)
	})
	return wrapper, nil
}

func wireEngineAndServers(
	ctx context.Context,
	args engineWireArgs,
	stack *shutdownStack,
) (entryWireInfo, error) {
	eng, err := engine.New(engine.Config{
		Repo:                  args.store,
		FS:                    args.sfs,
		Clock:                 args.clk,
		Entropy:               args.entropy,
		DefaultTargetDir:      args.paths.targetDir,
		DefaultTempDir:        args.paths.tempDir,
		RangeFetcher:          args.drivers.fetcher,
		DiskSinkFactory:       args.drivers.sinkFactory,
		ExtraEngines:          args.drivers.protocols.extraEngines(),
		Hooks:                 args.hooks,
		GlobalOptions:         algebraic.Some(args.cfg.GlobalOptions()),
		PartSuffix:            args.cfg.Storage.PartSuffix,
		AutoResumeOnBootstrap: args.cfg.Storage.AutoResume,
		DuplicatePolicy:       args.dupPolicy,
	})
	if err != nil {
		return entryWireInfo{}, fmt.Errorf("create core engine: %w", err)
	}
	stack.Add("core-engine", func(shutCtx context.Context) error {
		return eng.Close(shutCtx)
	})
	if err := eng.Bootstrap(ctx); err != nil {
		return entryWireInfo{}, fmt.Errorf("bootstrap core engine: %w", err)
	}
	schedHolder, err := wireRateSchedule(ctx, args.cfg, args.clk, eng, args.logger, args.limitSrc, stack)
	if err != nil {
		return entryWireInfo{}, err
	}
	maintHolder, err := wireMaintenance(ctx, args.cfg, args.clk, args.sfs, eng, args.paths.targetDir, args.paths.tempDir, args.logger, stack)
	if err != nil {
		return entryWireInfo{}, err
	}
	autoHolder, err := wireAutomation(ctx, args.cfg, args.clk, args.entropy, args.env, args.sfs, args.store, args.drivers.fetcher, eng, args.logger, stack)
	if err != nil {
		return entryWireInfo{}, err
	}

	info, err := wireEntryServers(ctx, args, eng, maintHolder.Metrics, autoHolder, stack)
	if err != nil {
		return entryWireInfo{}, err
	}
	info.eng = eng
	info.schedHolder = schedHolder
	info.maintHolder = maintHolder
	info.autoHolder = autoHolder
	return info, nil
}

func wireEntryServers(
	ctx context.Context,
	args engineWireArgs,
	eng *engine.Engine,
	maintMetrics func() api.MaintenanceMetricsSnapshot,
	autoHolder *automationHolder,
	stack *shutdownStack,
) (entryWireInfo, error) {
	runtimeConfigStore := newRuntimeConfigStore(args.reloaderRef)
	autoStore := newAPIAutomationStoreAdapter(autoHolder)
	var autoMetrics func() api.AutomationMetricsSnapshot
	if autoHolder != nil {
		autoMetrics = autoHolder.Metrics
	}
	apiHandler, err := buildNativeAPIHandlerWithAutomation(args.cfg, eng, args.drivers, runtimeConfigStore, maintMetrics, autoStore, autoMetrics, args.logger)
	if err != nil {
		return entryWireInfo{}, err
	}
	apiOwned := false
	defer func() {
		if !apiOwned && apiHandler != nil {
			_ = apiHandler.Shutdown(context.Background())
		}
	}()

	uiHandler, uiCloser, err := buildWebUIHandler(args.cfg.WebUI)
	if err != nil {
		return entryWireInfo{}, err
	}
	uiReloadable := webui.NewReloadableHandler(uiHandler, uiCloser)
	uiOwned := false
	defer func() {
		if !uiOwned {
			_ = uiReloadable.Close()
		}
	}()

	compatWire, err := wireInitialCompatHandlers(args, eng)
	if err != nil {
		return entryWireInfo{}, err
	}
	compatOwned := false
	defer func() {
		if !compatOwned {
			_ = shutdownCompatTriple(context.Background(), compatWire.deps.aria2Handler, compatWire.deps.qbHandler, compatWire.deps.trHandler)
		}
	}()

	tlsCertPEM, tlsKeyPEM, tlsDigests, err := loadServerTLSPEMWithDigests(args.sfs, args.cfg.Server)
	if err != nil {
		return entryWireInfo{}, err
	}

	srvCfg := httpserver.Config{
		ListenAddr:      formatListenAddr(args.cfg.Server.ListenAddr, args.cfg.Server.ListenPort),
		CORSAllowOrigin: args.cfg.Server.CORSAllowOrigin,
		TLSCertPEM:      tlsCertPEM,
		TLSKeyPEM:       tlsKeyPEM,
		WebUI:           uiReloadable,
		EnableMetrics:   args.cfg.API.EnableMetrics,
		EnablePprof:     args.cfg.API.EnablePprof,
		CompatMounts:    compatWire.mounts,
		Logger:          args.logger,
	}
	// Guard non-nil to avoid wrapping typed-nil (*api.Handler)(nil) into http.Handler.
	if apiHandler != nil {
		srvCfg.NativeAPI = apiHandler
	}
	httpServer, err := httpserver.NewServer(srvCfg)
	if err != nil {
		return entryWireInfo{}, fmt.Errorf("create http server: %w", err)
	}
	apiOwned = true
	uiOwned = true
	compatOwned = true
	initialAPI := apiHandler
	initialAria2 := compatWire.deps.aria2Handler
	initialQB := compatWire.deps.qbHandler
	initialTR := compatWire.deps.trHandler
	reloaderRef := args.reloaderRef
	stack.Add("entry-servers", func(shutCtx context.Context) error {
		entryErr := shutdownEntryServers(
			shutCtx,
			apiShutdownGrace,
			func(apiCtx context.Context) error {
				return shutdownTrackedAPIHandlers(apiCtx, reloaderRef, initialAPI)
			},
			httpServer.Shutdown,
			uiReloadable,
		)
		compatErr := shutdownTrackedCompatHandlers(shutCtx, reloaderRef, initialAria2, initialQB, initialTR)
		return errors.Join(entryErr, compatErr)
	})
	if err := httpServer.Start(ctx); err != nil {
		return entryWireInfo{}, fmt.Errorf("start http server: %w", err)
	}
	drivers := args.drivers
	logger := args.logger
	return entryWireInfo{
		addr:         httpServer.Addr(),
		hasAuth:      args.cfg.Server.Secret.IsValid(),
		hasTLS:       len(tlsCertPEM) > 0,
		webUIEnabled: uiHandler != nil,
		apiEnabled:   apiHandler != nil,
		aria2Enabled: compatWire.deps.aria2Handler != nil,
		qbEnabled:    compatWire.deps.qbHandler != nil,
		trEnabled:    compatWire.deps.trHandler != nil,
		httpServer:   httpServer,
		apiHandler:   apiHandler,
		uiHandler:    uiReloadable,
		buildAPI: func(cfg *config.Config) (*api.Handler, error) {
			return buildNativeAPIHandlerWithAutomation(cfg, eng, drivers, runtimeConfigStore, maintMetrics, autoStore, autoMetrics, logger)
		},
		compat:     compatWire.deps,
		tlsDigests: tlsDigests,
	}, nil
}

func buildWebUIHandler(cfg config.WebUIConfig) (*webui.Handler, io.Closer, error) {
	if !cfg.Enabled {
		return nil, nil, nil
	}
	if cfg.Dir != "" {
		dir, err := osfs.ResolveLocalDir(cfg.Dir)
		if err != nil {
			return nil, nil, fmt.Errorf("resolve webui dir: %w", err)
		}
		roFS, closer, err := osfs.OpenReadOnlyFS(dir)
		if err != nil {
			return nil, nil, fmt.Errorf("open webui dir: %w", err)
		}
		h, err := webui.NewHandler(webui.Config{ExternalFS: roFS})
		if err != nil {
			_ = closer.Close()
			return nil, nil, fmt.Errorf("create external webui handler: %w", err)
		}
		return h, closer, nil
	}
	h, err := webui.NewHandler(webui.Config{})
	if err != nil {
		return nil, nil, fmt.Errorf("create embedded webui handler: %w", err)
	}
	return h, nil, nil
}

func readScopedFile(sfs *osfs.ScopedFS, rawPath, label string) ([]byte, error) {
	dir, dest, err := osfs.SplitLocalFile(rawPath)
	if err != nil {
		return nil, fmt.Errorf("resolve %s path: %w", label, err)
	}
	var data []byte
	if err := sfs.WithRoot(dir, func(root ports.RootHandle) error {
		var readErr error
		data, readErr = root.ReadFile(dest)
		return readErr
	}); err != nil {
		return nil, fmt.Errorf("read %s: %w", label, err)
	}
	return data, nil
}

func normalizeTaskOptionsDirs(sfs *osfs.ScopedFS, opts *option.TaskOptions, ensureDirs bool) error {
	if opts == nil {
		return nil
	}
	if rawDir, ok := opts.Dir.Get(); ok {
		resolved, err := osfs.ResolveLocalDir(rawDir)
		if err != nil {
			return fmt.Errorf("resolve option dir: %w", err)
		}
		if ensureDirs {
			if err := sfs.EnsureRoot(resolved, defaultDirPerm); err != nil {
				return fmt.Errorf("ensure option dir: %w", err)
			}
		}
		opts.Dir = algebraic.Some(resolved.Raw())
	}
	if rawTempDir, ok := opts.TempDir.Get(); ok {
		resolved, err := osfs.ResolveLocalDir(rawTempDir)
		if err != nil {
			return fmt.Errorf("resolve option temp-dir: %w", err)
		}
		if ensureDirs {
			if err := sfs.EnsureRoot(resolved, defaultDirPerm); err != nil {
				return fmt.Errorf("ensure option temp-dir: %w", err)
			}
		}
		opts.TempDir = algebraic.Some(resolved.Raw())
	}
	return nil
}

func formatListenAddr(host string, port int) string {
	trimmed := strings.TrimSpace(host)
	portStr := strconv.Itoa(port)
	if strings.Contains(trimmed, ":") && !strings.HasPrefix(trimmed, "[") {
		return "[" + trimmed + "]:" + portStr
	}
	return trimmed + ":" + portStr
}
