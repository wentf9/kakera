package subpkg

import "embed"

//go:embed index.html
var disallowedSubpkgAssets embed.FS // want "禁止声明可变包级 var"

func Use() embed.FS { return disallowedSubpkgAssets }
