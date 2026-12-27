package tlaaudit_test

import (
	"strings"
	"testing"

	"github.com/wentf9/kakera/scripts/ci/internal/tlaaudit"
)

func TestCheckTypeOKShadowingDetectsTightBounds(t *testing.T) {
	tlaSrc := strings.Join([]string{
		"---- MODULE Demo ----",
		"TypeOK ==",
		"    /\\ bCur \\in 0..BudgetLimit",
		"    /\\ pub \\in [stopped : 0..1]",
		"    /\\ Len(queue) <= BufferCap",
		"    /\\ faults \\in 0..MaxFaults",
		"",
		"BudgetBound == bCur <= BudgetLimit",
		"AtMostOnce == pub.stopped <= 1",
		"QueueBound == Len(queue) <= BufferCap",
		"FaultsBound == faults <= MaxFaults",
		"====",
	}, "\n")
	ops := map[string]string{
		"BudgetBound": "bCur <= BudgetLimit",
		"AtMostOnce":  "pub.stopped <= 1",
		"QueueBound":  "Len(queue) <= BufferCap",
		"FaultsBound": "faults <= MaxFaults",
	}
	errs := tlaaudit.CheckTypeOKShadowing("Demo", tlaSrc, []string{"BudgetBound", "AtMostOnce", "QueueBound", "FaultsBound"}, ops)
	joined := strings.Join(errs, "\n")
	for _, want := range []string{"BudgetBound", "AtMostOnce", "QueueBound"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected shadowing error for %s in:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "FaultsBound") {
		t.Fatalf("pure fuel counter MaxFaults must be excluded, got:\n%s", joined)
	}
	if len(errs) != 3 {
		t.Fatalf("expected exactly 3 errors, got %d:\n%s", len(errs), joined)
	}
}

func TestCheckTypeOKShadowingAllowsRelaxedAndExemptBounds(t *testing.T) {
	tlaSrc := strings.Join([]string{
		"---- MODULE Demo ----",
		"TypeOK ==",
		"    /\\ bCur \\in 0..(BudgetLimit + 1)",
		"    /\\ pub \\in [stopped : 0..2]",
		"    /\\ Len(acquireCh) <= AcquireBufCap",
		"    /\\ x \\in 0..Cap \\* audit:allow-typeok-bound (structural)",
		"",
		"BudgetBound == bCur <= BudgetLimit",
		"AtMostOnce == pub.stopped <= 1",
		"OtherInv == Len(acquireCh) >= 0",
		"XBound == x <= Cap",
		"====",
	}, "\n")
	ops := map[string]string{
		"BudgetBound": "bCur <= BudgetLimit",
		"AtMostOnce":  "pub.stopped <= 1",
		"OtherInv":    "Len(acquireCh) >= 0",
		"XBound":      "x <= Cap",
	}
	errs := tlaaudit.CheckTypeOKShadowing("Demo", tlaSrc, []string{"BudgetBound", "AtMostOnce", "OtherInv", "XBound"}, ops)
	if len(errs) != 0 {
		t.Fatalf("expected 0 errors for relaxed, non-shadowed, and exempted bounds, got %v", errs)
	}
}
