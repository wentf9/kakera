package leaseuse

import (
	"context"
	"slices"

	"example.com/leasedef"
)

var g0r2Escaped leasedef.RootHandle

// badG0R2SyncClosureEscape 验证同步闭包/IIFE 回写外层变量逃逸必须拦截。
func badG0R2SyncClosureEscape(fs leasedef.RootFS) {
	_ = fs.WithRoot(context.Background(), func(ctx context.Context, h leasedef.RootHandle) error {
		leasedef.RunSync(func() {
			g0r2Escaped = h // want "禁止将 //kakera:borrowed 借用变量逃逸"
		})
		func() {
			g0r2Escaped = h // want "禁止将 //kakera:borrowed 借用变量逃逸"
		}()
		return nil
	})
}

// badG0R2NamedReturnDeferEscape 验证 defer 闭包向祖先具名返回值逃逸必须拦截。
func badG0R2NamedReturnDeferEscape(fs leasedef.RootFS) (out leasedef.RootHandle) {
	_ = fs.WithRoot(context.Background(), func(ctx context.Context, h leasedef.RootHandle) error {
		defer func() {
			out = h // want "禁止将 //kakera:borrowed 借用变量逃逸"
		}()
		return nil
	})
	return out
}

// badG0R2PanicAndGoRecv 验证 panic(h) 与 go h.Close() 必须拦截。
func badG0R2PanicAndGoRecv(fs leasedef.RootFS) {
	_ = fs.WithRoot(context.Background(), func(ctx context.Context, h leasedef.RootHandle) error {
		go h.Close() // want "白名单包 core/conc 之外禁止使用裸 go 语句" "禁止在 go 语句中调用捕获了 //kakera:borrowed 变量的闭包"
		panic(h)     // want "禁止将 //kakera:borrowed 借用变量传入 panic"
	})
}

// badG0R2DirectIterSeqAndPhiClosure 验证直接调用 slices.Values 与分支 Phi 闭包逃逸。
func badG0R2DirectIterSeqAndPhiClosure(fs leasedef.RootFS, cond bool) {
	_ = fs.WithHandles(context.Background(), func(ctx context.Context, hs []leasedef.RootHandle) error {
		slices.Values(hs)(func(s leasedef.RootHandle) bool {
			g0r2Escaped = s // want "禁止将 //kakera:borrowed 借用变量逃逸"
			return false
		})
		var fn func()
		if cond {
			fn = func() {
				g0r2Escaped = hs[0] // want "禁止将 //kakera:borrowed 借用变量逃逸"
			}
		} else {
			fn = func() {}
		}
		leasedef.RunSync(fn)
		return nil
	})
}

// badG0R2UnknownCallback 验证向 //kakera:borrowed 传入未知外部回调变量必须 fail-closed 拦截。
func badG0R2UnknownCallback(fs leasedef.RootFS, cb func(context.Context, leasedef.RootHandle) error) error {
	return fs.WithRoot(context.Background(), cb) // want "禁止将无法静态验证的未知函数或回调传入 //kakera:borrowed 高阶函数"
}
