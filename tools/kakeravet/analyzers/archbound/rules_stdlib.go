package archbound

import (
	"fmt"
	"slices"
	"strings"

	"github.com/wentf9/kakera/tools/kakeravet/internal/vetutil"
)

func checkStdlibImport(src vetutil.PkgInfo, isTest bool, impPath string) (string, bool) {
	if isGlobalBannedStdlib(impPath) {
		return fmt.Sprintf("global banned standard library package %q is forbidden", impPath), false
	}
	if src.Class.IsCore() {
		return checkCoreStdlibImport(src, isTest, impPath)
	}
	return checkRootOrToolStdlibImport(src, isTest, impPath)
}

func checkCoreStdlibImport(src vetutil.PkgInfo, isTest bool, impPath string) (string, bool) {
	switch src.Class {
	case vetutil.ClassCoreDomain:
		if isDomainAllowedStdlib(impPath) || (isTest && isDomainTestAllowedStdlib(impPath)) {
			return "", true
		}
		return fmt.Sprintf("core/domain/* is forbidden from importing non-allowlisted stdlib %q", impPath), false
	case vetutil.ClassCoreConc, vetutil.ClassCoreFoundation, vetutil.ClassCoreEvents:
		if isPureMemoryLayerBannedStdlib(isTest, impPath) {
			return fmt.Sprintf("%s is forbidden from importing OS, network, SQL, reflection, or restricted stdlib %q", src.Class, impPath), false
		}
		return "", true
	case vetutil.ClassCorePorts:
		return checkCorePortsStdlib(isTest, impPath)
	case vetutil.ClassCoreTCK:
		if isDatabaseSQL(impPath) || slices.Contains([]string{"os/exec", "syscall", "unsafe", "reflect"}, impPath) {
			return fmt.Sprintf("core/ports/tck is forbidden from importing low-level or SQL stdlib %q", impPath), false
		}
		return "", true
	case vetutil.ClassCoreOSFS:
		return checkCoreOSFSStdlib(impPath)
	case vetutil.ClassCoreKernel, vetutil.ClassCoreEngine:
		return checkCoreRuntimeStdlib(src.Class, isTest, impPath)
	case vetutil.ClassCoreSim:
		return checkCoreSimStdlib(isTest, impPath)
	default:
		return fmt.Sprintf("unregistered core layer is forbidden from importing %q", impPath), false
	}
}

func checkCorePortsStdlib(isTest bool, impPath string) (string, bool) {
	if isDatabaseSQL(impPath) || slices.Contains([]string{"os/exec", "syscall", "unsafe", "reflect", "crypto/tls", "embed"}, impPath) {
		return fmt.Sprintf("core/ports is forbidden from importing low-level or SQL stdlib %q", impPath), false
	}
	if !isTest && (isOSFamily(impPath) || isHTTPFamily(impPath) || isRandFamily(impPath) || impPath == "path/filepath" || impPath == "testing" || strings.HasPrefix(impPath, "testing/")) {
		return fmt.Sprintf("core/ports production code is forbidden from importing %q", impPath), false
	}
	return "", true
}

func checkCoreOSFSStdlib(impPath string) (string, bool) {
	if isNetFamily(impPath) || impPath == "os/exec" || isDatabaseSQL(impPath) {
		return fmt.Sprintf("core/osfs is forbidden from importing network, exec, or SQL stdlib %q", impPath), false
	}
	if slices.Contains([]string{"crypto/tls", "reflect", "embed"}, impPath) {
		return fmt.Sprintf("core/osfs is forbidden from importing %q", impPath), false
	}
	return "", true
}

func checkCoreRuntimeStdlib(cls vetutil.PackageClass, isTest bool, impPath string) (string, bool) {
	if isDatabaseSQL(impPath) || slices.Contains([]string{"os/exec", "syscall", "unsafe", "reflect", "crypto/tls", "embed"}, impPath) {
		return fmt.Sprintf("%s is forbidden from importing low-level, exec, TLS, or SQL stdlib %q", cls, impPath), false
	}
	if !isTest && (isOSFamily(impPath) || isRandFamily(impPath) || impPath == "net" || isHTTPFamily(impPath) || impPath == "path/filepath") {
		return fmt.Sprintf("%s production code is forbidden from importing OS, randomness, or network stdlib %q", cls, impPath), false
	}
	return "", true
}

func checkCoreSimStdlib(isTest bool, impPath string) (string, bool) {
	if isDatabaseSQL(impPath) || slices.Contains([]string{"os/exec", "syscall", "unsafe", "reflect", "crypto/tls", "embed"}, impPath) {
		return fmt.Sprintf("core/internal/sim is forbidden from importing low-level, exec, TLS, or SQL stdlib %q", impPath), false
	}
	if !isTest && (isOSFamily(impPath) || impPath == "net" || isHTTPFamily(impPath) || impPath == "path/filepath") {
		return fmt.Sprintf("core/internal/sim production code is forbidden from importing real OS or HTTP stdlib %q", impPath), false
	}
	return "", true
}

func checkRootOrToolStdlibImport(src vetutil.PkgInfo, isTest bool, impPath string) (string, bool) {
	switch src.Class {
	case vetutil.ClassRootLeaf:
		if isRootLeafAllowedStdlib(impPath) {
			return "", true
		}
		return fmt.Sprintf("internal/leaf package %s is forbidden from importing non-allowlisted stdlib %q", src.Subpath, impPath), false
	case vetutil.ClassEntry:
		return checkEntryStdlibImport(src.Subpath, isTest, impPath)
	case vetutil.ClassHost:
		return checkHostStdlibImport(src.Subpath, isTest, impPath)
	case vetutil.ClassCmd:
		return checkCmdStdlibImport(isTest, impPath)
	case vetutil.ClassTest:
		if impPath == "unsafe" {
			return "test/conformance is forbidden from importing \"unsafe\"", false
		}
		return "", true
	case vetutil.ClassTool:
		if isNetFamily(impPath) || isDatabaseSQL(impPath) || slices.Contains([]string{"unsafe", "os/exec", "syscall", "crypto/tls"}, impPath) {
			return fmt.Sprintf("tools/kakeravet is forbidden from importing system, network, or SQL stdlib %q", impPath), false
		}
		return "", true
	case vetutil.ClassScript:
		if impPath == "unsafe" {
			return "scripts is forbidden from importing \"unsafe\"", false
		}
		return "", true
	default:
		return fmt.Sprintf("unregistered layer is forbidden from importing stdlib %q", impPath), false
	}
}

func checkEntryStdlibImport(subpath string, isTest bool, impPath string) (string, bool) {
	if subpath == "internal/termstyle" {
		if isTermStyleAllowedStdlib(impPath) {
			return "", true
		}
		return fmt.Sprintf("internal/termstyle is forbidden from importing non-allowlisted stdlib %q", impPath), false
	}
	if isDatabaseSQL(impPath) || slices.Contains([]string{"os/exec", "syscall", "unsafe", "reflect"}, impPath) {
		return fmt.Sprintf("internal/entry/* is forbidden from importing low-level or SQL stdlib %q", impPath), false
	}
	if impPath == "embed" && subpath != "internal/entry/webui" {
		return fmt.Sprintf("only internal/entry/webui may import \"embed\" (forbidden in %s)", subpath), false
	}
	if !isTest && impPath == "crypto/tls" && subpath != "internal/entry/httpserver" && subpath != "internal/entry/aria2rpc" && subpath != "internal/entry/api" {
		return fmt.Sprintf("crypto/tls is only allowed in httpserver/aria2rpc/api entry packages (forbidden in %s)", subpath), false
	}
	if !isTest && (isOSFamily(impPath) || impPath == "path/filepath") {
		return fmt.Sprintf("internal/entry/* production code is forbidden from importing OS filesystem stdlib %q", impPath), false
	}
	return "", true
}

func checkHostStdlibImport(subpath string, isTest bool, impPath string) (string, bool) {
	if slices.Contains([]string{"unsafe", "reflect"}, impPath) {
		return fmt.Sprintf("internal/host/* is forbidden from importing %q", impPath), false
	}
	if isDatabaseSQL(impPath) && subpath != "internal/host/storage/sqlite" {
		return fmt.Sprintf("database/sql is only allowed in internal/host/storage/sqlite (forbidden in %s)", subpath), false
	}
	if impPath == "embed" && subpath != "internal/host/storage/sqlite" {
		return fmt.Sprintf("embed in internal/host/* is only allowed in internal/host/storage/sqlite (forbidden in %s)", subpath), false
	}
	if !isTest && impPath == "os/exec" && subpath != "internal/host/hook" && subpath != "internal/host/sys" {
		return fmt.Sprintf("os/exec is only allowed in internal/host/hook and internal/host/sys (forbidden in %s)", subpath), false
	}
	if !isTest && impPath == "syscall" && subpath != "internal/host/sys" {
		return fmt.Sprintf("syscall in internal/host/* is only allowed in internal/host/sys (forbidden in %s)", subpath), false
	}
	return checkHostNetworkAndOSStdlib(subpath, isTest, impPath)
}

func checkHostNetworkAndOSStdlib(subpath string, isTest bool, impPath string) (string, bool) {
	if isTest {
		return "", true
	}
	if (impPath == "net" || isHTTPFamily(impPath) || impPath == "crypto/tls") && !isHostNetworkImportAllowed(subpath, impPath) {
		return fmt.Sprintf("host package %s is forbidden from importing network/TLS stdlib %q", subpath, impPath), false
	}
	if isOSFamily(impPath) && impPath != "os/exec" && subpath != "internal/host/sys" {
		return fmt.Sprintf("host package %s production code is forbidden from importing %q (use core/osfs or internal/host/sys)", subpath, impPath), false
	}
	if impPath == "path/filepath" && subpath != "internal/host/sys" {
		return fmt.Sprintf("host package %s production code is forbidden from importing \"path/filepath\" (use pathalg/core/osfs)", subpath), false
	}
	return "", true
}

func isHostNetworkImportAllowed(subpath, impPath string) bool {
	if isHostNetworkPackage(subpath) {
		return true
	}
	return subpath == "internal/host/automation" && impPath == "net/http"
}

func isHostNetworkPackage(subpath string) bool {
	return isHostEngineDriver(subpath) || subpath == "internal/host/hook" || subpath == "internal/host/sys"
}

func checkCmdStdlibImport(isTest bool, impPath string) (string, bool) {
	if isDatabaseSQL(impPath) || slices.Contains([]string{"unsafe", "reflect", "embed"}, impPath) {
		return fmt.Sprintf("cmd/kakera is forbidden from importing %q", impPath), false
	}
	if !isTest && (impPath == "os/exec" || impPath == "crypto/tls" || impPath == "net" || isHTTPFamily(impPath)) {
		return fmt.Sprintf("cmd/kakera production code is forbidden from importing exec, TLS, or network stdlib %q", impPath), false
	}
	return "", true
}

func isGlobalBannedStdlib(impPath string) bool {
	return matchPkgPrefix(impPath, "net/rpc") ||
		slices.Contains([]string{
			"plugin", "runtime/cgo", "io/ioutil", "log/syslog",
			"net/http/cgi", "net/http/fcgi",
		}, impPath)
}

func isOSFamily(impPath string) bool    { return matchPkgPrefix(impPath, "os") }
func isNetFamily(impPath string) bool   { return matchPkgPrefix(impPath, "net") }
func isHTTPFamily(impPath string) bool  { return matchPkgPrefix(impPath, "net/http") }
func isDatabaseSQL(impPath string) bool { return matchPkgPrefix(impPath, "database/sql") }
func isLogFamily(impPath string) bool   { return matchPkgPrefix(impPath, "log") }
func isRandFamily(impPath string) bool {
	return impPath == "crypto/rand" || matchPkgPrefix(impPath, "math/rand")
}

func isEventsBannedStdlib(impPath string) bool {
	return isOSFamily(impPath) || isNetFamily(impPath) || isDatabaseSQL(impPath) || isLogFamily(impPath) ||
		slices.Contains([]string{"crypto/tls", "syscall", "unsafe", "reflect", "embed", "path/filepath"}, impPath)
}

func isPureMemoryBannedStdlib(impPath string) bool {
	return isEventsBannedStdlib(impPath) || matchPkgPrefix(impPath, "math/rand") ||
		slices.Contains([]string{"crypto/rand", "flag", "mime"}, impPath)
}

func isPureMemoryLayerBannedStdlib(isTest bool, impPath string) bool {
	if isTest {
		return isEventsBannedStdlib(impPath)
	}
	return isPureMemoryBannedStdlib(impPath)
}

func isDomainTestAllowedStdlib(impPath string) bool {
	return slices.Contains([]string{
		"context",
		"crypto/rand",
		"math/rand",
		"math/rand/v2",
		"runtime",
	}, impPath)
}

func isDomainAllowedStdlib(impPath string) bool {
	return slices.Contains([]string{
		"bytes",
		"cmp",
		"crypto/md5",
		"crypto/sha1",
		"crypto/sha256",
		"crypto/sha512",
		"crypto/subtle",
		"encoding",
		"encoding/base32",
		"encoding/base64",
		"encoding/binary",
		"encoding/hex",
		"encoding/json",
		"encoding/json/jsontext",
		"encoding/json/v2",
		"encoding/xml",
		"errors",
		"fmt",
		"hash",
		"io",
		"iter",
		"maps",
		"math",
		"math/bits",
		"net/netip",
		"net/url",
		"path",
		"regexp",
		"slices",
		"sort",
		"strconv",
		"strings",
		"sync",
		"sync/atomic",
		"time",
		"unicode",
		"unicode/utf16",
		"unicode/utf8",
	}, impPath)
}

func isTermStyleAllowedStdlib(impPath string) bool {
	return slices.Contains([]string{
		"bytes", "errors", "fmt", "hash", "hash/fnv", "io",
		"slices", "strings", "unicode", "unicode/utf8",
	}, impPath)
}

func isRootLeafAllowedStdlib(impPath string) bool {
	return slices.Contains([]string{
		"errors", "fmt", "slices", "strings", "unicode/utf8",
	}, impPath)
}
