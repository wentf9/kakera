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
	"github.com/wentf9/kakera/internal/entry/aria2rpc"
	"github.com/wentf9/kakera/internal/entry/cli"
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
	qbEnabled         bool
	trEnabled         bool
	btEnabled         bool
	http3Enabled      bool
	automationEnabled bool
	watchEnabled      bool
	rssEnabled        bool
}

type outboundDrivers struct {
	sinkFactory       *disk.SinkFactory
	fetcher           *hosthttp.Fetcher
	dnsWrapper        *swappableDNSResolver
	proxyWrapper      *swappableProxyRouter
	proxyRuleStore    api.ProxyRuleStore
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
	drivers     outboundDrivers
	hooks       ports.HookDispatcher
	paths       storagePaths
	dupPolicy   engine.DuplicatePolicy
	logger      *slog.Logger
	onShutdown  func(force bool)
	reloaderRef *reloaderSlot
	envLimitSet bool
}

type rpcWireInfo struct {
	addr         string
	hasAuth      bool
	hasTLS       bool
	webUIEnabled bool
	apiEnabled   bool
	qbEnabled    bool
	trEnabled    bool
	eng          *engine.Engine
	schedHolder  *scheduleHolder
	maintHolder  *maintenanceHolder
	autoHolder   *automationHolder
	rpcServer    *aria2rpc.Server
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
		slog.Bool("qbittorrent_enabled", daemon.qbEnabled),
		slog.Bool("transmission_enabled", daemon.trEnabled),
		slog.Bool("bt_enabled", daemon.btEnabled),
		slog.Bool("http3_enabled", daemon.http3Enabled),
		slog.Bool("automation_enabled", daemon.automationEnabled),
		slog.Bool("watch_enabled", daemon.watchEnabled),
		slog.Bool("rss_enabled", daemon.rssEnabled),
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
	if err := normalizeOptionLayerDirs(sfs, &cfg.EnvCLILayer, true); err != nil {
		return nil, err
	}
	if err := normalizeOptionLayerDirs(sfs, &cfg.YAMLLayer, true); err != nil {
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

	rpcInfo, err := wireEngineAndRPC(ctx, engineWireArgs{
		cfg:         cfg,
		sfs:         sfs,
		store:       store,
		clk:         clk,
		entropy:     entropy,
		drivers:     drivers,
		hooks:       hooksPort,
		paths:       paths,
		dupPolicy:   dupPolicy,
		logger:      logger,
		onShutdown:  onShutdown,
		reloaderRef: reloaderRef,
		envLimitSet: boot.envDownload.MaxOverallDownloadLimit.IsSome(),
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
		boundAddr:         rpcInfo.addr,
		eng:               rpcInfo.eng,
		sinkFactory:       drivers.sinkFactory,
		schedHolder:       rpcInfo.schedHolder,
		maintHolder:       rpcInfo.maintHolder,
		autoHolder:        rpcInfo.autoHolder,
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
		rpcServer:         rpcInfo.rpcServer,
		apiHandler:        rpcInfo.apiHandler,
		uiHandler:         rpcInfo.uiHandler,
		buildAPI:          rpcInfo.buildAPI,
		compat:            rpcInfo.compat,
		fileDigests:       mergeFileDigests(rpcInfo.tlsDigests, drivers.protocols.sftpDigests, drivers.authDigests),
		yamlLayer:         boot.yamlLayer,
		dbLayer:           dbLayer,
		envLayer:          boot.envLayer,
		cliLayer:          boot.cliLayer,
		yamlDownload:      boot.yamlDownload,
		envDownload:       boot.envDownload,
		cliDownload:       boot.cliDownload,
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
		addr:              rpcInfo.addr,
		targetDir:         paths.targetDir.Raw(),
		stateDir:          paths.stateDir.Raw(),
		authEnabled:       rpcInfo.hasAuth,
		tlsEnabled:        rpcInfo.hasTLS,
		webUIEnabled:      rpcInfo.webUIEnabled,
		apiEnabled:        rpcInfo.apiEnabled,
		qbEnabled:         rpcInfo.qbEnabled,
		trEnabled:         rpcInfo.trEnabled,
		btEnabled:         cfg.BT.Enabled,
		http3Enabled:      cfg.Network.EnableHTTP3,
		automationEnabled: cfg.Automation.Enabled,
		watchEnabled:      cfg.Automation.Enabled && cfg.Automation.Watch.Enabled,
		rssEnabled:        cfg.Automation.Enabled && cfg.Automation.RSS.Enabled,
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
	proxyWrapper, proxyRuleStore, err := wireProxyRouter(cfg, dnsWrapper, reloaderRef)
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
		proxyRuleStore:    proxyRuleStore,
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

func wireEngineAndRPC(
	ctx context.Context,
	args engineWireArgs,
	stack *shutdownStack,
) (rpcWireInfo, error) {
	eng, err := engine.New(engine.Config{
		Repo:             args.store,
		FS:               args.sfs,
		Clock:            args.clk,
		Entropy:          args.entropy,
		DefaultTargetDir: args.paths.targetDir,
		DefaultTempDir:   args.paths.tempDir,
		RangeFetcher:     args.drivers.fetcher,
		DiskSinkFactory:  args.drivers.sinkFactory,
		ExtraEngines:     args.drivers.protocols.extraEngines(),
		Hooks:            args.hooks,
		StaticLayers: engine.StaticLayers{
			EnvCLI: args.cfg.EnvCLILayer,
			YAML:   args.cfg.YAMLLayer,
		},
		PartSuffix:            args.cfg.Storage.PartSuffix,
		AutoResumeOnBootstrap: args.cfg.Storage.AutoResume,
		DuplicatePolicy:       args.dupPolicy,
	})
	if err != nil {
		return rpcWireInfo{}, fmt.Errorf("create core engine: %w", err)
	}
	stack.Add("core-engine", func(shutCtx context.Context) error {
		return eng.Close(shutCtx)
	})
	if err := eng.Bootstrap(ctx); err != nil {
		return rpcWireInfo{}, fmt.Errorf("bootstrap core engine: %w", err)
	}
	schedHolder, err := wireRateSchedule(ctx, args.cfg, args.clk, eng, args.logger, args.envLimitSet, stack)
	if err != nil {
		return rpcWireInfo{}, err
	}
	maintHolder, err := wireMaintenance(ctx, args.cfg, args.clk, args.sfs, eng, args.paths.targetDir, args.paths.tempDir, args.logger, stack)
	if err != nil {
		return rpcWireInfo{}, err
	}
	autoHolder, err := wireAutomation(ctx, args.cfg, args.clk, args.entropy, args.sfs, args.store, args.drivers.fetcher, eng, args.logger, stack)
	if err != nil {
		return rpcWireInfo{}, err
	}

	info, err := wireEntryServers(ctx, args, eng, maintHolder.Metrics, autoHolder, stack)
	if err != nil {
		return rpcWireInfo{}, err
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
) (rpcWireInfo, error) {
	runtimeConfigStore := newRuntimeConfigStore(args.reloaderRef)
	autoStore := newAPIAutomationStoreAdapter(autoHolder)
	var autoMetrics func() api.AutomationMetricsSnapshot
	if autoHolder != nil {
		autoMetrics = autoHolder.Metrics
	}
	apiHandler, err := buildNativeAPIHandlerWithAutomation(args.cfg, eng, args.drivers, runtimeConfigStore, maintMetrics, autoStore, autoMetrics, args.logger)
	if err != nil {
		return rpcWireInfo{}, err
	}
	apiOwned := false
	defer func() {
		if !apiOwned && apiHandler != nil {
			_ = apiHandler.Shutdown(context.Background())
		}
	}()

	uiHandler, uiCloser, err := buildWebUIHandler(args.cfg.WebUI)
	if err != nil {
		return rpcWireInfo{}, err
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
		return rpcWireInfo{}, err
	}
	compatOwned := false
	defer func() {
		if !compatOwned {
			_ = shutdownCompatPair(context.Background(), compatWire.deps.qbHandler, compatWire.deps.trHandler)
		}
	}()

	tlsCertPEM, tlsKeyPEM, tlsDigests, err := loadRPCTLSPEMWithDigests(args.sfs, args.cfg.Server)
	if err != nil {
		return rpcWireInfo{}, err
	}

	rpcCfg := aria2rpc.Config{
		Engine:                eng,
		ListenAddr:            formatListenAddr(args.cfg.Server.ListenAddr, args.cfg.Server.ListenPort),
		Secret:                args.cfg.Server.RPCSecret,
		CORSAllowOrigin:       args.cfg.Server.CORSAllowOrigin,
		TLSCertPEM:            tlsCertPEM,
		TLSKeyPEM:             tlsKeyPEM,
		BuildVersion:          rpcBuildVersion(),
		DisableIPv6:           isIPv6Disabled(args.cfg),
		ReadOnlyGlobalOptions: initialReadOnlyGlobalOptions(args.cfg, args.drivers.protocols.btWrapper),
		Logger:                args.logger,
		OnShutdown:            args.onShutdown,
		WebUI:                 uiReloadable,
		Compat:                compatWire.mount,
	}
	// Guard non-nil to avoid wrapping typed-nil (*api.Handler)(nil) into http.Handler.
	if apiHandler != nil {
		rpcCfg.NativeAPI = apiHandler
	}
	if rtStore := newRuntimeOptionsStoreAdapter(args.cfg, args.drivers.protocols.btWrapper, args.reloaderRef); rtStore != nil {
		rpcCfg.RuntimeOptionsStore = rtStore
	}
	if btWrap := args.drivers.protocols.btWrapper; btWrap != nil {
		rpcCfg.ActiveBTTrackers = btWrap.ActiveSessionTrackers
	}
	rpcServer, err := aria2rpc.NewServer(rpcCfg)
	if err != nil {
		return rpcWireInfo{}, fmt.Errorf("create aria2 rpc server: %w", err)
	}
	apiOwned = true
	uiOwned = true
	compatOwned = true
	initialAPI := apiHandler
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
			rpcServer.Shutdown,
			uiReloadable,
		)
		compatErr := shutdownTrackedCompatHandlers(shutCtx, reloaderRef, initialQB, initialTR)
		return errors.Join(entryErr, compatErr)
	})
	if err := rpcServer.Start(ctx); err != nil {
		return rpcWireInfo{}, fmt.Errorf("start aria2 rpc server: %w", err)
	}
	warnUnauthCompatIfNonLoopback(args.logger, rpcServer.Addr(), args.cfg)
	drivers := args.drivers
	logger := args.logger
	return rpcWireInfo{
		addr:         rpcServer.Addr(),
		hasAuth:      args.cfg.Server.RPCSecret.IsValid(),
		hasTLS:       len(tlsCertPEM) > 0,
		webUIEnabled: uiHandler != nil,
		apiEnabled:   apiHandler != nil,
		qbEnabled:    compatWire.deps.qbHandler != nil,
		trEnabled:    compatWire.deps.trHandler != nil,
		rpcServer:    rpcServer,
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

func loadConfigFileOrEnv(sfs *osfs.ScopedFS, env ports.EnvPort, cfgPath algebraic.Option[string]) (*config.Config, error) {
	if path, ok := cfgPath.Get(); ok {
		dir, dest, err := osfs.SplitLocalFile(path)
		if err != nil {
			return nil, fmt.Errorf("resolve config path: %w", err)
		}
		return config.LoadFromScopedFS(sfs, dir, dest, env)
	}
	return config.LoadFromEnv(env)
}

func applyCommonStorageAndLogFlags(
	cfg *config.Config,
	dirOpt, tempDirOpt, stateDirOpt, logLevelOpt, logFormatOpt algebraic.Option[string],
) {
	if d, ok := dirOpt.Get(); ok {
		cfg.Storage.Dir = d
		cfg.EnvCLILayer.Dir = algebraic.Some(d)
	}
	if td, ok := tempDirOpt.Get(); ok {
		cfg.Storage.TempDir = td
		cfg.EnvCLILayer.TempDir = algebraic.Some(td)
	}
	if sd, ok := stateDirOpt.Get(); ok {
		cfg.Storage.StateDir = sd
	}
	if lvl, ok := logLevelOpt.Get(); ok {
		cfg.Log.Level = lvl
	}
	if format, ok := logFormatOpt.Get(); ok {
		cfg.Log.Format = format
	}
}

func normalizeOptionLayerDirs(sfs *osfs.ScopedFS, layer *option.OptionLayer, ensureDirs bool) error {
	if layer == nil {
		return nil
	}
	if rawDir, ok := layer.Dir.Get(); ok {
		resolved, err := osfs.ResolveLocalDir(rawDir)
		if err != nil {
			return fmt.Errorf("resolve option dir: %w", err)
		}
		if ensureDirs {
			if err := sfs.EnsureRoot(resolved, defaultDirPerm); err != nil {
				return fmt.Errorf("ensure option dir: %w", err)
			}
		}
		layer.Dir = algebraic.Some(resolved.Raw())
	}
	if rawTempDir, ok := layer.TempDir.Get(); ok {
		resolved, err := osfs.ResolveLocalDir(rawTempDir)
		if err != nil {
			return fmt.Errorf("resolve option temp-dir: %w", err)
		}
		if ensureDirs {
			if err := sfs.EnsureRoot(resolved, defaultDirPerm); err != nil {
				return fmt.Errorf("ensure option temp-dir: %w", err)
			}
		}
		layer.TempDir = algebraic.Some(resolved.Raw())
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
