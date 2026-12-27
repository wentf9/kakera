package option_test

import (
	jsonv2 "encoding/json/v2"
	"errors"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/redact"
)

func mustRate(t *testing.T, raw string) option.ByteRate {
	t.Helper()
	r, err := option.ParseByteRate(raw)
	if err != nil {
		t.Fatalf("ParseByteRate(%q): %v", raw, err)
	}
	return r
}

func mustSize(t *testing.T, raw string) option.ByteSize {
	t.Helper()
	s, err := option.ParseByteSize(raw)
	if err != nil {
		t.Fatalf("ParseByteSize(%q): %v", raw, err)
	}
	return s
}

func mustProxy(t *testing.T, raw string) option.ProxyOverride {
	t.Helper()
	p, err := option.ParseProxyOverride(raw)
	if err != nil {
		t.Fatalf("ParseProxyOverride(%q): %v", raw, err)
	}
	return p
}

func mustSeedTime(t *testing.T, raw string) option.SeedTime {
	t.Helper()
	st, err := option.ParseSeedTime(raw)
	if err != nil {
		t.Fatalf("ParseSeedTime(%q): %v", raw, err)
	}
	return st
}

func optDur(d time.Duration) algebraic.Option[algebraic.Duration] {
	return algebraic.Some(algebraic.FromStdDuration(d))
}

func TestScopeKeysAndDefensiveCopies(t *testing.T) {
	gk := option.GlobalKeys()
	ck := option.CategoryKeys()
	tk := option.TaskKeys()
	if len(gk) != 23 || len(ck) != 23 || len(tk) != 26 {
		t.Fatalf("unexpected key counts: global=%d category=%d task=%d", len(gk), len(ck), len(tk))
	}
	for _, list := range [][]string{gk, ck, tk} {
		for _, k := range list {
			if strings.Contains(k, "-") {
				t.Fatalf("canonical key %q must be snake_case", k)
			}
		}
	}
	gk[0], ck[0], tk[0] = "mutated", "mutated", "mutated"
	if option.GlobalKeys()[0] == "mutated" || option.CategoryKeys()[0] == "mutated" || option.TaskKeys()[0] == "mutated" {
		t.Fatal("GlobalKeys/CategoryKeys/TaskKeys must return defensive copies")
	}
}

func TestDefaultGlobalOptionsAndResolveDefaults(t *testing.T) {
	g := option.DefaultGlobalOptions()
	if err := g.Validate(); err != nil {
		t.Fatalf("DefaultGlobalOptions must validate: %v", err)
	}
	var zeroGlobal option.GlobalOptions
	if err := zeroGlobal.Validate(); !errors.Is(err, option.ErrInvalidOption) || !errors.Is(err, option.ErrInvalidSeedTime) {
		t.Fatalf("zero GlobalOptions must fail closed: %v", err)
	}
	if g.Equal(zeroGlobal) || zeroGlobal.Equal(zeroGlobal) {
		t.Fatal("GlobalOptions.Equal must fail closed on invalid SeedTime")
	}

	var emptyTask option.TaskOptions
	var emptyCat option.CategoryOptions
	var emptyDom option.DomainOptions
	if !emptyTask.IsEmpty() || !emptyCat.IsEmpty() || !emptyDom.IsEmpty() {
		t.Fatal("zero Task/Category/Domain options must be empty")
	}

	eff, err := option.Resolve(emptyTask, emptyCat, emptyDom, g)
	if err != nil {
		t.Fatalf("Resolve(defaults): %v", err)
	}
	if eff.Dir.IsSome() || eff.Out.IsSome() || eff.TempDir.IsSome() ||
		eff.ProxyOverride.IsSome() || eff.Checksum.IsSome() || eff.SelectFile.IsSome() {
		t.Fatalf("optional fields without layer override must stay None: %+v", eff)
	}
	if eff.MaxConnectionPerServer != option.DefaultMaxConnectionPerServer ||
		eff.Split != option.DefaultSplit ||
		eff.MinSplitSize.Bytes() != option.DefaultMinSplitSize ||
		!eff.MaxDownloadLimit.IsUnlimited() ||
		!eff.MaxUploadLimit.IsUnlimited() ||
		eff.Header == nil || len(eff.Header) != 0 ||
		eff.UserAgent != option.DefaultUserAgent ||
		eff.Referer != "" ||
		eff.SeedRatio != option.DefaultSeedRatio ||
		!eff.SeedTime.IsUnlimited() ||
		eff.MaxTries != option.DefaultMaxTries ||
		eff.RetryWait.Std() != option.DefaultRetryWait ||
		eff.Timeout.Std() != option.DefaultTimeout ||
		eff.ConnectTimeout.Std() != option.DefaultConnectTimeout ||
		!eff.LowestSpeedLimit.IsUnlimited() ||
		!eff.AutoFileRenaming ||
		eff.AllowOverwrite ||
		!eff.Continue ||
		!eff.CheckCertificate ||
		eff.SequentialDownload {
		t.Fatalf("default resolved fields mismatch: %+v", eff)
	}

	gNilHeader := g
	gNilHeader.Header = nil
	effNilHeader, err := option.Resolve(emptyTask, emptyCat, emptyDom, gNilHeader)
	if err != nil || effNilHeader.Header == nil || len(effNilHeader.Header) != 0 {
		t.Fatalf("Resolve must always return non-nil empty Header slice: (%#v, %v)", effNilHeader.Header, err)
	}
}

func TestResolveFourLayerPrecedenceAndExplicitZeroOverrides(t *testing.T) {
	global := option.DefaultGlobalOptions()
	global.Split = 2
	global.MaxConnectionPerServer = 2
	global.MaxDownloadLimit = mustRate(t, "1M")
	global.MaxUploadLimit = mustRate(t, "512K")
	global.UserAgent = "global-ua"
	global.Referer = "https://global.example/ref"
	global.Header = []string{"X-Layer: global"}
	global.SeedRatio = 2.0
	global.SeedTime = mustSeedTime(t, "60m")
	global.MaxTries = 10
	global.RetryWait = algebraic.FromStdDuration(10 * time.Second)
	global.AutoFileRenaming = true
	global.Continue = true
	global.CheckCertificate = true

	domain := option.DomainOptions{
		Dir:                    algebraic.Some("/srv/domain"),
		TempDir:                algebraic.Some("/tmp/domain"),
		ProxyOverride:          algebraic.Some(mustProxy(t, "socks5://proxy.domain:1080")),
		Split:                  algebraic.Some(4),
		MaxConnectionPerServer: algebraic.Some(4),
		MaxDownloadLimit:       algebraic.Some(mustRate(t, "2M")),
		UserAgent:              algebraic.Some("domain-ua"),
		Referer:                algebraic.Some("https://domain.example/ref"),
		Header:                 algebraic.Some([]string{"X-Layer: domain"}),
		SeedTime:               algebraic.Some(mustSeedTime(t, "30m")),
	}
	category := option.CategoryOptions{
		Dir:              algebraic.Some("/srv/category"),
		ProxyOverride:    algebraic.Some(mustProxy(t, "http://proxy.cat:8080")),
		Split:            algebraic.Some(8),
		MaxDownloadLimit: algebraic.Some(mustRate(t, "4M")),
		Referer:          algebraic.Some("https://cat.example/ref"),
		SeedTime:         algebraic.Some(mustSeedTime(t, "15m")),
	}
	task := option.TaskOptions{
		Dir:              algebraic.Some("/srv/task"),
		Out:              algebraic.Some("archive.tar.zst"),
		ProxyOverride:    algebraic.Some(option.DirectProxyOverride()),
		MaxDownloadLimit: algebraic.Some(option.UnlimitedByteRate()),
		MaxTries:         algebraic.Some(0),
		RetryWait:        optDur(0),
		SeedRatio:        algebraic.Some(0.0),
		SeedTime:         algebraic.Some(option.SeedTimeUnlimited()),
		Referer:          algebraic.Some(""),
		UserAgent:        algebraic.Some(""),
		Header:           algebraic.Some([]string{}),
		AutoFileRenaming: algebraic.Some(false),
		Continue:         algebraic.Some(false),
		CheckCertificate: algebraic.Some(false),
	}

	eff, err := option.Resolve(task, category, domain, global)
	if err != nil {
		t.Fatalf("Resolve(4-layer): %v", err)
	}
	if d, _ := eff.Dir.Get(); d != "/srv/task" {
		t.Fatalf("Dir precedence want /srv/task, got %q", d)
	}
	if td, _ := eff.TempDir.Get(); td != "/tmp/domain" {
		t.Fatalf("TempDir precedence want /tmp/domain, got %q", td)
	}
	if out, _ := eff.Out.Get(); out != "archive.tar.zst" {
		t.Fatalf("Out want archive.tar.zst, got %q", out)
	}
	if po, ok := eff.ProxyOverride.Get(); !ok || !po.IsDirect() {
		t.Fatalf("Task DirectProxyOverride must beat category/domain URL: (%+v, %v)", po, ok)
	}
	if eff.Split != 8 || eff.MaxConnectionPerServer != 4 || eff.MaxUploadLimit.BytesPerSec() != 512<<10 {
		t.Fatalf("Category>Domain>Global precedence mismatch: split=%d conn=%d ul=%d",
			eff.Split, eff.MaxConnectionPerServer, eff.MaxUploadLimit.BytesPerSec())
	}
	if !eff.MaxDownloadLimit.IsUnlimited() || eff.MaxTries != 0 || !eff.RetryWait.IsZero() ||
		eff.SeedRatio != 0 || !eff.SeedTime.IsUnlimited() ||
		eff.Referer != "" || eff.UserAgent != "" || eff.Header == nil || len(eff.Header) != 0 ||
		eff.AutoFileRenaming || eff.Continue || eff.CheckCertificate {
		t.Fatalf("Task explicit zero/false/empty/unlimited overrides failed: %+v", eff)
	}

	effNoTask, err := option.Resolve(option.TaskOptions{}, category, domain, global)
	if err != nil {
		t.Fatalf("Resolve(no task): %v", err)
	}
	if d, _ := effNoTask.Dir.Get(); d != "/srv/category" {
		t.Fatalf("Category>Domain Dir want /srv/category, got %q", d)
	}
	if po, ok := effNoTask.ProxyOverride.Get(); !ok || po.String() != "http://proxy.cat:8080" {
		t.Fatalf("Category>Domain ProxyOverride want http://proxy.cat:8080, got (%v, %v)", po, ok)
	}
	if effNoTask.Referer != "https://cat.example/ref" || !effNoTask.SeedTime.Equal(mustSeedTime(t, "15m")) {
		t.Fatalf("Category>Domain Referer/SeedTime mismatch: %q %v", effNoTask.Referer, effNoTask.SeedTime)
	}
	if !slices.Equal(effNoTask.Header, []string{"X-Layer: domain"}) || effNoTask.UserAgent != "domain-ua" {
		t.Fatalf("Domain>Global Header/UA mismatch: %v %q", effNoTask.Header, effNoTask.UserAgent)
	}

	effDomainOnly, err := option.Resolve(option.TaskOptions{}, option.CategoryOptions{}, domain, global)
	if err != nil {
		t.Fatalf("Resolve(domain only): %v", err)
	}
	if d, _ := effDomainOnly.Dir.Get(); d != "/srv/domain" || !effDomainOnly.SeedTime.Equal(mustSeedTime(t, "30m")) {
		t.Fatalf("Domain>Global Dir/SeedTime mismatch: %v %v", effDomainOnly.Dir, effDomainOnly.SeedTime)
	}
}

func TestGlobalOptionsEqualAndDiffKeys(t *testing.T) {
	a := option.DefaultGlobalOptions()
	b := a.Clone()
	if !a.Equal(b) || len(a.DiffKeys(b)) != 0 {
		t.Fatalf("identical GlobalOptions must be equal: diff=%v", a.DiffKeys(b))
	}

	b.MaxOverallDownloadLimit = mustRate(t, "10M")
	b.MaxConcurrentDownloads = 8
	b.Header = []string{"X-Test: 1"}
	b.Referer = "https://example.com/"
	b.SeedTime = mustSeedTime(t, "0s")
	b.SequentialDownload = true
	diff := a.DiffKeys(b)
	want := []string{
		option.KeyMaxOverallDownloadLimit,
		option.KeyMaxConcurrentDownloads,
		option.KeyHeader,
		option.KeyReferer,
		option.KeySeedTime,
		option.KeySequentialDownload,
	}
	if a.Equal(b) || !slices.Equal(diff, want) {
		t.Fatalf("DiffKeys = %v, want %v", diff, want)
	}

	nanA := option.DefaultGlobalOptions()
	nanB := option.DefaultGlobalOptions()
	nanA.SeedRatio = math.NaN()
	nanB.SeedRatio = math.NaN()
	if nanA.Equal(nanB) || !slices.Equal(nanA.DiffKeys(nanB), []string{option.KeySeedRatio}) {
		t.Fatalf("NaN SeedRatio must fail closed in Equal/DiffKeys: diff=%v", nanA.DiffKeys(nanB))
	}
}

func TestScopesDefensiveCloneAndRedaction(t *testing.T) {
	secretHeaders := []string{
		"Authorization: Bearer super-secret-token",
		"Cookie: sid=top-secret-cookie",
		"X-Trace: ok",
	}
	secretProxy := mustProxy(t, "http://alice:proxy-secret@proxy.lan:8080")
	secretReferer := "https://site.example/dl?token=ref-secret-123"

	g := option.DefaultGlobalOptions()
	g.Header = slices.Clone(secretHeaders)
	g.Referer = secretReferer
	gClone := g.Clone()
	gClone.Header[2] = "mutated"
	if g.Header[2] != "X-Trace: ok" {
		t.Fatal("GlobalOptions.Clone aliased Header")
	}
	gRed := g.Redacted()
	assertRedactedHeaderAndReferer(t, "GlobalOptions", gRed.Header, gRed.Referer)

	dom := option.DomainOptions{
		Header:        algebraic.Some(slices.Clone(secretHeaders)),
		ProxyOverride: algebraic.Some(secretProxy),
		Referer:       algebraic.Some(secretReferer),
	}
	domClone := dom.Clone()
	dh, _ := domClone.Header.Get()
	dh[2] = "mutated"
	if orig, _ := dom.Header.Get(); orig[2] != "X-Trace: ok" {
		t.Fatal("DomainOptions.Clone aliased Header")
	}
	domRed := dom.Redacted()
	dhRed, _ := domRed.Header.Get()
	drRed, _ := domRed.Referer.Get()
	dpRed, _ := domRed.ProxyOverride.Get()
	assertRedactedHeaderAndReferer(t, "DomainOptions", dhRed, drRed)
	assertRedactedProxy(t, "DomainOptions", dpRed)

	cat := option.CategoryOptions{
		Header:        algebraic.Some(slices.Clone(secretHeaders)),
		ProxyOverride: algebraic.Some(secretProxy),
		Referer:       algebraic.Some(secretReferer),
	}
	catRed := cat.Redacted()
	chRed, _ := catRed.Header.Get()
	crRed, _ := catRed.Referer.Get()
	cpRed, _ := catRed.ProxyOverride.Get()
	assertRedactedHeaderAndReferer(t, "CategoryOptions", chRed, crRed)
	assertRedactedProxy(t, "CategoryOptions", cpRed)

	task := option.TaskOptions{
		Header:        algebraic.Some(slices.Clone(secretHeaders)),
		ProxyOverride: algebraic.Some(secretProxy),
		Referer:       algebraic.Some(secretReferer),
	}
	taskRed := task.Redacted()
	thRed, _ := taskRed.Header.Get()
	trRed, _ := taskRed.Referer.Get()
	tpRed, _ := taskRed.ProxyOverride.Get()
	assertRedactedHeaderAndReferer(t, "TaskOptions", thRed, trRed)
	assertRedactedProxy(t, "TaskOptions", tpRed)

	eff, err := option.Resolve(task, option.CategoryOptions{}, option.DomainOptions{}, option.DefaultGlobalOptions())
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	eff.Header[2] = "mutated-eff"
	if orig, _ := task.Header.Get(); orig[2] != "X-Trace: ok" {
		t.Fatal("Resolve aliased task Header")
	}
	effClone := eff.Clone()
	effClone.Header[2] = "mutated-clone"
	if eff.Header[2] != "mutated-eff" {
		t.Fatal("EffectiveTaskOptions.Clone aliased Header")
	}
	effRed := eff.Redacted()
	epRed, _ := effRed.ProxyOverride.Get()
	assertRedactedHeaderAndReferer(t, "EffectiveTaskOptions", effRed.Header, effRed.Referer)
	assertRedactedProxy(t, "EffectiveTaskOptions", epRed)
}

func assertRedactedHeaderAndReferer(t *testing.T, label string, headers []string, referer string) {
	t.Helper()
	joined := strings.Join(headers, "\n")
	if strings.Contains(joined, "super-secret-token") || strings.Contains(joined, "top-secret-cookie") || !strings.Contains(joined, redact.Placeholder) {
		t.Fatalf("%s.Redacted() failed to redact Header: %v", label, headers)
	}
	if strings.Contains(referer, "ref-secret-123") || !strings.Contains(referer, redact.Placeholder) {
		t.Fatalf("%s.Redacted() failed to redact Referer: %q", label, referer)
	}
}

func assertRedactedProxy(t *testing.T, label string, po option.ProxyOverride) {
	t.Helper()
	text, err := po.MarshalText()
	if err != nil || strings.Contains(string(text), "proxy-secret") || strings.Contains(string(text), "alice") || !strings.Contains(string(text), redact.Placeholder) {
		t.Fatalf("%s.Redacted() failed to redact ProxyOverride: (%q, %v)", label, text, err)
	}
}

func TestScopesJSONRoundTripSnakeCase(t *testing.T) {
	cs, err := option.ParseChecksum("sha-1=" + strings.Repeat("ab", 20))
	if err != nil {
		t.Fatal(err)
	}
	sel, err := option.ParseFileSelection("0,2-3")
	if err != nil {
		t.Fatal(err)
	}
	task := option.TaskOptions{
		Out:                algebraic.Some("file.bin"),
		TempDir:            algebraic.Some("/tmp/k"),
		ProxyOverride:      algebraic.Some(option.DirectProxyOverride()),
		Checksum:           algebraic.Some(cs),
		SelectFile:         algebraic.Some(sel),
		MaxDownloadLimit:   algebraic.Some(option.UnlimitedByteRate()),
		Header:             algebraic.Some([]string{}),
		SeedRatio:          algebraic.Some(0.0),
		SeedTime:           algebraic.Some(mustSeedTime(t, "0s")),
		MaxTries:           algebraic.Some(0),
		RetryWait:          optDur(0),
		AllowOverwrite:     algebraic.Some(false),
		SequentialDownload: algebraic.Some(true),
	}
	raw, err := jsonv2.Marshal(task, jsonv2.Deterministic(true))
	if err != nil {
		t.Fatalf("Marshal TaskOptions: %v", err)
	}
	want := `{"out":"file.bin","temp_dir":"/tmp/k","proxy_override":"direct",` +
		`"checksum":"sha-1=` + strings.Repeat("ab", 20) + `","select_file":"0,2-3",` +
		`"max_download_limit":"0","header":[],"seed_ratio":0,"seed_time":"0s",` +
		`"max_tries":0,"retry_wait":"0s","allow_overwrite":false,"bt_sequential":true}`
	if string(raw) != want {
		t.Fatalf("TaskOptions JSON mismatch:\n got: %s\nwant: %s", raw, want)
	}
	var decoded option.TaskOptions
	if err := jsonv2.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("Unmarshal TaskOptions: %v", err)
	}
	if !slices.Equal(decoded.SetKeys(), task.SetKeys()) {
		t.Fatalf("TaskOptions SetKeys mismatch: got=%v want=%v", decoded.SetKeys(), task.SetKeys())
	}

	g := option.DefaultGlobalOptions()
	gRaw, err := jsonv2.Marshal(g, jsonv2.Deterministic(true))
	if err != nil {
		t.Fatalf("Marshal GlobalOptions: %v", err)
	}
	var gDecoded option.GlobalOptions
	if err := jsonv2.Unmarshal(gRaw, &gDecoded); err != nil {
		t.Fatalf("Unmarshal GlobalOptions: %v", err)
	}
	if !g.Equal(gDecoded) {
		t.Fatalf("GlobalOptions JSON round-trip mismatch: diff=%v", g.DiffKeys(gDecoded))
	}
}

func TestValidationBoundsAcrossScopes(t *testing.T) {
	badTasks := []struct {
		name      string
		opt       option.TaskOptions
		extraWant error
	}{
		{"empty dir", option.TaskOptions{Dir: algebraic.Some("")}, nil},
		{"empty out", option.TaskOptions{Out: algebraic.Some("")}, nil},
		{"empty temp_dir", option.TaskOptions{TempDir: algebraic.Some("")}, nil},
		{"control char dir", option.TaskOptions{Dir: algebraic.Some("/tmp/a\nb")}, nil},
		{"too long referer", option.TaskOptions{Referer: algebraic.Some(strings.Repeat("x", 4097))}, nil},
		{"conn low", option.TaskOptions{MaxConnectionPerServer: algebraic.Some(0)}, nil},
		{"conn high", option.TaskOptions{MaxConnectionPerServer: algebraic.Some(option.MaxConnectionsPerServer + 1)}, nil},
		{"split low", option.TaskOptions{Split: algebraic.Some(0)}, nil},
		{"split high", option.TaskOptions{Split: algebraic.Some(option.MaxSplit + 1)}, nil},
		{"min split low", option.TaskOptions{MinSplitSize: algebraic.Some(mustSize(t, "512K"))}, nil},
		{"min split high", option.TaskOptions{MinSplitSize: algebraic.Some(mustSize(t, "2G"))}, nil},
		{"bad header", option.TaskOptions{Header: algebraic.Some([]string{"Invalid Header"})}, nil},
		{"bad header crlf", option.TaskOptions{Header: algebraic.Some([]string{"X-A: v\r\nX-B: 2"})}, nil},
		{"zero proxy override", option.TaskOptions{ProxyOverride: algebraic.Some(algebraic.Zero[option.ProxyOverride]())}, option.ErrInvalidProxyOverride},
		{"zero checksum", option.TaskOptions{Checksum: algebraic.Some(algebraic.Zero[option.Checksum]())}, option.ErrInvalidChecksum},
		{"zero select_file", option.TaskOptions{SelectFile: algebraic.Some(algebraic.Zero[option.FileSelection]())}, option.ErrInvalidFileSelection},
		{"zero seed_time", option.TaskOptions{SeedTime: algebraic.Some(algebraic.Zero[option.SeedTime]())}, option.ErrInvalidSeedTime},
		{"neg seed_ratio", option.TaskOptions{SeedRatio: algebraic.Some(-0.1)}, nil},
		{"nan seed_ratio", option.TaskOptions{SeedRatio: algebraic.Some(math.NaN())}, nil},
		{"inf seed_ratio", option.TaskOptions{SeedRatio: algebraic.Some(math.Inf(1))}, nil},
		{"neg max_tries", option.TaskOptions{MaxTries: algebraic.Some(-1)}, nil},
		{"high max_tries", option.TaskOptions{MaxTries: algebraic.Some(option.MaxTriesCap + 1)}, nil},
		{"neg retry_wait", option.TaskOptions{RetryWait: optDur(-time.Second)}, nil},
		{"high retry_wait", option.TaskOptions{RetryWait: optDur(option.MaxRetryWait + time.Second)}, nil},
		{"low timeout", option.TaskOptions{Timeout: optDur(500 * time.Millisecond)}, nil},
		{"high timeout", option.TaskOptions{Timeout: optDur(option.MaxTimeout + time.Second)}, nil},
		{"low connect_timeout", option.TaskOptions{ConnectTimeout: optDur(0)}, nil},
		{"high connect_timeout", option.TaskOptions{ConnectTimeout: optDur(option.MaxTimeout + time.Second)}, nil},
	}
	for _, tc := range badTasks {
		err := tc.opt.Validate()
		if !errors.Is(err, option.ErrInvalidOption) {
			t.Fatalf("%s: Validate = %v, want ErrInvalidOption", tc.name, err)
		}
		if tc.extraWant != nil && !errors.Is(err, tc.extraWant) {
			t.Fatalf("%s: Validate = %v, want %v", tc.name, err, tc.extraWant)
		}
		if _, rErr := option.Resolve(tc.opt, option.CategoryOptions{}, option.DomainOptions{}, option.DefaultGlobalOptions()); !errors.Is(rErr, option.ErrInvalidOption) {
			t.Fatalf("%s: Resolve = %v, want ErrInvalidOption", tc.name, rErr)
		}
	}

	if _, err := option.Resolve(
		option.TaskOptions{},
		option.CategoryOptions{Split: algebraic.Some(0)},
		option.DomainOptions{},
		option.DefaultGlobalOptions(),
	); !errors.Is(err, option.ErrInvalidOption) {
		t.Fatalf("Resolve must reject invalid CategoryOptions: %v", err)
	}
	if _, err := option.Resolve(
		option.TaskOptions{},
		option.CategoryOptions{},
		option.DomainOptions{ProxyOverride: algebraic.Some(algebraic.Zero[option.ProxyOverride]())},
		option.DefaultGlobalOptions(),
	); !errors.Is(err, option.ErrInvalidOption) || !errors.Is(err, option.ErrInvalidProxyOverride) {
		t.Fatalf("Resolve must reject invalid DomainOptions: %v", err)
	}

	badGlobal := option.DefaultGlobalOptions()
	badGlobal.MaxConcurrentDownloads = option.MaxConcurrentDownloadsCap + 1
	if _, err := option.Resolve(option.TaskOptions{}, option.CategoryOptions{}, option.DomainOptions{}, badGlobal); !errors.Is(err, option.ErrInvalidOption) {
		t.Fatalf("Resolve must reject invalid GlobalOptions: %v", err)
	}
}
