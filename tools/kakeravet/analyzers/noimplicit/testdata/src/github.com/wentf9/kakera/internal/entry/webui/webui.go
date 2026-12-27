package webui

import (
	"embed"
	"io/fs"
)

//go:embed index.html
var assetsFS embed.FS

//go:embed index.html
var badRawHTML []byte // want "禁止声明可变包级 var"

//go:embed index.html
var ExportedAssets embed.FS // want "禁止声明可变包级 var"

func Assets() fs.FS {
	_, _ = badRawHTML, ExportedAssets
	return assetsFS
}

func MutateAssets() {
	assetsFS = embed.FS{} // want "禁止在运行期修改只读嵌入文件系统变量 assetsFS"
	_ = &assetsFS         // want "禁止对只读嵌入文件系统变量 assetsFS 取地址"
}
