package leaseuse

import (
	"context"
	"iter"
	"slices"

	"example.com/leasedef"
)

var (
	leakedHandlePtr *leasedef.RootHandle
	leakedChanVal   leasedef.RootHandle
)

// 未标注 //kakera:syncclosure 的 With* 函数必须按非同步拦截。
func WithOnClose(fn func()) {
	fnStorage = append(fnStorage, fn)
}

func evilIter(n int) iter.Seq[int] {
	return func(yield func(int) bool) {
		for i := range n {
			if !yield(i) {
				return
			}
		}
	}
}

func copyOutBorrowed(dst, src []leasedef.RootHandle) {
	copy(dst, src) // want "禁止通过 copy 将 //kakera:borrowed 借用变量逃逸"
}

func badRegressions(
	ctx context.Context,
	fs leasedef.RootFS,
	//kakera:borrowed
	hs []leasedef.RootHandle,
	//kakera:borrowed
	ch chan leasedef.RootHandle,
) {
	leakedSlice = append(hs, nil) // want "禁止将 //kakera:borrowed 借用变量逃逸"
	if v, ok := <-ch; ok {
		leakedChanVal = v // want "禁止将 //kakera:borrowed 借用变量逃逸"
	}

	copyOutBorrowed(leakedSlice, hs)

	_ = fs.WithRoot(ctx, func(ctx context.Context, h leasedef.RootHandle) error {
		leakedHandlePtr = new(h) // want "禁止将 //kakera:borrowed 借用变量逃逸"

		WithOnClose(func() { // want "禁止在非同步子闭包"
			_ = h.Close()
		})

		leasedef.RunSync(func() {
			_ = h.Open(ctx, "sync-do-ok")
		})

		buf := make([]leasedef.RootHandle, 4)
		leakedSlice = buf // want "禁止将 //kakera:borrowed 借用变量逃逸"
		sub := buf[1:]
		sub[0] = h

		for s := range slices.Values(hs) {
			_ = s.Open(ctx, "iter-ok")
		}
		for range evilIter(1) { // want "禁止在非标准库自定义迭代器中捕获"
			_ = h.Close()
		}
		return nil
	})
}
