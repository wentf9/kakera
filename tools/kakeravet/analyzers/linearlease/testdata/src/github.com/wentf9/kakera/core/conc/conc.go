package conc

import "sync"

type Handle struct{ id int }

func Spawn(fn func()) {
	go fn()
	var wg sync.WaitGroup
	wg.Go(fn)
	wg.Wait()
}

//kakera:borrowed
func WithHandle(fn func(h *Handle)) { // want WithHandle:"syncclosure,borrowed"
	h := &Handle{id: 1}
	fn(h)
}

var leaked *Handle

func badGoCapture() {
	var wg sync.WaitGroup
	WithHandle(func(h *Handle) {
		go func() { // want "禁止在 go 语句中调用捕获了 //kakera:borrowed 变量的闭包"
			_ = h.id
		}()
		wg.Go(func() { // want "禁止在非同步子闭包中捕获 //kakera:borrowed 借用变量"
			_ = h.id
		})
	})
	wg.Wait()
}

func badDirectEscape(
	//kakera:borrowed
	h *Handle,
) {
	leaked = h // want "禁止将 //kakera:borrowed 借用变量逃逸"
}
