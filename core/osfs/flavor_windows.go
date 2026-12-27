//go:build windows

package osfs

import "github.com/wentf9/kakera/core/domain/pathalg"

func HostLocalPathFlavor() pathalg.LocalPathFlavor {
	return pathalg.LocalPathFlavorWindows
}
