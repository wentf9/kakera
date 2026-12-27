package conc

import (
	"sync"
	"testing"
)

func TestConcInternalBareGoAllowed(t *testing.T) {
	done := make(chan struct{})
	go func() {
		close(done)
	}()
	<-done

	var wg sync.WaitGroup
	wg.Go(func() {})
	wg.Wait()
}
