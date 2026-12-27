//go:build windows

package sys_test

import (
	"testing"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/internal/host/sys"
)

func TestReloadSignalsWindows(t *testing.T) {
	defer goleak.VerifyNone(t)

	if sigs := sys.ReloadSignals(); sigs != nil {
		t.Fatalf("ReloadSignals() = %v, want nil", sigs)
	}
}
