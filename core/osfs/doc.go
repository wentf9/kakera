package osfs

import "io/fs"

const (
	defaultFilePerm fs.FileMode = 0o600
	defaultDirPerm  fs.FileMode = 0o700
)
