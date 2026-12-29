package automation

import (
	jsonv2 "encoding/json/v2"
	"net/url"
	"slices"
	"testing"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
)

func TestRelocateLocalDirPOSIXAndWindows(t *testing.T) {
	d, err := ParseRelocateLocalDir("/tmp/aria2/", pathalg.LocalPathFlavorPOSIX)
	if err != nil || d.Raw() != "/tmp/aria2" {
		t.Fatalf("POSIX parse = %q, %v", d.Raw(), err)
	}
	wd, err := ParseRelocateLocalDir(`c:\Media\Movies\`, pathalg.LocalPathFlavorWindows)
	if err != nil || wd.Raw() != `C:\Media\Movies` {
		t.Fatalf("Windows parse = %q, %v", wd.Raw(), err)
	}
	for _, bad := range []string{"", "   ", "relative/dir", "/data/../etc", "/data\x00/x", "/data\n/x", `C:\Media`} {
		if _, err := ParseRelocateLocalDir(bad, pathalg.LocalPathFlavorPOSIX); err == nil {
			t.Fatalf("expected POSIX rejection for %q", bad)
		}
	}
	for _, bad := range []string{"", "/posix/dir", `\\server\share`, `\\?\C:\Data`, `C:\Data\..\Other`, `C:\Data\CON`, "C:\\Data\\x\n"} {
		if _, err := ParseRelocateLocalDir(bad, pathalg.LocalPathFlavorWindows); err == nil {
			t.Fatalf("expected Windows rejection for %q", bad)
		}
	}

	if !SameRelocateLocalDir(`c:\Data\Movies`, `C:/data/MOVIES/`) {
		t.Fatal("expected Windows dirs to match case-insensitively across slash styles")
	}
	if SameRelocateLocalDir("/data/Movies", "/data/movies") {
		t.Fatal("POSIX dirs must be case-sensitive")
	}
	if SameRelocateLocalDir("/data/../etc", "/etc") {
		t.Fatal("traversal path must not equal clean dir")
	}
	if RelocateDirKey("relative") != "" || SameRelocateLocalDir("relative", "relative") {
		t.Fatal("invalid relative paths must return empty key and never match")
	}

	if _, err := ParseRelocateLocalFile("/data/manifest.json/", pathalg.LocalPathFlavorPOSIX); err == nil {
		t.Fatal("expected trailing slash rejection for file path")
	}
	if _, err := ParseRelocateLocalFile(`C:\`, pathalg.LocalPathFlavorWindows); err == nil {
		t.Fatal("expected root rejection for Windows file path")
	}
	if fp, err := ParseRelocateLocalFile(`c:\data\log.jsonl`, pathalg.LocalPathFlavorWindows); err != nil || fp != "C:/data/log.jsonl" {
		t.Fatalf("ParseRelocateLocalFile windows = %q, %v", fp, err)
	}
}

func TestWithinRelocatePrefixesEdgeCases(t *testing.T) {
	cases := []struct {
		dir      string
		prefixes []string
		want     bool
	}{
		{"/tmp/aria2", []string{"/tmp/aria2"}, true},
		{"/tmp/aria2/sub", []string{"/tmp/aria2"}, true},
		{"/tmp/aria20", []string{"/tmp/aria2"}, false},
		{"/tmp/aria20/sub", []string{"/tmp/aria2"}, false},
		{"/tmp/aria2/../etc", []string{"/tmp/aria2"}, false},
		{"/anything/here", []string{"/"}, true},
		{`c:\Downloads\Movie`, []string{`C:/downloads`}, true},
		{`C:\downloads2\Movie`, []string{`C:\downloads`}, false},
		{`C:\sub`, []string{`C:\`}, true},
		{`D:\sub`, []string{`C:\`}, false},
		{"/data/sub", []string{`C:\data`}, false},
		{`C:\data\sub`, []string{"/data"}, false},
	}
	for _, tc := range cases {
		if got := WithinRelocatePrefixes(tc.dir, tc.prefixes); got != tc.want {
			t.Fatalf("WithinRelocatePrefixes(%q, %v) = %v, want %v", tc.dir, tc.prefixes, got, tc.want)
		}
	}
}

func TestCutCandidateSuffixAndStripConfinement(t *testing.T) {
	// POSIX suffix cutting and boundary safety.
	if got, ok := CutCandidateSuffix("/media/Show/ep1.mkv", pathalg.LocalPathFlavorPOSIX, "Show/ep1.mkv"); !ok || got != "/media" {
		t.Fatalf("CutCandidateSuffix POSIX = %q, %v", got, ok)
	}
	if got, ok := CutCandidateSuffix("/media/foobar.mkv", pathalg.LocalPathFlavorPOSIX, "bar.mkv"); ok {
		t.Fatalf("partial segment should not cut, got %q", got)
	}
	if got, ok := CutCandidateSuffix("/media/file.mkv", pathalg.LocalPathFlavorPOSIX, "media/file.mkv"); !ok || got != "/" {
		t.Fatalf("CutCandidateSuffix to root = %q, %v", got, ok)
	}

	// Confinement MUST prevent escaping /media to / or escaping /media/sub to /media!
	cands := StripFileSuffixCandidates("/media/file.mkv", []string{"media/file.mkv"}, []string{"/media"})
	if !slices.Equal(cands, []string{"/media/file.mkv"}) {
		t.Fatalf("expected /media escape blocked, got %v", cands)
	}
	cands = StripFileSuffixCandidates("/media/sub/file.mkv", []string{"sub/file.mkv"}, []string{"/media/sub"})
	if !slices.Equal(cands, []string{"/media/sub/file.mkv"}) {
		t.Fatalf("expected /media/sub escape blocked, got %v", cands)
	}
	cands = StripFileSuffixCandidates("/media/Show/Season1/ep1.mkv", []string{"Show/Season1/ep1.mkv"}, []string{"/media"})
	if !slices.Equal(cands, []string{"/media/Show/Season1/ep1.mkv", "/media"}) {
		t.Fatalf("unexpected multi-segment strip result: %v", cands)
	}
	// Traversal file paths must be ignored safely.
	cands = StripFileSuffixCandidates("/media/sub/file.mkv", []string{"../file.mkv", "/abs/file.mkv"}, []string{"/media"})
	if !slices.Equal(cands, []string{"/media/sub/file.mkv"}) {
		t.Fatalf("expected invalid rel paths ignored, got %v", cands)
	}

	// Windows case-insensitive suffix stripping & confinement.
	if got, ok := CutCandidateSuffix(`C:\Media\Show\EP01.MKV`, pathalg.LocalPathFlavorWindows, "show/ep01.mkv"); !ok || got != "C:/Media" {
		t.Fatalf("CutCandidateSuffix Windows = %q, %v", got, ok)
	}
	winCands := StripFileSuffixCandidates(`c:\Media\Show\EP01.MKV`, []string{"show/ep01.mkv", "media/show/ep01.mkv"}, []string{`C:\media`})
	if !slices.Equal(winCands, []string{"C:/Media/Show/EP01.MKV", "C:/Media"}) {
		t.Fatalf("unexpected Windows confined strip candidates: %v", winCands)
	}
	if empty := StripFileSuffixCandidates("/media/a", []string{"a"}, nil); empty != nil {
		t.Fatalf("empty allowedRoots must fail closed, got %v", empty)
	}
}

func TestRelocatePathMapLongestPrefixAndConfinement(t *testing.T) {
	compiled, err := CompileRelocatePathMaps([]RelocatePathMap{
		{From: "/storage", To: "/data"},
		{From: "/storage/movies/", To: "/mnt/movies"},
	}, pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatalf("CompileRelocatePathMaps: %v", err)
	}
	if compiled[0].From != "/storage/movies" {
		t.Fatalf("expected longest virtual prefix first, got %+v", compiled)
	}
	gotDir, gotRoot, ok := MapRelocateVirtualPath("/storage/movies/Dune", compiled, pathalg.LocalPathFlavorPOSIX)
	if !ok || gotDir != "/mnt/movies/Dune" || gotRoot != "/mnt/movies" {
		t.Fatalf("longest prefix mapping = (%q, %q, %v)", gotDir, gotRoot, ok)
	}
	if _, _, ok := MapRelocateVirtualPath("/storage2/file", compiled, pathalg.LocalPathFlavorPOSIX); ok {
		t.Fatal("prefix collision /storage2 must not match /storage")
	}
	if _, _, ok := MapRelocateVirtualPath("/storage/../secret", compiled, pathalg.LocalPathFlavorPOSIX); ok {
		t.Fatal("traversal /storage/../secret must not escape path_map")
	}
	if gotDir, gotRoot, ok := MapRelocateVirtualPath("/storage/sub/../ok", compiled, pathalg.LocalPathFlavorPOSIX); !ok || gotDir != "/data/ok" || gotRoot != "/data" {
		t.Fatalf("in-bounds cleaned subpath = (%q, %q, %v)", gotDir, gotRoot, ok)
	}

	// Windows mapping & reserved device name rejection.
	winMaps, err := CompileRelocatePathMaps([]RelocatePathMap{{From: "/storage", To: `C:\Data`}}, pathalg.LocalPathFlavorWindows)
	if err != nil {
		t.Fatalf("CompileRelocatePathMaps windows: %v", err)
	}
	if d, r, ok := MapRelocateVirtualPath("/storage/Movies/Dune", winMaps, pathalg.LocalPathFlavorWindows); !ok || d != "C:/Data/Movies/Dune" || r != "C:/Data" {
		t.Fatalf("Windows path_map = (%q, %q, %v)", d, r, ok)
	}
	if _, _, ok := MapRelocateVirtualPath("/storage/CON/file", winMaps, pathalg.LocalPathFlavorWindows); ok {
		t.Fatal("expected Windows reserved segment CON to be rejected")
	}
	if _, err := CompileRelocatePathMaps([]RelocatePathMap{{From: "/a", To: "/x"}, {From: "/a/", To: "/y"}}, pathalg.LocalPathFlavorPOSIX); err == nil {
		t.Fatal("expected duplicate virtual prefix rejection")
	}
}

func TestRelocateTaskVarsTemplateQueryAndJSONBodySafety(t *testing.T) {
	id, err := task.ParseTaskID("00000000000000ab")
	if err != nil {
		t.Fatal(err)
	}
	ih, err := task.ParseInfoHash("0123456789abcdef0123456789abcdef01234567")
	if err != nil {
		t.Fatal(err)
	}
	cat, err := task.ParseCategoryName("movies/4k")
	if err != nil {
		t.Fatal(err)
	}
	dir, err := pathalg.ParseLocalDirFor("/tmp/downloads", pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatal(err)
	}
	tk := &task.Task{
		ID:        id,
		Name:      "Film \"2024\" \n\\ {{task.dir}} & a=b/c?d#e",
		TargetDir: dir,
		InfoHash:  algebraic.Some(ih),
		Category:  algebraic.Some(cat),
		Protocol:  task.ProtocolBitTorrent,
	}
	vars := RelocateTaskVarsFromTask(tk)

	// Single-pass template expansion prevents second-order {{task.dir}} injection!
	got := ExpandRelocateTemplate("id={{task.id}}|name={{task.name}}|hash={{task.info_hash_upper}}|cat={{task.category}}|proto={{task.protocol}}|unk={{task.nope}}", vars)
	want := "id=00000000000000ab|name=" + tk.Name + "|hash=0123456789ABCDEF0123456789ABCDEF01234567|cat=movies/4k|proto=bt|unk={{task.nope}}"
	if got != want {
		t.Fatalf("ExpandRelocateTemplate mismatch:\ngot:  %q\nwant: %q", got, want)
	}

	// Query and URL path escaping prevent query/fragment/path injection.
	q := ExpandRelocateQuery(map[string]string{"name": "{{task.name}}", "hash": "{{task.info_hash}}"}, vars)
	if q.Get("name") != tk.Name || q.Get("hash") != ih.String() {
		t.Fatalf("ExpandRelocateQuery unexpected values: %v", q)
	}
	builtURL, err := AppendRelocateQueryParams(
		"https://api.example.local/my%20items/{{task.name}}?existing=1",
		map[string]string{"q": "{{task.name}}"},
		map[string]string{"apikey": "k=1&v=2"},
		vars,
	)
	if err != nil {
		t.Fatalf("AppendRelocateQueryParams: %v", err)
	}
	parsed, err := url.Parse(builtURL)
	if err != nil {
		t.Fatalf("url.Parse(%q): %v", builtURL, err)
	}
	if parsed.Fragment != "" {
		t.Fatalf("fragment injection occurred in %q", builtURL)
	}
	if parsed.Query().Get("q") != tk.Name || parsed.Query().Get("apikey") != "k=1&v=2" || parsed.Query().Get("existing") != "1" {
		t.Fatalf("query mismatch: %v", parsed.Query())
	}
	if _, err := AppendRelocateQueryParams("http://{{task.name}}/api", nil, nil, vars); err == nil {
		t.Fatal("expected authority placeholder rejection")
	}

	// Structured JSON body recursively expands only string leaves and escapes quotes/newlines/backslashes safely!
	bodyTmpl := map[string]any{
		"name":   "{{task.name}}",
		"nested": map[string]any{"hash": "{{task.info_hash_upper}}", "count": 3, "flag": true},
		"list":   []any{"{{task.id}}", "{{task.dir}}", 42},
	}
	rawJSON, err := MarshalRelocateJSONBody(bodyTmpl, vars)
	if err != nil {
		t.Fatalf("MarshalRelocateJSONBody: %v", err)
	}
	var decoded map[string]any
	if err := jsonv2.Unmarshal(rawJSON, &decoded); err != nil {
		t.Fatalf("marshaled body is invalid JSON (%s): %v", rawJSON, err)
	}
	if decoded["name"] != tk.Name {
		t.Fatalf("JSON body string leaf corrupted: got %q, want %q", decoded["name"], tk.Name)
	}
	nested := decoded["nested"].(map[string]any)
	if nested["hash"] != "0123456789ABCDEF0123456789ABCDEF01234567" || nested["count"] != float64(3) || nested["flag"] != true {
		t.Fatalf("unexpected nested JSON body: %#v", nested)
	}
	list := decoded["list"].([]any)
	if list[0] != "00000000000000ab" || list[1] != "/tmp/downloads" || list[2] != float64(42) {
		t.Fatalf("unexpected list JSON body: %#v", list)
	}

	// Excessively nested body_json must fail closed.
	deep := any("leaf")
	for range maxRelocateJSONBodyDepth + 2 {
		deep = map[string]any{"n": deep}
	}
	if _, err := ExpandRelocateJSONBody(deep, vars); err == nil {
		t.Fatal("expected depth overflow error for body_json")
	}
}

func TestAppendRelocateQueryParamsPathLiteralsAndTraversal(t *testing.T) {
	vars := RelocateTaskVars{ID: "00000000000000ab", Name: "a/b c"}
	got, err := AppendRelocateQueryParams(
		"https://api.example.local/v1/tasks:lookup/a%2Fb/@me/my%20dir/{{task.id}}/{{task.name}}",
		map[string]string{"k": "v"},
		nil,
		vars,
	)
	if err != nil {
		t.Fatalf("AppendRelocateQueryParams literal preservation failed: %v", err)
	}
	want := "https://api.example.local/v1/tasks:lookup/a%2Fb/@me/my%20dir/00000000000000ab/a%2Fb%20c?k=v"
	if got != want {
		t.Fatalf("literal path mangled:\ngot:  %s\nwant: %s", got, want)
	}

	// Reject empty, dot, dot-dot, percent-encoded dot traversal, userinfo, query/fragment placeholders, and unknown path placeholders.
	badCases := []struct {
		name   string
		rawURL string
		vars   RelocateTaskVars
	}{
		{"dotdot", "https://api.example.local/v1/items/{{task.name}}/status", RelocateTaskVars{Name: ".."}},
		{"dot", "https://api.example.local/v1/items/{{task.name}}/status", RelocateTaskVars{Name: "."}},
		{"empty", "https://api.example.local/v1/items/{{task.name}}/status", RelocateTaskVars{Name: ""}},
		{"pct_dot_dot", "https://api.example.local/v1/items/%2e{{task.name}}/status", RelocateTaskVars{Name: "."}},
		{"pct_dotdot_empty", "https://api.example.local/v1/items/%2E%2e{{task.name}}/status", RelocateTaskVars{Name: ""}},
		{"userinfo", "https://user:pass@api.example.local/v1", vars},
		{"query_placeholder", "https://api.example.local/v1?id={{task.id}}", vars},
		{"fragment_placeholder", "https://api.example.local/v1#{{task.id}}", vars},
		{"unknown_path_placeholder", "https://api.example.local/v1/{{unknown.field}}", vars},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			if res, err := AppendRelocateQueryParams(tc.rawURL, nil, nil, tc.vars); err == nil {
				t.Fatalf("%s: expected fail-closed error, got %q", tc.name, res)
			}
		})
	}
}
