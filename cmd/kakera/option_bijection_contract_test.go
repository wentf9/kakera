package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/internal/entry/aria2rpc"
	"github.com/wentf9/kakera/internal/host/config"
	"go.uber.org/goleak"
)

func TestOptionBijectionContract_All29FirstClassKeysASTAndRoundTrip(t *testing.T) {
	defer goleak.VerifyNone(t)

	allKeys := option.FirstClassKeys()
	if len(allKeys) != 29 {
		t.Fatalf("option.FirstClassKeys() count = %d, want 29", len(allKeys))
	}

	assertYAMLSchemaCoversAll29Keys(t, allKeys)
	assertAria2OptionsMapperCoversAll29KeyConsts(t)

	t.Run("yaml-to-layer-to-aria2-to-layer-to-yaml", func(t *testing.T) {
		testBijectionYAMLToAria2ToYAML(t, allKeys)
	})
	t.Run("aria2-to-layer-to-yaml-to-layer-to-aria2", func(t *testing.T) {
		testBijectionAria2ToYAMLToAria2(t, allKeys)
	})
	t.Run("raw-yaml-text-global-keys-bijection", testBijectionRawYAMLText)
	t.Run("none-vs-explicit-zero-never-collapse", testBijectionNoneVsExplicitZero)
	t.Run("upload-limits-none-vs-zero-vs-nonzero", testBijectionUploadLimitsTriState)
	t.Run("check-certificate-none-vs-false-vs-true", testBijectionCheckCertificateTriState)
	t.Run("bt-sequential-none-vs-false-vs-true", testBijectionBTSequentialTriState)
}

func assertYAMLSchemaCoversAll29Keys(t *testing.T, allKeys []string) {
	t.Helper()
	schemaPath := filepath.Join("..", "..", "internal", "host", "config", "schema.go")
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, schemaPath, nil, 0)
	if err != nil {
		t.Fatalf("ParseFile(%s): %v", schemaPath, err)
	}
	yamlTags := make(map[string]bool)
	ast.Inspect(file, func(n ast.Node) bool {
		ts, ok := n.(*ast.TypeSpec)
		if !ok || ts.Name.Name != "YAMLDownloadConfig" {
			return true
		}
		st, ok := ts.Type.(*ast.StructType)
		if !ok {
			return false
		}
		for _, f := range st.Fields.List {
			if f.Tag == nil {
				continue
			}
			tag := strings.Trim(f.Tag.Value, "`")
			if idx := strings.Index(tag, `yaml:"`); idx >= 0 {
				rest := tag[idx+len(`yaml:"`):]
				if end := strings.IndexByte(rest, '"'); end >= 0 {
					name, _, _ := strings.Cut(rest[:end], ",")
					yamlTags[name] = true
				}
			}
		}
		return false
	})

	for _, key := range allKeys {
		snake := strings.ReplaceAll(key, "-", "_")
		if !yamlTags[snake] {
			t.Errorf("YAMLDownloadConfig missing yaml tag %q for first-class option %q", snake, key)
		}
	}
}

func assertAria2OptionsMapperCoversAll29KeyConsts(t *testing.T) {
	t.Helper()
	layerPath := filepath.Join("..", "..", "core", "domain", "option", "layer.go")
	keyConsts := scanOptionKeyConsts(t, layerPath)
	if len(keyConsts) != 29 {
		t.Fatalf("scanned option.Key* constants = %d, want 29", len(keyConsts))
	}

	optPath := filepath.Join("..", "..", "internal", "entry", "aria2rpc", "options.go")
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, optPath, nil, 0)
	if err != nil {
		t.Fatalf("ParseFile(%s): %v", optPath, err)
	}
	used := make(map[string]int)
	ast.Inspect(file, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		pkgIdent, ok := sel.X.(*ast.Ident)
		if ok && pkgIdent.Name == "option" && strings.HasPrefix(sel.Sel.Name, "Key") {
			used[sel.Sel.Name]++
		}
		return true
	})

	for _, keyConst := range keyConsts {
		if used[keyConst] < 2 {
			t.Errorf("aria2rpc/options.go references option.%s only %d time(s), want >= 2 (decode + encode)", keyConst, used[keyConst])
		}
	}
}

func scanOptionKeyConsts(t *testing.T, path string) []string {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		t.Fatalf("ParseFile(%s): %v", path, err)
	}
	var out []string
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		for _, spec := range gen.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for _, ident := range vs.Names {
				if strings.HasPrefix(ident.Name, "Key") {
					out = append(out, ident.Name)
				}
			}
		}
	}
	slices.Sort(out)
	return out
}

func testBijectionYAMLToAria2ToYAML(t *testing.T, allKeys []string) {
	origLayer := buildFull29KeyOptionLayer(t)
	if !slices.Equal(origLayer.SetKeys(), allKeys) {
		t.Fatalf("fixture SetKeys mismatch:\ngot:  %v\nwant: %v", origLayer.SetKeys(), allKeys)
	}

	yamlCfg, err := config.OptionLayerToYAML(origLayer)
	if err != nil {
		t.Fatalf("OptionLayerToYAML: %v", err)
	}
	fromYAML, err := config.YAMLToOptionLayer(yamlCfg)
	if err != nil {
		t.Fatalf("YAMLToOptionLayer: %v", err)
	}
	assertBijectionOptionLayersEqual(t, fromYAML, origLayer)

	aria2Map := aria2rpc.MapOptionLayerToAria2(fromYAML)
	for _, key := range allKeys {
		if _, ok := aria2Map[key]; !ok {
			t.Errorf("MapOptionLayerToAria2 omitted first-class key %q", key)
		}
	}
	if aria2Map["enable-mmap"] != "false" || aria2Map["file-allocation"] != "falloc" {
		t.Errorf("MapOptionLayerToAria2 lost LegacyPassthrough: %v", aria2Map)
	}

	fromAria2, err := aria2rpc.MapAria2ToOptionLayer(stringMapToAnyMap(aria2Map))
	if err != nil {
		t.Fatalf("MapAria2ToOptionLayer: %v", err)
	}
	assertBijectionOptionLayersEqual(t, fromAria2, origLayer)

	yamlCfg2, err := config.OptionLayerToYAML(fromAria2)
	if err != nil {
		t.Fatalf("second OptionLayerToYAML: %v", err)
	}
	fromYAML2, err := config.YAMLToOptionLayer(yamlCfg2)
	if err != nil {
		t.Fatalf("second YAMLToOptionLayer: %v", err)
	}
	assertBijectionOptionLayersEqual(t, fromYAML2, origLayer)
}

func testBijectionAria2ToYAMLToAria2(t *testing.T, allKeys []string) {
	const (
		testSeedTimeMinutes       = "120"
		testRetryWaitSeconds      = "10"
		testTimeoutSeconds        = "90"
		testConnectTimeoutSeconds = "15"
	)

	rawAria2 := map[string]any{
		option.KeyDir:                     "/srv/downloads",
		option.KeyOut:                     "release.tar.zst",
		option.KeyTempDir:                 "/srv/staging",
		option.KeyMaxConnectionPerServer:  "32",
		option.KeySplit:                   "24",
		option.KeyMinSplitSize:            "4M",
		option.KeyMaxDownloadLimit:        "25M",
		option.KeyMaxOverallDownloadLimit: "100M",
		option.KeyMaxUploadLimit:          "5M",
		option.KeyMaxOverallUploadLimit:   "20M",
		option.KeyMaxConcurrentDownloads:  "8",
		option.KeyHeader:                  []any{"X-Mirror: primary", "Accept-Language: en-US"},
		option.KeyAllProxy:                "http://127.0.0.1:7890",
		option.KeyUserAgent:               "Kakera-contract/1.0",
		option.KeyReferer:                 "https://downloads.example.org/index",
		option.KeyChecksum:                "sha-256=" + strings.Repeat("cd", 32),
		option.KeySelectFile:              "1-3,5,8-10",
		option.KeySeedRatio:               "1.5",
		option.KeySeedTime:                testSeedTimeMinutes,
		option.KeyMaxTries:                "7",
		option.KeyRetryWait:               testRetryWaitSeconds,
		option.KeyTimeout:                 testTimeoutSeconds,
		option.KeyConnectTimeout:          testConnectTimeoutSeconds,
		option.KeyLowestSpeedLimit:        "64K",
		option.KeyAutoFileRenaming:        "true",
		option.KeyAllowOverwrite:          "true",
		option.KeyContinue:                "true",
		option.KeyCheckCertificate:        "false",
		option.KeySequentialDownload:      "true",
		"enable-mmap":                     "false",
		"file-allocation":                 "none",
	}

	layer1, err := aria2rpc.MapAria2ToOptionLayer(rawAria2)
	if err != nil {
		t.Fatalf("MapAria2ToOptionLayer: %v", err)
	}
	if !slices.Equal(layer1.SetKeys(), allKeys) {
		t.Fatalf("decoded SetKeys mismatch:\ngot:  %v\nwant: %v", layer1.SetKeys(), allKeys)
	}

	yaml1, err := config.OptionLayerToYAML(layer1)
	if err != nil {
		t.Fatalf("OptionLayerToYAML: %v", err)
	}
	layer2, err := config.YAMLToOptionLayer(yaml1)
	if err != nil {
		t.Fatalf("YAMLToOptionLayer: %v", err)
	}
	assertBijectionOptionLayersEqual(t, layer2, layer1)

	aria2Canonical1 := aria2rpc.MapOptionLayerToAria2(layer1)
	aria2Canonical2 := aria2rpc.MapOptionLayerToAria2(layer2)
	if !maps.Equal(aria2Canonical1, aria2Canonical2) {
		t.Fatalf("canonical Aria2 maps diverged:\n1: %v\n2: %v", aria2Canonical1, aria2Canonical2)
	}

	layer3, err := aria2rpc.MapAria2ToOptionLayer(stringMapToAnyMap(aria2Canonical2))
	if err != nil {
		t.Fatalf("second MapAria2ToOptionLayer: %v", err)
	}
	assertBijectionOptionLayersEqual(t, layer3, layer1)
}

func testBijectionRawYAMLText(t *testing.T) {
	const rawYAML = `
download:
  dir: /data/downloads
  temp_dir: /data/tmp
  max_connection_per_server: 32
  split: 16
  min_split_size: 4M
  max_download_limit: 0
  max_overall_download_limit: 50M
  max_upload_limit: 0
  max_overall_upload_limit: 10M
  max_concurrent_downloads: 6
  header:
    - "X-Trace: alpha"
    - "Accept-Language: zh-CN"
  all_proxy: http://127.0.0.1:8080
  user_agent: ""
  referer: ""
  seed_ratio: 0
  seed_time: 0s
  max_tries: 0
  retry_wait: 0s
  timeout: 45s
  connect_timeout: 12s
  lowest_speed_limit: 0
  auto_file_renaming: false
  allow_overwrite: false
  continue: false
  check_certificate: false
  bt_sequential: false
  legacy_passthrough:
    enable-mmap: "false"
`
	cfg, err := config.LoadFromReader(strings.NewReader(rawYAML), nil)
	if err != nil {
		t.Fatalf("LoadFromReader: %v", err)
	}

	if len(cfg.YAMLLayer.SetKeys()) != 26 {
		t.Fatalf("global YAML SetKeys count = %d (%v), want 26", len(cfg.YAMLLayer.SetKeys()), cfg.YAMLLayer.SetKeys())
	}

	aria2Map := aria2rpc.MapOptionLayerToAria2(cfg.YAMLLayer)
	backLayer, err := aria2rpc.MapAria2ToGlobalOptionLayer(stringMapToAnyMap(aria2Map))
	if err != nil {
		t.Fatalf("MapAria2ToGlobalOptionLayer: %v", err)
	}
	assertBijectionOptionLayersEqual(t, backLayer, cfg.YAMLLayer)
}

func testBijectionNoneVsExplicitZero(t *testing.T) {
	var empty option.OptionLayer
	emptyYAML, err := config.OptionLayerToYAML(empty)
	if err != nil {
		t.Fatalf("OptionLayerToYAML(empty): %v", err)
	}
	if !emptyYAML.IsZero() {
		t.Fatal("empty OptionLayer must produce YAMLDownloadConfig.IsZero() == true")
	}
	if aria2Empty := aria2rpc.MapOptionLayerToAria2(empty); len(aria2Empty) != 0 {
		t.Fatalf("empty OptionLayer produced non-empty Aria2 map: %v", aria2Empty)
	}

	zeroLayer := option.OptionLayer{
		MaxDownloadLimit:        algebraic.Some(option.UnlimitedByteRate()),
		MaxOverallDownloadLimit: algebraic.Some(option.UnlimitedByteRate()),
		MaxUploadLimit:          algebraic.Some(option.UnlimitedByteRate()),
		MaxOverallUploadLimit:   algebraic.Some(option.UnlimitedByteRate()),
		LowestSpeedLimit:        algebraic.Some(option.UnlimitedByteRate()),
		Header:                  algebraic.Some([]string{}),
		AllProxy:                algebraic.Some(""),
		UserAgent:               algebraic.Some(""),
		Referer:                 algebraic.Some(""),
		SeedRatio:               algebraic.Some(0.0),
		SeedTime:                algebraic.Some(algebraic.ZeroDuration()),
		MaxTries:                algebraic.Some(0),
		RetryWait:               algebraic.Some(algebraic.ZeroDuration()),
		AutoFileRenaming:        algebraic.Some(false),
		AllowOverwrite:          algebraic.Some(false),
		Continue:                algebraic.Some(false),
		CheckCertificate:        algebraic.Some(false),
		SequentialDownload:      algebraic.Some(false),
	}

	yamlZero, err := config.OptionLayerToYAML(zeroLayer)
	if err != nil {
		t.Fatalf("OptionLayerToYAML(zeroLayer): %v", err)
	}
	if yamlZero.IsZero() {
		t.Fatal("explicit-zero YAMLDownloadConfig must report IsZero() == false")
	}
	fromYAML, err := config.YAMLToOptionLayer(yamlZero)
	if err != nil {
		t.Fatalf("YAMLToOptionLayer(zeroLayer): %v", err)
	}
	assertBijectionOptionLayersEqual(t, fromYAML, zeroLayer)

	aria2Zero := aria2rpc.MapOptionLayerToAria2(fromYAML)
	if len(aria2Zero) != len(zeroLayer.SetKeys()) {
		t.Fatalf("Aria2 zero map len = %d, want %d (map=%v)", len(aria2Zero), len(zeroLayer.SetKeys()), aria2Zero)
	}
	if aria2Zero[option.KeyMaxDownloadLimit] != "0" ||
		aria2Zero[option.KeyMaxUploadLimit] != "0" ||
		aria2Zero[option.KeyMaxOverallUploadLimit] != "0" ||
		aria2Zero[option.KeySeedTime] != "0" ||
		aria2Zero[option.KeyRetryWait] != "0" ||
		aria2Zero[option.KeyAutoFileRenaming] != "false" ||
		aria2Zero[option.KeyCheckCertificate] != "false" ||
		aria2Zero[option.KeySequentialDownload] != "false" ||
		aria2Zero[option.KeyAllProxy] != "" {
		t.Fatalf("unexpected explicit-zero Aria2 serialization: %v", aria2Zero)
	}

	fromAria2, err := aria2rpc.MapAria2ToOptionLayer(stringMapToAnyMap(aria2Zero))
	if err != nil {
		t.Fatalf("MapAria2ToOptionLayer(zeroLayer): %v", err)
	}
	assertBijectionOptionLayersEqual(t, fromAria2, zeroLayer)

	highTask := fromAria2.Clone()
	highTask.MaxOverallDownloadLimit = algebraic.None[option.ByteRate]()
	highTask.MaxOverallUploadLimit = algebraic.None[option.ByteRate]()
	highTask.MaxConcurrentDownloads = algebraic.None[int]()

	lowGlobal := buildFull29KeyOptionLayer(t)
	lowGlobal.Out = algebraic.None[string]()
	lowGlobal.Checksum = algebraic.None[option.Checksum]()
	lowGlobal.SelectFile = algebraic.None[option.FileSelection]()

	eff, err := option.ResolveEffectiveOptions(highTask, option.OptionLayer{}, option.OptionLayer{}, option.OptionLayer{}, lowGlobal)
	if err != nil {
		t.Fatalf("ResolveEffectiveOptions: %v", err)
	}
	if !eff.MaxDownloadLimit.IsUnlimited() || !eff.MaxUploadLimit.IsUnlimited() ||
		eff.AutoFileRenaming || eff.Continue || eff.CheckCertificate ||
		eff.SequentialDownload || eff.MaxTries != 0 || eff.RetryWait.Std() != 0 {
		t.Fatalf("explicit-zero high layer failed to override low layer: %+v", eff)
	}
	if eff.AllProxy.OrElse("WRONG") != "" || eff.UserAgent != "" || eff.Referer.OrElse("WRONG") != "" || len(eff.Header) != 0 {
		t.Fatalf("explicit-empty high layer failed to override low layer: %+v", eff)
	}
	if eff.Split != 16 || eff.Timeout.Std() != 120*time.Second || eff.Dir.OrElse("") != "/data/downloads" {
		t.Fatalf("unset fields in high layer bled instead of falling through: split=%d timeout=%v dir=%v", eff.Split, eff.Timeout.Std(), eff.Dir)
	}

	effGlobal, err := option.ResolveEffectiveGlobalOptions(fromAria2, option.OptionLayer{}, lowGlobal)
	if err != nil {
		t.Fatalf("ResolveEffectiveGlobalOptions: %v", err)
	}
	if !effGlobal.MaxOverallDownloadLimit.IsUnlimited() || !effGlobal.MaxOverallUploadLimit.IsUnlimited() {
		t.Fatalf("explicit-zero global rate limits failed to override low layer: dl=%v ul=%v", effGlobal.MaxOverallDownloadLimit, effGlobal.MaxOverallUploadLimit)
	}
	if effGlobal.MaxConcurrentDownloads != 7 {
		t.Fatalf("unset global MaxConcurrentDownloads = %d, want inherited 7", effGlobal.MaxConcurrentDownloads)
	}
}

func testBijectionUploadLimitsTriState(t *testing.T) {
	var noneLayer option.OptionLayer
	noneYAML, err := config.OptionLayerToYAML(noneLayer)
	if err != nil {
		t.Fatalf("OptionLayerToYAML(none): %v", err)
	}
	if noneYAML.MaxUploadLimit != nil || noneYAML.MaxOverallUploadLimit != nil {
		t.Fatalf("None upload limits became non-nil pointers: ul=%v overall=%v", noneYAML.MaxUploadLimit, noneYAML.MaxOverallUploadLimit)
	}
	if aria2None := aria2rpc.MapOptionLayerToAria2(noneLayer); len(aria2None) != 0 {
		t.Fatalf("None upload limits emitted unexpected Aria2 keys: %v", aria2None)
	}

	rate512K, err := option.ParseByteRate("512K")
	if err != nil {
		t.Fatalf("ParseByteRate(512K): %v", err)
	}
	rate2M, err := option.ParseByteRate("2M")
	if err != nil {
		t.Fatalf("ParseByteRate(2M): %v", err)
	}
	zeroBoth := option.OptionLayer{
		MaxUploadLimit:        algebraic.Some(option.UnlimitedByteRate()),
		MaxOverallUploadLimit: algebraic.Some(option.UnlimitedByteRate()),
	}
	nonZeroBoth := option.OptionLayer{
		MaxUploadLimit:        algebraic.Some(rate512K),
		MaxOverallUploadLimit: algebraic.Some(rate2M),
	}

	for _, tc := range []struct {
		name        string
		layer       option.OptionLayer
		wantUL      string
		wantOverall string
	}{
		{"explicit-zero", zeroBoth, "0", "0"},
		{"non-zero", nonZeroBoth, "524288", "2097152"},
	} {
		assertUploadLimitLayerRoundTrip(t, tc.name, tc.layer, tc.wantUL, tc.wantOverall)
	}

	assertUploadLimitPrecedence(t, noneLayer, zeroBoth, nonZeroBoth, rate512K, rate2M)
}

func assertUploadLimitLayerRoundTrip(t *testing.T, name string, layer option.OptionLayer, wantUL, wantOverall string) {
	t.Helper()
	y, err := config.OptionLayerToYAML(layer)
	if err != nil {
		t.Fatalf("%s OptionLayerToYAML: %v", name, err)
	}
	if y.MaxUploadLimit == nil || y.MaxOverallUploadLimit == nil {
		t.Fatalf("%s upload limit pointers collapsed to nil", name)
	}
	fromY, err := config.YAMLToOptionLayer(y)
	if err != nil {
		t.Fatalf("%s YAMLToOptionLayer: %v", name, err)
	}
	assertBijectionOptionLayersEqual(t, fromY, layer)

	aMap := aria2rpc.MapOptionLayerToAria2(fromY)
	if aMap[option.KeyMaxUploadLimit] != wantUL || aMap[option.KeyMaxOverallUploadLimit] != wantOverall {
		t.Fatalf("%s Aria2 values = (%q, %q), want (%q, %q)", name, aMap[option.KeyMaxUploadLimit], aMap[option.KeyMaxOverallUploadLimit], wantUL, wantOverall)
	}
	fromA, err := aria2rpc.MapAria2ToGlobalOptionLayer(stringMapToAnyMap(aMap))
	if err != nil {
		t.Fatalf("%s MapAria2ToGlobalOptionLayer: %v", name, err)
	}
	assertBijectionOptionLayersEqual(t, fromA, layer)
}

func assertUploadLimitPrecedence(
	t *testing.T,
	noneLayer, zeroBoth, nonZeroBoth option.OptionLayer,
	rate512K, rate2M option.ByteRate,
) {
	t.Helper()
	zeroTask := option.OptionLayer{MaxUploadLimit: algebraic.Some(option.UnlimitedByteRate())}
	effOverrideZero, err := option.ResolveEffectiveOptions(zeroTask, option.OptionLayer{}, option.OptionLayer{}, option.OptionLayer{}, nonZeroBoth)
	if err != nil {
		t.Fatalf("ResolveEffectiveOptions(zero > nonZero): %v", err)
	}
	if !effOverrideZero.MaxUploadLimit.IsUnlimited() {
		t.Fatalf("Some(0) task MaxUploadLimit failed to override lower Some(512K): %v", effOverrideZero.MaxUploadLimit)
	}
	effInheritTask, err := option.ResolveEffectiveOptions(noneLayer, option.OptionLayer{}, option.OptionLayer{}, option.OptionLayer{}, nonZeroBoth)
	if err != nil {
		t.Fatalf("ResolveEffectiveOptions(none > nonZero): %v", err)
	}
	if !effInheritTask.MaxUploadLimit.Equal(rate512K) {
		t.Fatalf("None task MaxUploadLimit = %v, want inherited %v", effInheritTask.MaxUploadLimit, rate512K)
	}

	effGlobalZero, err := option.ResolveEffectiveGlobalOptions(zeroBoth, option.OptionLayer{}, nonZeroBoth)
	if err != nil {
		t.Fatalf("ResolveEffectiveGlobalOptions(zero > nonZero): %v", err)
	}
	if !effGlobalZero.MaxOverallUploadLimit.IsUnlimited() {
		t.Fatalf("Some(0) global MaxOverallUploadLimit failed to override lower Some(2M): %v", effGlobalZero.MaxOverallUploadLimit)
	}
	effGlobalInherit, err := option.ResolveEffectiveGlobalOptions(noneLayer, option.OptionLayer{}, nonZeroBoth)
	if err != nil {
		t.Fatalf("ResolveEffectiveGlobalOptions(none > nonZero): %v", err)
	}
	if !effGlobalInherit.MaxOverallUploadLimit.Equal(rate2M) {
		t.Fatalf("None global MaxOverallUploadLimit = %v, want inherited %v", effGlobalInherit.MaxOverallUploadLimit, rate2M)
	}
}

func testBijectionCheckCertificateTriState(t *testing.T) {
	var noneLayer option.OptionLayer
	noneYAML, err := config.OptionLayerToYAML(noneLayer)
	if err != nil {
		t.Fatalf("OptionLayerToYAML(none): %v", err)
	}
	if noneYAML.CheckCertificate != nil {
		t.Fatalf("None CheckCertificate became non-nil pointer: %v", *noneYAML.CheckCertificate)
	}
	if aria2None := aria2rpc.MapOptionLayerToAria2(noneLayer); len(aria2None) != 0 {
		t.Fatalf("None CheckCertificate emitted unexpected Aria2 keys: %v", aria2None)
	}
	effDefault, err := option.ResolveEffectiveOptions(noneLayer, option.OptionLayer{}, option.OptionLayer{}, option.OptionLayer{}, option.OptionLayer{})
	if err != nil {
		t.Fatalf("ResolveEffectiveOptions(default): %v", err)
	}
	if !effDefault.CheckCertificate {
		t.Fatal("default CheckCertificate must fail-closed to true")
	}

	falseLayer := option.OptionLayer{CheckCertificate: algebraic.Some(false)}
	trueLayer := option.OptionLayer{CheckCertificate: algebraic.Some(true)}

	for _, tc := range []struct {
		name  string
		layer option.OptionLayer
		want  string
	}{
		{"some-false", falseLayer, "false"},
		{"some-true", trueLayer, "true"},
	} {
		y, yErr := config.OptionLayerToYAML(tc.layer)
		if yErr != nil {
			t.Fatalf("%s OptionLayerToYAML: %v", tc.name, yErr)
		}
		if y.CheckCertificate == nil {
			t.Fatalf("%s CheckCertificate collapsed to nil", tc.name)
		}
		fromY, fyErr := config.YAMLToOptionLayer(y)
		if fyErr != nil {
			t.Fatalf("%s YAMLToOptionLayer: %v", tc.name, fyErr)
		}
		assertBijectionOptionLayersEqual(t, fromY, tc.layer)

		aMap := aria2rpc.MapOptionLayerToAria2(fromY)
		if aMap[option.KeyCheckCertificate] != tc.want {
			t.Fatalf("%s Aria2 value = %q, want %q", tc.name, aMap[option.KeyCheckCertificate], tc.want)
		}
		fromA, faErr := aria2rpc.MapAria2ToOptionLayer(stringMapToAnyMap(aMap))
		if faErr != nil {
			t.Fatalf("%s MapAria2ToOptionLayer: %v", tc.name, faErr)
		}
		assertBijectionOptionLayersEqual(t, fromA, tc.layer)
	}

	effOverrideTrue, err := option.ResolveEffectiveOptions(trueLayer, option.OptionLayer{}, option.OptionLayer{}, option.OptionLayer{}, falseLayer)
	if err != nil {
		t.Fatalf("ResolveEffectiveOptions(true > false): %v", err)
	}
	if !effOverrideTrue.CheckCertificate {
		t.Fatal("Some(true) task layer must override Some(false) YAML layer")
	}
	effInheritFalse, err := option.ResolveEffectiveOptions(noneLayer, option.OptionLayer{}, option.OptionLayer{}, option.OptionLayer{}, falseLayer)
	if err != nil {
		t.Fatalf("ResolveEffectiveOptions(none > false): %v", err)
	}
	if effInheritFalse.CheckCertificate {
		t.Fatal("None task layer must inherit Some(false) YAML layer")
	}
}

func testBijectionBTSequentialTriState(t *testing.T) {
	var noneLayer option.OptionLayer
	noneYAML, err := config.OptionLayerToYAML(noneLayer)
	if err != nil {
		t.Fatalf("OptionLayerToYAML(none): %v", err)
	}
	if noneYAML.BTSequential != nil {
		t.Fatalf("None BTSequential became non-nil pointer: %v", *noneYAML.BTSequential)
	}
	if aria2None := aria2rpc.MapOptionLayerToAria2(noneLayer); len(aria2None) != 0 {
		t.Fatalf("None BTSequential emitted unexpected Aria2 keys: %v", aria2None)
	}
	effDefault, err := option.ResolveEffectiveOptions(noneLayer, option.OptionLayer{}, option.OptionLayer{}, option.OptionLayer{}, option.OptionLayer{})
	if err != nil {
		t.Fatalf("ResolveEffectiveOptions(default): %v", err)
	}
	if effDefault.SequentialDownload {
		t.Fatal("default SequentialDownload must be false")
	}

	falseLayer := option.OptionLayer{SequentialDownload: algebraic.Some(false)}
	trueLayer := option.OptionLayer{SequentialDownload: algebraic.Some(true)}

	for _, tc := range []struct {
		name  string
		layer option.OptionLayer
		want  string
	}{
		{"some-false", falseLayer, "false"},
		{"some-true", trueLayer, "true"},
	} {
		y, yErr := config.OptionLayerToYAML(tc.layer)
		if yErr != nil {
			t.Fatalf("%s OptionLayerToYAML: %v", tc.name, yErr)
		}
		if y.BTSequential == nil {
			t.Fatalf("%s BTSequential collapsed to nil", tc.name)
		}
		fromY, fyErr := config.YAMLToOptionLayer(y)
		if fyErr != nil {
			t.Fatalf("%s YAMLToOptionLayer: %v", tc.name, fyErr)
		}
		assertBijectionOptionLayersEqual(t, fromY, tc.layer)

		aMap := aria2rpc.MapOptionLayerToAria2(fromY)
		if aMap[option.KeySequentialDownload] != tc.want {
			t.Fatalf("%s Aria2 value = %q, want %q", tc.name, aMap[option.KeySequentialDownload], tc.want)
		}
		fromA, faErr := aria2rpc.MapAria2ToOptionLayer(stringMapToAnyMap(aMap))
		if faErr != nil {
			t.Fatalf("%s MapAria2ToOptionLayer: %v", tc.name, faErr)
		}
		assertBijectionOptionLayersEqual(t, fromA, tc.layer)
	}

	effOverrideFalse, err := option.ResolveEffectiveOptions(falseLayer, option.OptionLayer{}, option.OptionLayer{}, option.OptionLayer{}, trueLayer)
	if err != nil {
		t.Fatalf("ResolveEffectiveOptions(false > true): %v", err)
	}
	if effOverrideFalse.SequentialDownload {
		t.Fatal("Some(false) task layer must override Some(true) YAML layer")
	}
	effInheritTrue, err := option.ResolveEffectiveOptions(noneLayer, option.OptionLayer{}, option.OptionLayer{}, option.OptionLayer{}, trueLayer)
	if err != nil {
		t.Fatalf("ResolveEffectiveOptions(none > true): %v", err)
	}
	if !effInheritTrue.SequentialDownload {
		t.Fatal("None task layer must inherit Some(true) YAML layer")
	}
}

func buildFull29KeyOptionLayer(t *testing.T) option.OptionLayer {
	t.Helper()
	minSplit, err := option.ParseByteSize("4M")
	if err != nil {
		t.Fatalf("ParseByteSize: %v", err)
	}
	dlRate, err := option.ParseByteRate("25M")
	if err != nil {
		t.Fatalf("ParseByteRate(25M): %v", err)
	}
	overallRate, err := option.ParseByteRate("100M")
	if err != nil {
		t.Fatalf("ParseByteRate(100M): %v", err)
	}
	ulRate, err := option.ParseByteRate("5M")
	if err != nil {
		t.Fatalf("ParseByteRate(5M): %v", err)
	}
	overallULRate, err := option.ParseByteRate("20M")
	if err != nil {
		t.Fatalf("ParseByteRate(20M): %v", err)
	}
	lowestRate, err := option.ParseByteRate("64K")
	if err != nil {
		t.Fatalf("ParseByteRate(64K): %v", err)
	}
	csum, err := option.ParseChecksum("sha-256=" + strings.Repeat("ab", 32))
	if err != nil {
		t.Fatalf("ParseChecksum: %v", err)
	}
	sel, err := option.ParseFileSelection("1-3,7,9-10")
	if err != nil {
		t.Fatalf("ParseFileSelection: %v", err)
	}
	return option.OptionLayer{
		Dir:                     algebraic.Some("/data/downloads"),
		Out:                     algebraic.Some("ubuntu.iso"),
		TempDir:                 algebraic.Some("/data/tmp"),
		MaxConnectionPerServer:  algebraic.Some(32),
		Split:                   algebraic.Some(16),
		MinSplitSize:            algebraic.Some(minSplit),
		MaxDownloadLimit:        algebraic.Some(dlRate),
		MaxOverallDownloadLimit: algebraic.Some(overallRate),
		MaxUploadLimit:          algebraic.Some(ulRate),
		MaxOverallUploadLimit:   algebraic.Some(overallULRate),
		MaxConcurrentDownloads:  algebraic.Some(7),
		Header:                  algebraic.Some([]string{"X-Test: one", "Accept-Language: en-US"}),
		AllProxy:                algebraic.Some("http://127.0.0.1:7890"),
		UserAgent:               algebraic.Some("Kakera-bijection/1.0"),
		Referer:                 algebraic.Some("https://example.org/releases"),
		Checksum:                algebraic.Some(csum),
		SelectFile:              algebraic.Some(sel),
		SeedRatio:               algebraic.Some(2.5),
		SeedTime:                algebraic.Some(algebraic.FromStdDuration(90 * time.Minute)),
		MaxTries:                algebraic.Some(9),
		RetryWait:               algebraic.Some(algebraic.FromStdDuration(15 * time.Second)),
		Timeout:                 algebraic.Some(algebraic.FromStdDuration(120 * time.Second)),
		ConnectTimeout:          algebraic.Some(algebraic.FromStdDuration(20 * time.Second)),
		LowestSpeedLimit:        algebraic.Some(lowestRate),
		AutoFileRenaming:        algebraic.Some(true),
		AllowOverwrite:          algebraic.Some(true),
		Continue:                algebraic.Some(true),
		CheckCertificate:        algebraic.Some(true),
		SequentialDownload:      algebraic.Some(true),
		LegacyPassthrough: map[string]string{
			"enable-mmap":     "false",
			"file-allocation": "falloc",
		},
	}
}

func stringMapToAnyMap(in map[string]string) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func assertBijectionOptionLayersEqual(t *testing.T, got, want option.OptionLayer) {
	t.Helper()
	if !slices.Equal(got.SetKeys(), want.SetKeys()) {
		t.Fatalf("SetKeys mismatch:\ngot:  %v\nwant: %v", got.SetKeys(), want.SetKeys())
	}
	assertOptEq(t, "Dir", got.Dir, want.Dir)
	assertOptEq(t, "Out", got.Out, want.Out)
	assertOptEq(t, "TempDir", got.TempDir, want.TempDir)
	assertOptEq(t, "MaxConnectionPerServer", got.MaxConnectionPerServer, want.MaxConnectionPerServer)
	assertOptEq(t, "Split", got.Split, want.Split)
	assertOptFuncEq(t, "MinSplitSize", got.MinSplitSize, want.MinSplitSize, option.ByteSize.Equal)
	assertOptFuncEq(t, "MaxDownloadLimit", got.MaxDownloadLimit, want.MaxDownloadLimit, option.ByteRate.Equal)
	assertOptFuncEq(t, "MaxOverallDownloadLimit", got.MaxOverallDownloadLimit, want.MaxOverallDownloadLimit, option.ByteRate.Equal)
	assertOptFuncEq(t, "MaxUploadLimit", got.MaxUploadLimit, want.MaxUploadLimit, option.ByteRate.Equal)
	assertOptFuncEq(t, "MaxOverallUploadLimit", got.MaxOverallUploadLimit, want.MaxOverallUploadLimit, option.ByteRate.Equal)
	assertOptEq(t, "MaxConcurrentDownloads", got.MaxConcurrentDownloads, want.MaxConcurrentDownloads)
	assertOptFuncEq(t, "Header", got.Header, want.Header, slices.Equal[[]string])
	assertOptEq(t, "AllProxy", got.AllProxy, want.AllProxy)
	assertOptEq(t, "UserAgent", got.UserAgent, want.UserAgent)
	assertOptEq(t, "Referer", got.Referer, want.Referer)
	assertOptFuncEq(t, "Checksum", got.Checksum, want.Checksum, option.Checksum.Equal)
	assertOptFuncEq(t, "SelectFile", got.SelectFile, want.SelectFile, option.FileSelection.Equal)
	assertOptEq(t, "SeedRatio", got.SeedRatio, want.SeedRatio)
	assertOptFuncEq(t, "SeedTime", got.SeedTime, want.SeedTime, algebraic.Duration.Equal)
	assertOptEq(t, "MaxTries", got.MaxTries, want.MaxTries)
	assertOptFuncEq(t, "RetryWait", got.RetryWait, want.RetryWait, algebraic.Duration.Equal)
	assertOptFuncEq(t, "Timeout", got.Timeout, want.Timeout, algebraic.Duration.Equal)
	assertOptFuncEq(t, "ConnectTimeout", got.ConnectTimeout, want.ConnectTimeout, algebraic.Duration.Equal)
	assertOptFuncEq(t, "LowestSpeedLimit", got.LowestSpeedLimit, want.LowestSpeedLimit, option.ByteRate.Equal)
	assertOptEq(t, "AutoFileRenaming", got.AutoFileRenaming, want.AutoFileRenaming)
	assertOptEq(t, "AllowOverwrite", got.AllowOverwrite, want.AllowOverwrite)
	assertOptEq(t, "Continue", got.Continue, want.Continue)
	assertOptEq(t, "CheckCertificate", got.CheckCertificate, want.CheckCertificate)
	assertOptEq(t, "SequentialDownload", got.SequentialDownload, want.SequentialDownload)
	if !maps.Equal(got.LegacyPassthrough, want.LegacyPassthrough) {
		t.Errorf("LegacyPassthrough = %v, want %v", got.LegacyPassthrough, want.LegacyPassthrough)
	}
}

func assertOptEq[T comparable](t *testing.T, name string, got, want algebraic.Option[T]) {
	t.Helper()
	if !algebraic.EqualOption(got, want) {
		gv, gok := got.Get()
		wv, wok := want.Get()
		t.Errorf("%s = (%v, %v), want (%v, %v)", name, gv, gok, wv, wok)
	}
}

func assertOptFuncEq[T any](t *testing.T, name string, got, want algebraic.Option[T], eq func(T, T) bool) {
	t.Helper()
	gv, gok := got.Get()
	wv, wok := want.Get()
	if gok != wok || (gok && !eq(gv, wv)) {
		t.Errorf("%s = (%v, %v), want (%v, %v)", name, gv, gok, wv, wok)
	}
}
