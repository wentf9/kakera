package disk_test

import (
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports/tck"
	"github.com/wentf9/kakera/internal/host/disk"
)

func defaultDiskSinkTCKFixture() tck.DiskSinkFactoryFixture {
	return tck.DiskSinkFactoryFixture{
		NewCase: func(t *testing.T) tck.DiskSinkCase {
			t.Helper()
			sfs := osfs.NewScopedFS()
			dir := mustTempLocalDir(t)
			factory, err := disk.NewSinkFactory(disk.FactoryConfig{
				FS: sfs,
			})
			if err != nil {
				t.Fatalf("NewSinkFactory(default): %v", err)
			}
			t.Cleanup(func() {
				if got := factory.Budget().InFlight(); got != 0 {
					t.Errorf("Budget.InFlight() after TCK case = %d, want 0", got)
				}
				if got := factory.ActiveSinkCount(); got != 0 {
					t.Errorf("ActiveSinkCount() after TCK case = %d, want 0", got)
				}
			})
			return tck.DiskSinkCase{
				Factory: factory,
				FS:      sfs,
				Dir:     dir,
			}
		},
	}
}

func smallBlocksDiskSinkTCKFixture() tck.DiskSinkFactoryFixture {
	return tck.DiskSinkFactoryFixture{
		NewCase: func(t *testing.T) tck.DiskSinkCase {
			t.Helper()
			sfs := osfs.NewScopedFS()
			dir := mustTempLocalDir(t)
			budget, err := disk.NewGlobalBufferBudget(32 << 10)
			if err != nil {
				t.Fatalf("NewGlobalBufferBudget: %v", err)
			}
			factory, err := disk.NewSinkFactory(disk.FactoryConfig{
				FS:           sfs,
				Clock:        realTestClock{},
				Budget:       budget,
				BlockSize:    8 << 10,
				FlushTimeout: 50 * time.Millisecond,
				QueueDepth:   4,
			})
			if err != nil {
				t.Fatalf("NewSinkFactory(small blocks): %v", err)
			}
			t.Cleanup(func() {
				if peak := budget.PeakInFlight(); peak > budget.Limit() {
					t.Errorf("Budget.PeakInFlight() = %d > Limit() = %d", peak, budget.Limit())
				}
				if got := budget.InFlight(); got != 0 {
					t.Errorf("Budget.InFlight() after TCK case = %d, want 0", got)
				}
				if got := factory.ActiveSinkCount(); got != 0 {
					t.Errorf("ActiveSinkCount() after TCK case = %d, want 0", got)
				}
			})
			return tck.DiskSinkCase{
				Factory: factory,
				FS:      sfs,
				Dir:     dir,
			}
		},
	}
}

func TestDiskSink_TCK_DefaultConfig(t *testing.T) {
	defer goleak.VerifyNone(t)
	tck.RunDiskSinkSuite(t, defaultDiskSinkTCKFixture())
}

func TestDiskSink_TCK_WithClockAndSmallBlocks(t *testing.T) {
	defer goleak.VerifyNone(t)
	tck.RunDiskSinkSuite(t, smallBlocksDiskSinkTCKFixture())
}

func TestReadableDiskSink_TCK_DefaultConfig(t *testing.T) {
	defer goleak.VerifyNone(t)
	tck.RunReadableDiskSinkSuite(t, defaultDiskSinkTCKFixture())
}

func TestReadableDiskSink_TCK_WithClockAndSmallBlocks(t *testing.T) {
	defer goleak.VerifyNone(t)
	tck.RunReadableDiskSinkSuite(t, smallBlocksDiskSinkTCKFixture())
}
