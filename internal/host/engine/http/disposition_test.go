package http_test

import (
	"testing"

	hosthttp "github.com/wentf9/kakera/internal/host/engine/http"
)

func TestParseContentDispositionFilename(t *testing.T) {
	tests := []struct {
		name   string
		header string
		want   string
	}{
		{
			name:   "empty header",
			header: "",
			want:   "",
		},
		{
			name:   "inline without filename",
			header: "inline",
			want:   "",
		},
		{
			name:   "plain quoted filename",
			header: `attachment; filename="archive-v1.tar.zst"`,
			want:   "archive-v1.tar.zst",
		},
		{
			name:   "plain unquoted filename",
			header: `attachment; filename=ubuntu-24.04.iso`,
			want:   "ubuntu-24.04.iso",
		},
		{
			name:   "quoted filename with escaped quotes and semicolon",
			header: `attachment; filename="report \"2026\"; final.pdf"`,
			want:   `report "2026"; final.pdf`,
		},
		{
			name:   "RFC5987 UTF-8 CJK filename* takes precedence over filename",
			header: `attachment; filename="fallback.zip"; filename*=UTF-8''%E4%B8%AD%E6%96%87%20%E6%B5%8B%E8%AF%95%E6%96%87%E4%BB%B6.zip`,
			want:   "中文 测试文件.zip",
		},
		{
			name:   "RFC5987 UTF-8 filename* before filename with language tag",
			header: `attachment; filename*=utf-8'zh-CN'%E6%97%A5%E6%9C%AC%E8%AA%9E_%F0%9F%93%A6.tar.gz; filename="ascii.tar.gz"`,
			want:   "日本語_📦.tar.gz",
		},
		{
			name:   "RFC5987 ISO-8859-1 filename*",
			header: `attachment; filename="rates.pdf"; filename*=ISO-8859-1'en'%A3%20rates%202026.pdf`,
			want:   "£ rates 2026.pdf",
		},
		{
			name:   "strips POSIX directory traversal components",
			header: `attachment; filename="../../etc/passwd"`,
			want:   "passwd",
		},
		{
			name:   "strips Windows directory components",
			header: `attachment; filename="C:\\Users\\Alice\\Downloads\\payload.exe"`,
			want:   "payload.exe",
		},
		{
			name:   "strips directory components from RFC5987 filename*",
			header: `attachment; filename*=UTF-8''..%2F..%2Fsecret%2F%E6%96%87%E4%BB%B6.bin`,
			want:   "文件.bin",
		},
		{
			name:   "dot and dotdot filenames rejected",
			header: `attachment; filename=".."`,
			want:   "",
		},
		{
			name:   "NUL byte rejected",
			header: `attachment; filename*=UTF-8''bad%00name.bin`,
			want:   "",
		},
		{
			name:   "malformed filename* falls back to plain filename without panicking",
			header: `attachment; filename*=UTF-8''%ZZinvalid; filename="safe-fallback.bin"`,
			want:   "safe-fallback.bin",
		},
		{
			name:   "unknown charset in filename* falls back to plain filename",
			header: `attachment; filename*=GB18030''%B2%E2%CA%D4.bin; filename="fallback.bin"`,
			want:   "fallback.bin",
		},
		{
			name:   "missing disposition type still parses filename",
			header: `filename="direct.bin"`,
			want:   "direct.bin",
		},
		{
			name:   "unterminated quote and stray semicolons never panic",
			header: `attachment; ;;; broken; filename="unterminated.bin`,
			want:   "unterminated.bin",
		},
		{
			name:   "truncated percent escape ignored safely",
			header: `attachment; filename*=UTF-8''abc%2`,
			want:   "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := hosthttp.ParseContentDispositionFilename(tc.header)
			if got != tc.want {
				t.Errorf("ParseContentDispositionFilename(%q) = %q, want %q", tc.header, got, tc.want)
			}
		})
	}
}
