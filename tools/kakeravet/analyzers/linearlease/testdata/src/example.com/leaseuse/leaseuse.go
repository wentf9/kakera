package leaseuse

import (
	"context"
	"sync"
	"time"

	"example.com/leasedef"
	"github.com/wentf9/kakera/core/domain/secret"
)

type ReadOnlyTag struct{}

type Nursery interface {
	Go(fn func())
	GoErr(fn func() error)
}

type Closer interface {
	Close() error
}

type Holder struct {
	H leasedef.RootHandle
}

type myFunc func()

type myHandles []leasedef.RootHandle

func getOuterSlice() []leasedef.RootHandle {
	return leakedSlice
}

var (
	leakedHandle leasedef.RootHandle
	leakedCloser Closer
	leakedBox    *leasedef.SecretBox
	leakedPlain  []byte
	leakedReader leasedef.Reader
	leakedFn     func() error
	leakedFnZero func()
	leakedAny    any
	leakedSlice  []leasedef.RootHandle
	handleChan   chan leasedef.RootHandle
	fnStorage    []func()
)

func registerAsync(fn func()) {
	fnStorage = append(fnStorage, fn)
}

func helperSync(ctx context.Context, h leasedef.RootHandle) error {
	return h.Open(ctx, "ok")
}

func okNestedBracketAndShadowing(ctx context.Context, fs leasedef.RootFS, store leasedef.SecretStore, pool leasedef.BufferPool) error {
	var totalSize int64
	if err := pool.WithBuffer(ctx, "/tmp/a", func(r leasedef.Reader, size int64) error {
		totalSize = size
		buf := make([]byte, 4)
		_, err := r.Read(buf)
		return err
	}); err != nil {
		return err
	}
	_ = totalSize

	return leasedef.WithScoped[ReadOnlyTag](ctx, func(lease leasedef.ScopedLease[ReadOnlyTag]) error {
		_ = lease
		return fs.WithRoot(ctx, func(ctx context.Context, h leasedef.RootHandle) error {
			defer h.Close()
			defer func() {
				_ = h.Open(ctx, "defer")
			}()
			if err := func() error {
				return helperSync(ctx, h)
			}(); err != nil {
				return err
			}
			localFn := func() error {
				return h.Open(ctx, "localfn")
			}
			if err := localFn(); err != nil {
				return err
			}
			defer localFn()
			fnOkOrig := func() error {
				return h.Open(ctx, "ok-alias")
			}
			fnOkAlias := fnOkOrig
			leasedef.RunSync(func() {
				_ = fnOkAlias()
			})
			func(x leasedef.RootHandle) {
				_ = x.Open(ctx, "iife-clean")
			}(h)

			return store.WithSecret(ctx, "k", func(box *leasedef.SecretBox) error {
				// 参数同名遮蔽不应引起误报
				shadow := func(h *leasedef.SecretBox) { _ = h }
				shadow(box)
				return box.Use(func(plain []byte) error {
					var sum byte
					for _, b := range plain {
						sum += b
					}
					var err error
					leasedef.RunSync(func() {
						err = h.Open(ctx, sum)
					})
					return err
				})
			})
		})
	})
}

func badSecretBoxPlainEscape(raw []byte) error {
	return secret.WithBytes(raw, func(box *secret.SecretBox) error {
		return box.Use(func(plain []byte) error {
			leakedPlain = plain // want "禁止将 //kakera:borrowed 借用变量逃逸"
			return nil
		})
	})
}

func okInlineBorrowedSliceRange( // want okInlineBorrowedSliceRange:"syncclosure,borrowed"
	fn func(
		//kakera:borrowed
		plain []byte,
	),
) {
	_ = fn
}

func okNamedCallback(cb leasedef.BorrowedCallback) {
	leasedef.RunWithNamed(cb)
}

func badBareGo() {
	go func() {}() // want "禁止使用裸 go 语句"
}

type embeddedWG struct {
	sync.WaitGroup
}

type wgAlias = sync.WaitGroup

type wgSpawner interface {
	Go(func())
}

type wgWaiter interface {
	Wait()
}

func spawnGeneric[T wgSpawner](s T, fn func()) {
	s.Go(fn)
}

func waitGeneric[T wgWaiter](w T) {
	w.Wait()
}

func consumeSpawner(sp wgSpawner) {
	sp.Go(func() {})
}

func badWaitGroupGo(n Nursery) {
	var wg sync.WaitGroup
	wg.Add(1)
	wg.Done()
	wg.Wait()
	n.Go(func() {})

	wg.Go(func() {}) // want "禁止使用 sync.WaitGroup.Go"

	var eg embeddedWG
	eg.Go(func() {}) // want "禁止使用 sync.WaitGroup.Go"

	spawn := wg.Go // want "禁止使用 sync.WaitGroup.Go"
	spawn(func() {})

	(*sync.WaitGroup).Go(&wg, func() {}) // want "禁止使用 sync.WaitGroup.Go"

	var ag wgAlias
	(*wgAlias).Go(&ag, func() {}) // want "禁止使用 sync.WaitGroup.Go"

	consumeSpawner(&wg) // want "禁止将 sync.WaitGroup 擦除为含 Go 方法的接口"
	consumeSpawner(&eg) // want "禁止将 sync.WaitGroup 擦除为含 Go 方法的接口"

	var sp wgSpawner = &wg
	sp.Go(func() {}) // want "禁止将 sync.WaitGroup 擦除为含 Go 方法的接口"

	spawnGeneric(&wg, func() {}) // want "禁止以 sync.WaitGroup 实例化含 Go 方法约束的泛型"

	// 不暴露 Go 方法的接口、泛型或 any 合法放行。
	var w wgWaiter = &wg
	w.Wait()
	waitGeneric(&wg)
	var _ any = &wg
}

func badEscapes(ctx context.Context, fs leasedef.RootFS, store leasedef.SecretStore, n Nursery, pool leasedef.BufferPool) {
	_ = fs.WithRoot(ctx, func(ctx context.Context, h leasedef.RootHandle) error {
		leakedHandle = h // want "禁止将 //kakera:borrowed 借用变量逃逸"

		var localAlias leasedef.RootHandle
		localAlias = h
		leakedHandle = localAlias // want "禁止将 //kakera:borrowed 借用变量逃逸"

		var holder Holder
		holder.H = h // want "禁止将 //kakera:borrowed 借用变量写入结构体字段"

		_ = Holder{H: h}                           // want "禁止将 //kakera:borrowed 借用变量存入复合字面量"
		_ = []leasedef.RootHandle{h}               // want "禁止将 //kakera:borrowed 借用变量存入复合字面量"
		_ = map[string]leasedef.RootHandle{"k": h} // want "禁止将 //kakera:borrowed 借用变量存入复合字面量"
		leakedSlice = append(leakedSlice, h)       // want "禁止通过 append 将 //kakera:borrowed 借用变量存入切片"

		handleChan <- h // want "禁止将 //kakera:borrowed 借用变量发送至 channel"

		if c, ok := any(h).(Closer); ok {
			leakedCloser = c // want "禁止将 //kakera:borrowed 借用变量逃逸"
		}
		switch tv := any(h).(type) {
		case Closer:
			leakedCloser = tv // want "禁止将 //kakera:borrowed 借用变量逃逸"
		}

		n.Go(func() { // want "禁止在非同步子闭包"
			_ = h.Close()
		})
		n.GoErr(h.Close)   // want "禁止将 //kakera:borrowed 接收者的未调用方法值转存或逃逸"
		leakedAny = h.Open // want "禁止将 //kakera:borrowed 接收者的未调用方法值转存或逃逸"

		badClosure := func() error {
			return h.Open(ctx, "x")
		}
		n.Go(func() { // want "禁止在非同步子闭包"
			_ = badClosure()
		})
		leakedFn = badClosure  // want "禁止将 //kakera:borrowed 借用变量逃逸"
		registerAsync(func() { // want "禁止在非同步子闭包"
			_ = h
		})

		_ = store.WithSecret(ctx, "k", func(box *leasedef.SecretBox) error {
			leakedBox = box // want "禁止将 //kakera:borrowed 借用变量逃逸"
			return nil
		})
		return nil
	})

	_ = pool.WithBuffer(ctx, "/tmp/b", func(r leasedef.Reader, size int64) error {
		leakedReader = r // want "禁止将 //kakera:borrowed 借用变量逃逸"
		return nil
	})
}

func badOuterAliasInsideInner(ctx context.Context, fs leasedef.RootFS, store leasedef.SecretStore) error {
	return fs.WithRoot(ctx, func(ctx context.Context, h leasedef.RootHandle) error {
		var outerAlias leasedef.RootHandle
		var outerBox *leasedef.SecretBox
		_ = store.WithSecret(ctx, "k", func(box *leasedef.SecretBox) error {
			outerAlias = h
			outerBox = box // want "禁止将 //kakera:borrowed 借用变量逃逸"
			return nil
		})
		leakedHandle = outerAlias // want "禁止将 //kakera:borrowed 借用变量逃逸"
		_ = outerBox
		return nil
	})
}

func badReturnAndNamedResult(ctx context.Context, fs leasedef.RootFS) {
	_ = func() leasedef.RootHandle {
		var out leasedef.RootHandle
		_ = fs.WithRoot(ctx, func(ctx context.Context, h leasedef.RootHandle) error {
			out = h // want "禁止将 //kakera:borrowed 借用变量逃逸"
			return nil
		})
		return out
	}()

	_ = fs.WithRoot(ctx, func(ctx context.Context, h leasedef.RootHandle) error {
		f := func() (out leasedef.RootHandle) {
			out = h
			return // want "禁止通过 return 返回 //kakera:borrowed 借用变量"
		}
		_ = f()
		_ = func() any {
			return any(h) // want "禁止通过 return 返回 //kakera:borrowed 借用变量"
		}()
		return nil
	})
}

func badStandaloneNestedAndRange(ctx context.Context, fs leasedef.RootFS, n Nursery) {
	n.Go(func() {
		_ = fs.WithRoot(ctx, func(ctx context.Context, h leasedef.RootHandle) error {
			leakedHandle = h // want "禁止将 //kakera:borrowed 借用变量逃逸"
			return nil
		})
	})

	fn := func(
		//kakera:borrowed
		hs []leasedef.RootHandle,
	) {
		for _, h := range hs {
			leakedHandle = h // want "禁止将 //kakera:borrowed 借用变量逃逸"
		}
	}
	_ = fn
}

func badNamedCallbackBody(ctx context.Context) {
	leasedef.RunWithNamed(func(ctx context.Context, h leasedef.RootHandle) error {
		leakedHandle = h // want "禁止将 //kakera:borrowed 借用变量逃逸"
		return nil
	})
}

func badBypassTypeAssertAndWrap(ctx context.Context, fs leasedef.RootFS, n Nursery) {
	_ = fs.WithRoot(ctx, func(ctx context.Context, h leasedef.RootHandle) error {
		var fAny any = func() {
			_ = h.Open(ctx, "any")
		}
		n.Go(fAny.(func()))          // want "禁止将捕获了 //kakera:borrowed 变量的闭包传入非同步调用"
		leakedFnZero = fAny.(func()) // want "禁止将 //kakera:borrowed 借用变量逃逸"
		n.Go(myFunc(func() {         // want "禁止将捕获了 //kakera:borrowed 变量的闭包传入非同步调用"
			_ = h.Close()
		}))
		n.Go(any(h.Close).(func())) // want "禁止将 //kakera:borrowed 接收者的未调用方法值转存或逃逸"
		_ = func() func() {
			return fAny.(func()) // want "禁止通过 return 返回 //kakera:borrowed 借用变量"
		}()
		return nil
	})
}

func badBypassClosureAliasChain(ctx context.Context, fs leasedef.RootFS) {
	_ = fs.WithRoot(ctx, func(ctx context.Context, h leasedef.RootHandle) error {
		fnOrig := func() {
			leakedHandle = h // want "禁止将 //kakera:borrowed 借用变量逃逸"
		}
		fnAlias := fnOrig
		leasedef.RunSync(fnAlias)

		// 6 跳逆序局部闭包别名链测试（循环确保 SSA 真实可达）
		var a1, a2, a3, a4, a5, a6 func()
		for range 6 {
			a6 = a5
			a5 = a4
			a4 = a3
			a3 = a2
			a2 = a1
			a1 = func() {
				leakedHandle = h // want "禁止将 //kakera:borrowed 借用变量逃逸"
			}
		}
		fnConv := myFunc(a6)
		leasedef.RunSync(fnConv)
		return nil
	})
}

func badBypassIIFE(ctx context.Context, fs leasedef.RootFS) {
	_ = fs.WithRoot(ctx, func(ctx context.Context, h leasedef.RootHandle) error {
		inlineBorrowed := func(
			//kakera:borrowed
			s leasedef.RootHandle,
		) {
			leakedHandle = s // want "禁止将 //kakera:borrowed 借用变量逃逸"
		}
		inlineBorrowed(h)

		func(
			//kakera:borrowed
			s leasedef.RootHandle,
		) {
			leakedHandle = s // want "禁止将 //kakera:borrowed 借用变量逃逸"
		}(h)

		func(x leasedef.RootHandle) {
			leakedHandle = x // want "禁止将 //kakera:borrowed 借用变量逃逸"
		}(h)
		return nil
	})
}

func badBypassSliceRange(ctx context.Context, fs leasedef.RootFS) {
	_ = fs.WithHandles(ctx, func(ctx context.Context, hs []leasedef.RootHandle) error {
		for _, h := range hs {
			_ = h
		}
		for _, leakedHandle = range hs { // want "禁止将 //kakera:borrowed 借用变量逃逸"
		}
		return nil
	})
}

func badBypassCopy(
	//kakera:borrowed
	src []leasedef.RootHandle,
) {
	copy(leakedSlice, src) // want "禁止通过 copy 将 //kakera:borrowed 借用变量逃逸"
	localBuf := make([]leasedef.RootHandle, len(src))
	copy(localBuf[0:], src)
	localEscape := make([]leasedef.RootHandle, len(src))
	copy(localEscape, src)
	leakedSlice = localEscape // want "禁止将 //kakera:borrowed 借用变量逃逸"
}

func badVariadicCallbacks() {
	leasedef.WithVariadic(
		func(h leasedef.RootHandle) { _ = h.Close() },
		func(h leasedef.RootHandle) { leakedHandle = h }, // want "禁止将 //kakera:borrowed 借用变量逃逸"
	)
}

func badBypassIIFECallbacks(ctx context.Context, fs leasedef.RootFS, n Nursery) {
	_ = fs.WithRoot(ctx, func(ctx context.Context, h leasedef.RootHandle) error {
		func(cb func()) {
			cb()
		}(func() {
			leakedHandle = h // want "禁止将 //kakera:borrowed 借用变量逃逸"
		})

		func(cb func()) {
			n.Go(cb) // want "禁止将捕获了 //kakera:borrowed 变量的闭包传入非同步调用"
		}(func() {
			_ = h.Open(ctx, "bypass-iife-ngo")
		})

		func(cb func()) {
			leakedFnZero = cb // want "禁止将 //kakera:borrowed 借用变量逃逸"
		}(func() {
			_ = h.Open(ctx, "bypass-iife-leakfn")
		})

		runCB := func(cb func()) { cb() }
		runCB(func() {
			leakedHandle = h // want "禁止将 //kakera:borrowed 借用变量逃逸"
		})

		spawnCB := func(cb func()) {
			n.Go(cb) // want "禁止将捕获了 //kakera:borrowed 变量的闭包传入非同步调用"
		}
		spawnCB(func() {
			_ = h.Open(ctx, "bypass-localcb-ngo")
		})

		func(cb func()) {
			cb()
		}(func() {
			_ = h.Open(ctx, "clean-iife-cb")
		})
		return nil
	})
}

func badBypassVariadicClosures(ctx context.Context, fs leasedef.RootFS, n Nursery) {
	_ = fs.WithRoot(ctx, func(ctx context.Context, h leasedef.RootHandle) error {
		func(cbs ...func()) {
			n.Go(cbs[0]) // want "禁止将捕获了 //kakera:borrowed 变量的闭包传入非同步调用"
		}(func() {
			_ = h.Open(ctx, "nb-index")
		})

		func(cbs ...func()) {
			for _, c := range cbs {
				n.Go(c) // want "禁止将捕获了 //kakera:borrowed 变量的闭包传入非同步调用"
			}
		}(func() {
			_ = h.Open(ctx, "nb-range")
		})

		func(cbs ...func()) {
			for _, leakedFnZero = range cbs { // want "禁止将 //kakera:borrowed 借用变量逃逸至外层变量或具名返回值"
			}
		}(func() {
			_ = h.Open(ctx, "nb-range-outer")
		})

		func(cbs ...func()) {
			cbs[0]()
		}(func() {
			leakedHandle = h // want "禁止将 //kakera:borrowed 借用变量逃逸至外层变量或具名返回值"
		})

		func(cbs ...func()) {
			for _, c := range cbs {
				c()
			}
		}(func() {
			leakedHandle = h // want "禁止将 //kakera:borrowed 借用变量逃逸至外层变量或具名返回值"
		})

		func(cbs ...func()) {
			cbs[0]()
		}(func() {
			_ = h.Open(ctx, "nb-clean-index")
		})

		func(cbs ...func()) {
			for _, c := range cbs {
				c()
			}
		}(func() {
			_ = h.Open(ctx, "nb-clean-range")
		})
		return nil
	})
}

func badDeferAsyncAndCopyCallTargets(
	ctx context.Context,
	fs leasedef.RootFS,
	n Nursery,
	//kakera:borrowed
	src []leasedef.RootHandle,
	//kakera:borrowed
	plain []byte,
) {
	_ = fs.WithRoot(ctx, func(ctx context.Context, h leasedef.RootHandle) error {
		defer n.Go(func() { // want "禁止在非同步子闭包"
			_ = h.Close()
		})
		defer time.AfterFunc(time.Second, func() { // want "禁止在非同步子闭包"
			_ = h.Close()
		})
		defer registerAsync(func() { // want "禁止在非同步子闭包"
			_ = h
		})
		defer func() {
			_ = h.Open(ctx, "ok-defer-iife")
		}()
		defer h.Close()
		return nil
	})

	copy(getOuterSlice(), src)        // want "禁止通过 copy 将 //kakera:borrowed 借用变量写入非新建局部切片目标"
	copy(myHandles(leakedSlice), src) // want "禁止通过 copy 将 //kakera:borrowed 借用变量写入非新建局部切片目标"
	copy(make([]leasedef.RootHandle, 1), src)
	copy([]byte("xxxx"), plain)
	copy([]byte(nil), plain)
}
