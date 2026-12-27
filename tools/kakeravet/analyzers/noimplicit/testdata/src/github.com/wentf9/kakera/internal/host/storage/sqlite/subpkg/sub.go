package subpkg

import "embed"

//go:embed 001.sql
var disallowedSubpkgFS embed.FS // want "禁止声明可变包级 var"

func Use() embed.FS { return disallowedSubpkgFS }
