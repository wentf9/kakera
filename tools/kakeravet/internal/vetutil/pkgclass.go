package vetutil

import (
	"strings"

	"golang.org/x/tools/go/analysis"
)

const (
	RootModule = "github.com/wentf9/kakera"
	CoreModule = "github.com/wentf9/kakera/core"
	ToolModule = "github.com/wentf9/kakera/tools/kakeravet"
)

//kakera:failclosed
type PackageClass uint8

const (
	ClassUnknown PackageClass = iota
	ClassStdlib
	ClassCGO
	ClassExternal
	ClassCoreDomain
	ClassCoreConc
	ClassCoreEvents
	ClassCorePorts
	ClassCoreTCK
	ClassCoreOSFS
	ClassCoreEngine
	ClassCoreFoundation
	ClassCoreKernel
	ClassCoreSim
	ClassRootLeaf
	ClassHost
	ClassEntry
	ClassCmd
	ClassTest
	ClassTool
	ClassScript
)

func (c PackageClass) String() string {
	switch c {
	case ClassStdlib:
		return "stdlib"
	case ClassCGO:
		return "cgo"
	case ClassExternal:
		return "external"
	case ClassCoreDomain:
		return "core/domain"
	case ClassCoreConc:
		return "core/conc"
	case ClassCoreEvents:
		return "core/events"
	case ClassCorePorts:
		return "core/ports"
	case ClassCoreTCK:
		return "core/ports/tck"
	case ClassCoreOSFS:
		return "core/osfs"
	case ClassCoreEngine:
		return "core/engine"
	case ClassCoreFoundation:
		return "core/internal/foundation"
	case ClassCoreKernel:
		return "core/internal/kernel"
	case ClassCoreSim:
		return "core/internal/sim"
	case ClassRootLeaf:
		return "internal/leaf"
	case ClassHost:
		return "internal/host"
	case ClassEntry:
		return "internal/entry"
	case ClassCmd:
		return "cmd"
	case ClassTest:
		return "test"
	case ClassTool:
		return "tools/kakeravet"
	case ClassScript:
		return "scripts"
	default:
		return "unknown"
	}
}

func (c PackageClass) IsCore() bool {
	return c >= ClassCoreDomain && c <= ClassCoreSim
}

func (c PackageClass) IsRepo() bool {
	return c >= ClassCoreDomain && c <= ClassScript
}

type PkgInfo struct {
	RawPath        string
	BasePath       string
	Subpath        string
	Class          PackageClass
	IsRepo         bool
	IsCore         bool
	IsExternalTest bool
}

func IsSyntheticTestMain(pass *analysis.Pass) bool {
	return pass != nil && pass.Pkg != nil && strings.HasSuffix(pass.Pkg.Path(), ".test") && pass.Pkg.Name() == "main"
}

func StripTestSuffix(pkgPath string) (base string, isExtTest bool) {
	p, _, _ := strings.Cut(pkgPath, " [")
	if trimmed, ok := strings.CutSuffix(p, "_test"); ok && trimmed != "" {
		return trimmed, true
	}
	return p, false
}

func IsTestPackage(pkgPath string) bool {
	raw, _, _ := strings.Cut(pkgPath, " [")
	if strings.HasSuffix(raw, ".test") {
		return true
	}
	_, isExtTest := StripTestSuffix(pkgPath)
	return isExtTest
}

func IsRepoPackage(pkgPath string) bool {
	base, _ := StripTestSuffix(pkgPath)
	return isModulePath(base, RootModule)
}

func IsCorePackage(pkgPath string) bool {
	base, _ := StripTestSuffix(pkgPath)
	return isModulePath(base, CoreModule)
}

func PackageSubpath(pkgPath string) (string, bool) {
	base, _ := StripTestSuffix(pkgPath)
	if !isModulePath(base, RootModule) {
		return "", false
	}
	if base == RootModule {
		return "", true
	}
	return strings.TrimPrefix(base, RootModule+"/"), true
}

func IsStdlibImport(impPath string) bool {
	if impPath == "" || impPath == "C" {
		return false
	}
	head, _, _ := strings.Cut(impPath, "/")
	return head != "" && !strings.Contains(head, ".")
}

func ClassifyPackage(pkgPath string) PkgInfo {
	base, isExtTest := StripTestSuffix(pkgPath)
	return classifyWithExt(pkgPath, base, isExtTest)
}

func ClassifyPass(pass *analysis.Pass) PkgInfo {
	if pass == nil || pass.Pkg == nil {
		return PkgInfo{}
	}
	info := ClassifyPackage(pass.Pkg.Path())
	if !info.IsExternalTest || len(pass.Files) == 0 {
		return info
	}
	for _, f := range pass.Files {
		if !IsTestFile(pass, f) {
			raw, _, _ := strings.Cut(pass.Pkg.Path(), " [")
			return classifyWithExt(pass.Pkg.Path(), raw, false)
		}
	}
	return info
}

func classifyWithExt(rawPath, base string, isExtTest bool) PkgInfo {
	if base == "" {
		return PkgInfo{RawPath: rawPath, BasePath: base, Class: ClassUnknown, IsExternalTest: isExtTest}
	}
	if base == "C" {
		return PkgInfo{RawPath: rawPath, BasePath: base, Class: ClassCGO, IsExternalTest: isExtTest}
	}
	if isModulePath(base, RootModule) {
		subpath := ""
		if base != RootModule {
			subpath = strings.TrimPrefix(base, RootModule+"/")
		}
		return PkgInfo{
			RawPath:        rawPath,
			BasePath:       base,
			Subpath:        subpath,
			Class:          classifyRepoSubpath(subpath),
			IsRepo:         true,
			IsCore:         isModulePath(base, CoreModule),
			IsExternalTest: isExtTest,
		}
	}
	if IsStdlibImport(base) {
		return PkgInfo{RawPath: rawPath, BasePath: base, Class: ClassStdlib, IsExternalTest: isExtTest}
	}
	if isExternalImport(base) {
		return PkgInfo{RawPath: rawPath, BasePath: base, Class: ClassExternal, IsExternalTest: isExtTest}
	}
	return PkgInfo{RawPath: rawPath, BasePath: base, Class: ClassUnknown, IsExternalTest: isExtTest}
}

func classifyRepoSubpath(subpath string) PackageClass {
	if cls := classifyCoreSubpath(subpath); cls != ClassUnknown {
		return cls
	}
	if cls := classifyRootSubpath(subpath); cls != ClassUnknown {
		return cls
	}
	if matchSubtree(subpath, "tools/kakeravet") {
		return ClassTool
	}
	if matchSubtree(subpath, "scripts") {
		return ClassScript
	}
	return ClassUnknown
}

func classifyCoreSubpath(subpath string) PackageClass {
	switch subpath {
	case "core/domain/algebraic",
		"core/domain/pathalg",
		"core/domain/secret",
		"core/domain/redact",
		"core/domain/interval",
		"core/domain/option",
		"core/domain/task",
		"core/domain/fsm":
		return ClassCoreDomain
	case "core/conc":
		return ClassCoreConc
	case "core/events":
		return ClassCoreEvents
	case "core/ports":
		return ClassCorePorts
	case "core/ports/tck":
		return ClassCoreTCK
	case "core/osfs":
		return ClassCoreOSFS
	case "core/engine",
		"core/engine/internal/assembly":
		return ClassCoreEngine
	case "core/internal/foundation/actor",
		"core/internal/foundation/limiter":
		return ClassCoreFoundation
	case "core/internal/rangesteal",
		"core/internal/scheduler":
		return ClassCoreKernel
	case "core/internal/sim":
		return ClassCoreSim
	default:
		return ClassUnknown
	}
}

func classifyRootSubpath(subpath string) PackageClass {
	switch subpath {
	case "internal/routeprefix":
		return ClassRootLeaf
	case "internal/host/config",
		"internal/host/storage/sqlite",
		"internal/host/disk",
		"internal/host/httpauth",
		"internal/host/engine",
		"internal/host/engine/http",
		"internal/host/engine/bt",
		"internal/host/engine/hls",
		"internal/host/engine/dash",
		"internal/host/engine/extproto",
		"internal/host/hook",
		"internal/host/automation",
		"internal/host/sys":
		return ClassHost
	case "internal/entry/httpserver",
		"internal/entry/aria2rpc",
		"internal/entry/api",
		"internal/entry/compat",
		"internal/entry/qbittorrent",
		"internal/entry/transmission",
		"internal/entry/webui",
		"internal/entry/cli",
		"internal/entry/tui",
		"internal/termstyle":
		return ClassEntry
	case "cmd/kakera":
		return ClassCmd
	case "test/conformance":
		return ClassTest
	default:
		return ClassUnknown
	}
}

func isModulePath(base, mod string) bool {
	return base == mod || strings.HasPrefix(base, mod+"/")
}

func matchSubtree(subpath, prefix string) bool {
	return subpath == prefix || strings.HasPrefix(subpath, prefix+"/")
}

func isExternalImport(base string) bool {
	head, _, _ := strings.Cut(base, "/")
	return head != "" && head != "." && head != ".." &&
		strings.Contains(head, ".") &&
		!strings.HasPrefix(head, ".") && !strings.HasSuffix(head, ".")
}

func AllowBareGo(info PkgInfo) bool {
	return !info.IsExternalTest && info.Class == ClassCoreConc
}

func AllowOSFSPrimitives(info PkgInfo) bool {
	return !info.IsExternalTest && info.Class == ClassCoreOSFS
}

func AllowSysExecEnv(info PkgInfo) bool {
	return !info.IsExternalTest && info.Subpath == "internal/host/sys"
}

func AllowHookExec(info PkgInfo) bool {
	return !info.IsExternalTest && info.Subpath == "internal/host/hook"
}

func AllowContextValue(_ PkgInfo) bool {
	return false
}

func AllowSecretPlaintext(info PkgInfo) bool {
	if info.IsExternalTest {
		return false
	}
	switch info.Subpath {
	case "core/domain/secret",
		"internal/entry/httpserver",
		"internal/entry/aria2rpc",
		"internal/host/config",
		"internal/host/httpauth",
		"internal/host/sys",
		"internal/host/engine/http",
		"internal/host/engine/extproto",
		"internal/host/hook",
		"internal/host/automation":
		return true
	default:
		return false
	}
}

func AllowNolint(info PkgInfo) bool {
	if info.IsExternalTest {
		return false
	}
	return info.Class == ClassCoreOSFS ||
		info.Class == ClassCoreConc ||
		info.Subpath == "internal/host/sys"
}
