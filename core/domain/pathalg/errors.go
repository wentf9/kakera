package pathalg

import "errors"

const (
	// MaxComponentBytes caps components at 255 UTF-8 bytes, which also satisfies NTFS's 255 UTF-16 code-unit limit because UTF-16 code units never exceed UTF-8 bytes.
	MaxComponentBytes = 255

	// MinPartSuffixHeadroom reserves at least 16 UTF-8 bytes for base filenames and multi-digit conflict tags (" (100000)").
	MinPartSuffixHeadroom = 16

	DefaultSanitizedFileName = "download"
)

var (
	ErrInvalidFlavor = errors.New("pathalg: invalid local path flavor")

	ErrEmptyPath = errors.New("pathalg: empty path")

	ErrInvalidUTF8 = errors.New("pathalg: invalid UTF-8")

	ErrContainsNUL = errors.New("pathalg: path contains NUL byte")

	ErrNotAbsolute = errors.New("pathalg: directory path is not absolute")

	ErrInvalidDir = errors.New("pathalg: invalid local directory")

	ErrPathTraversal = errors.New("pathalg: path traversal or malformed separator")

	ErrInvalidComponent = errors.New("pathalg: invalid path component")

	ErrReservedName = errors.New("pathalg: reserved Windows device name")

	ErrComponentTooLong = errors.New("pathalg: path component exceeds maximum byte length")

	ErrInvalidConflictAttempt = errors.New("pathalg: conflict resolution attempt must be >= 1")

	ErrInvalidSuffix = errors.New("pathalg: invalid component suffix")
)
