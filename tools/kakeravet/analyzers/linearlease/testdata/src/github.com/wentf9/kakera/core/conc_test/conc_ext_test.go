package conc_test

import (
	"sync"
	"testing"
)

func TestExternalTestBareGoDenied(t *testing.T) {
	go func() {}() // want "core/conc 之外禁止使用裸 go 语句，请使用 core/conc.Nursery"
	var wg sync.WaitGroup
	wg.Go(func() {}) // want "core/conc 之外禁止使用 sync.WaitGroup.Go，请使用 core/conc.Nursery"
	wg.Wait()
}
