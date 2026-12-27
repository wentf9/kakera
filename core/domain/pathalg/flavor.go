package pathalg

//kakera:failclosed
type LocalPathFlavor uint8

const (
	LocalPathFlavorInvalid LocalPathFlavor = iota
	LocalPathFlavorPOSIX
	LocalPathFlavorWindows
)

func (f LocalPathFlavor) IsValid() bool {
	switch f {
	case LocalPathFlavorPOSIX, LocalPathFlavorWindows:
		return true
	default:
		return false
	}
}

func (f LocalPathFlavor) String() string {
	switch f {
	case LocalPathFlavorPOSIX:
		return "posix"
	case LocalPathFlavorWindows:
		return "windows"
	default:
		return "invalid"
	}
}
