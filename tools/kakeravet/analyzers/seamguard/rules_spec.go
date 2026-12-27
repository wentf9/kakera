package seamguard

import "github.com/wentf9/kakera/tools/kakeravet/internal/vetutil"

//kakera:failclosed
type RuleKind uint8

const (
	RuleKindInvalid RuleKind = iota
	RuleKindCall
	RuleKindSymbolUse
	RuleKindCallArgPrefix
	RuleKindRawANSISGR
	RuleKindCallArgExact
	RuleKindInterfaceMethod
	RuleKindReturnSymbol
)

const (
	ReceiverPackageLevel = ""
	ReceiverAny          = "*"
	SymbolAny            = "*"
)

type SymbolTarget struct {
	PkgPath  string
	Receiver string
	Names    []string
}

type SeamRule struct {
	ID                     string
	Active                 bool
	Kind                   RuleKind
	CallerScope            []string
	AllowPkgs              []string
	AllowFuncs             []string
	EnclosingFuncSuffixes  []string
	InlineLockCheck        bool
	AllowedOuterLockFields []SymbolTarget
	Targets                []SymbolTarget
	MethodNames            []string
	ArgIndex               int
	ArgPrefixes            []string
	ArgExactValues         []string
	KVTargets              []SymbolTarget
	CanonicalAPI           string
	Diagnostic             string
	ActivationRef          string
}

const repoMod = vetutil.RootModule + "/"

func defaultRules() []SeamRule {
	return []SeamRule{
		ruleSG01BufferedFileSinkBypass(),
		ruleSG02AckFlushedIntervalBypass(),
		ruleSG03UnredactedCredentialLog(),
		ruleSG04RawANSISGR(),
		ruleSG05BTLockOrder(),
		ruleSG06BTResolvedInfoHash(),
		ruleSG07PartBudgetedConflictAPI(),
	}
}

func ruleSG01BufferedFileSinkBypass() SeamRule {
	return SeamRule{
		ID:          "SG-01",
		Active:      true,
		Kind:        RuleKindCall,
		CallerScope: []string{"core/internal/rangesteal"},
		Targets: []SymbolTarget{
			{PkgPath: repoMod + "core/ports", Receiver: "RandomAccessFile", Names: []string{"WriteAt"}},
			{PkgPath: "io", Receiver: "WriterAt", Names: []string{"WriteAt"}},
		},
		CanonicalAPI:  "ports.DiskSink / internal/host/disk.BufferedFileSink",
		Diagnostic:    "HTTP range workers must not bypass BufferedFileSink by calling RandomAccessFile.WriteAt / io.WriterAt.WriteAt directly",
		ActivationRef: "Phase 6 (P1)",
	}
}

func ruleSG02AckFlushedIntervalBypass() SeamRule {
	return SeamRule{
		ID:          "SG-02",
		Active:      true,
		Kind:        RuleKindCall,
		CallerScope: []string{"internal/host/engine", "internal/host/disk"},
		Targets: []SymbolTarget{
			{PkgPath: repoMod + "core/domain/interval", Receiver: "Set", Names: []string{"Add"}},
		},
		CanonicalAPI:  "core/internal/rangesteal AckFlushed control-lane seam",
		Diagnostic:    "protocol and disk drivers must not mutate persisted interval.Set directly; report flushed ranges via the AckFlushed seam",
		ActivationRef: "Phase 6 (P1)",
	}
}

func ruleSG03UnredactedCredentialLog() SeamRule {
	return SeamRule{
		ID:     "SG-03",
		Active: true,
		Kind:   RuleKindCallArgExact,
		CallerScope: []string{
			"core/internal/rangesteal",
			"core/internal/scheduler",
			"internal/host/engine",
			"internal/host/sys",
			"internal/host/config",
			"internal/host/hook",
			"internal/host/automation",
			"internal/entry/httpserver",
			"internal/entry/aria2rpc",
			"internal/entry/api",
			"internal/entry/compat",
			"internal/entry/qbittorrent",
			"internal/entry/transmission",
			"cmd/kakera",
		},
		AllowPkgs: []string{"core/domain/redact"},
		Targets: []SymbolTarget{
			{PkgPath: "log/slog", Receiver: ReceiverPackageLevel, Names: []string{"String", "Any"}},
		},
		KVTargets: []SymbolTarget{
			{PkgPath: "log/slog", Receiver: ReceiverPackageLevel, Names: []string{"Info", "Warn", "Error", "Debug", "Log", "With", "InfoContext", "WarnContext", "ErrorContext", "DebugContext"}},
			{PkgPath: "log/slog", Receiver: "Logger", Names: []string{"Info", "Warn", "Error", "Debug", "Log", "With", "InfoContext", "WarnContext", "ErrorContext", "DebugContext"}},
		},
		ArgIndex: 0,
		ArgExactValues: []string{
			"authorization",
			"proxy-authorization",
			"cookie",
			"dl-key",
			"dl_key",
			"dlkey",
			"passkey",
			"passphrase",
			"passwd",
			"password",
			"rpc-secret",
			"rpc_secret",
			"rss-key",
			"rss_key",
			"rsskey",
			"secret",
			"secret_access_key",
			"token",
		},
		CanonicalAPI:  "core/domain/redact",
		Diagnostic:    "sensitive credential, header, or passkey fields must not be logged directly; route through core/domain/redact",
		ActivationRef: "Phase 6 (P1)",
	}
}

func ruleSG04RawANSISGR() SeamRule {
	return SeamRule{
		ID:            "SG-04",
		Active:        true,
		Kind:          RuleKindRawANSISGR,
		CallerScope:   []string{"cmd", "internal/entry", "internal/host"},
		AllowPkgs:     []string{"internal/termstyle"},
		CanonicalAPI:  "internal/termstyle.Styler",
		Diagnostic:    "hardcoded raw ANSI SGR color escape sequences are forbidden outside internal/termstyle",
		ActivationRef: "Phase 6 (P1)",
	}
}

func ruleSG05BTLockOrder() SeamRule {
	return SeamRule{
		ID:                    "SG-05",
		Active:                true,
		Kind:                  RuleKindCall,
		CallerScope:           []string{"internal/host/engine/bt"},
		EnclosingFuncSuffixes: []string{"Locked"},
		InlineLockCheck:       true,
		AllowedOuterLockFields: []SymbolTarget{
			{PkgPath: repoMod + "internal/host/engine/bt", Receiver: "Session", Names: []string{"updateMu", "stopMu", "prioMu"}},
			{PkgPath: repoMod + "internal/host/engine/bt", Receiver: "Engine", Names: []string{"configMu"}},
		},
		Targets: []SymbolTarget{
			{PkgPath: "github.com/anacrolix/torrent", Receiver: "Client", Names: []string{SymbolAny}},
			{PkgPath: "github.com/anacrolix/torrent", Receiver: "Torrent", Names: []string{SymbolAny}},
			{PkgPath: "github.com/anacrolix/torrent", Receiver: "PeerConn", Names: []string{SymbolAny}},
		},
		CanonicalAPI:  "release BT locks before invoking anacrolix/torrent methods",
		Diagnostic:    "must not call *torrent.Client, *torrent.Torrent, or *torrent.PeerConn methods while holding a BT lock or inside *Locked functions (prevents Client._mu ABBA deadlock)",
		ActivationRef: "Wave 2.1 (P2)",
	}
}

func ruleSG06BTResolvedInfoHash() SeamRule {
	return SeamRule{
		ID:          "SG-06",
		Active:      true,
		Kind:        RuleKindCall,
		CallerScope: []string{"internal/host/engine/bt"},
		AllowFuncs:  []string{"resolvedTorrentInfoHash"},
		Targets: []SymbolTarget{
			{PkgPath: "github.com/anacrolix/torrent", Receiver: "Torrent", Names: []string{"InfoHash"}},
		},
		CanonicalAPI:  "resolvedTorrentInfoHash",
		Diagnostic:    "must not call (*torrent.Torrent).InfoHash() directly outside resolvedTorrentInfoHash (hybrid/v2 infohash requires tor.Info() != nil)",
		ActivationRef: "Phase 4A (FM-02)",
	}
}

func ruleSG07PartBudgetedConflictAPI() SeamRule {
	return SeamRule{
		ID:     "SG-07",
		Active: true,
		Kind:   RuleKindCall,
		CallerScope: []string{
			"core/domain/task",
			"core/internal/scheduler",
			"core/internal/rangesteal",
			"internal/host/engine",
		},
		Targets: []SymbolTarget{
			{
				PkgPath:  repoMod + "core/domain/pathalg",
				Receiver: ReceiverPackageLevel,
				Names:    []string{"ResolveConflictNameFor"},
			},
		},
		CanonicalAPI:  "core/domain/pathalg.ResolveConflictNameWithMaxBytesFor",
		Diagnostic:    "part-budgeted conflict callers must use pathalg.ResolveConflictNameWithMaxBytesFor instead of unbounded ResolveConflictNameFor with ad-hoc shrinking",
		ActivationRef: "PathAlg Formal Hunt (BUG-1D)",
	}
}
