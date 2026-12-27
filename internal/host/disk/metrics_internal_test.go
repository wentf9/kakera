package disk

import (
	"testing"
	"time"
)

func TestDiskMetrics_ObserveWriteZeroAllocs(t *testing.T) {
	var m diskMetrics
	okAllocs := testing.AllocsPerRun(500, func() {
		m.observeWrite(3*time.Millisecond, 512<<10, false)
	})
	if okAllocs != 0 {
		t.Fatalf("observeWrite(ok) allocs/op = %.2f, want 0", okAllocs)
	}
	errAllocs := testing.AllocsPerRun(500, func() {
		m.observeWrite(7*time.Millisecond, 0, true)
	})
	if errAllocs != 0 {
		t.Fatalf("observeWrite(err) allocs/op = %.2f, want 0", errAllocs)
	}
	if got := m.writesTotal.Load(); got == 0 {
		t.Fatal("expected writesTotal > 0")
	}
	if got := m.writeErrors.Load(); got == 0 {
		t.Fatal("expected writeErrors > 0")
	}
}

func TestLatencyBucketIndex_Boundaries(t *testing.T) {
	cases := []struct {
		dur  time.Duration
		want int
	}{
		{-1 * time.Millisecond, 0},
		{0, 0},
		{500 * time.Microsecond, 0},
		{500*time.Microsecond + 1, 1},
		{1 * time.Millisecond, 1},
		{2500 * time.Microsecond, 2},
		{5 * time.Millisecond, 3},
		{10 * time.Millisecond, 4},
		{25 * time.Millisecond, 5},
		{50 * time.Millisecond, 6},
		{100 * time.Millisecond, 7},
		{250 * time.Millisecond, 8},
		{500 * time.Millisecond, 9},
		{1 * time.Second, 10},
		{2500 * time.Millisecond, 11},
		{2500*time.Millisecond + 1, diskLatencyBucketCount},
	}
	for _, tc := range cases {
		if got := latencyBucketIndex(tc.dur.Nanoseconds()); got != tc.want {
			t.Errorf("latencyBucketIndex(%v) = %d, want %d", tc.dur, got, tc.want)
		}
	}
}
