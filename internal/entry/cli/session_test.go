package cli_test

import (
	"bytes"
	"errors"
	"slices"
	"strings"
	"testing"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/internal/entry/cli"
)

func TestParseAria2Session_RealWorldMultiEntry(t *testing.T) {
	defer goleak.VerifyNone(t)

	const sessionDoc = "" +
		"# aria2 saved session file\n" +
		"\n" +
		"https://mirror1.example.com/releases/ubuntu.iso\thttps://mirror2.example.com/releases/ubuntu.iso\t\n" +
		" gid=2089b05ecca3d829\n" +
		" dir=/data/downloads\n" +
		" out=ubuntu-24.04.iso\n" +
		" split=8\n" +
		" split=16\n" +
		" max-connection-per-server=16\n" +
		" max-download-limit=20M\n" +
		" checksum=sha-256=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\n" +
		" check-certificate=false\n" +
		" all-proxy=http://127.0.0.1:7890\n" +
		" user-agent=Mozilla/5.0 (Kakera)\n" +
		" referer=https://releases.example.com/\n" +
		" header=Authorization: Bearer token-123\n" +
		"\theader=Cookie: sid=abc\n" +
		" header=X-Trace-ID: trace-42\n" +
		" enable-mmap=false\n" +
		" pause=true\n" +
		"\n" +
		"  # Magnet task with BT options\n" +
		"magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567&dn=linux-distro&tr=https%3A%2F%2Ftracker.example.org%2Fannounce\n" +
		"\tdir=/data/torrents\n" +
		"\tselect-file=1-3,5\n" +
		"\tseed-ratio=2.0\n" +
		"\tseed-time=120\n" +
		"\tbt-tracker=udp://tracker.example.org:6969\n" +
		"\tpause=true\n" +
		"\tpause=false\n" +
		"\n" +
		"http://archive.example.org/plain.tar.gz\n"

	entries, err := cli.ParseAria2Session(strings.NewReader(sessionDoc))
	if err != nil {
		t.Fatalf("ParseAria2Session: %v", err)
	}
	if len(entries) != 3 {
		t.Fatalf("len(entries) = %d, want 3", len(entries))
	}

	assertFirstSessionEntry(t, entries[0])
	assertSecondSessionEntry(t, entries[1])

	e2 := entries[2]
	if e2.Line != 32 || !slices.Equal(e2.URIs, []string{"http://archive.example.org/plain.tar.gz"}) || e2.Paused || len(e2.Options) != 0 {
		t.Fatalf("unexpected entry[2]: %+v", e2)
	}
	if m := e2.ToAria2OptionMap(); m != nil {
		t.Fatalf("entry[2].ToAria2OptionMap() = %v, want nil", m)
	}
}

func assertFirstSessionEntry(t *testing.T, e cli.SessionEntry) {
	t.Helper()
	wantURIs := []string{
		"https://mirror1.example.com/releases/ubuntu.iso",
		"https://mirror2.example.com/releases/ubuntu.iso",
	}
	if e.Line != 3 || !slices.Equal(e.URIs, wantURIs) {
		t.Fatalf("entry[0] line/URIs = (%d, %v), want (3, %v)", e.Line, e.URIs, wantURIs)
	}
	if !e.Paused {
		t.Fatal("entry[0].Paused = false, want true")
	}
	if _, hasPause := e.Options["pause"]; hasPause {
		t.Fatal("pause directive should not be duplicated in entry[0].Options")
	}
	wantHeaders := []string{
		"Authorization: Bearer token-123",
		"Cookie: sid=abc",
		"X-Trace-ID: trace-42",
	}
	if !slices.Equal(e.Options["header"], wantHeaders) {
		t.Fatalf("entry[0] headers = %v, want %v", e.Options["header"], wantHeaders)
	}
	scalarExpectations := map[string]string{
		"gid":                       "2089b05ecca3d829",
		"dir":                       "/data/downloads",
		"out":                       "ubuntu-24.04.iso",
		"split":                     "16",
		"max-connection-per-server": "16",
		"max-download-limit":        "20M",
		"checksum":                  "sha-256=" + strings.Repeat("a", 64),
		"check-certificate":         "false",
		"all-proxy":                 "http://127.0.0.1:7890",
		"user-agent":                "Mozilla/5.0 (Kakera)",
		"referer":                   "https://releases.example.com/",
		"enable-mmap":               "false",
	}
	for k, want := range scalarExpectations {
		if got := e.Options[k]; !slices.Equal(got, []string{want}) {
			t.Errorf("entry[0].Options[%q] = %v, want [%q]", k, got, want)
		}
	}

	optMap := e.ToAria2OptionMap()
	gotHeaders, ok := optMap["header"].([]string)
	if !ok || !slices.Equal(gotHeaders, wantHeaders) {
		t.Fatalf("ToAria2OptionMap()[header] = %#v, want %v", optMap["header"], wantHeaders)
	}
	gotHeaders[0] = "mutated"
	if e.Options["header"][0] == "mutated" {
		t.Fatal("ToAria2OptionMap must clone header slice")
	}
	if optMap["check-certificate"] != "false" || optMap["split"] != "16" || optMap["gid"] != "2089b05ecca3d829" {
		t.Errorf("unexpected ToAria2OptionMap scalars: %+v", optMap)
	}
}

func assertSecondSessionEntry(t *testing.T, e cli.SessionEntry) {
	t.Helper()
	if e.Line != 23 || len(e.URIs) != 1 || !strings.HasPrefix(e.URIs[0], "magnet:?xt=urn:btih:") {
		t.Fatalf("entry[1] line/URIs = (%d, %v)", e.Line, e.URIs)
	}
	if e.Paused {
		t.Fatal("entry[1].Paused = true, want false (last pause=false wins)")
	}
	for k, want := range map[string]string{
		"dir":         "/data/torrents",
		"select-file": "1-3,5",
		"seed-ratio":  "2.0",
		"seed-time":   "120",
		"bt-tracker":  "udp://tracker.example.org:6969",
	} {
		if got := e.Options[k]; !slices.Equal(got, []string{want}) {
			t.Errorf("entry[1].Options[%q] = %v, want [%q]", k, got, want)
		}
	}
}

func TestParseAria2Session_CRLFUTF8BOMAndEmptyInputs(t *testing.T) {
	defer goleak.VerifyNone(t)

	for _, raw := range []string{"", "   \r\n\t\r\n", "# only comments\r\n  # indented comment\r\n"} {
		entries, err := cli.ParseAria2Session(strings.NewReader(raw))
		if err != nil {
			t.Fatalf("ParseAria2Session(%q): %v", raw, err)
		}
		if len(entries) != 0 {
			t.Fatalf("ParseAria2Session(%q) returned %d entries, want 0", raw, len(entries))
		}
	}

	bomCRLF := "\xef\xbb\xbfhttps://example.com/a.bin\thttps://cdn.example.com/a.bin\r\n dir=/dl\r\n user-agent=\r\n pause=true"
	entries, err := cli.ParseAria2Session(strings.NewReader(bomCRLF))
	if err != nil {
		t.Fatalf("ParseAria2Session(BOM+CRLF): %v", err)
	}
	if len(entries) != 1 || entries[0].Line != 1 || !entries[0].Paused {
		t.Fatalf("unexpected BOM+CRLF entry: %+v", entries)
	}
	if !slices.Equal(entries[0].URIs, []string{"https://example.com/a.bin", "https://cdn.example.com/a.bin"}) {
		t.Fatalf("URIs = %v", entries[0].URIs)
	}
	if got := entries[0].Options["user-agent"]; !slices.Equal(got, []string{""}) {
		t.Fatalf("user-agent = %v, want [\"\"]", got)
	}
}

func TestParseAria2Session_MalformedAndRedactedErrors(t *testing.T) {
	defer goleak.VerifyNone(t)

	cases := []struct {
		name      string
		raw       []byte
		wantErr   error
		wantSub   string
		noLeakStr string
	}{
		{
			name:    "orphan-space-option-line-1",
			raw:     []byte(" dir=/tmp\nhttps://example.com/a.bin\n"),
			wantErr: cli.ErrInvalidSession,
			wantSub: "line 1",
		},
		{
			name:    "orphan-tab-option-after-comment",
			raw:     []byte("# header comment\n\n\tsplit=8\n"),
			wantErr: cli.ErrInvalidSession,
			wantSub: "line 3",
		},
		{
			name:    "nul-byte-in-uri",
			raw:     []byte("https://example.com/a\x00.bin\n"),
			wantErr: cli.ErrInvalidSession,
			wantSub: "line 1",
		},
		{
			name:    "nul-byte-in-option",
			raw:     []byte("https://example.com/a.bin\n dir=/tmp\x00bad\n"),
			wantErr: cli.ErrInvalidSession,
			wantSub: "line 2",
		},
		{
			name:    "embedded-cr-midline",
			raw:     []byte("https://example.com/a.bin\n out=foo\rbar\n"),
			wantErr: cli.ErrInvalidSession,
			wantSub: "line 2",
		},
		{
			name:    "ascii-bell-control-char",
			raw:     []byte("https://example.com/a.bin\n out=foo\x07bar\n"),
			wantErr: cli.ErrInvalidSession,
			wantSub: "line 2",
		},
		{
			name:    "invalid-utf8",
			raw:     []byte("https://example.com/a.bin\n out=\xff\xfe\n"),
			wantErr: cli.ErrInvalidSession,
			wantSub: "line 2",
		},
		{
			name:    "option-missing-equals",
			raw:     []byte("https://example.com/a.bin\n split-without-equals\n"),
			wantErr: cli.ErrInvalidSession,
			wantSub: "line 2",
		},
		{
			name:    "invalid-option-key-uppercase",
			raw:     []byte("https://example.com/a.bin\n Split=8\n"),
			wantErr: cli.ErrInvalidSession,
			wantSub: "line 2",
		},
		{
			name:    "invalid-option-key-leading-dash",
			raw:     []byte("https://example.com/a.bin\n -split=8\n"),
			wantErr: cli.ErrInvalidSession,
			wantSub: "line 2",
		},
		{
			name:    "invalid-pause-value",
			raw:     []byte("https://example.com/a.bin\n pause=maybe\n"),
			wantErr: cli.ErrInvalidSession,
			wantSub: "line 2",
		},
		{
			name:      "malformed-header-without-colon-no-leak",
			raw:       []byte("https://example.com/a.bin\n header=Bearer HeaderCanary777\n"),
			wantErr:   cli.ErrInvalidSession,
			wantSub:   "line 2",
			noLeakStr: "HeaderCanary777",
		},
		{
			name:    "malformed-header-empty-name",
			raw:     []byte("https://example.com/a.bin\n header=: value\n"),
			wantErr: cli.ErrInvalidSession,
			wantSub: "line 2",
		},
		{
			name:    "schemeless-non-indented-line",
			raw:     []byte("not-a-valid-uri\n"),
			wantErr: cli.ErrInvalidSession,
			wantSub: "line 1",
		},
		{
			name:    "unsupported-scheme-uri",
			raw:     []byte("javascript:alert(1)\n"),
			wantErr: cli.ErrInvalidSession,
			wantSub: "line 1",
		},
		{
			name:      "uri-with-space-redacted",
			raw:       []byte("https://alice:SpaceSecret111@example.com/my file.iso?token=Tok222\n"),
			wantErr:   cli.ErrInvalidSession,
			wantSub:   "line 1",
			noLeakStr: "SpaceSecret111",
		},
		{
			name:      "uri-invalid-port-redacted",
			raw:       []byte("https://alice:PortSecret333@example.com:99999/file.iso?passkey=PK444\n"),
			wantErr:   cli.ErrInvalidSession,
			wantSub:   "line 1",
			noLeakStr: "PortSecret333",
		},
		{
			name:    "uri-missing-host",
			raw:     []byte("https:///nohost.iso\n"),
			wantErr: cli.ErrInvalidSession,
			wantSub: "line 1",
		},
		{
			name:    "empty-magnet-query",
			raw:     []byte("magnet:?\n"),
			wantErr: cli.ErrInvalidSession,
			wantSub: "line 1",
		},
		{
			name:    "opaque-magnet-missing-question-mark",
			raw:     []byte("magnet:xt=urn:btih:0123456789abcdef0123456789abcdef01234567\n"),
			wantErr: cli.ErrInvalidSession,
			wantSub: "line 1",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := cli.ParseAria2Session(bytes.NewReader(tc.raw))
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("error = %v, want %v", err, tc.wantErr)
			}
			if tc.wantSub != "" && !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("error %q missing expected substring %q", err.Error(), tc.wantSub)
			}
			if tc.noLeakStr != "" && strings.Contains(err.Error(), tc.noLeakStr) {
				t.Fatalf("error leaked secret %q: %v", tc.noLeakStr, err)
			}
		})
	}

	t.Run("nil-reader-rejected", func(t *testing.T) {
		if _, err := cli.ParseAria2Session(nil); !errors.Is(err, cli.ErrInvalidSession) {
			t.Fatalf("nil reader error = %v, want ErrInvalidSession", err)
		}
	})

	t.Run("oversized-session-rejected", func(t *testing.T) {
		oversized := bytes.Repeat([]byte(" "), cli.MaxSessionFileBytes+1)
		if _, err := cli.ParseAria2Session(bytes.NewReader(oversized)); !errors.Is(err, cli.ErrSessionTooLarge) {
			t.Fatalf("oversized error = %v, want ErrSessionTooLarge", err)
		}
	})
}
