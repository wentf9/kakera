package verifykit

import (
	"strings"
	"testing"
)

func TestAssertGoTestEvidence_TestMode(t *testing.T) {
	validCases := []struct {
		name string
		out  string
	}{
		{"package_ok_tab", "ok  \tgithub.com/wentf9/kakera/core/conc\t0.145s\n"},
		{"package_ok_space", "ok github.com/wentf9/kakera/core/conc 0.01s\n"},
		{"verbose_pass", "=== RUN   TestAlpha\n--- PASS: TestAlpha (0.00s)\nPASS\n"},
		{"crlf_ok", "ok  \tgithub.com/wentf9/kakera/cmd/kakera\t1.200s\r\n"},
	}
	for _, tc := range validCases {
		if err := AssertGoTestEvidence(EvidenceTest, tc.out); err != nil {
			t.Errorf("%s: unexpected error: %v", tc.name, err)
		}
	}

	invalidCases := []struct {
		name    string
		out     string
		wantSub string
	}{
		{
			"no_tests_to_run_warning_even_with_ok",
			"testing: warning: no tests to run\nPASS\nok  \tgithub.com/wentf9/kakera/core/conc\t0.002s\n",
			"no tests to run",
		},
		{
			"no_test_files",
			"?   \tgithub.com/wentf9/kakera/core/ports\t[no test files]\n",
			"no passing test evidence",
		},
		{
			"empty_output",
			"",
			"no passing test evidence",
		},
	}
	for _, tc := range invalidCases {
		err := AssertGoTestEvidence(EvidenceTest, tc.out)
		if err == nil {
			t.Errorf("%s: expected error, got nil", tc.name)
			continue
		}
		if !strings.Contains(err.Error(), tc.wantSub) {
			t.Errorf("%s: error %q missing %q", tc.name, err.Error(), tc.wantSub)
		}
	}
}

func TestAssertGoTestEvidence_FuzzMode(t *testing.T) {
	good := "fuzz: elapsed: 0s, gathering baseline coverage: 0/5 completed\n" +
		"fuzz: elapsed: 1s, execs: 1024 (1024/sec), new interesting: 0\n" +
		"PASS\nok  \tgithub.com/wentf9/kakera/core/domain/interval\t1.012s\n"
	if err := AssertGoTestEvidence(EvidenceFuzz, good); err != nil {
		t.Fatalf("valid fuzz output rejected: %v", err)
	}
	if err := AssertGoTestEvidence(EvidenceFuzz, "ok  \tgithub.com/wentf9/kakera/core/domain/interval\t0.003s\n"); err == nil {
		t.Error("fuzz output without 'fuzz: elapsed:' must fail")
	}
	if err := AssertGoTestEvidence(EvidenceFuzz, "fuzz: elapsed: 1s, execs: 100\n"); err == nil {
		t.Error("fuzz output without 'ok ' must fail")
	}
	if err := AssertGoTestEvidence(EvidenceFuzz, "testing: warning: no fuzz tests to run\nPASS\nok  \tpkg\t0.001s\n"); err == nil {
		t.Error("fuzz no-op warning must fail")
	}
	if err := AssertGoTestEvidence(EvidenceFuzz, "testing: warning: no fuzz tests to fuzz\nPASS\nok  \tpkg\t0.001s\n"); err == nil {
		t.Error("Go 1.27 fuzz no-op warning must fail")
	}
}

func TestAssertGoTestEvidence_BenchMode(t *testing.T) {
	good := "goos: linux\nBenchmarkMerge-8   \t1\t1234 ns/op\nPASS\nok  \tgithub.com/wentf9/kakera/core/domain/interval\t0.015s\n"
	if err := AssertGoTestEvidence(EvidenceBench, good); err != nil {
		t.Fatalf("valid bench output rejected: %v", err)
	}
	if err := AssertGoTestEvidence(EvidenceBench, "PASS\nok  \tgithub.com/wentf9/kakera/core/domain/interval\t0.002s\n"); err == nil {
		t.Error("bench output without '^Benchmark' must fail")
	}
	if err := AssertGoTestEvidence(EvidenceBench, "BenchmarkMerge-8\t1\t1234 ns/op\n"); err == nil {
		t.Error("bench output without 'ok ' must fail")
	}
	if err := AssertGoTestEvidence(EvidenceBench, "testing: warning: no benchmarks to run\nPASS\nok  \tpkg\t0.001s\n"); err == nil {
		t.Error("bench no-op warning must fail")
	}
}

func TestAssertGoTestEvidence_NoneAndUnknown(t *testing.T) {
	if err := AssertGoTestEvidence(EvidenceNone, ""); err != nil {
		t.Errorf("EvidenceNone failed: %v", err)
	}
	if err := AssertGoTestEvidence(EvidenceMode("bogus"), "ok  \tpkg\t0.1s\n"); err == nil {
		t.Error("unknown mode must fail closed")
	}
}
