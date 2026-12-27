package main

import (
	"slices"
	"testing"
)

func TestAnalyzersListCompleteAndUnique(t *testing.T) {
	list := analyzers()
	wantNames := []string{
		"archbound",
		"codebudget",
		"failclosed",
		"linearlease",
		"noimplicit",
		"osboundary",
		"seamguard",
		"secretguard",
		"sumexhaust",
	}
	if len(list) != len(wantNames) {
		t.Fatalf("got %d analyzers, want %d", len(list), len(wantNames))
	}
	seen := make(map[string]bool, len(list))
	gotNames := make([]string, 0, len(list))
	for i, a := range list {
		if a == nil {
			t.Fatalf("analyzers()[%d] is nil", i)
		}
		if a.Name == "" || a.Doc == "" || a.Run == nil {
			t.Fatalf("analyzer %q missing required metadata (doc=%q, run=%v)", a.Name, a.Doc, a.Run != nil)
		}
		if seen[a.Name] {
			t.Fatalf("duplicate analyzer name %q", a.Name)
		}
		seen[a.Name] = true
		gotNames = append(gotNames, a.Name)
	}
	slices.Sort(gotNames)
	if !slices.Equal(gotNames, wantNames) {
		t.Fatalf("analyzer names = %v, want %v", gotNames, wantNames)
	}
}
