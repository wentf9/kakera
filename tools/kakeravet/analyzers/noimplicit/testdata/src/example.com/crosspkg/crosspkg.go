package crosspkg

import (
	"embed"
	"io"

	"example.com/sentinelpkg"
)

// 合法：跨包只读哨兵重导出（Err* / io.EOF）。
var ErrReexport = sentinelpkg.ErrShared
var ErrEOF = io.EOF

// 非法：非哨兵名跨包重导出、同包复制与 //go:embed。
var ErrBadReexport = sentinelpkg.SharedFailure // want "禁止声明可变包级 var"
var ErrSamePkgCopy = ErrReexport               // want "禁止声明可变包级 var"

//go:embed assets.txt
var wrongPkgEmbed embed.FS // want "禁止声明可变包级 var"

func mutateCrossPkgSentinel() {
	sentinelpkg.ErrShared = nil // want "禁止在运行期修改哨兵错误 ErrShared"
	p := &sentinelpkg.ErrShared // want "禁止对哨兵错误 ErrShared 取地址"
	_ = p

	ErrReexport = nil // want "禁止在运行期修改哨兵错误 ErrReexport"
	q := &ErrReexport // want "禁止对哨兵错误 ErrReexport 取地址"
	_ = q
	_ = wrongPkgEmbed

	for _, sentinelpkg.ErrShared = range []error{nil} { // want "禁止在运行期修改哨兵错误 ErrShared"
	}

	var h sentinelpkg.FieldHolder
	h.ErrField = nil
	_ = &h.ErrField
}

func callIndirectContextValue() any {
	c := sentinelpkg.NewOverriding()
	return c.Value("k") // want "禁止调用 ctx.Value"
}
