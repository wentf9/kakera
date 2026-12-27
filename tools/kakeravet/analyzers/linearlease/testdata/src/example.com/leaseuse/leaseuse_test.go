package leaseuse

import (
	"sync"
	"testing"
)

func TestLeaseUseBareGoInTest(t *testing.T) {
	go func() {}() // want "禁止使用裸 go 语句"
	var wg sync.WaitGroup
	wg.Go(func() {}) // want "禁止使用 sync.WaitGroup.Go"
	wg.Wait()
}
