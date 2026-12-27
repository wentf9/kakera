package sqlite

import (
	"embed"
	"testing"
)

//go:embed 001_init.sql
var testDeclaredEmbedFS embed.FS // want "禁止声明可变包级 var"

func TestCannotMutateEmbedFS(t *testing.T) {
	migrationsFS = embed.FS{} // want "禁止在运行期修改只读嵌入文件系统变量 migrationsFS"
	_ = &migrationsFS         // want "禁止对只读嵌入文件系统变量 migrationsFS 取地址"
	_ = testDeclaredEmbedFS
}
