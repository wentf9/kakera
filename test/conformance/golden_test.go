package conformance

import (
	"bytes"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"go.uber.org/goleak"
)

func TestGolden_Aria2WireFormatAndRecordedFixtures(t *testing.T) {
	defer goleak.VerifyNone(t)

	env := newConformanceEnv(t, envOptions{secret: testRPCSecret})
	defer env.close()

	t.Run("ariang_connect_multicall", func(t *testing.T) {
		connectReq := renderFixtureTemplate(t, "ariang_connect_multicall.req.json", map[string]string{
			"{{TOKEN}}": env.tokenParam(),
		})
		code, _, connectRaw := env.postRaw(connectReq)
		if code != http.StatusOK {
			t.Fatalf("connect golden HTTP %d: %s", code, string(connectRaw))
		}
		auditAria2WireJSON(t, "ariang_connect_multicall", connectRaw)
		assertMatchesGolden(t, "ariang_connect_multicall.golden.json", connectRaw, env, nil)
	})

	t.Run("auth_unauthorized", func(t *testing.T) {
		unauthReq := readTestdata(t, "aria2_auth_unauthorized.req.json")
		code, _, unauthRaw := env.postRaw(unauthReq)
		if code != http.StatusBadRequest {
			t.Fatalf("unauth golden HTTP %d, want 400: %s", code, string(unauthRaw))
		}
		assertMatchesGolden(t, "aria2_auth_unauthorized.golden.json", unauthRaw, env, nil)
	})

	payload := makeDeterministicPayload(0xd1, 3<<20)
	fileURL := env.fileSrv.addStatic("/golden/golden-3m.bin", payload, "")
	gid := callRPC[string](env, "golden-add", "aria2.addUri", []string{fileURL}, map[string]any{"out": "golden-3m.bin"})
	env.waitStatus(gid, "complete", testPollTimeout)
	gidMap := map[string]string{gid: "<GID_1>"}

	statusReq := map[string]any{
		"jsonrpc": "2.0",
		"id":      "golden-status-1",
		"method":  "aria2.tellStatus",
		"params":  []any{env.tokenParam(), gid},
	}
	code, _, statusRaw := env.postJSON(statusReq)
	if code != http.StatusOK {
		t.Fatalf("tellStatus golden HTTP %d: %s", code, string(statusRaw))
	}
	auditAria2WireJSON(t, "aria2_tell_status_complete", statusRaw)
	assertMatchesGolden(t, "aria2_tell_status_complete.golden.json", statusRaw, env, gidMap)

	t.Run("motrix_batch_poll", func(t *testing.T) {
		batchReq := renderFixtureTemplate(t, "motrix_batch_poll.req.json", map[string]string{
			"{{TOKEN}}": env.tokenParam(),
		})
		code, _, batchRaw := env.postRaw(batchReq)
		if code != http.StatusOK {
			t.Fatalf("motrix batch golden HTTP %d: %s", code, string(batchRaw))
		}
		auditAria2WireJSON(t, "motrix_batch_poll", batchRaw)
		assertMatchesGolden(t, "motrix_batch_poll.golden.json", batchRaw, env, gidMap)
	})

	t.Run("getFiles_wire_compliance", func(t *testing.T) {
		filesReq := map[string]any{
			"jsonrpc": "2.0",
			"id":      "golden-files-1",
			"method":  "aria2.getFiles",
			"params":  []any{env.tokenParam(), gid},
		}
		code, _, filesRaw := env.postJSON(filesReq)
		if code != http.StatusOK {
			t.Fatalf("getFiles wire check HTTP %d: %s", code, string(filesRaw))
		}
		auditAria2WireJSON(t, "aria2_get_files", filesRaw)
		assertRawFileArrayCompliance(t, filesRaw)
	})
}

func readTestdata(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("read testdata/%s: %v", name, err)
	}
	return string(b)
}

func renderFixtureTemplate(t *testing.T, name string, replacements map[string]string) string {
	t.Helper()
	text := readTestdata(t, name)
	for k, v := range replacements {
		text = strings.ReplaceAll(text, k, v)
	}
	return text
}

func assertMatchesGolden(
	t *testing.T,
	goldenName string,
	actualRaw []byte,
	env *conformanceEnv,
	gidMap map[string]string,
) {
	t.Helper()
	normalized := normalizeDynamicJSON(t, actualRaw, env, gidMap)
	got := canonicalFormatJSON(t, normalized)
	want := canonicalFormatJSON(t, []byte(readTestdata(t, goldenName)))
	if !bytes.Equal(got, want) {
		t.Fatalf("golden mismatch for %s:\n--- got ---\n%s\n--- want ---\n%s", goldenName, string(got), string(want))
	}
}

func normalizeDynamicJSON(t *testing.T, raw []byte, env *conformanceEnv, gidMap map[string]string) []byte {
	t.Helper()
	var val any
	if err := jsonv2.Unmarshal(raw, &val); err != nil {
		t.Fatalf("unmarshal for normalization: %v (raw=%s)", err, string(raw))
	}
	norm := normalizeJSONValue(val, env.downloadDir.Raw(), env.fileSrv.srv.URL, gidMap)
	out, err := jsonv2.Marshal(norm)
	if err != nil {
		t.Fatalf("marshal normalized json: %v", err)
	}
	return out
}

func normalizeJSONValue(v any, downloadDir, fileSrvURL string, gidMap map[string]string) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, elem := range x {
			out[k] = normalizeJSONValue(elem, downloadDir, fileSrvURL, gidMap)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, elem := range x {
			out[i] = normalizeJSONValue(elem, downloadDir, fileSrvURL, gidMap)
		}
		return out
	case string:
		if repl, ok := gidMap[x]; ok {
			return repl
		}
		s := x
		if fileSrvURL != "" {
			s = strings.ReplaceAll(s, fileSrvURL, "<FILE_SERVER_URL>")
		}
		return normalizeDownloadDirPath(s, downloadDir)
	default:
		return v
	}
}

func normalizeDownloadDirPath(s, downloadDir string) string {
	if downloadDir == "" {
		return s
	}
	slashDir := strings.ReplaceAll(downloadDir, `\`, "/")
	trimmedSlashDir := strings.TrimRight(slashDir, "/")
	slashS := strings.ReplaceAll(s, `\`, "/")

	if s == downloadDir || slashS == slashDir || (trimmedSlashDir != "" && slashS == trimmedSlashDir) {
		return "<DOWNLOAD_DIR>"
	}
	if trimmedSlashDir != "" && strings.HasPrefix(slashS, trimmedSlashDir+"/") {
		return "<DOWNLOAD_DIR>" + strings.TrimPrefix(slashS, trimmedSlashDir)
	}
	if slashDir == "/" && strings.HasPrefix(slashS, "/") {
		return "<DOWNLOAD_DIR>" + slashS
	}
	return s
}

func TestNormalizeJSONValue_WindowsDownloadDirPaths(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		downloadDir string
		fileSrvURL  string
		gidMap      map[string]string
		in          any
		want        any
	}{
		{
			name:        "windows_dir_and_forward_slash_file_path",
			downloadDir: `C:\Users\RUNNER~1\AppData\Local\Temp\TestGolden\001\downloads`,
			fileSrvURL:  "http://127.0.0.1:45678",
			gidMap:      map[string]string{"0123456789abcdef": "<GID_1>"},
			in: map[string]any{
				"gid": "0123456789abcdef",
				"dir": `C:\Users\RUNNER~1\AppData\Local\Temp\TestGolden\001\downloads`,
				"files": []any{
					map[string]any{
						"path": "C:/Users/RUNNER~1/AppData/Local/Temp/TestGolden/001/downloads/golden-3m.bin",
						"uri":  "http://127.0.0.1:45678/golden/golden-3m.bin",
					},
					map[string]any{
						"path": `C:\Users\RUNNER~1\AppData\Local\Temp\TestGolden\001\downloads\sub\nested.bin`,
					},
				},
				"other": "C:/Users/RUNNER~1/AppData/Local/Temp/TestGolden/001/downloads-other/file.bin",
			},
			want: map[string]any{
				"gid": "<GID_1>",
				"dir": "<DOWNLOAD_DIR>",
				"files": []any{
					map[string]any{
						"path": "<DOWNLOAD_DIR>/golden-3m.bin",
						"uri":  "<FILE_SERVER_URL>/golden/golden-3m.bin",
					},
					map[string]any{
						"path": "<DOWNLOAD_DIR>/sub/nested.bin",
					},
				},
				"other": "C:/Users/RUNNER~1/AppData/Local/Temp/TestGolden/001/downloads-other/file.bin",
			},
		},
		{
			name:        "windows_trailing_backslash",
			downloadDir: `C:\tmp\downloads\`,
			in: map[string]any{
				"dir":       `C:\tmp\downloads\`,
				"slashPath": "C:/tmp/downloads/golden-3m.bin",
				"bsPath":    `C:\tmp\downloads\golden-3m.bin`,
			},
			want: map[string]any{
				"dir":       "<DOWNLOAD_DIR>",
				"slashPath": "<DOWNLOAD_DIR>/golden-3m.bin",
				"bsPath":    "<DOWNLOAD_DIR>/golden-3m.bin",
			},
		},
		{
			name:        "windows_drive_root",
			downloadDir: `C:\`,
			in: map[string]any{
				"dir":  `C:\`,
				"path": "C:/golden-3m.bin",
			},
			want: map[string]any{
				"dir":  "<DOWNLOAD_DIR>",
				"path": "<DOWNLOAD_DIR>/golden-3m.bin",
			},
		},
		{
			name:        "posix_paths_and_sibling_prefix",
			downloadDir: "/tmp/test/downloads",
			in: map[string]any{
				"dir":     "/tmp/test/downloads",
				"path":    "/tmp/test/downloads/golden-3m.bin",
				"sibling": "/tmp/test/downloads-extra/golden-3m.bin",
			},
			want: map[string]any{
				"dir":     "<DOWNLOAD_DIR>",
				"path":    "<DOWNLOAD_DIR>/golden-3m.bin",
				"sibling": "/tmp/test/downloads-extra/golden-3m.bin",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := normalizeJSONValue(tc.in, tc.downloadDir, tc.fileSrvURL, tc.gidMap)
			gotJSON, err := jsonv2.Marshal(got, jsonv2.Deterministic(true))
			if err != nil {
				t.Fatalf("marshal got: %v", err)
			}
			wantJSON, err := jsonv2.Marshal(tc.want, jsonv2.Deterministic(true))
			if err != nil {
				t.Fatalf("marshal want: %v", err)
			}
			if !bytes.Equal(gotJSON, wantJSON) {
				t.Fatalf("normalizeJSONValue mismatch:\n--- got ---\n%s\n--- want ---\n%s", string(gotJSON), string(wantJSON))
			}
		})
	}
}

func canonicalFormatJSON(t *testing.T, raw []byte) []byte {
	t.Helper()
	var val any
	if err := jsonv2.Unmarshal(raw, &val); err != nil {
		t.Fatalf("canonicalFormatJSON unmarshal: %v", err)
	}
	out, err := jsonv2.Marshal(val, jsonv2.Deterministic(true), jsontext.WithIndent("  "))
	if err != nil {
		t.Fatalf("canonicalFormatJSON marshal: %v", err)
	}
	return append(bytes.TrimSpace(out), '\n')
}

func auditAria2WireJSON(t *testing.T, label string, raw []byte) {
	t.Helper()
	gidRe := regexp.MustCompile(`^[0-9a-f]{16}$`)
	intFields := map[string]bool{
		"totalLength":     true,
		"completedLength": true,
		"uploadLength":    true,
		"downloadSpeed":   true,
		"uploadSpeed":     true,
		"connections":     true,
		"pieceLength":     true,
		"numPieces":       true,
		"numActive":       true,
		"numWaiting":      true,
		"numStopped":      true,
		"numStoppedTotal": true,
		"length":          true,
		"index":           true,
		"errorCode":       true,
		"verifiedLength":  true,
	}
	auditWireNode(t, label, jsontext.Value(raw), gidRe, intFields)
}

func auditWireNode(t *testing.T, path string, node jsontext.Value, gidRe *regexp.Regexp, intFields map[string]bool) {
	t.Helper()
	switch node.Kind() {
	case '[':
		var arr []jsontext.Value
		if err := jsonv2.Unmarshal(node, &arr); err != nil {
			t.Fatalf("%s: unmarshal array: %v", path, err)
		}
		for i, elem := range arr {
			auditWireNode(t, path+"["+strconv.Itoa(i)+"]", elem, gidRe, intFields)
		}
	case '{':
		var obj map[string]jsontext.Value
		if err := jsonv2.Unmarshal(node, &obj); err != nil {
			t.Fatalf("%s: unmarshal object: %v", path, err)
		}
		auditWireObject(t, path, obj, gidRe, intFields)
	}
}

func auditWireObject(
	t *testing.T,
	path string,
	obj map[string]jsontext.Value,
	gidRe *regexp.Regexp,
	intFields map[string]bool,
) {
	t.Helper()
	for k, v := range obj {
		fieldPath := path + "." + k
		if intFields[k] {
			assertJSONStringDecimal(t, fieldPath, v)
		}
		switch k {
		case "gid":
			s := decodeJSONString(t, v)
			if !gidRe.MatchString(s) {
				t.Errorf("%s: gid %q does not match ^[0-9a-f]{16}$", fieldPath, s)
			}
		case "selected":
			s := decodeJSONString(t, v)
			if s != "true" && s != "false" {
				t.Errorf("%s: selected = %q, want \"true\" or \"false\"", fieldPath, s)
			}
		case "files":
			assertFileSliceTokens(t, fieldPath, v)
		case "bitfield":
			assertValidBitfieldWire(t, obj)
		}
		if v.Kind() == '{' || v.Kind() == '[' {
			auditWireNode(t, fieldPath, v, gidRe, intFields)
		}
	}
}

func assertJSONStringDecimal(t *testing.T, fieldPath string, v jsontext.Value) {
	t.Helper()
	if v.Kind() != '"' {
		t.Errorf("%s must be a JSON string (never a JSON number), got kind %q (%s)", fieldPath, v.Kind(), string(v))
		return
	}
	s := decodeJSONString(t, v)
	if _, err := strconv.ParseInt(s, 10, 64); err != nil {
		t.Errorf("%s = %q is not a decimal integer string: %v", fieldPath, s, err)
	}
}

func assertFileSliceTokens(t *testing.T, fieldPath string, raw jsontext.Value) {
	t.Helper()
	if raw.Kind() != '[' {
		t.Errorf("%s must be JSON array, got %s", fieldPath, string(raw))
		return
	}
	var files []map[string]jsontext.Value
	if err := jsonv2.Unmarshal(raw, &files); err != nil {
		t.Errorf("%s unmarshal file list: %v", fieldPath, err)
		return
	}
	for i, f := range files {
		wantIdx := strconv.Itoa(i + 1)
		if idxRaw, ok := f["index"]; !ok || idxRaw.Kind() != '"' || decodeJSONString(t, idxRaw) != wantIdx {
			t.Errorf("%s[%d].index = %s, want 1-based string %q", fieldPath, i, string(idxRaw), wantIdx)
		}
		if selRaw, ok := f["selected"]; !ok || selRaw.Kind() != '"' {
			t.Errorf("%s[%d].selected must be JSON string \"true\"/\"false\", got %s", fieldPath, i, string(selRaw))
		}
	}
}

func assertRawFileArrayCompliance(t *testing.T, envelopeRaw []byte) {
	t.Helper()
	var env rpcEnvelope
	if err := jsonv2.Unmarshal(envelopeRaw, &env); err != nil || env.Error != nil {
		t.Fatalf("getFiles envelope err=%v rpcErr=%+v", err, env.Error)
	}
	assertFileSliceTokens(t, "aria2.getFiles.result", env.Result)
}
