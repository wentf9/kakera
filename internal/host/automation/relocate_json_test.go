package automation

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestEvalJSONPathSyntax(t *testing.T) {
	doc := map[string]any{
		"a": map[string]any{
			"b": map[string]any{"c": "leaf"},
			"arr": []any{
				map[string]any{"v": "first"},
				map[string]any{"v": "second"},
			},
			"dict": map[string]any{
				"z": map[string]any{"v": "last"},
				"a": map[string]any{"v": "alpha"},
			},
			"matrix": []any{
				[]any{"m00", "m01"},
				[]any{"m10"},
			},
		},
	}
	if got := EvalJSONPath(doc, "."); len(got) != 1 {
		t.Fatalf("EvalJSONPath(.) len = %d", len(got))
	}
	if got := EvalJSONPath(doc, ""); len(got) != 1 {
		t.Fatalf("EvalJSONPath('') len = %d", len(got))
	}
	if got := EvalJSONPath(doc, "a.b.c"); len(got) != 1 || got[0] != "leaf" {
		t.Fatalf("a.b.c = %v", got)
	}
	if got := EvalJSONPath(doc, "a.arr.1.v"); len(got) != 1 || got[0] != "second" {
		t.Fatalf("a.arr.1.v = %v", got)
	}
	if got := EvalJSONPath(doc, "a.arr[].v"); !slices.Equal(asStrings(got), []string{"first", "second"}) {
		t.Fatalf("a.arr[].v = %v", got)
	}
	if got := EvalJSONPath(doc, "a.dict.*.v"); !slices.Equal(asStrings(got), []string{"alpha", "last"}) {
		t.Fatalf("a.dict.*.v (deterministic sorted keys) = %v", got)
	}
	if got := EvalJSONPath(doc, "a.matrix[][]"); !slices.Equal(asStrings(got), []string{"m00", "m01", "m10"}) {
		t.Fatalf("a.matrix[][] = %v", got)
	}
	if got := EvalJSONPath(doc, "a..b"); got != nil {
		t.Fatalf("malformed path must return nil, got %v", got)
	}
	if got := EvalJSONPath(doc, "a.arr.99.v"); len(got) != 0 {
		t.Fatalf("out-of-bounds index must return empty, got %v", got)
	}
}

func TestCompiledJSONExtractSpecTransferShapes(t *testing.T) {
	spec, err := CompileJSONExtractSpec(RelocateJSONExtractSpec{
		OKPath:         "code",
		OKEquals:       200,
		ItemsPath:      "data",
		SkipIfNonEmpty: []string{"error"},
		Extract: []RelocateJSONExtractEntry{
			{Path: "destination"},
			{Path: "dst"},
			{
				Path:            "name",
				Regex:           `.* to \[([^\]]+)\]\((.+)\)$`,
				Template:        "${1}",
				SubpathTemplate: "${2}",
				EmitBaseAlso:    true,
			},
			{
				Path:     "name",
				Regex:    `.* to \[(.+)\]$`,
				Template: "${1}",
			},
			{
				Path:     "name",
				Regex:    `.* to (/[^\x00]+)$`,
				Template: "${1}",
			},
		},
	})
	if err != nil {
		t.Fatalf("CompileJSONExtractSpec: %v", err)
	}

	payload := []byte(`{
		"code": 200,
		"data": [
			{"name": "transfer Movie (2024) [4K] to [BD].mkv to [/storage](/movies/Movie (2024))", "error": ""},
			{"name": "transfer Clip [4K] to [BD].mkv to [/archive]", "error": null},
			{"name": "transfer Escape.mkv to [/storage](/../other)", "error": ""},
			{"name": "transfer Plain.mkv to /storage/plain", "error": ""},
			{"name": "transfer Failed.mkv to [/ignored]", "error": "disk full"}
		]
	}`)
	got, warnings, err := spec.ExtractBytes(payload, RelocateFileFormatJSON, 0, RelocateTaskVars{})
	if err != nil || len(warnings) != 0 {
		t.Fatalf("ExtractBytes failed: err=%v warnings=%v", err, warnings)
	}
	want := []string{
		"/storage",
		"/storage/movies/Movie (2024)",
		"/archive",
		"/storage/other",
		"/storage/plain",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("transfer extract mismatch:\ngot:  %v\nwant: %v", got, want)
	}

	// data: null with valid code=200 must yield 0 items and no error.
	got, _, err = spec.ExtractBytes([]byte(`{"code": 200, "data": null}`), RelocateFileFormatJSON, 0, RelocateTaskVars{})
	if err != nil || len(got) != 0 {
		t.Fatalf("expected empty success for data:null, got %v, %v", got, err)
	}

	// Fail-closed on missing code, wrong value, null code, or type mismatch ("200").
	for _, bad := range []string{`{"data": []}`, `{"code": 500, "data": []}`, `{"code": null, "data": []}`, `{"code": "200", "data": []}`} {
		if _, _, err := spec.ExtractBytes([]byte(bad), RelocateFileFormatJSON, 0, RelocateTaskVars{}); err == nil {
			t.Fatalf("expected ok_path fail-closed error for %s", bad)
		}
	}

	// Zero-value scalar ok_equals (0 and false) must match exact values and fail closed on missing/type mismatch.
	zeroSpec, err := CompileJSONExtractSpec(RelocateJSONExtractSpec{
		OKPath:   "errno",
		OKEquals: 0,
		Extract:  []RelocateJSONExtractEntry{{Path: "dest"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if out, _, err := zeroSpec.ExtractBytes([]byte(`{"errno": 0, "dest": "/ok"}`), RelocateFileFormatJSON, 0, RelocateTaskVars{}); err != nil || !slices.Equal(out, []string{"/ok"}) {
		t.Fatalf("errno=0 extract = %v, %v", out, err)
	}
	if _, _, err := zeroSpec.ExtractBytes([]byte(`{"dest": "/ok"}`), RelocateFileFormatJSON, 0, RelocateTaskVars{}); err == nil {
		t.Fatal("missing errno must fail closed")
	}
	boolSpec, err := CompileJSONExtractSpec(RelocateJSONExtractSpec{
		OKPath:   "failed",
		OKEquals: false,
		Extract:  []RelocateJSONExtractEntry{{Path: "dest"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if out, _, err := boolSpec.ExtractBytes([]byte(`{"failed": false, "dest": "/ok"}`), RelocateFileFormatJSON, 0, RelocateTaskVars{}); err != nil || !slices.Equal(out, []string{"/ok"}) {
		t.Fatalf("failed=false extract = %v, %v", out, err)
	}
	if _, _, err := boolSpec.ExtractBytes([]byte(`{"failed": 0, "dest": "/ok"}`), RelocateFileFormatJSON, 0, RelocateTaskVars{}); err == nil {
		t.Fatal("type mismatch 0 vs false must fail closed")
	}
}

func TestCompiledJSONExtractSpecHistoryMatcherAndFanOut(t *testing.T) {
	vars := RelocateTaskVars{
		InfoHash:      "abcdef0123456789abcdef0123456789abcdef01",
		InfoHashUpper: "ABCDEF0123456789ABCDEF0123456789ABCDEF01",
	}
	spec, err := CompileJSONExtractSpec(RelocateJSONExtractSpec{
		ItemsPath: "records",
		RequireEquals: map[string]any{
			"eventType":  "downloadFolderImported",
			"downloadId": "{{task.info_hash_upper}}",
		},
		IgnoreCase: true,
		Extract: []RelocateJSONExtractEntry{
			{Path: "data.importedPath"},
		},
	})
	if err != nil {
		t.Fatalf("CompileJSONExtractSpec: %v", err)
	}
	payload := []byte(`{
		"records": [
			{"eventType": "grabbed", "downloadId": "ABCDEF0123456789ABCDEF0123456789ABCDEF01", "data": {"importedPath": "/movies/wrong"}},
			{"eventType": "downloadFolderImported", "downloadId": "0000000000000000000000000000000000000000", "data": {"importedPath": "/movies/other"}},
			{"eventType": "downloadFolderImported", "downloadId": "abcdef0123456789abcdef0123456789abcdef01", "data": {"importedPath": "/movies/Film (2024)/Film.mkv"}}
		]
	}`)
	got, _, err := spec.ExtractBytes(payload, RelocateFileFormatJSON, 0, vars)
	if err != nil || !slices.Equal(got, []string{"/movies/Film (2024)/Film.mkv"}) {
		t.Fatalf("history matcher extract = %v, %v", got, err)
	}

	// Nested files[].dest fan-out.
	fanSpec, err := CompileJSONExtractSpec(RelocateJSONExtractSpec{
		ItemsPath: "items",
		Extract:   []RelocateJSONExtractEntry{{Path: "files[].dest"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	fanPayload := []byte(`{"items": [{"files": [{"dest": "/dest/a"}, {"dest": "/dest/b"}, {"dest": "/dest/a"}]}]}`)
	got, _, err = fanSpec.ExtractBytes(fanPayload, RelocateFileFormatJSON, 0, RelocateTaskVars{})
	if err != nil || !slices.Equal(got, []string{"/dest/a", "/dest/b"}) {
		t.Fatalf("fan-out extract = %v, %v", got, err)
	}
}

func TestCompiledJSONExtractSpecRootShapesAndNDJSON(t *testing.T) {
	rootDotSpec, err := CompileJSONExtractSpec(RelocateJSONExtractSpec{
		ItemsPath: ".",
		Extract:   []RelocateJSONExtractEntry{{Path: "."}},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Root array of strings.
	got, _, err := rootDotSpec.ExtractBytes([]byte(`["/a", "/b"]`), RelocateFileFormatJSON, 0, RelocateTaskVars{})
	if err != nil || !slices.Equal(got, []string{"/a", "/b"}) {
		t.Fatalf("root array = %v, %v", got, err)
	}
	// Root string scalar.
	got, _, err = rootDotSpec.ExtractBytes([]byte(`"/solo"`), RelocateFileFormatJSON, 0, RelocateTaskVars{})
	if err != nil || !slices.Equal(got, []string{"/solo"}) {
		t.Fatalf("root string = %v, %v", got, err)
	}
	// Root object.
	rootObjSpec, err := CompileJSONExtractSpec(RelocateJSONExtractSpec{
		Extract: []RelocateJSONExtractEntry{{Path: "dest"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	got, _, err = rootObjSpec.ExtractBytes([]byte(`{"dest": "/obj"}`), RelocateFileFormatJSON, 0, RelocateTaskVars{})
	if err != nil || !slices.Equal(got, []string{"/obj"}) {
		t.Fatalf("root object = %v, %v", got, err)
	}

	// NDJSON: skip blanks, report parse warning without aborting valid lines, enforce max_lines tail window.
	ndjsonSpec, err := CompileJSONExtractSpec(RelocateJSONExtractSpec{
		RequireEquals: map[string]any{"event": "moved"},
		Extract:       []RelocateJSONExtractEntry{{Path: "dest"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	ndjsonData := []byte(strings.Join([]string{
		`{"event": "moved", "dest": "/data/old1"}`,
		``,
		`{not valid json`,
		`{"event": "moved", "dest": "/data/new2"}`,
		`{"event": "skip", "dest": "/data/ignored"}`,
		`{"event": "moved", "dest": "/data/new3"}`,
	}, "\n"))
	got, warnings, err := ndjsonSpec.ExtractBytes(ndjsonData, RelocateFileFormatNDJSON, 3, RelocateTaskVars{})
	if err != nil {
		t.Fatalf("NDJSON extract failed: %v", err)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "line 3") {
		t.Fatalf("expected 1 warning for line 3, got %v", warnings)
	}
	// Last 3 valid JSON lines are: new2, skip, new3 -> old1 evicted by max_lines=3.
	if !slices.Equal(got, []string{"/data/new2", "/data/new3"}) {
		t.Fatalf("NDJSON bounded extract = %v, want [/data/new2 /data/new3]", got)
	}

	// DecodeRelocateJSON preserves NDJSON warnings directly as well.
	docs, decWarn, err := DecodeRelocateJSON(ndjsonData, RelocateFileFormatNDJSON, 2)
	if err != nil || len(docs) != 2 || len(decWarn) != 1 {
		t.Fatalf("DecodeRelocateJSON = docs:%d warnings:%v err:%v", len(docs), decWarn, err)
	}
}

func TestCompileJSONExtractSpecRejectsInvalid(t *testing.T) {
	cases := []RelocateJSONExtractSpec{
		{}, // empty extract
		{OKEquals: 200, Extract: []RelocateJSONExtractEntry{{Path: "a"}}},                                       // ok_equals without ok_path
		{OKPath: "code", OKEquals: []string{"bad"}, Extract: []RelocateJSONExtractEntry{{Path: "a"}}},           // non-scalar ok_equals
		{OKPath: "code", Extract: []RelocateJSONExtractEntry{{Path: "a"}}},                                      // nil ok_equals
		{Extract: []RelocateJSONExtractEntry{{Path: "a", Template: "${1}"}}},                                    // template without regex
		{Extract: []RelocateJSONExtractEntry{{Path: "a", SubpathTemplate: "${1}"}}},                             // subpath without regex
		{Extract: []RelocateJSONExtractEntry{{Path: "a", EmitBaseAlso: true}}},                                  // emit_base_also without regex
		{Extract: []RelocateJSONExtractEntry{{Path: "a", Regex: "["}}},                                          // invalid regex
		{Extract: []RelocateJSONExtractEntry{{Path: "a", Regex: strings.Repeat("a", MaxRelocateRegexBytes+1)}}}, // regex too long
		{RequireEquals: map[string]any{"k": map[string]any{}}, Extract: []RelocateJSONExtractEntry{{Path: "a"}}},
	}
	for i, tc := range cases {
		if _, err := CompileJSONExtractSpec(tc); err == nil {
			t.Fatalf("case %d: expected compile error", i)
		}
	}
}

func asStrings(vals []any) []string {
	out := make([]string, 0, len(vals))
	for _, v := range vals {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func TestNDJSONBoundedRingAndWarningCap(t *testing.T) {
	var validBuf strings.Builder
	for i := 1; i <= 200; i++ {
		fmt.Fprintf(&validBuf, `{"dest": "/data/item-%03d"}`+"\n", i)
	}
	spec, err := CompileJSONExtractSpec(RelocateJSONExtractSpec{
		Extract: []RelocateJSONExtractEntry{{Path: "dest"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	got, warnings, err := spec.ExtractBytes([]byte(validBuf.String()), RelocateFileFormatNDJSON, 5, RelocateTaskVars{})
	if err != nil || len(warnings) != 0 {
		t.Fatalf("ExtractBytes ring test failed: err=%v warnings=%v", err, warnings)
	}
	want := []string{"/data/item-196", "/data/item-197", "/data/item-198", "/data/item-199", "/data/item-200"}
	if !slices.Equal(got, want) {
		t.Fatalf("ring chronological order mismatch:\ngot:  %v\nwant: %v", got, want)
	}

	// Exceeding MaxRelocateNDJSONWarnings must cap warnings with a single omission summary.
	var badBuf strings.Builder
	for range MaxRelocateNDJSONWarnings + 70 {
		badBuf.WriteString("{broken json\n")
	}
	badBuf.WriteString(`{"dest": "/data/survived"}` + "\n")
	got, warnings, err = spec.ExtractBytes([]byte(badBuf.String()), RelocateFileFormatNDJSON, 10, RelocateTaskVars{})
	if err != nil {
		t.Fatalf("ExtractBytes with malformed lines failed: %v", err)
	}
	if !slices.Equal(got, []string{"/data/survived"}) {
		t.Fatalf("expected valid line to survive malformed flood, got %v", got)
	}
	if len(warnings) != MaxRelocateNDJSONWarnings+1 || !strings.Contains(warnings[len(warnings)-1], "70 more warnings omitted") {
		t.Fatalf("expected capped warnings (%d + summary), got len=%d last=%q", MaxRelocateNDJSONWarnings, len(warnings), warnings[len(warnings)-1])
	}
}

func TestCompiledJSONExtractSpecEmptyTaskPlaceholderAndControlChars(t *testing.T) {
	// Non-empty template containing {{task.*}} that expands to "" must NOT match empty JSON values.
	spec, err := CompileJSONExtractSpec(RelocateJSONExtractSpec{
		ItemsPath:     "records",
		RequireEquals: map[string]any{"downloadId": "{{task.info_hash_upper}}"},
		Extract:       []RelocateJSONExtractEntry{{Path: "dest"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	payload := []byte(`{"records": [{"downloadId": "", "dest": "/should-not-match"}]}`)
	got, _, err := spec.ExtractBytes(payload, RelocateFileFormatJSON, 0, RelocateTaskVars{})
	if err != nil || len(got) != 0 {
		t.Fatalf("empty expanded task placeholder must not match empty field, got %v, %v", got, err)
	}

	// Explicit literal "" in require_equals MUST still match empty string values.
	litSpec, err := CompileJSONExtractSpec(RelocateJSONExtractSpec{
		ItemsPath:     "records",
		RequireEquals: map[string]any{"error": ""},
		Extract:       []RelocateJSONExtractEntry{{Path: "dest"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	got, _, err = litSpec.ExtractBytes([]byte(`{"records": [{"error": "", "dest": "/ok"}, {"error": "fail", "dest": "/no"}]}`), RelocateFileFormatJSON, 0, RelocateTaskVars{})
	if err != nil || !slices.Equal(got, []string{"/ok"}) {
		t.Fatalf("literal empty require_equals failed: got %v, %v", got, err)
	}

	// Control characters in direct extracted string or regex base must be rejected fail-closed.
	ctrlSpec, err := CompileJSONExtractSpec(RelocateJSONExtractSpec{
		Extract: []RelocateJSONExtractEntry{
			{Path: "direct"},
			{Path: "line", Regex: `to \[([^\]]+)\]$`, Template: "${1}"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	got, _, err = ctrlSpec.ExtractBytes([]byte(`{"direct": "/data/bad\nline", "line": "mv to [/data/bad\tdir]"}`), RelocateFileFormatJSON, 0, RelocateTaskVars{})
	if err != nil || len(got) != 0 {
		t.Fatalf("expected control-char candidates rejected, got %v, %v", got, err)
	}
}
