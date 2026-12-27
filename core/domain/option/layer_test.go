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
)

func mustRate(t *testing.T, raw string) option.ByteRate {
	t.Helper()
	r, err := option.ParseByteRate(raw)
	if err != nil {
		t.Fatalf("ParseByteRate(%q): %v", raw, err)
	}
	return r
}

func dur(d time.Duration) algebraic.Option[algebraic.Duration] {
	return algebraic.Some(algebraic.FromStdDuration(d))
}

func TestResolveDefaultsOnly(t *testing.T) {
	var empty option.OptionLayer
	if !empty.IsEmpty() || len(empty.SetKeys()) != 0 {
		t.Fatal("zero OptionLayer must be empty")
	}
	eff, err := option.ResolveEffectiveOptions(empty, empty, empty, empty, empty)
	if err != nil {
		t.Fatalf("ResolveEffectiveOptions(empty): %v", err)
	}
	if eff.Dir.IsSome() || eff.Out.IsSome() || eff.TempDir.IsSome() || eff.AllProxy.IsSome() || eff.Referer.IsSome() ||
		eff.Checksum.IsSome() || eff.SelectFile.IsSome() || eff.SeedTime.IsSome() {
		t.Fatalf("options without safe defaults must stay None: %+v", eff)
	}
	if eff.MaxConnectionPerServer != option.DefaultMaxConnectionPerServer || eff.Split != option.DefaultSplit ||
		eff.MinSplitSize.Bytes() != option.DefaultMinSplitSize || !eff.MaxDownloadLimit.IsUnlimited() ||
		!eff.MaxUploadLimit.IsUnlimited() ||
		eff.Header == nil || len(eff.Header) != 0 || eff.UserAgent != option.DefaultUserAgent ||
		eff.SeedRatio != option.DefaultSeedRatio || eff.MaxTries != option.DefaultMaxTries ||
		eff.RetryWait.Std() != option.DefaultRetryWait || eff.Timeout.Std() != option.DefaultTimeout ||
		eff.ConnectTimeout.Std() != option.DefaultConnectTimeout || !eff.LowestSpeedLimit.IsUnlimited() ||
		!eff.AutoFileRenaming || eff.AllowOverwrite || !eff.Continue || !eff.CheckCertificate || eff.SequentialDownload || eff.LegacyPassthrough == nil {
		t.Fatalf("built-in defaults mismatch: %+v", eff)
	}
	if err := option.BuiltinDefaults().ValidateGlobalScope(); err != nil {
		t.Fatalf("BuiltinDefaults must pass global scope validation: %v", err)
	}
	glob, err := option.ResolveEffectiveGlobalOptions(empty, empty, empty)
	if err != nil || !glob.MaxOverallDownloadLimit.IsUnlimited() || !glob.MaxOverallUploadLimit.IsUnlimited() ||
		glob.MaxConcurrentDownloads != option.DefaultMaxConcurrentDownloads {
		t.Fatalf("global defaults mismatch: %+v %v", glob, err)
	}
}

func TestResolveFiveLayerPrecedence(t *testing.T) {
	yaml := option.OptionLayer{
		Dir:                    algebraic.Some("/srv/yaml"),
		MaxDownloadLimit:       algebraic.Some(mustRate(t, "1M")),
		UserAgent:              algebraic.Some("yaml-agent"),
		Split:                  algebraic.Some(4),
		MaxConnectionPerServer: algebraic.Some(2),
		MaxConcurrentDownloads: algebraic.Some(2),
		LegacyPassthrough:      map[string]string{"enable-mmap": "true", "file-allocation": "prealloc", "disk-cache": "16M"},
	}
	globalDyn := option.OptionLayer{
		Dir:                     algebraic.Some("/srv/dyn"),
		Split:                   algebraic.Some(6),
		MaxConnectionPerServer:  algebraic.Some(4),
		MaxConcurrentDownloads:  algebraic.Some(3),
		MaxOverallDownloadLimit: algebraic.Some(mustRate(t, "8M")),
		LegacyPassthrough:       map[string]string{"file-allocation": "none", "disk-cache": "32M"},
	}
	envCli := option.OptionLayer{
		Dir:                    algebraic.Some("/srv/env"),
		Split:                  algebraic.Some(8),
		MaxConcurrentDownloads: algebraic.Some(6),
		LegacyPassthrough:      map[string]string{"file-allocation": "falloc"},
	}
	domain := option.OptionLayer{
		Header:   algebraic.Some([]string{"Referer: https://site.example/"}),
		AllProxy: algebraic.Some("socks5://proxy.lan:1080"),
	}
	taskLayer := option.OptionLayer{
		Dir:              algebraic.Some("/srv/task"),
		MaxDownloadLimit: algebraic.Some(option.UnlimitedByteRate()),
		Out:              algebraic.Some("file.iso"),
	}
	eff, err := option.ResolveEffectiveOptions(taskLayer, domain, globalDyn, envCli, yaml)
	if err != nil {
		t.Fatalf("ResolveEffectiveOptions: %v", err)
	}
	if d, _ := eff.Dir.Get(); d != "/srv/task" {
		t.Fatalf("dir precedence: %q", d)
	}
	if !eff.MaxDownloadLimit.IsUnlimited() {
		t.Fatal("task Some(0) unlimited must override yaml 1M (Some(0) must not collapse into None)")
	}
	if eff.Split != 8 || eff.MaxConnectionPerServer != 4 || eff.UserAgent != "yaml-agent" || eff.MaxTries != option.DefaultMaxTries {
		t.Fatalf("env/dyn/yaml/default precedence: split=%d maxConn=%d ua=%q maxTries=%d",
			eff.Split, eff.MaxConnectionPerServer, eff.UserAgent, eff.MaxTries)
	}
	if !slices.Equal(eff.Header, []string{"Referer: https://site.example/"}) {
		t.Fatalf("domain header: %v", eff.Header)
	}
	if p, _ := eff.AllProxy.Get(); p != "socks5://proxy.lan:1080" {
		t.Fatalf("domain proxy: %q", p)
	}
	if eff.LegacyPassthrough["file-allocation"] != "falloc" ||
		eff.LegacyPassthrough["disk-cache"] != "32M" ||
		eff.LegacyPassthrough["enable-mmap"] != "true" {
		t.Fatalf("passthrough merge: %v", eff.LegacyPassthrough)
	}

	noTaskLimit := taskLayer
	noTaskLimit.MaxDownloadLimit = algebraic.None[option.ByteRate]()
	eff2, err := option.ResolveEffectiveOptions(noTaskLimit, domain, globalDyn, envCli, yaml)
	if err != nil || eff2.MaxDownloadLimit.BytesPerSec() != 1<<20 {
		t.Fatalf("task None must fall through to yaml 1M: %v %v", eff2.MaxDownloadLimit, err)
	}

	glob, err := option.ResolveEffectiveGlobalOptions(globalDyn, envCli, yaml)
	if err != nil || glob.MaxConcurrentDownloads != 6 || glob.MaxOverallDownloadLimit.BytesPerSec() != 8<<20 || !glob.MaxOverallUploadLimit.IsUnlimited() {
		t.Fatalf("global precedence: %+v %v", glob, err)
	}
}

func TestResolveSixLayerOrderAndExplicitZero(t *testing.T) {
	var empty option.OptionLayer
	yaml := option.OptionLayer{Dir: algebraic.Some("/yaml"), MaxDownloadLimit: algebraic.Some(mustRate(t, "1M"))}
	dyn := option.OptionLayer{Dir: algebraic.Some("/dyn"), MaxDownloadLimit: algebraic.Some(mustRate(t, "2M"))}
	env := option.OptionLayer{Dir: algebraic.Some("/env"), MaxDownloadLimit: algebraic.Some(option.UnlimitedByteRate())}
	domain := option.OptionLayer{Dir: algebraic.Some("/domain"), MaxDownloadLimit: algebraic.Some(mustRate(t, "4M"))}
	taskLayer := option.OptionLayer{Dir: algebraic.Some("/task")}

	cases := []struct {
		name              string
		t, d, g, e, y     option.OptionLayer
		wantDir           string
		wantMaxDownload   int64
		wantMaxTriesValue int
	}{
		{"default", empty, empty, empty, empty, empty, "", 0, option.DefaultMaxTries},
		{"yaml>default", empty, empty, empty, empty, yaml, "/yaml", 1 << 20, option.DefaultMaxTries},
		{"globalDyn>yaml", empty, empty, dyn, empty, yaml, "/dyn", 2 << 20, option.DefaultMaxTries},
		{"envCli>globalDyn", empty, empty, dyn, env, yaml, "/env", 0, option.DefaultMaxTries},
		{"domain>envCli", empty, domain, dyn, env, yaml, "/domain", 4 << 20, option.DefaultMaxTries},
		{"task>domain", taskLayer, domain, dyn, env, yaml, "/task", 4 << 20, option.DefaultMaxTries},
	}
	for _, tc := range cases {
		eff, err := option.ResolveEffectiveOptions(tc.t, tc.d, tc.g, tc.e, tc.y)
		if err != nil {
			t.Fatalf("%s: ResolveEffectiveOptions: %v", tc.name, err)
		}
		if got := eff.Dir.OrElse(""); got != tc.wantDir || eff.MaxDownloadLimit.BytesPerSec() != tc.wantMaxDownload || eff.MaxTries != tc.wantMaxTriesValue {
			t.Fatalf("%s: got dir=%q dl=%d tries=%d, want dir=%q dl=%d tries=%d",
				tc.name, got, eff.MaxDownloadLimit.BytesPerSec(), eff.MaxTries, tc.wantDir, tc.wantMaxDownload, tc.wantMaxTriesValue)
		}
	}

	dynZero := option.OptionLayer{MaxOverallDownloadLimit: algebraic.Some(option.UnlimitedByteRate())}
	envZero := option.OptionLayer{MaxOverallDownloadLimit: algebraic.Some(option.UnlimitedByteRate())}
	yamlRate := option.OptionLayer{MaxOverallDownloadLimit: algebraic.Some(mustRate(t, "1M"))}
	dynRate := option.OptionLayer{MaxOverallDownloadLimit: algebraic.Some(mustRate(t, "2M"))}
	if g, err := option.ResolveEffectiveGlobalOptions(dynZero, empty, yamlRate); err != nil || !g.MaxOverallDownloadLimit.IsUnlimited() {
		t.Fatalf("globalDyn Some(0) must override yaml: %+v %v", g, err)
	}
	if g, err := option.ResolveEffectiveGlobalOptions(dynRate, envZero, yamlRate); err != nil || !g.MaxOverallDownloadLimit.IsUnlimited() {
		t.Fatalf("envCli Some(0) must override globalDyn: %+v %v", g, err)
	}
}

func TestResolveIsolatesCallerSlicesAndMaps(t *testing.T) {
	header := []string{"X-Trace: 1"}
	pass := map[string]string{"enable-mmap": "true"}
	taskLayer := option.OptionLayer{Header: algebraic.Some(header), LegacyPassthrough: pass}
	var empty option.OptionLayer
	eff, err := option.ResolveEffectiveOptions(taskLayer, empty, empty, empty, empty)
	if err != nil {
		t.Fatal(err)
	}
	eff.Header[0] = "mutated"
	eff.LegacyPassthrough["enable-mmap"] = "mutated"
	if header[0] != "X-Trace: 1" || pass["enable-mmap"] != "true" {
		t.Fatal("ResolveEffectiveOptions must not alias caller slices or maps")
	}
	clone := eff.Clone()
	clone.Header[0] = "again"
	clone.LegacyPassthrough["enable-mmap"] = "again"
	if eff.Header[0] != "mutated" || eff.LegacyPassthrough["enable-mmap"] != "mutated" {
		t.Fatal("EffectiveTaskOptions.Clone must deep copy")
	}
	layerClone := taskLayer.Clone()
	h, _ := layerClone.Header.Get()
	h[0] = "changed"
	layerClone.LegacyPassthrough["enable-mmap"] = "changed"
	if header[0] != "X-Trace: 1" || pass["enable-mmap"] != "true" {
		t.Fatal("OptionLayer.Clone must deep copy")
	}
}

func TestLayerJSONRoundTripPreservesNoneVersusZero(t *testing.T) {
	cs, err := option.ParseChecksum("sha-1=" + strings.Repeat("ab", 20))
	if err != nil {
		t.Fatal(err)
	}
	sel, err := option.ParseFileSelection("3,1-2")
	if err != nil {
		t.Fatal(err)
	}
	layer := option.OptionLayer{
		Out:              algebraic.Some("a.bin"),
		MaxDownloadLimit: algebraic.Some(option.UnlimitedByteRate()),
		MaxTries:         algebraic.Some(0),
		SeedRatio:        algebraic.Some(0.0),
		SeedTime:         dur(0),
		RetryWait:        dur(0),
		AllowOverwrite:   algebraic.Some(false),
		Header:           algebraic.Some([]string{}),
		AllProxy:         algebraic.Some(""),
		Checksum:         algebraic.Some(cs),
		SelectFile:       algebraic.Some(sel),
		LegacyPassthrough: map[string]string{
			"enable-mmap": "true",
		},
	}
	raw, err := jsonv2.Marshal(layer, jsonv2.Deterministic(true))
	if err != nil {
		t.Fatalf("Marshal layer: %v", err)
	}
	want := `{"out":"a.bin","max-download-limit":"0","header":[],"all-proxy":"",` +
		`"checksum":"sha-1=` + strings.Repeat("ab", 20) + `","select-file":"1-3","seed-ratio":0,"seed-time":"0s",` +
		`"max-tries":0,"retry-wait":"0s","allow-overwrite":false,"legacy-passthrough":{"enable-mmap":"true"}}`
	if string(raw) != want {
		t.Fatalf("layer JSON mismatch:\n got: %s\nwant: %s", raw, want)
	}
	var decoded option.OptionLayer
	if err := jsonv2.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("Unmarshal layer: %v", err)
	}
	if !slices.Equal(decoded.SetKeys(), layer.SetKeys()) {
		t.Fatalf("set keys changed: %v vs %v", decoded.SetKeys(), layer.SetKeys())
	}
	if decoded.MaxConnectionPerServer.IsSome() || decoded.Split.IsSome() || decoded.Dir.IsSome() {
		t.Fatal("None fields must stay None after round-trip")
	}
	again, err := jsonv2.Marshal(decoded, jsonv2.Deterministic(true))
	if err != nil || string(again) != string(raw) {
		t.Fatalf("layer JSON not stable: %s vs %s (%v)", again, raw, err)
	}
	var empty option.OptionLayer
	rawEmpty, err := jsonv2.Marshal(empty)
	if err != nil || string(rawEmpty) != `{}` {
		t.Fatalf("empty layer JSON = (%s, %v)", rawEmpty, err)
	}
}

func TestEffectiveJSONRoundTrip(t *testing.T) {
	taskLayer := option.OptionLayer{
		Out:              algebraic.Some("x.iso"),
		MaxDownloadLimit: algebraic.Some(mustRate(t, "500K")),
		SeedTime:         dur(0),
	}
	var empty option.OptionLayer
	eff, err := option.ResolveEffectiveOptions(taskLayer, empty, empty, empty, empty)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := jsonv2.Marshal(eff, jsonv2.Deterministic(true))
	if err != nil {
		t.Fatalf("Marshal effective: %v", err)
	}
	var decoded option.EffectiveTaskOptions
	if err := jsonv2.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("Unmarshal effective: %v", err)
	}
	again, err := jsonv2.Marshal(decoded, jsonv2.Deterministic(true))
	if err != nil || string(again) != string(raw) {
		t.Fatalf("effective JSON round-trip not lossless:\n%s\n%s (%v)", raw, again, err)
	}
	if !decoded.SeedTime.IsSome() || decoded.Dir.IsSome() || decoded.Referer.IsSome() {
		t.Fatal("Some(0s) seed-time must survive and None fields must stay None")
	}
	if strings.Contains(string(raw), `"dir"`) || !strings.Contains(string(raw), `"seed-time":"0s"`) {
		t.Fatalf("effective JSON None/Some encoding wrong: %s", raw)
	}
}

func TestLayerValidationRejectsBadValues(t *testing.T) {
	cases := map[string]option.OptionLayer{
		"empty dir":          {Dir: algebraic.Some("")},
		"nul out":            {Out: algebraic.Some("a\x00b")},
		"conn zero":          {MaxConnectionPerServer: algebraic.Some(0)},
		"conn too high":      {MaxConnectionPerServer: algebraic.Some(option.MaxConnectionsPerServer + 1)},
		"split zero":         {Split: algebraic.Some(0)},
		"min split small":    {MinSplitSize: algebraic.Some(mustSize(t, "512K"))},
		"min split big":      {MinSplitSize: algebraic.Some(mustSize(t, "2G"))},
		"concurrent zero":    {MaxConcurrentDownloads: algebraic.Some(0)},
		"header injection":   {Header: algebraic.Some([]string{"X-A: 1\r\nX-B: 2"})},
		"header no colon":    {Header: algebraic.Some([]string{"novalue"})},
		"header bad name":    {Header: algebraic.Some([]string{"Bad Name: v"})},
		"ua newline":         {UserAgent: algebraic.Some("ua\n")},
		"referer too long":   {Referer: algebraic.Some(strings.Repeat("a", 5000))},
		"zero checksum":      {Checksum: algebraic.Some(algebraic.Zero[option.Checksum]())},
		"zero selection":     {SelectFile: algebraic.Some(algebraic.Zero[option.FileSelection]())},
		"seed ratio neg":     {SeedRatio: algebraic.Some(-0.1)},
		"seed ratio nan":     {SeedRatio: algebraic.Some(math.NaN())},
		"seed ratio inf":     {SeedRatio: algebraic.Some(math.Inf(1))},
		"seed time neg":      {SeedTime: dur(-time.Second)},
		"max tries neg":      {MaxTries: algebraic.Some(-1)},
		"retry wait big":     {RetryWait: dur(601 * time.Second)},
		"timeout zero":       {Timeout: dur(0)},
		"connect timeout":    {ConnectTimeout: dur(time.Hour)},
		"passthrough upper":  {LegacyPassthrough: map[string]string{"Enable-Mmap": "1"}},
		"passthrough first":  {LegacyPassthrough: map[string]string{"split": "5"}},
		"passthrough secret": {LegacyPassthrough: map[string]string{"rpc-secret": "s3cr3t"}},
		"passthrough nul":    {LegacyPassthrough: map[string]string{"enable-mmap": "a\x00"}},
		"passthrough empty":  {LegacyPassthrough: map[string]string{"": "x"}},
		"passthrough dash":   {LegacyPassthrough: map[string]string{"-x": "x"}},
	}
	var empty option.OptionLayer
	for name, layer := range cases {
		err := layer.Validate()
		if !errors.Is(err, option.ErrInvalidOption) && !errors.Is(err, option.ErrForbiddenPassthroughKey) {
			t.Fatalf("%s: Validate() = %v, want ErrInvalidOption/ErrForbiddenPassthroughKey", name, err)
		}
		if _, rErr := option.ResolveEffectiveOptions(layer, empty, empty, empty, empty); rErr == nil {
			t.Fatalf("%s: ResolveEffectiveOptions must fail closed", name)
		}
	}
	tooMany := make(map[string]string)
	for i := range 600 {
		tooMany["k"+strings.Repeat("x", i%50)+string(rune('a'+i%26))+string(rune('a'+i/26))] = "v"
	}
	if err := (option.OptionLayer{LegacyPassthrough: tooMany}).Validate(); !errors.Is(err, option.ErrForbiddenPassthroughKey) {
		t.Fatalf("too many passthrough entries = %v", err)
	}
	if err := (option.OptionLayer{AllProxy: algebraic.Some(""), Referer: algebraic.Some("*")}).Validate(); err != nil {
		t.Fatalf("empty all-proxy and '*' referer must be allowed: %v", err)
	}
}

func mustSize(t *testing.T, raw string) option.ByteSize {
	t.Helper()
	s, err := option.ParseByteSize(raw)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestScopeValidation(t *testing.T) {
	var empty option.OptionLayer
	globalOnly := option.OptionLayer{MaxOverallDownloadLimit: algebraic.Some(mustRate(t, "1M"))}
	globalUpload := option.OptionLayer{MaxOverallUploadLimit: algebraic.Some(mustRate(t, "512K"))}
	concurrent := option.OptionLayer{MaxConcurrentDownloads: algebraic.Some(2)}
	for _, l := range []option.OptionLayer{globalOnly, globalUpload, concurrent} {
		if err := l.ValidateTaskScope(); !errors.Is(err, option.ErrOptionScope) {
			t.Fatalf("ValidateTaskScope must reject global-only options: %v", err)
		}
		if _, err := option.ResolveEffectiveOptions(l, empty, empty, empty, empty); !errors.Is(err, option.ErrOptionScope) {
			t.Fatalf("task layer with global-only option = %v", err)
		}
		if _, err := option.ResolveEffectiveOptions(empty, l, empty, empty, empty); !errors.Is(err, option.ErrOptionScope) {
			t.Fatalf("domain layer with global-only option = %v", err)
		}
		if err := l.ValidateGlobalScope(); err != nil {
			t.Fatalf("global-only option must pass global scope: %v", err)
		}
	}
	cs, _ := option.ParseChecksum("md5=" + strings.Repeat("a", 32))
	sel, _ := option.ParseFileSelection("1")
	for _, l := range []option.OptionLayer{
		{Out: algebraic.Some("f")}, {Checksum: algebraic.Some(cs)}, {SelectFile: algebraic.Some(sel)},
	} {
		if err := l.ValidateGlobalScope(); !errors.Is(err, option.ErrOptionScope) {
			t.Fatalf("ValidateGlobalScope must reject task-only options: %v", err)
		}
		for i := range 3 {
			layers := [3]option.OptionLayer{}
			layers[i] = l
			if _, err := option.ResolveEffectiveOptions(empty, empty, layers[0], layers[1], layers[2]); !errors.Is(err, option.ErrOptionScope) {
				t.Fatalf("global layer %d with task-only option = %v", i, err)
			}
			if _, err := option.ResolveEffectiveGlobalOptions(layers[0], layers[1], layers[2]); !errors.Is(err, option.ErrOptionScope) {
				t.Fatalf("ResolveEffectiveGlobalOptions layer %d with task-only option = %v", i, err)
			}
		}
		if err := l.ValidateTaskScope(); err != nil {
			t.Fatalf("task-only option must pass task scope: %v", err)
		}
	}
}

func TestRedactedLayerAndEffectiveOptions(t *testing.T) {
	layer := option.OptionLayer{
		Header:   algebraic.Some([]string{"Authorization: Bearer topsecret", "Cookie: sid=abc", "X-Trace: 1"}),
		AllProxy: algebraic.Some("http://alice:hunter2@proxy.lan:3128"),
		Referer:  algebraic.Some("https://site.example/?token=tok123"),
		LegacyPassthrough: map[string]string{
			"http-passwd": "pw999",
			"http-user":   "alice",
			"bt-tracker":  "https://pt.example/announce?passkey=ptkey77",
			"enable-mmap": "true",
		},
	}
	red := layer.Redacted()
	raw, err := jsonv2.Marshal(red, jsonv2.Deterministic(true))
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"topsecret", "sid=abc", "hunter2", "tok123", "pw999", "alice", "ptkey77"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("OptionLayer.Redacted leaked %q: %s", secret, raw)
		}
	}
	if !strings.Contains(string(raw), "X-Trace: 1") || red.LegacyPassthrough["enable-mmap"] != "true" {
		t.Fatalf("OptionLayer.Redacted removed non-sensitive data: %s", raw)
	}
	if h, _ := layer.Header.Get(); h[0] != "Authorization: Bearer topsecret" || layer.LegacyPassthrough["http-passwd"] != "pw999" {
		t.Fatal("OptionLayer.Redacted must not mutate the original layer")
	}

	validTask := option.OptionLayer{
		Header:   algebraic.Some([]string{"Authorization: Bearer effsecret", "X-Api-Key: effkey", "User-Agent: custom"}),
		AllProxy: algebraic.Some("socks5://bob:effpass@127.0.0.1:1080"),
		Referer:  algebraic.Some("https://dl.example/p?passkey=effptkey"),
		LegacyPassthrough: map[string]string{
			"bt-tracker":  "https://pt.example/announce?passkey=trackersec",
			"enable-mmap": "true",
		},
	}
	var empty option.OptionLayer
	eff, err := option.ResolveEffectiveOptions(validTask, empty, empty, empty, empty)
	if err != nil {
		t.Fatalf("ResolveEffectiveOptions: %v", err)
	}
	effRed := eff.Redacted()
	effRaw, err := jsonv2.Marshal(effRed, jsonv2.Deterministic(true))
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"effsecret", "effkey", "bob", "effpass", "effptkey", "trackersec"} {
		if strings.Contains(string(effRaw), secret) {
			t.Fatalf("EffectiveTaskOptions.Redacted leaked %q: %s", secret, effRaw)
		}
	}
	if effRed.LegacyPassthrough["enable-mmap"] != "true" || effRed.Header[2] != "User-Agent: custom" {
		t.Fatalf("EffectiveTaskOptions.Redacted corrupted non-sensitive data: %s", effRaw)
	}
	if eff.Header[0] != "Authorization: Bearer effsecret" {
		t.Fatal("EffectiveTaskOptions.Redacted mutated original Header slice")
	}

	glob, err := option.ResolveEffectiveGlobalOptions(
		option.GlobalOptionLayer{MaxConcurrentDownloads: algebraic.Some(8)}, empty, empty,
	)
	if err != nil {
		t.Fatalf("ResolveEffectiveGlobalOptions: %v", err)
	}
	if globRed := glob.Redacted(); globRed != glob {
		t.Fatalf("EffectiveGlobalOptions.Redacted = %+v, want %+v", globRed, glob)
	}
	if len(option.FirstClassKeys()) != 29 {
		t.Fatalf("FirstClassKeys len = %d", len(option.FirstClassKeys()))
	}
	for _, k := range option.FirstClassKeys() {
		if !option.IsFirstClassKey(k) {
			t.Fatalf("IsFirstClassKey(%q) = false, want true", k)
		}
	}
	if option.IsFirstClassKey("enable-mmap") || option.IsFirstClassKey("") {
		t.Fatal("IsFirstClassKey must return false for non-first-class keys")
	}
}

func TestLegacyPassthroughRejectsCredentialKeys(t *testing.T) {
	forbidden := []string{
		"rpc-secret", "rpc-user", "rpc-passwd", "rpc-private-key", "rpc-certificate", "rpc-listen-port",
		"http-passwd", "ftp-passwd", "all-proxy-passwd", "http-proxy-passwd", "https-proxy-passwd", "ftp-proxy-passwd",
		"http-user", "ftp-user", "all-proxy-user", "https-proxy-user",
		"client-password", "client-secret", "auth-token", "access-token", "bt-passkey",
		"private-key", "api-key", "client-key", "cookie", "proxy-authorization", "credential",
	}
	for _, k := range forbidden {
		layer := option.OptionLayer{LegacyPassthrough: map[string]string{k: "val"}}
		if err := layer.Validate(); !errors.Is(err, option.ErrForbiddenPassthroughKey) {
			t.Fatalf("Validate(%q) = %v, want ErrForbiddenPassthroughKey", k, err)
		}
		if err := layer.ValidateTaskScope(); !errors.Is(err, option.ErrForbiddenPassthroughKey) {
			t.Fatalf("ValidateTaskScope(%q) = %v, want ErrForbiddenPassthroughKey", k, err)
		}
		if err := layer.ValidateGlobalScope(); !errors.Is(err, option.ErrForbiddenPassthroughKey) {
			t.Fatalf("ValidateGlobalScope(%q) = %v, want ErrForbiddenPassthroughKey", k, err)
		}
	}
	allowed := []string{
		"enable-mmap", "file-allocation", "disk-cache", "bt-tracker",
		"http-auth-challenge",
	}
	for _, k := range allowed {
		layer := option.OptionLayer{LegacyPassthrough: map[string]string{k: "true"}}
		if err := layer.Validate(); err != nil {
			t.Fatalf("Validate(%q) unexpectedly failed: %v", k, err)
		}
	}
}

func TestReadOnlyRuntimeKeysAndPassthroughRejection(t *testing.T) {
	want := []string{
		"bt-enable-lpd",
		"enable-dht",
		"enable-peer-exchange",
		"listen-port",
		"log-level",
		"no-proxy",
		"peer-agent",
		"peer-id-prefix",
	}
	got := option.ReadOnlyRuntimeKeys()
	if !slices.Equal(got, want) {
		t.Fatalf("ReadOnlyRuntimeKeys() = %v, want %v", got, want)
	}
	if !slices.IsSorted(got) {
		t.Fatalf("ReadOnlyRuntimeKeys() must be sorted: %v", got)
	}
	got[0] = "mutated"
	if !slices.Equal(option.ReadOnlyRuntimeKeys(), want) {
		t.Fatal("ReadOnlyRuntimeKeys() aliased internal storage")
	}

	for _, k := range want {
		if !option.IsReadOnlyRuntimeKey(k) {
			t.Fatalf("IsReadOnlyRuntimeKey(%q) = false, want true", k)
		}
		if option.IsFirstClassKey(k) {
			t.Fatalf("read-only key %q must not overlap FirstClassKeys", k)
		}
		layer := option.OptionLayer{LegacyPassthrough: map[string]string{k: "val"}}
		for scope, err := range map[string]error{
			"Validate":            layer.Validate(),
			"ValidateTaskScope":   layer.ValidateTaskScope(),
			"ValidateGlobalScope": layer.ValidateGlobalScope(),
		} {
			if !errors.Is(err, option.ErrInvalidOption) {
				t.Fatalf("%s(%q) = %v, want ErrInvalidOption", scope, k, err)
			}
			if !strings.Contains(err.Error(), "read-only at runtime; configure via YAML") {
				t.Fatalf("%s(%q) message = %q, want read-only guidance", scope, k, err.Error())
			}
		}
	}

	if option.IsReadOnlyRuntimeKey("enable-mmap") || option.IsReadOnlyRuntimeKey("") {
		t.Fatal("IsReadOnlyRuntimeKey returned true for non-read-only key")
	}
	for _, k := range option.FirstClassKeys() {
		if option.IsReadOnlyRuntimeKey(k) {
			t.Fatalf("first-class key %q must not be marked read-only", k)
		}
	}
}

func TestCheckCertificateFirstClassOption(t *testing.T) {
	passLayer := option.OptionLayer{LegacyPassthrough: map[string]string{option.KeyCheckCertificate: "false"}}
	if err := passLayer.Validate(); !errors.Is(err, option.ErrForbiddenPassthroughKey) {
		t.Fatalf("LegacyPassthrough[check-certificate] = %v, want ErrForbiddenPassthroughKey", err)
	}

	disableLayer := option.OptionLayer{CheckCertificate: algebraic.Some(false)}
	if err := disableLayer.ValidateTaskScope(); err != nil {
		t.Fatalf("ValidateTaskScope(CheckCertificate=false): %v", err)
	}
	if err := disableLayer.ValidateGlobalScope(); err != nil {
		t.Fatalf("ValidateGlobalScope(CheckCertificate=false): %v", err)
	}
	if !slices.Equal(disableLayer.SetKeys(), []string{option.KeyCheckCertificate}) {
		t.Fatalf("SetKeys = %v, want [%s]", disableLayer.SetKeys(), option.KeyCheckCertificate)
	}

	var empty option.OptionLayer
	effGlobalOff, err := option.ResolveEffectiveOptions(empty, empty, disableLayer, empty, empty)
	if err != nil || effGlobalOff.CheckCertificate {
		t.Fatalf("global CheckCertificate=false resolution = (%v, %v), want (false, nil)", effGlobalOff.CheckCertificate, err)
	}
	enableLayer := option.OptionLayer{CheckCertificate: algebraic.Some(true)}
	effTaskOn, err := option.ResolveEffectiveOptions(enableLayer, empty, disableLayer, empty, empty)
	if err != nil || !effTaskOn.CheckCertificate {
		t.Fatalf("task CheckCertificate=true must override global false = (%v, %v)", effTaskOn.CheckCertificate, err)
	}

	raw, err := jsonv2.Marshal(disableLayer, jsonv2.Deterministic(true))
	if err != nil || string(raw) != `{"check-certificate":false}` {
		t.Fatalf("Marshal CheckCertificate=false = (%s, %v)", raw, err)
	}
	var decoded option.OptionLayer
	if err := jsonv2.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("Unmarshal CheckCertificate=false: %v", err)
	}
	if v, ok := decoded.CheckCertificate.Get(); !ok || v {
		t.Fatalf("decoded CheckCertificate = (%v, %v), want (false, true)", v, ok)
	}
}

func TestSequentialDownloadFirstClassOption(t *testing.T) {
	passLayer := option.OptionLayer{LegacyPassthrough: map[string]string{option.KeySequentialDownload: "true"}}
	if err := passLayer.Validate(); !errors.Is(err, option.ErrForbiddenPassthroughKey) {
		t.Fatalf("LegacyPassthrough[bt-sequential] = %v, want ErrForbiddenPassthroughKey", err)
	}

	enableLayer := option.OptionLayer{SequentialDownload: algebraic.Some(true)}
	if err := enableLayer.ValidateTaskScope(); err != nil {
		t.Fatalf("ValidateTaskScope(SequentialDownload=true): %v", err)
	}
	if err := enableLayer.ValidateGlobalScope(); err != nil {
		t.Fatalf("ValidateGlobalScope(SequentialDownload=true): %v", err)
	}
	if !slices.Equal(enableLayer.SetKeys(), []string{option.KeySequentialDownload}) {
		t.Fatalf("SetKeys = %v, want [%s]", enableLayer.SetKeys(), option.KeySequentialDownload)
	}

	var empty option.OptionLayer
	effGlobalOn, err := option.ResolveEffectiveOptions(empty, empty, enableLayer, empty, empty)
	if err != nil || !effGlobalOn.SequentialDownload {
		t.Fatalf("global SequentialDownload=true resolution = (%v, %v), want (true, nil)", effGlobalOn.SequentialDownload, err)
	}
	disableLayer := option.OptionLayer{SequentialDownload: algebraic.Some(false)}
	effTaskOff, err := option.ResolveEffectiveOptions(disableLayer, empty, enableLayer, empty, empty)
	if err != nil || effTaskOff.SequentialDownload {
		t.Fatalf("task SequentialDownload=false must override global true = (%v, %v)", effTaskOff.SequentialDownload, err)
	}

	rawFalse, err := jsonv2.Marshal(disableLayer, jsonv2.Deterministic(true))
	if err != nil || string(rawFalse) != `{"bt-sequential":false}` {
		t.Fatalf("Marshal SequentialDownload=false = (%s, %v)", rawFalse, err)
	}
	rawTrue, err := jsonv2.Marshal(enableLayer, jsonv2.Deterministic(true))
	if err != nil || string(rawTrue) != `{"bt-sequential":true}` {
		t.Fatalf("Marshal SequentialDownload=true = (%s, %v)", rawTrue, err)
	}
	var decoded option.OptionLayer
	if err := jsonv2.Unmarshal(rawTrue, &decoded); err != nil {
		t.Fatalf("Unmarshal SequentialDownload=true: %v", err)
	}
	if v, ok := decoded.SequentialDownload.Get(); !ok || !v {
		t.Fatalf("decoded SequentialDownload = (%v, %v), want (true, true)", v, ok)
	}
}

func TestUploadLimitFirstClassOptions(t *testing.T) {
	for _, k := range []string{option.KeyMaxUploadLimit, option.KeyMaxOverallUploadLimit} {
		passLayer := option.OptionLayer{LegacyPassthrough: map[string]string{k: "1M"}}
		if err := passLayer.Validate(); !errors.Is(err, option.ErrForbiddenPassthroughKey) {
			t.Fatalf("LegacyPassthrough[%s] = %v, want ErrForbiddenPassthroughKey", k, err)
		}
	}

	taskUL := option.OptionLayer{MaxUploadLimit: algebraic.Some(mustRate(t, "256K"))}
	if err := taskUL.ValidateTaskScope(); err != nil {
		t.Fatalf("ValidateTaskScope(MaxUploadLimit): %v", err)
	}
	if err := taskUL.ValidateGlobalScope(); err != nil {
		t.Fatalf("ValidateGlobalScope(MaxUploadLimit): %v", err)
	}
	if !slices.Equal(taskUL.SetKeys(), []string{option.KeyMaxUploadLimit}) {
		t.Fatalf("SetKeys = %v, want [%s]", taskUL.SetKeys(), option.KeyMaxUploadLimit)
	}

	var empty option.OptionLayer
	globalUL := option.OptionLayer{
		MaxUploadLimit:        algebraic.Some(mustRate(t, "512K")),
		MaxOverallUploadLimit: algebraic.Some(mustRate(t, "2M")),
	}
	effGlobal, err := option.ResolveEffectiveOptions(empty, empty, globalUL, empty, empty)
	if err != nil || effGlobal.MaxUploadLimit.BytesPerSec() != 512<<10 {
		t.Fatalf("global MaxUploadLimit resolution = (%v, %v), want 512K", effGlobal.MaxUploadLimit, err)
	}
	taskUnlimited := option.OptionLayer{MaxUploadLimit: algebraic.Some(option.UnlimitedByteRate())}
	effOverride, err := option.ResolveEffectiveOptions(taskUnlimited, empty, globalUL, empty, empty)
	if err != nil || !effOverride.MaxUploadLimit.IsUnlimited() {
		t.Fatalf("task Some(0) MaxUploadLimit must override global 512K = (%v, %v)", effOverride.MaxUploadLimit, err)
	}

	yamlUL := option.OptionLayer{MaxOverallUploadLimit: algebraic.Some(mustRate(t, "1M"))}
	globDynZero := option.OptionLayer{MaxOverallUploadLimit: algebraic.Some(option.UnlimitedByteRate())}
	envUL := option.OptionLayer{MaxOverallUploadLimit: algebraic.Some(mustRate(t, "4M"))}
	envZero := option.OptionLayer{MaxOverallUploadLimit: algebraic.Some(option.UnlimitedByteRate())}
	globRes1, err := option.ResolveEffectiveGlobalOptions(globalUL, empty, yamlUL)
	if err != nil || globRes1.MaxOverallUploadLimit.BytesPerSec() != 2<<20 {
		t.Fatalf("ResolveEffectiveGlobalOptions(2M) = (%+v, %v)", globRes1, err)
	}
	globRes2, err := option.ResolveEffectiveGlobalOptions(globDynZero, empty, yamlUL)
	if err != nil || !globRes2.MaxOverallUploadLimit.IsUnlimited() {
		t.Fatalf("ResolveEffectiveGlobalOptions(Some(0)) = (%+v, %v)", globRes2, err)
	}
	if globRes3, err := option.ResolveEffectiveGlobalOptions(globalUL, envUL, yamlUL); err != nil || globRes3.MaxOverallUploadLimit.BytesPerSec() != 4<<20 {
		t.Fatalf("ResolveEffectiveGlobalOptions(env 4M > dyn 2M) = (%+v, %v)", globRes3, err)
	}
	if globRes4, err := option.ResolveEffectiveGlobalOptions(globalUL, envZero, yamlUL); err != nil || !globRes4.MaxOverallUploadLimit.IsUnlimited() {
		t.Fatalf("ResolveEffectiveGlobalOptions(env Some(0) > dyn 2M) = (%+v, %v)", globRes4, err)
	}

	raw, err := jsonv2.Marshal(globalUL, jsonv2.Deterministic(true))
	if err != nil || string(raw) != `{"max-upload-limit":"524288","max-overall-upload-limit":"2097152"}` {
		t.Fatalf("Marshal upload limits = (%s, %v)", raw, err)
	}
	var decoded option.OptionLayer
	if err := jsonv2.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("Unmarshal upload limits: %v", err)
	}
	if !slices.Equal(decoded.SetKeys(), []string{option.KeyMaxUploadLimit, option.KeyMaxOverallUploadLimit}) {
		t.Fatalf("decoded SetKeys = %v", decoded.SetKeys())
	}
}

func TestCategoryScopeKeysAndValidation(t *testing.T) {
	catKeys := option.CategoryScopeKeys()
	if len(catKeys) != 23 {
		t.Fatalf("CategoryScopeKeys len = %d, want 23", len(catKeys))
	}
	catKeysCopy := slices.Clone(catKeys)
	catKeys[0] = "mutated"
	if !slices.Equal(option.CategoryScopeKeys(), catKeysCopy) {
		t.Fatal("CategoryScopeKeys aliased internal storage")
	}
	catKeys = option.CategoryScopeKeys()

	excluded := []string{
		option.KeyMaxOverallDownloadLimit,
		option.KeyMaxOverallUploadLimit,
		option.KeyMaxConcurrentDownloads,
		option.KeyOut,
		option.KeyChecksum,
		option.KeySelectFile,
	}
	var expectedInOrder []string
	for _, k := range option.FirstClassKeys() {
		if slices.Contains(excluded, k) {
			if option.IsCategoryScopeKey(k) {
				t.Fatalf("excluded key %q reported as category-scope key", k)
			}
			continue
		}
		if !option.IsCategoryScopeKey(k) {
			t.Fatalf("allowed key %q not reported as category-scope key", k)
		}
		expectedInOrder = append(expectedInOrder, k)
	}
	if !slices.Equal(catKeys, expectedInOrder) {
		t.Fatalf("CategoryScopeKeys order mismatch:\n got: %v\nwant: %v", catKeys, expectedInOrder)
	}
	if option.IsCategoryScopeKey("") || option.IsCategoryScopeKey("enable-mmap") {
		t.Fatal("IsCategoryScopeKey must reject unknown/empty keys")
	}

	validCat := option.CategoryOptionLayer{
		Dir:                    algebraic.Some("movies/4k"),
		TempDir:                algebraic.Some("/ssd/tmp"),
		MaxConnectionPerServer: algebraic.Some(8),
		Split:                  algebraic.Some(8),
		MinSplitSize:           algebraic.Some(mustSize(t, "4M")),
		MaxDownloadLimit:       algebraic.Some(option.UnlimitedByteRate()),
		MaxUploadLimit:         algebraic.Some(option.UnlimitedByteRate()),
		Header:                 algebraic.Some([]string{"X-Cat: 1"}),
		AllProxy:               algebraic.Some("socks5://127.0.0.1:1080"),
		UserAgent:              algebraic.Some("cat-ua"),
		Referer:                algebraic.Some("https://cat.example/"),
		SeedRatio:              algebraic.Some(0.0),
		SeedTime:               dur(0),
		MaxTries:               algebraic.Some(0),
		RetryWait:              dur(0),
		Timeout:                dur(30 * time.Second),
		ConnectTimeout:         dur(15 * time.Second),
		LowestSpeedLimit:       algebraic.Some(option.UnlimitedByteRate()),
		AutoFileRenaming:       algebraic.Some(false),
		AllowOverwrite:         algebraic.Some(true),
		Continue:               algebraic.Some(false),
		CheckCertificate:       algebraic.Some(false),
		SequentialDownload:     algebraic.Some(true),
		LegacyPassthrough:      map[string]string{"enable-mmap": "true"},
	}
	if err := validCat.ValidateCategoryScope(); err != nil {
		t.Fatalf("valid CategoryOptionLayer rejected: %v", err)
	}

	cs, _ := option.ParseChecksum("md5=" + strings.Repeat("a", 32))
	sel, _ := option.ParseFileSelection("1")
	rejectedScope := []option.CategoryOptionLayer{
		{MaxOverallDownloadLimit: algebraic.Some(mustRate(t, "1M"))},
		{MaxOverallUploadLimit: algebraic.Some(mustRate(t, "1M"))},
		{MaxConcurrentDownloads: algebraic.Some(2)},
		{Out: algebraic.Some("f.bin")},
		{Checksum: algebraic.Some(cs)},
		{SelectFile: algebraic.Some(sel)},
	}
	var empty option.OptionLayer
	for i, l := range rejectedScope {
		if err := l.ValidateCategoryScope(); !errors.Is(err, option.ErrOptionScope) {
			t.Fatalf("rejectedScope[%d] ValidateCategoryScope = %v, want ErrOptionScope", i, err)
		}
		if _, err := option.ResolveEffectiveOptionsWithCategory(empty, l, empty, empty, empty, empty); !errors.Is(err, option.ErrOptionScope) {
			t.Fatalf("rejectedScope[%d] ResolveEffectiveOptionsWithCategory = %v, want ErrOptionScope", i, err)
		}
	}

	if err := (option.CategoryOptionLayer{SeedRatio: algebraic.Some(-0.5)}).ValidateCategoryScope(); !errors.Is(err, option.ErrInvalidOption) {
		t.Fatalf("negative SeedRatio = %v, want ErrInvalidOption", err)
	}
	if err := (option.CategoryOptionLayer{LegacyPassthrough: map[string]string{"rpc-secret": "s"}}).ValidateCategoryScope(); !errors.Is(err, option.ErrForbiddenPassthroughKey) {
		t.Fatalf("forbidden passthrough = %v, want ErrForbiddenPassthroughKey", err)
	}
	if err := (option.CategoryOptionLayer{LegacyPassthrough: map[string]string{"listen-port": "6881"}}).ValidateCategoryScope(); !errors.Is(err, option.ErrInvalidOption) {
		t.Fatalf("read-only runtime key = %v, want ErrInvalidOption", err)
	}
}

func TestResolveEffectiveOptionsWithCategoryPrecedence(t *testing.T) {
	var empty option.OptionLayer
	yaml := option.OptionLayer{
		Dir:                algebraic.Some("/yaml"),
		MaxDownloadLimit:   algebraic.Some(mustRate(t, "1M")),
		SeedRatio:          algebraic.Some(1.5),
		SequentialDownload: algebraic.Some(true),
		LegacyPassthrough:  map[string]string{"enable-mmap": "yaml", "disk-cache": "16M"},
	}
	dyn := option.OptionLayer{
		Dir:               algebraic.Some("/dyn"),
		MaxDownloadLimit:  algebraic.Some(mustRate(t, "2M")),
		LegacyPassthrough: map[string]string{"enable-mmap": "dyn"},
	}
	env := option.OptionLayer{
		Dir:               algebraic.Some("/env"),
		MaxDownloadLimit:  algebraic.Some(mustRate(t, "3M")),
		MaxUploadLimit:    algebraic.Some(mustRate(t, "512K")),
		SeedRatio:         algebraic.Some(2.0),
		LegacyPassthrough: map[string]string{"enable-mmap": "env"},
	}
	domain := option.OptionLayer{
		Dir:               algebraic.Some("/domain"),
		MaxDownloadLimit:  algebraic.Some(mustRate(t, "4M")),
		UserAgent:         algebraic.Some("domain-ua"),
		LegacyPassthrough: map[string]string{"enable-mmap": "domain"},
	}
	category := option.CategoryOptionLayer{
		Dir:                algebraic.Some("/category"),
		MaxDownloadLimit:   algebraic.Some(option.UnlimitedByteRate()),
		MaxUploadLimit:     algebraic.Some(option.UnlimitedByteRate()),
		SeedRatio:          algebraic.Some(0.0),
		SequentialDownload: algebraic.Some(false),
		LegacyPassthrough:  map[string]string{"enable-mmap": "category"},
	}
	taskLayer := option.OptionLayer{
		Dir:               algebraic.Some("/task"),
		LegacyPassthrough: map[string]string{"enable-mmap": "task"},
	}

	effCat, err := option.ResolveEffectiveOptionsWithCategory(empty, category, domain, dyn, env, yaml)
	if err != nil {
		t.Fatalf("ResolveEffectiveOptionsWithCategory(category): %v", err)
	}
	if effCat.Dir.OrElse("") != "/category" {
		t.Fatalf("category Dir must beat domain/envCli: got %q", effCat.Dir.OrElse(""))
	}
	if !effCat.MaxDownloadLimit.IsUnlimited() || !effCat.MaxUploadLimit.IsUnlimited() {
		t.Fatalf("category explicit Some(0) limits must override lower non-zero limits: dl=%v ul=%v", effCat.MaxDownloadLimit, effCat.MaxUploadLimit)
	}
	if effCat.SeedRatio != 0.0 || effCat.SequentialDownload {
		t.Fatalf("category explicit zero/false must override lower layers: ratio=%v seq=%v", effCat.SeedRatio, effCat.SequentialDownload)
	}
	if effCat.UserAgent != "domain-ua" {
		t.Fatalf("category None UserAgent must fall through to domain: got %q", effCat.UserAgent)
	}
	if effCat.LegacyPassthrough["enable-mmap"] != "category" || effCat.LegacyPassthrough["disk-cache"] != "16M" {
		t.Fatalf("category passthrough merge mismatch: %v", effCat.LegacyPassthrough)
	}

	effTask, err := option.ResolveEffectiveOptionsWithCategory(taskLayer, category, domain, dyn, env, yaml)
	if err != nil {
		t.Fatalf("ResolveEffectiveOptionsWithCategory(task+category): %v", err)
	}
	if effTask.Dir.OrElse("") != "/task" {
		t.Fatalf("task Dir must beat category: got %q", effTask.Dir.OrElse(""))
	}
	if !effTask.MaxDownloadLimit.IsUnlimited() || effTask.SeedRatio != 0.0 {
		t.Fatalf("task None must fall through to category explicit zeros: dl=%v ratio=%v", effTask.MaxDownloadLimit, effTask.SeedRatio)
	}
	if effTask.LegacyPassthrough["enable-mmap"] != "task" {
		t.Fatalf("task passthrough must beat category: %v", effTask.LegacyPassthrough)
	}

	effLegacy, err := option.ResolveEffectiveOptions(taskLayer, domain, dyn, env, yaml)
	if err != nil {
		t.Fatalf("ResolveEffectiveOptions: %v", err)
	}
	effWithEmptyCat, err := option.ResolveEffectiveOptionsWithCategory(taskLayer, empty, domain, dyn, env, yaml)
	if err != nil {
		t.Fatalf("ResolveEffectiveOptionsWithCategory(empty): %v", err)
	}
	rawLegacy, _ := jsonv2.Marshal(effLegacy, jsonv2.Deterministic(true))
	rawEmptyCat, _ := jsonv2.Marshal(effWithEmptyCat, jsonv2.Deterministic(true))
	if string(rawLegacy) != string(rawEmptyCat) {
		t.Fatalf("ResolveEffectiveOptions != ResolveEffectiveOptionsWithCategory(empty):\n%s\nvs\n%s", rawLegacy, rawEmptyCat)
	}
}

func TestNormalizeKey(t *testing.T) {
	for _, key := range option.FirstClassKeys() {
		if got := option.NormalizeKey("  " + key + "  "); got != key {
			t.Errorf("NormalizeKey(%q) = %q, want %q", "  "+key+"  ", got, key)
		}
		snake := strings.ReplaceAll(key, "-", "_")
		if got := option.NormalizeKey(snake); got != key {
			t.Errorf("NormalizeKey(%q) = %q, want %q", snake, got, key)
		}
		if got := option.NormalizeKey(" " + snake + "\t"); got != key {
			t.Errorf("NormalizeKey(%q) = %q, want %q", " "+snake+"\t", got, key)
		}
	}
	extra := []struct {
		in   string
		want string
	}{
		{"headers", option.KeyHeader},
		{"  headers  ", option.KeyHeader},
		{"bt_sequential", option.KeySequentialDownload},
		{"enable-mmap", "enable-mmap"},
		{"  custom_key  ", "custom_key"},
		{"", ""},
	}
	for _, tc := range extra {
		if got := option.NormalizeKey(tc.in); got != tc.want {
			t.Errorf("NormalizeKey(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestBuiltinDefaultsPopulatesAllConcreteFields(t *testing.T) {
	var empty option.OptionLayer
	effTask, err := option.ResolveEffectiveOptionsWithCategory(empty, empty, empty, empty, empty, empty)
	if err != nil {
		t.Fatalf("ResolveEffectiveOptionsWithCategory(empty): %v", err)
	}
	if effTask.MaxConnectionPerServer != option.DefaultMaxConnectionPerServer ||
		effTask.Split != option.DefaultSplit ||
		effTask.MinSplitSize.Bytes() != option.DefaultMinSplitSize ||
		effTask.UserAgent != option.DefaultUserAgent ||
		effTask.MaxTries != option.DefaultMaxTries {
		t.Fatalf("unexpected resolved default task options: %+v", effTask)
	}
	effGlobal, err := option.ResolveEffectiveGlobalOptions(empty, empty, empty)
	if err != nil {
		t.Fatalf("ResolveEffectiveGlobalOptions(empty): %v", err)
	}
	if effGlobal.MaxConcurrentDownloads != option.DefaultMaxConcurrentDownloads ||
		!effGlobal.MaxOverallDownloadLimit.IsUnlimited() ||
		!effGlobal.MaxOverallUploadLimit.IsUnlimited() {
		t.Fatalf("unexpected resolved default global options: %+v", effGlobal)
	}
}
