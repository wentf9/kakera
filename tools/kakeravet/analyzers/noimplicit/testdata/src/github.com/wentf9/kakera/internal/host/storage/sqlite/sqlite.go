package sqlite

import (
	"embed"
	"io/fs"
)

//go:embed 001_init.sql
var migrationsFS embed.FS

var (
	//go:embed 001_init.sql
	blockMigrationsFS embed.FS
	badNoDirectiveFS  embed.FS // want "禁止声明可变包级 var"
)

//go:embed 001_init.sql
var (
	badGroupA embed.FS // want "禁止声明可变包级 var"
	badGroupB embed.FS // want "禁止声明可变包级 var"
)

//go:embed 001_init.sql
var ExportedMigrationsFS embed.FS // want "禁止声明可变包级 var"

//go:embed 001_init.sql
var rawSQLString string // want "禁止声明可变包级 var"

//go:embed 001_init.sql
var rawSQLBytes []byte // want "禁止声明可变包级 var"

type aliasFS = embed.FS

//go:embed 001_init.sql
var aliasedEmbedFS aliasFS // want "禁止声明可变包级 var"

func ReadMigration() ([]byte, error) {
	_, _ = fs.ReadFile(blockMigrationsFS, "001_init.sql")
	return migrationsFS.ReadFile("001_init.sql")
}

func MutateEmbedFS() {
	migrationsFS = embed.FS{} // want "禁止在运行期修改只读嵌入文件系统变量 migrationsFS"
	p := &blockMigrationsFS   // want "禁止对只读嵌入文件系统变量 blockMigrationsFS 取地址"
	_ = p
	for _, migrationsFS = range []embed.FS{{}} { // want "禁止在运行期修改只读嵌入文件系统变量 migrationsFS"
	}
	_, _, _, _ = badNoDirectiveFS, ExportedMigrationsFS, rawSQLString, rawSQLBytes
	_, _, _ = badGroupA, badGroupB, aliasedEmbedFS
}
