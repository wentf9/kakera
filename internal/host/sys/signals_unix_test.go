//go:build !windows

package sys_test

import (
	"os"
	"slices"
	"syscall"
	"testing"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/internal/host/sys"
)

func TestReloadSignalsUnix(t *testing.T) {
	defer goleak.VerifyNone(t)

	sigs := sys.ReloadSignals()
	want := []os.Signal{syscall.SIGHUP}
	if !slices.Equal(sigs, want) {
		t.Fatalf("ReloadSignals() = %v, want %v", sigs, want)
	}

	sigs[0] = nil
	if again := sys.ReloadSignals(); !slices.Equal(again, want) {
		t.Fatalf("ReloadSignals() after mutation = %v, want %v", again, want)
	}
}
