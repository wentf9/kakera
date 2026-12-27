package archbound

import (
	"fmt"
	"strings"

	"github.com/wentf9/kakera/tools/kakeravet/internal/vetutil"
)

func checkExternalImport(src vetutil.PkgInfo, _ bool, impPath string) (string, bool) {
	if isAllowedCoreExternalImport(src, impPath) || isAllowedRootOrToolExternalImport(src, impPath) {
		return "", true
	}
	return fmt.Sprintf("package %q (%s) is forbidden from importing external dependency %q", src.Subpath, src.Class, impPath), false
}

func isAllowedCoreExternalImport(src vetutil.PkgInfo, impPath string) bool {
	switch src.Class {
	case vetutil.ClassCoreTCK, vetutil.ClassCoreSim:
		return impPath == "go.uber.org/goleak"
	case vetutil.ClassCoreOSFS:
		return impPath == "golang.org/x/sys/unix" || impPath == "golang.org/x/sys/windows"
	default:
		return false
	}
}

func isAllowedRootOrToolExternalImport(src vetutil.PkgInfo, impPath string) bool {
	switch src.Class {
	case vetutil.ClassHost:
		return isAllowedHostExternalImport(src.Subpath, impPath)
	case vetutil.ClassEntry:
		return isAllowedEntryExternalImport(src.Subpath, impPath)
	case vetutil.ClassTest:
		return impPath == "go.uber.org/goleak" ||
			matchPkgPrefix(impPath, "github.com/coder/websocket") ||
			matchPkgPrefix(impPath, "golang.org/x/crypto/ssh")
	case vetutil.ClassTool:
		return strings.HasPrefix(impPath, "golang.org/x/tools/")
	default:
		return false
	}
}

func isAllowedHostExternalImport(subpath, impPath string) bool {
	switch subpath {
	case "internal/host/storage/sqlite":
		return matchPkgPrefix(impPath, "modernc.org/sqlite")
	case "internal/host/config":
		return impPath == "go.yaml.in/yaml/v3"
	case "internal/host/engine/bt":
		return matchPkgPrefix(impPath, "github.com/anacrolix/torrent") || impPath == "golang.org/x/time/rate"
	case "internal/host/engine/http":
		return matchPkgPrefix(impPath, "github.com/quic-go/quic-go")
	case "internal/host/engine/extproto":
		return matchPkgPrefix(impPath, "golang.org/x/crypto/ssh")
	default:
		return false
	}
}

func isAllowedEntryExternalImport(subpath, impPath string) bool {
	switch subpath {
	case "internal/entry/aria2rpc":
		return matchPkgPrefix(impPath, "github.com/coder/websocket")
	case "internal/entry/tui":
		return matchPkgPrefix(impPath, "charm.land/bubbletea/v2") || matchPkgPrefix(impPath, "charm.land/lipgloss/v2")
	default:
		return false
	}
}
