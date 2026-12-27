package archbound

import (
	"fmt"
	"slices"
	"strings"

	"github.com/wentf9/kakera/tools/kakeravet/internal/vetutil"
)

func checkImportAllowed(src vetutil.PkgInfo, isTest bool, impPath string) (string, bool) {
	if impPath == "C" {
		return "importing CGO pseudo-package \"C\" is forbidden (zero-CGO rule)", false
	}
	if src.Class == vetutil.ClassUnknown {
		return fmt.Sprintf("unregistered package %q is forbidden from importing %q", src.BasePath, impPath), false
	}
	if isTest && isCommonTestImportAllowed(src, impPath) {
		return "", true
	}
	if vetutil.IsStdlibImport(impPath) {
		return checkStdlibImport(src, isTest, impPath)
	}
	dst := vetutil.ClassifyPackage(impPath)
	if !dst.IsRepo {
		if dst.Class != vetutil.ClassExternal {
			return fmt.Sprintf("unclassified or malformed import path %q is forbidden", impPath), false
		}
		return checkExternalImport(src, isTest, impPath)
	}
	return checkInternalImport(src, dst, isTest, impPath)
}

func isCommonTestImportAllowed(src vetutil.PkgInfo, impPath string) bool {
	if impPath == "testing" || strings.HasPrefix(impPath, "testing/") {
		return true
	}
	if src.IsExternalTest && impPath == src.BasePath {
		return true
	}
	if impPath == "go.uber.org/goleak" {
		return allowsTestGoleak(src)
	}
	if impPath == vetutil.CoreModule+"/conc" {
		return allowsTestConc(src)
	}
	if impPath == vetutil.CoreModule+"/internal/sim" {
		return src.Class.IsCore() && src.Class != vetutil.ClassCoreDomain && src.Class != vetutil.ClassCoreConc
	}
	if impPath == vetutil.CoreModule+"/ports/tck" {
		return allowsTestTCK(src.Class)
	}
	return false
}

func allowsTestGoleak(src vetutil.PkgInfo) bool {
	if src.Subpath == "internal/termstyle" {
		return false
	}
	switch src.Class {
	case vetutil.ClassCoreDomain, vetutil.ClassCoreConc, vetutil.ClassCoreEvents,
		vetutil.ClassCorePorts, vetutil.ClassCoreTCK, vetutil.ClassCoreOSFS,
		vetutil.ClassCoreEngine, vetutil.ClassCoreFoundation, vetutil.ClassCoreKernel,
		vetutil.ClassCoreSim, vetutil.ClassHost, vetutil.ClassEntry,
		vetutil.ClassCmd, vetutil.ClassTest:
		return true
	default:
		return false
	}
}

func allowsTestConc(src vetutil.PkgInfo) bool {
	if src.Subpath == "internal/termstyle" {
		return false
	}
	switch src.Class {
	case vetutil.ClassCoreDomain, vetutil.ClassCoreEvents, vetutil.ClassCorePorts, vetutil.ClassCoreTCK,
		vetutil.ClassCoreOSFS, vetutil.ClassCoreFoundation, vetutil.ClassCoreKernel,
		vetutil.ClassCoreEngine, vetutil.ClassCoreSim,
		vetutil.ClassHost, vetutil.ClassEntry, vetutil.ClassCmd, vetutil.ClassTest:
		return true
	default:
		return false
	}
}

func allowsTestTCK(cls vetutil.PackageClass) bool {
	return slices.Contains([]vetutil.PackageClass{
		vetutil.ClassCoreOSFS,
		vetutil.ClassCoreFoundation,
		vetutil.ClassCoreKernel,
		vetutil.ClassCoreEngine,
		vetutil.ClassCoreSim,
		vetutil.ClassHost,
		vetutil.ClassCmd,
		vetutil.ClassTest,
	}, cls)
}

func checkInternalImport(src, dst vetutil.PkgInfo, _ bool, impPath string) (string, bool) {
	if dst.Class == vetutil.ClassUnknown {
		return fmt.Sprintf("importing unregistered repository package %q is forbidden", impPath), false
	}
	if src.Subpath == "internal/termstyle" {
		if dst.Class == vetutil.ClassCoreDomain || dst.Subpath == "internal/termstyle" {
			return "", true
		}
		return fmt.Sprintf("internal/termstyle may only import core/domain/* (forbidden: %q)", impPath), false
	}
	if src.Class == vetutil.ClassHost && dst.Class == vetutil.ClassHost {
		return checkIntraHostImport(src.Subpath, dst.Subpath, impPath)
	}
	if src.Class == vetutil.ClassEntry && dst.Class == vetutil.ClassCoreEngine && dst.Subpath != "core/engine" {
		return fmt.Sprintf("internal/entry/* may only import public core/engine facade (forbidden: %q)", impPath), false
	}
	if isInternalClassAllowed(src.Class, dst.Class) {
		return "", true
	}
	return fmt.Sprintf("layer %s is forbidden from importing %s (%q)", src.Class, dst.Class, impPath), false
}

func checkIntraHostImport(srcSub, dstSub, impPath string) (string, bool) {
	if srcSub == dstSub {
		return "", true
	}
	if srcSub == "internal/host/sys" {
		return fmt.Sprintf("internal/host/sys is a leaf host adapter and cannot import %q", impPath), false
	}
	if dstSub == "internal/host/storage/sqlite" {
		return fmt.Sprintf("internal/host/storage/sqlite may only be wired from cmd/kakera or tests (forbidden from %s)", srcSub), false
	}
	if isHostEngineDriver(dstSub) && srcSub != "internal/host/engine" {
		return fmt.Sprintf("protocol driver %q may only be imported by internal/host/engine registry (forbidden from %s)", impPath, srcSub), false
	}
	if isHostEngineDriver(srcSub) && dstSub == "internal/host/engine" {
		return fmt.Sprintf("protocol driver %s cannot import registry %q (avoids dependency cycle)", srcSub, impPath), false
	}
	return "", true
}

func isHostEngineDriver(subpath string) bool {
	return subpath == "internal/host/engine/http" ||
		subpath == "internal/host/engine/bt" ||
		subpath == "internal/host/engine/hls" ||
		subpath == "internal/host/engine/dash" ||
		subpath == "internal/host/engine/extproto"
}

func isInternalClassAllowed(src, dst vetutil.PackageClass) bool {
	if isCoreClassImportAllowed(src, dst) {
		return true
	}
	return isRootOrToolClassImportAllowed(src, dst)
}

func isCoreClassImportAllowed(src, dst vetutil.PackageClass) bool {
	switch src {
	case vetutil.ClassCoreDomain, vetutil.ClassCoreConc:
		return dst == src
	case vetutil.ClassCoreEvents:
		return slices.Contains([]vetutil.PackageClass{
			vetutil.ClassCoreDomain, vetutil.ClassCoreConc, vetutil.ClassCoreEvents,
		}, dst)
	case vetutil.ClassCorePorts:
		return slices.Contains([]vetutil.PackageClass{
			vetutil.ClassCoreDomain, vetutil.ClassCoreEvents, vetutil.ClassCorePorts,
		}, dst)
	case vetutil.ClassCoreTCK:
		return slices.Contains([]vetutil.PackageClass{
			vetutil.ClassCoreDomain, vetutil.ClassCoreConc, vetutil.ClassCoreEvents,
			vetutil.ClassCorePorts, vetutil.ClassCoreFoundation, vetutil.ClassCoreTCK,
		}, dst)
	case vetutil.ClassCoreOSFS:
		return slices.Contains([]vetutil.PackageClass{
			vetutil.ClassCoreDomain, vetutil.ClassCorePorts, vetutil.ClassCoreOSFS,
		}, dst)
	case vetutil.ClassCoreFoundation:
		return slices.Contains([]vetutil.PackageClass{
			vetutil.ClassCoreDomain, vetutil.ClassCoreConc, vetutil.ClassCorePorts, vetutil.ClassCoreFoundation,
		}, dst)
	case vetutil.ClassCoreKernel:
		return slices.Contains([]vetutil.PackageClass{
			vetutil.ClassCoreDomain, vetutil.ClassCoreConc, vetutil.ClassCoreEvents,
			vetutil.ClassCorePorts, vetutil.ClassCoreFoundation, vetutil.ClassCoreKernel,
		}, dst)
	case vetutil.ClassCoreEngine:
		return slices.Contains([]vetutil.PackageClass{
			vetutil.ClassCoreDomain, vetutil.ClassCoreConc, vetutil.ClassCoreEvents,
			vetutil.ClassCorePorts, vetutil.ClassCoreFoundation, vetutil.ClassCoreKernel, vetutil.ClassCoreEngine,
		}, dst)
	case vetutil.ClassCoreSim:
		return dst.IsCore()
	default:
		return false
	}
}

func isRootOrToolClassImportAllowed(src, dst vetutil.PackageClass) bool {
	switch src {
	case vetutil.ClassRootLeaf:
		return dst == vetutil.ClassCoreDomain || dst == vetutil.ClassRootLeaf
	case vetutil.ClassEntry:
		return slices.Contains([]vetutil.PackageClass{
			vetutil.ClassCoreDomain, vetutil.ClassCoreConc, vetutil.ClassCoreEvents,
			vetutil.ClassCoreEngine, vetutil.ClassRootLeaf, vetutil.ClassEntry,
		}, dst)
	case vetutil.ClassHost:
		return slices.Contains([]vetutil.PackageClass{
			vetutil.ClassCoreDomain, vetutil.ClassCoreConc, vetutil.ClassCoreEvents,
			vetutil.ClassCorePorts, vetutil.ClassCoreOSFS, vetutil.ClassRootLeaf, vetutil.ClassHost,
		}, dst)
	case vetutil.ClassCmd:
		return slices.Contains([]vetutil.PackageClass{
			vetutil.ClassCoreDomain, vetutil.ClassCoreConc, vetutil.ClassCoreEvents,
			vetutil.ClassCorePorts, vetutil.ClassCoreOSFS, vetutil.ClassCoreEngine,
			vetutil.ClassRootLeaf, vetutil.ClassHost, vetutil.ClassEntry, vetutil.ClassCmd,
		}, dst)
	case vetutil.ClassTest:
		return slices.Contains([]vetutil.PackageClass{
			vetutil.ClassCoreDomain, vetutil.ClassCoreConc, vetutil.ClassCoreEvents,
			vetutil.ClassCorePorts, vetutil.ClassCoreTCK, vetutil.ClassCoreOSFS,
			vetutil.ClassCoreEngine, vetutil.ClassRootLeaf, vetutil.ClassHost, vetutil.ClassEntry, vetutil.ClassTest,
		}, dst)
	case vetutil.ClassTool, vetutil.ClassScript:
		return dst == src
	default:
		return false
	}
}

func matchPkgPrefix(path, prefix string) bool {
	return path == prefix || strings.HasPrefix(path, prefix+"/")
}
