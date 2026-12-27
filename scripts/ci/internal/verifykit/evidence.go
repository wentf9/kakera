// Package verifykit provides pure-stdlib evidence checks and structured reporting for verify.go.
package verifykit

import (
	"errors"
	"fmt"
	"strings"
)

type EvidenceMode string

const (
	EvidenceNone  EvidenceMode = ""
	EvidenceTest  EvidenceMode = "test"
	EvidenceFuzz  EvidenceMode = "fuzz"
	EvidenceBench EvidenceMode = "bench"
)

// AssertGoTestEvidence validates real execution evidence for mode and rejects silent no-ops.
func AssertGoTestEvidence(mode EvidenceMode, output string) error {
	if mode == EvidenceNone {
		return nil
	}
	var hasOK, hasPass, hasFuzz, hasBench bool
	for raw := range strings.SplitSeq(output, "\n") {
		line := strings.TrimSuffix(raw, "\r")
		if strings.Contains(line, "testing: warning: no tests to run") ||
			(mode == EvidenceFuzz && (strings.Contains(line, "testing: warning: no fuzz tests to run") || strings.Contains(line, "testing: warning: no fuzz tests to fuzz"))) ||
			(mode == EvidenceBench && strings.Contains(line, "testing: warning: no benchmarks to run")) {
			return fmt.Errorf("go test reported empty run warning: %q", strings.TrimSpace(line))
		}
		hasOK = hasOK || (len(line) > 2 && line[0] == 'o' && line[1] == 'k' && (line[2] == ' ' || line[2] == '\t'))
		hasPass = hasPass || strings.HasPrefix(line, "--- PASS:")
		hasFuzz = hasFuzz || strings.Contains(line, "fuzz: elapsed:")
		hasBench = hasBench || strings.HasPrefix(line, "Benchmark")
	}
	switch mode {
	case EvidenceTest:
		if !hasOK && !hasPass {
			return errors.New("go test produced no passing test evidence (expected '^ok\\s' or '^--- PASS:')")
		}
		return nil
	case EvidenceFuzz:
		if !hasFuzz || !hasOK {
			return fmt.Errorf("go test -fuzz produced incomplete evidence (fuzz_elapsed=%v, ok=%v)", hasFuzz, hasOK)
		}
		return nil
	case EvidenceBench:
		if !hasBench || !hasOK {
			return fmt.Errorf("go test -bench produced incomplete evidence (benchmark=%v, ok=%v)", hasBench, hasOK)
		}
		return nil
	default:
		return fmt.Errorf("unknown evidence mode %q", mode)
	}
}
