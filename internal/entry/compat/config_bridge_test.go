package compat_test

import (
	"errors"
	"math"
	"slices"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/internal/entry/compat"
)

func TestGlobalConfigSnapshot_CloneIsolation(t *testing.T) {
	defer goleak.VerifyNone(t)

	bufSize, err := option.NewByteSize(32 * option.MiB)
	if err != nil {
		t.Fatalf("NewByteSize: %v", err)
	}
	orig := compat.GlobalConfigSnapshot{
		Download: option.GlobalOptions{
			Header: []string{"X-One: 1"},
		},
		Dir:              "/downloads",
		TempDir:          "/tmp/kakera",
		DiskBufferBudget: bufSize,
		AllProxy:         "http://***@proxy.local:8080",
		NoProxy:          []string{"localhost", "127.0.0.1"},
		DNSServers:       []string{"1.1.1.1", "8.8.8.8"},
		BTEnabled:        true,
		BTListenPort:     6881,
	}

	cloned := orig.Clone()
	cloned.Download.Header[0] = "X-Mutated: 2"
	cloned.NoProxy[0] = "evil.local"
	cloned.DNSServers[0] = "9.9.9.9"

	if orig.Download.Header[0] != "X-One: 1" || orig.NoProxy[0] != "localhost" || orig.DNSServers[0] != "1.1.1.1" {
		t.Fatalf("Clone did not isolate slices: %+v", orig)
	}
}

func TestGlobalConfigPatch_TypedSettersAndDeterminism(t *testing.T) {
	defer goleak.VerifyNone(t)

	// Zero value starts empty and lazily initializes on first Set*.
	var zero compat.GlobalConfigPatch
	if !zero.IsEmpty() || zero.Len() != 0 || len(zero.Keys()) != 0 || len(zero.Values()) != 0 {
		t.Fatalf("zero GlobalConfigPatch should be empty: len=%d keys=%v", zero.Len(), zero.Keys())
	}
	if _, ok := zero.Get("storage.dir"); ok {
		t.Fatal("zero Get should return false")
	}
	if !zero.Clone().IsEmpty() {
		t.Fatal("zero Clone should be empty")
	}

	rate, err := option.NewByteRate(5 * option.MiB)
	if err != nil {
		t.Fatalf("NewByteRate: %v", err)
	}
	size, err := option.NewByteSize(64 * option.MiB)
	if err != nil {
		t.Fatalf("NewByteSize: %v", err)
	}
	st60m, err := option.SeedTimeDuration(algebraic.FromStdDuration(60 * time.Minute))
	if err != nil {
		t.Fatalf("SeedTimeDuration: %v", err)
	}
	st0, err := option.SeedTimeDuration(algebraic.ZeroDuration())
	if err != nil {
		t.Fatalf("SeedTimeDuration(0): %v", err)
	}

	p := compat.NewGlobalConfigPatch()
	mustNoErr(t, p.SetString("storage.dir", "/downloads"))
	mustNoErr(t, p.SetBool("bt.enable_dht", true))
	mustNoErr(t, p.SetInt("download.max_concurrent_downloads", 8))
	mustNoErr(t, p.SetFloat("download.seed_ratio", 2.5))
	mustNoErr(t, p.SetStringSlice("proxy.no_proxy", nil))
	mustNoErr(t, p.SetStringSlice("network.dns_servers", []string{"1.1.1.1", "8.8.8.8"}))
	mustNoErr(t, p.SetByteRate("download.max_overall_download_limit", rate))
	mustNoErr(t, p.SetByteSize("storage.disk_buffer_budget", size))
	mustNoErr(t, p.SetDuration("download.timeout", algebraic.FromStdDuration(30*time.Second)))
	mustNoErr(t, p.SetSeedTime("download.seed_time", st60m))
	mustNoErr(t, p.SetSeedTime("download.seed_time_zero", st0))
	mustNoErr(t, p.SetSeedTime("download.seed_time_unlim", option.SeedTimeUnlimited()))

	if p.IsEmpty() || p.Len() != 12 {
		t.Fatalf("patch len = %d, want 12", p.Len())
	}

	wantJSON := map[string]string{
		"storage.dir":                         `"/downloads"`,
		"bt.enable_dht":                       `true`,
		"download.max_concurrent_downloads":   `8`,
		"download.seed_ratio":                 `2.5`,
		"proxy.no_proxy":                      `[]`,
		"network.dns_servers":                 `["1.1.1.1","8.8.8.8"]`,
		"download.max_overall_download_limit": `"5242880"`,
		"storage.disk_buffer_budget":          `"67108864"`,
		"download.timeout":                    `"30s"`,
		"download.seed_time":                  `"1h0m0s"`,
		"download.seed_time_zero":             `"0s"`,
		"download.seed_time_unlim":            `"unlimited"`,
	}
	for k, want := range wantJSON {
		got, ok := p.Get(k)
		if !ok || string(got) != want {
			t.Fatalf("Get(%q) = (%q, %v), want (%q, true)", k, string(got), ok, want)
		}
	}

	// Keys are sorted deterministically.
	keys := p.Keys()
	if !slices.IsSorted(keys) || len(keys) != 12 {
		t.Fatalf("Keys() not sorted: %v", keys)
	}

	// Clone, Get, and Values return defensive copies.
	gotBuf, _ := p.Get("storage.dir")
	gotBuf[0] = 'X'
	again, _ := p.Get("storage.dir")
	if string(again) != `"/downloads"` {
		t.Fatalf("Get buffer was not defensively cloned: %q", string(again))
	}

	vals := p.Values()
	vals["storage.dir"] = []byte(`"/evil"`)
	vals["extra.key"] = []byte(`1`)
	if v, _ := p.Get("storage.dir"); string(v) != `"/downloads"` || p.Len() != 12 {
		t.Fatalf("Values() mutation leaked into patch")
	}

	cloned := p.Clone()
	mustNoErr(t, cloned.SetString("storage.dir", "/other"))
	if v, _ := p.Get("storage.dir"); string(v) != `"/downloads"` {
		t.Fatalf("Clone() mutation leaked into original patch: %q", string(v))
	}
}

func TestGlobalConfigPatch_ValidationFailures(t *testing.T) {
	defer goleak.VerifyNone(t)

	var nilPatch *compat.GlobalConfigPatch
	if err := nilPatch.SetString("storage.dir", "/x"); !errors.Is(err, compat.ErrConfigInvalid) {
		t.Fatalf("nilPatch.SetString = %v, want ErrConfigInvalid", err)
	}

	var p compat.GlobalConfigPatch
	for _, badKey := range []string{"", "   ", "bad\nkey", "bad\x00key"} {
		if err := p.SetString(badKey, "x"); !errors.Is(err, compat.ErrConfigInvalid) {
			t.Fatalf("SetString(%q) = %v, want ErrConfigInvalid", badKey, err)
		}
	}
	for _, badFloat := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		if err := p.SetFloat("download.seed_ratio", badFloat); !errors.Is(err, compat.ErrConfigInvalid) {
			t.Fatalf("SetFloat(%v) = %v, want ErrConfigInvalid", badFloat, err)
		}
	}
	if err := p.SetDuration("download.timeout", algebraic.FromStdDuration(-time.Second)); !errors.Is(err, compat.ErrConfigInvalid) {
		t.Fatalf("SetDuration(negative) = %v, want ErrConfigInvalid", err)
	}
	var invalidST option.SeedTime
	if err := p.SetSeedTime("download.seed_time", invalidST); !errors.Is(err, compat.ErrConfigInvalid) {
		t.Fatalf("SetSeedTime(zero) = %v, want ErrConfigInvalid", err)
	}
	if !p.IsEmpty() {
		t.Fatalf("failed mutations must leave patch empty, got len=%d", p.Len())
	}
}

func mustNoErr(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}
