package scheduler

import "testing"

func TestVerifyProgressGateCoalescing(t *testing.T) {
	var gate verifyProgressGate

	if !gate.report(256 * 1024) {
		t.Fatal("first report must schedule delivery")
	}
	for i := int64(2); i <= 1000; i++ {
		if gate.report(i * 256 * 1024) {
			t.Fatalf("report #%d unexpectedly scheduled duplicate delivery", i)
		}
	}
	if got := gate.take(); got != 1000*256*1024 {
		t.Fatalf("take() = %d, want %d", got, 1000*256*1024)
	}

	if !gate.report(1001 * 256 * 1024) {
		t.Fatal("report after take must schedule fresh delivery")
	}
	if gate.report(1002 * 256 * 1024) {
		t.Fatal("second report before next take must coalesce")
	}
	if got := gate.take(); got != 1002*256*1024 {
		t.Fatalf("second take() = %d, want %d", got, 1002*256*1024)
	}
}
