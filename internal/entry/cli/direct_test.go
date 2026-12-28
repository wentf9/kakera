package cli_test

import (
	"bytes"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/internal/entry/cli"
	"github.com/wentf9/kakera/internal/termstyle"
)

func TestParseArgsDirectInvocationForms(t *testing.T) {
	defer goleak.VerifyNone(t)

	cases := []struct {
		name          string
		args          []string
		wantTargets   []string
		wantIsTorrent bool
		wantIsBT      bool
	}{
		{
			name:        "top-level https URL",
			args:        []string{"https://example.com/archive.tar.gz"},
			wantTargets: []string{"https://example.com/archive.tar.gz"},
		},
		{
			name:        "top-level http mirrors",
			args:        []string{"http://mirror1.example.com/a.bin", "https://mirror2.example.com/a.bin"},
			wantTargets: []string{"http://mirror1.example.com/a.bin", "https://mirror2.example.com/a.bin"},
		},
		{
			name:        "https URL ending with .torrent stays HTTP URI",
			args:        []string{"https://example.com/releases/linux.torrent"},
			wantTargets: []string{"https://example.com/releases/linux.torrent"},
		},
		{
			name:        "top-level magnet URI",
			args:        []string{"magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567"},
			wantTargets: []string{"magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567"},
			wantIsBT:    true,
		},
		{
			name:        "top-level ftp ftps sftp s3 webdav webdavs",
			args:        []string{"ftp://ftp.example.com/a.bin"},
			wantTargets: []string{"ftp://ftp.example.com/a.bin"},
		},
		{
			name:        "top-level sftp",
			args:        []string{"sftp://user@host.example.com/file.bin"},
			wantTargets: []string{"sftp://user@host.example.com/file.bin"},
		},
		{
			name:        "top-level s3",
			args:        []string{"s3://bucket/path/object.bin"},
			wantTargets: []string{"s3://bucket/path/object.bin"},
		},
		{
			name:        "top-level webdavs",
			args:        []string{"webdavs://dav.example.com/file.bin"},
			wantTargets: []string{"webdavs://dav.example.com/file.bin"},
		},
		{
			name:          "top-level local .torrent file",
			args:          []string{"ubuntu.torrent"},
			wantTargets:   []string{"ubuntu.torrent"},
			wantIsTorrent: true,
			wantIsBT:      true,
		},
		{
			name:          "top-level uppercase .TORRENT with WebSeed URIs",
			args:          []string{"/tmp/DISTRO.TORRENT", "https://seed1.example.com/files", "http://seed2.example.com/files"},
			wantTargets:   []string{"/tmp/DISTRO.TORRENT", "https://seed1.example.com/files", "http://seed2.example.com/files"},
			wantIsTorrent: true,
			wantIsBT:      true,
		},
		{
			name:        "leading known direct flags before URL",
			args:        []string{"-d", "/tmp", "-o", "a.bin", "https://example.com/a.bin"},
			wantTargets: []string{"https://example.com/a.bin"},
		},
		{
			name:        "interleaved flags before and after URL",
			args:        []string{"--dir=/tmp", "https://example.com/a.bin", "-o", "a.bin", "--quiet", "-s", "8"},
			wantTargets: []string{"https://example.com/a.bin"},
		},
		{
			name:        "explicit get subcommand",
			args:        []string{"get", "-q", "https://example.com/a.bin"},
			wantTargets: []string{"https://example.com/a.bin"},
		},
		{
			name:          "explicit get with double-dash leading hyphen torrent filename",
			args:          []string{"get", "-d", "/tmp", "--", "-weird.torrent"},
			wantTargets:   []string{"-weird.torrent"},
			wantIsTorrent: true,
			wantIsBT:      true,
		},
		{
			name:        "top-level double-dash before URL",
			args:        []string{"--", "https://example.com/a.bin"},
			wantTargets: []string{"https://example.com/a.bin"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertDirectInvocation(t, tc.args, tc.wantTargets, tc.wantIsTorrent, tc.wantIsBT)
		})
	}

	helpCmd, err := cli.ParseArgs([]string{"-d", "/tmp", "--help"})
	if err != nil {
		t.Fatalf("ParseArgs(-d /tmp --help): %v", err)
	}
	if helpCmd.Kind != cli.CommandHelp || helpCmd.HelpTopic != "get" {
		t.Fatalf("got (%v, %q), want (CommandHelp, get)", helpCmd.Kind, helpCmd.HelpTopic)
	}
}

func assertDirectInvocation(t *testing.T, args, wantTargets []string, wantIsTorrent, wantIsBT bool) {
	t.Helper()
	cmd, err := cli.ParseArgs(args)
	if err != nil {
		t.Fatalf("ParseArgs(%v) unexpected error: %v", args, err)
	}
	if cmd.Kind != cli.CommandDownload {
		t.Fatalf("Kind = %v, want CommandDownload", cmd.Kind)
	}
	if cmd.Download.IsTorrentFile != wantIsTorrent || cmd.Download.IsBitTorrentTarget() != wantIsBT {
		t.Fatalf("BT flags = (isTorrent=%v, isBT=%v), want (%v, %v)",
			cmd.Download.IsTorrentFile, cmd.Download.IsBitTorrentTarget(), wantIsTorrent, wantIsBT)
	}
	if len(cmd.Download.Targets) != len(wantTargets) {
		t.Fatalf("Targets = %v, want %v", cmd.Download.Targets, wantTargets)
	}
	for i := range wantTargets {
		if cmd.Download.Targets[i] != wantTargets[i] {
			t.Fatalf("Targets[%d] = %q, want %q", i, cmd.Download.Targets[i], wantTargets[i])
		}
	}
}

func TestParseArgsDirectBareDefaults(t *testing.T) {
	defer goleak.VerifyNone(t)

	bare, err := cli.ParseArgs([]string{"https://example.com/a.bin"})
	if err != nil {
		t.Fatalf("ParseArgs(bare) error: %v", err)
	}
	d := bare.Download
	if d.ConfigPath.IsSome() || d.Dir.IsSome() || d.Out.IsSome() || d.TempDir.IsSome() ||
		len(d.Headers) != 0 || d.Split.IsSome() || d.MaxConnectionPerServer.IsSome() ||
		d.MaxDownloadLimit.IsSome() || d.MaxUploadLimit.IsSome() || d.ProxyOverride.IsSome() ||
		d.UserAgent.IsSome() || d.Referer.IsSome() || d.Checksum.IsSome() || d.SelectFile.IsSome() ||
		d.BTSequential.IsSome() || d.SeedRatio.IsSome() || d.SeedTime.IsSome() ||
		d.CheckCertificate.IsSome() || d.AllowOverwrite.IsSome() || d.AutoFileRenaming.IsSome() ||
		d.Continue.IsSome() || d.MaxTries.IsSome() || d.RetryWait.IsSome() || d.Timeout.IsSome() ||
		d.ConnectTimeout.IsSome() || d.LogLevel.IsSome() || d.Quiet || d.JSON ||
		d.Color != termstyle.ColorModeAuto {
		t.Fatalf("bare direct download should leave optional flags unset: %+v", d)
	}
}

func TestParseArgsDirectAllFlags(t *testing.T) {
	defer goleak.VerifyNone(t)

	const digest = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	full, err := cli.ParseArgs([]string{
		"get",
		"-c", "/etc/kakera.yaml",
		"-d", "/downloads",
		"-o", "file.iso",
		"--temp-dir", "/tmp/part",
		"-H", "X-One: 1",
		"--header", "X-Two: 2",
		"-s", "16",
		"-x", "8",
		"--max-download-limit", "10M",
		"--max-upload-limit", "2M",
		"--proxy-override", "http://127.0.0.1:8080",
		"-U", "kakeraDirect/1.0",
		"--referer", "https://ref.example.com/",
		"--checksum", "sha-256=" + digest,
		"--select-file", "0-2,4",
		"--bt-sequential",
		"--seed-ratio", "1.5",
		"--seed-time", "10m",
		"--check-certificate=false",
		"--allow-overwrite",
		"--auto-file-renaming=false",
		"--continue",
		"--max-tries", "5",
		"--retry-wait", "3s",
		"--timeout", "45s",
		"--connect-timeout", "15s",
		"--log-level", "WARNING",
		"-q",
		"--json",
		"--color", "always",
		"https://example.com/file.iso",
	})
	if err != nil {
		t.Fatalf("ParseArgs(full) error: %v", err)
	}
	d := full.Download
	assertOptionEqual(t, "ConfigPath", d.ConfigPath, "/etc/kakera.yaml")
	assertOptionEqual(t, "Dir", d.Dir, "/downloads")
	assertOptionEqual(t, "Out", d.Out, "file.iso")
	assertOptionEqual(t, "TempDir", d.TempDir, "/tmp/part")
	if len(d.Headers) != 2 || d.Headers[0] != "X-One: 1" || d.Headers[1] != "X-Two: 2" {
		t.Fatalf("Headers = %v", d.Headers)
	}
	assertOptionEqual(t, "Split", d.Split, 16)
	assertOptionEqual(t, "MaxConnectionPerServer", d.MaxConnectionPerServer, 8)
	assertDirectRateAndValueFlags(t, d, digest)
	assertDirectBehaviorAndUXFlags(t, d)
}

func assertDirectRateAndValueFlags(t *testing.T, d cli.DirectFlags, digest string) {
	t.Helper()
	if rate, ok := d.MaxDownloadLimit.Get(); !ok || rate.BytesPerSec() != 10*1024*1024 {
		t.Fatalf("MaxDownloadLimit = (%v, %v)", rate, ok)
	}
	if rate, ok := d.MaxUploadLimit.Get(); !ok || rate.BytesPerSec() != 2*1024*1024 {
		t.Fatalf("MaxUploadLimit = (%v, %v)", rate, ok)
	}
	if po, ok := d.ProxyOverride.Get(); !ok || po.String() != "http://127.0.0.1:8080" {
		t.Fatalf("ProxyOverride = (%v, %v)", po, ok)
	}
	assertOptionEqual(t, "UserAgent", d.UserAgent, "kakeraDirect/1.0")
	assertOptionEqual(t, "Referer", d.Referer, "https://ref.example.com/")
	if cs, ok := d.Checksum.Get(); !ok || cs.String() != "sha-256="+digest {
		t.Fatalf("Checksum = (%v, %v)", cs, ok)
	}
	if sel, ok := d.SelectFile.Get(); !ok || sel.String() != "0-2,4" {
		t.Fatalf("SelectFile = (%v, %v)", sel, ok)
	}
}

func assertDirectBehaviorAndUXFlags(t *testing.T, d cli.DirectFlags) {
	t.Helper()
	assertOptionEqual(t, "BTSequential", d.BTSequential, true)
	assertOptionEqual(t, "SeedRatio", d.SeedRatio, 1.5)
	if st, ok := d.SeedTime.Get(); !ok || st.IsUnlimited() {
		t.Fatalf("SeedTime = (%v, %v)", st, ok)
	} else if dur, okDur := st.Duration(); !okDur || dur.Std() != 10*time.Minute {
		t.Fatalf("SeedTime.Duration() = (%v, %v), want 10m", dur, okDur)
	}
	assertOptionEqual(t, "CheckCertificate", d.CheckCertificate, false)
	assertOptionEqual(t, "AllowOverwrite", d.AllowOverwrite, true)
	assertOptionEqual(t, "AutoFileRenaming", d.AutoFileRenaming, false)
	assertOptionEqual(t, "Continue", d.Continue, true)
	assertOptionEqual(t, "MaxTries", d.MaxTries, 5)
	if rw, ok := d.RetryWait.Get(); !ok || rw.Std() != 3*time.Second {
		t.Fatalf("RetryWait = (%v, %v)", rw, ok)
	}
	if to, ok := d.Timeout.Get(); !ok || to.Std() != 45*time.Second {
		t.Fatalf("Timeout = (%v, %v)", to, ok)
	}
	if cto, ok := d.ConnectTimeout.Get(); !ok || cto.Std() != 15*time.Second {
		t.Fatalf("ConnectTimeout = (%v, %v)", cto, ok)
	}
	assertOptionEqual(t, "LogLevel", d.LogLevel, "warn")
	if !d.Quiet || !d.JSON || d.Color != termstyle.ColorModeAlways || !d.ResolveColorEnabled(false, nil) {
		t.Fatalf("UX flags mismatch: quiet=%v json=%v color=%v", d.Quiet, d.JSON, d.Color)
	}
}

func TestParseArgsDirectZeroBounds(t *testing.T) {
	defer goleak.VerifyNone(t)

	zeroCmd, err := cli.ParseArgs([]string{
		"--seed-ratio", "0",
		"--seed-time", "0s",
		"--max-tries", "0",
		"--retry-wait", "0s",
		"--timeout", "1s",
		"--connect-timeout", "1s",
		"--proxy-override", "direct",
		"-U", "",
		"--referer", "",
		"--color", "never",
		"https://example.com/z.bin",
	})
	if err != nil {
		t.Fatalf("ParseArgs(zero bounds) error: %v", err)
	}
	assertOptionEqual(t, "SeedRatio", zeroCmd.Download.SeedRatio, 0.0)
	if st, ok := zeroCmd.Download.SeedTime.Get(); !ok || st.IsUnlimited() {
		t.Fatalf("SeedTime = (%v, %v), want Some(0s)", st, ok)
	} else if dur, okDur := st.Duration(); !okDur || dur.Std() != 0 {
		t.Fatalf("SeedTime.Duration() = (%v, %v), want 0s", dur, okDur)
	}
	assertOptionEqual(t, "MaxTries", zeroCmd.Download.MaxTries, 0)
	if po, ok := zeroCmd.Download.ProxyOverride.Get(); !ok || !po.IsDirect() {
		t.Fatalf("ProxyOverride = (%v, %v), want direct", po, ok)
	}
	assertOptionEqual(t, "UserAgent", zeroCmd.Download.UserAgent, "")
	assertOptionEqual(t, "Referer", zeroCmd.Download.Referer, "")
	if zeroCmd.Download.ResolveColorEnabled(true, nil) {
		t.Fatal("ResolveColorEnabled with ColorModeNever must return false")
	}

	unlimitedCmd, err := cli.ParseArgs([]string{"--seed-time", "unlimited", "https://example.com/u.bin"})
	if err != nil {
		t.Fatalf("ParseArgs(seed-time=unlimited) error: %v", err)
	}
	if st, ok := unlimitedCmd.Download.SeedTime.Get(); !ok || !st.IsUnlimited() {
		t.Fatalf("SeedTime = (%v, %v), want unlimited", st, ok)
	}
}

func TestParseArgsDirectErrorsAndFailClosed(t *testing.T) {
	defer goleak.VerifyNone(t)

	cases := []struct {
		name    string
		args    []string
		wantErr error
	}{
		{name: "unknown subcommand preserved", args: []string{"download"}, wantErr: cli.ErrUnknownCommand},
		{name: "unknown subcommand with URL preserved", args: []string{"download", "https://example.com/a"}, wantErr: cli.ErrUnknownCommand},
		{name: "unknown top-level flag preserved", args: []string{"--bogus"}, wantErr: cli.ErrUnknownCommand},
		{name: "unknown top-level flag with non-target preserved", args: []string{"--bogus", "not-a-target"}, wantErr: cli.ErrUnknownCommand},
		{name: "bare .torrent with empty stem", args: []string{".torrent"}, wantErr: cli.ErrUnknownCommand},
		{name: "path ending in /.torrent with empty stem", args: []string{"/tmp/.torrent"}, wantErr: cli.ErrUnknownCommand},
		{name: "flag-like .torrent without double-dash", args: []string{"-foo.torrent"}, wantErr: cli.ErrUnknownCommand},
		{name: "bare double-dash", args: []string{"--"}, wantErr: cli.ErrUnknownCommand},
		{name: "double-dash non-target", args: []string{"--", "bogus"}, wantErr: cli.ErrUnknownCommand},
		{name: "unknown leading flag with URL gives ErrInvalidFlag", args: []string{"--bogus", "https://example.com/a.bin"}, wantErr: cli.ErrInvalidFlag},
		{name: "get missing target", args: []string{"get"}, wantErr: cli.ErrInvalidArgs},
		{name: "leading direct flag missing target", args: []string{"-d", "/tmp"}, wantErr: cli.ErrInvalidArgs},
		{name: "get unsupported non-URI target", args: []string{"get", "not-a-url"}, wantErr: cli.ErrInvalidArgs},
		{name: "multiple .torrent files", args: []string{"a.torrent", "b.torrent"}, wantErr: cli.ErrInvalidArgs},
		{name: "non-HTTP extra after .torrent", args: []string{"a.torrent", "ftp://ftp.example.com/a"}, wantErr: cli.ErrInvalidArgs},
		{name: "magnet extra after .torrent", args: []string{"a.torrent", "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567"}, wantErr: cli.ErrInvalidArgs},
		{name: "plain text extra after .torrent", args: []string{"a.torrent", "extra"}, wantErr: cli.ErrInvalidArgs},
		{name: "mixing HTTP URI with local .torrent", args: []string{"https://example.com/a.bin", "local.torrent"}, wantErr: cli.ErrInvalidArgs},
		{name: "non-URI mirror after HTTP URI", args: []string{"https://example.com/a.bin", "not-a-uri"}, wantErr: cli.ErrInvalidArgs},
		{name: "control char in target", args: []string{"https://example.com/a\nb.bin"}, wantErr: cli.ErrInvalidArgs},
		{name: "split zero", args: []string{"-s", "0", "https://example.com/a.bin"}, wantErr: cli.ErrInvalidFlag},
		{name: "split too large", args: []string{"-s", "257", "https://example.com/a.bin"}, wantErr: cli.ErrInvalidFlag},
		{name: "max-conn zero", args: []string{"-x", "0", "https://example.com/a.bin"}, wantErr: cli.ErrInvalidFlag},
		{name: "seed-ratio negative", args: []string{"--seed-ratio", "-0.5", "https://example.com/a.bin"}, wantErr: cli.ErrInvalidFlag},
		{name: "seed-ratio NaN", args: []string{"--seed-ratio", "NaN", "https://example.com/a.bin"}, wantErr: cli.ErrInvalidFlag},
		{name: "seed-ratio Inf", args: []string{"--seed-ratio", "Inf", "https://example.com/a.bin"}, wantErr: cli.ErrInvalidFlag},
		{name: "seed-time negative", args: []string{"--seed-time", "-1s", "https://example.com/a.bin"}, wantErr: cli.ErrInvalidFlag},
		{name: "max-tries negative", args: []string{"--max-tries", "-1", "https://example.com/a.bin"}, wantErr: cli.ErrInvalidFlag},
		{name: "retry-wait negative", args: []string{"--retry-wait", "-1s", "https://example.com/a.bin"}, wantErr: cli.ErrInvalidFlag},
		{name: "timeout zero", args: []string{"--timeout", "0s", "https://example.com/a.bin"}, wantErr: cli.ErrInvalidFlag},
		{name: "timeout sub-second", args: []string{"--timeout", "500ms", "https://example.com/a.bin"}, wantErr: cli.ErrInvalidFlag},
		{name: "connect-timeout zero", args: []string{"--connect-timeout", "0s", "https://example.com/a.bin"}, wantErr: cli.ErrInvalidFlag},
		{name: "bad checksum", args: []string{"--checksum", "sha-256=deadbeef", "https://example.com/a.bin"}, wantErr: cli.ErrInvalidFlag},
		{name: "bad select-file", args: []string{"--select-file", "-1", "a.torrent"}, wantErr: cli.ErrInvalidFlag},
		{name: "proxy-override rejects literal redacted", args: []string{"--proxy-override", "http://[REDACTED]@proxy.local:8080", "https://example.com/a.bin"}, wantErr: cli.ErrInvalidFlag},
		{name: "bad header", args: []string{"-H", "NoColonHere", "https://example.com/a.bin"}, wantErr: cli.ErrInvalidFlag},
		{name: "bad log-level", args: []string{"--log-level", "trace", "https://example.com/a.bin"}, wantErr: cli.ErrInvalidFlag},
		{name: "bad color", args: []string{"--color", "rainbow", "https://example.com/a.bin"}, wantErr: cli.ErrInvalidFlag},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd, err := cli.ParseArgs(tc.args)
			if err == nil {
				t.Fatalf("ParseArgs(%v) = %+v, nil; want %v", tc.args, cmd, tc.wantErr)
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("ParseArgs(%v) err = %v, want %v", tc.args, err, tc.wantErr)
			}
			if cmd.Kind != cli.CommandInvalid {
				t.Fatalf("Kind = %v, want CommandInvalid", cmd.Kind)
			}
		})
	}
}

func TestParseArgsDirectSecretZeroEcho(t *testing.T) {
	defer goleak.VerifyNone(t)

	const canary = "DirectSecretCanaryXYZ777"
	vectors := [][]string{
		{"--proxy-override", "http://u:" + canary + "@proxy:8080\nbad", "https://example.com/a.bin"},
		{"--proxy-override", "http://u:valid@proxy:8080", "--proxy-override", canary + "\rbad", "https://example.com/a.bin"},
		{"---proxy-override=http://u:" + canary + "@proxy:8080", "https://example.com/a.bin"},
		{"---proxy-override=" + canary},
		{"---all-proxy=http://u:" + canary + "@proxy:8080", "https://example.com/a.bin"},
		{"-H", "Authorization: Bearer " + canary + "\nbad", "https://example.com/a.bin"},
		{"--header", "BadHeader" + canary, "https://example.com/a.bin"},
		{"---header=Authorization: Bearer " + canary, "https://example.com/a.bin"},
		{"---H=Authorization: Bearer " + canary, "https://example.com/a.bin"},
		{"--referer", "https://ref.example.com/?token=" + canary + "\nbad", "https://example.com/a.bin"},
		{"---referer=https://ref.example.com/?token=" + canary, "https://example.com/a.bin"},
		{"a.torrent", "ftp://user:" + canary + "@seed.example.com/f?passkey=" + canary},
		{"get", "https://user:" + canary + "@example.com/f?token=" + canary + "\nbad"},
		{"--bogus=https://user:" + canary + "@example.com/f", "https://example.com/a.bin"},
	}

	for _, vec := range vectors {
		cmd, err := cli.ParseArgs(vec)
		if err == nil {
			t.Fatalf("ParseArgs(%v) succeeded; want error", vec)
		}
		if cmd.Kind != cli.CommandInvalid {
			t.Fatalf("ParseArgs(%v) returned valid Kind %v", vec, cmd.Kind)
		}
		if strings.Contains(err.Error(), canary) {
			t.Fatalf("ParseArgs(%v) leaked secret canary in error: %q", vec, err.Error())
		}
	}

	_, err := cli.ParseArgs([]string{"a.torrent", "ftp://user:" + canary + "@seed.example.com/f"})
	if err == nil || !strings.Contains(err.Error(), redact.Placeholder) {
		t.Fatalf("expected redaction placeholder in error, got: %v", err)
	}
}

func TestDirectProgressRendererFailClosed(t *testing.T) {
	defer goleak.VerifyNone(t)

	var zero cli.DirectProgressRenderer
	if zero.IsValid() {
		t.Fatal("zero DirectProgressRenderer must be invalid")
	}
	if err := zero.Update(cli.DirectProgressSnapshot{State: "active"}); err != nil {
		t.Fatalf("zero.Update: %v", err)
	}
	if err := zero.Finish(); err != nil {
		t.Fatalf("zero.Finish: %v", err)
	}

	nilR := cli.NewDirectProgressRenderer(nil, true, termstyle.NewStyler(true))
	if nilR.IsValid() {
		t.Fatal("nil-writer DirectProgressRenderer must be invalid")
	}
	if err := nilR.Update(cli.DirectProgressSnapshot{State: "active"}); err != nil {
		t.Fatalf("nilR.Update: %v", err)
	}
	if err := nilR.Finish(); err != nil {
		t.Fatalf("nilR.Finish: %v", err)
	}
}

func TestDirectProgressRendererTTY(t *testing.T) {
	defer goleak.VerifyNone(t)

	var buf bytes.Buffer
	r := cli.NewDirectProgressRenderer(&buf, true, termstyle.NewStyler(false))
	if !r.IsValid() {
		t.Fatal("expected valid renderer")
	}
	err := r.Update(cli.DirectProgressSnapshot{
		ID:              "0123456789abcdef",
		Name:            "https://user:TopSecretTTY@example.com/ubuntu.iso?token=TokSecret",
		Protocol:        "http",
		State:           "active",
		TotalLength:     10 * 1024 * 1024,
		CompletedLength: 5 * 1024 * 1024,
		DownloadSpeed:   1024 * 1024,
		Connections:     4,
		Elapsed:         5 * time.Second,
	})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	out := buf.String()
	if !strings.HasPrefix(out, "\r\x1b[2K") || strings.Contains(out, "\n") {
		t.Fatalf("TTY frame format mismatch: %q", out)
	}
	if strings.Contains(out, "TopSecretTTY") || strings.Contains(out, "TokSecret") {
		t.Fatalf("TTY frame leaked secret: %q", out)
	}
	assertContainsAll(t, out, "[active]", "50.0%", "5.0 MiB/10.0 MiB", "1.0 MiB/s", "CN:4", "ETA:5s")

	buf.Reset()
	if err := r.Finish(); err != nil || buf.String() != "\r\x1b[2K" {
		t.Fatalf("Finish = (%q, %v), want clear line", buf.String(), err)
	}
	buf.Reset()
	if err := r.Finish(); err != nil || buf.Len() != 0 {
		t.Fatalf("second Finish = (%q, %v), want no-op", buf.String(), err)
	}
}

func TestDirectProgressRendererNonTTY(t *testing.T) {
	defer goleak.VerifyNone(t)

	var buf bytes.Buffer
	r := cli.NewDirectProgressRenderer(&buf, false, termstyle.NewStyler(false))
	err := r.Update(cli.DirectProgressSnapshot{
		ID:              "0123456789abcdef",
		Name:            "payload.bin\r\ninjected",
		Protocol:        "http",
		State:           "active",
		TotalLength:     1000,
		CompletedLength: 250,
		DownloadSpeed:   250,
		Connections:     2,
	})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if err := r.Finish(); err != nil {
		t.Fatalf("Finish: %v", err)
	}
	out := buf.String()
	if strings.Contains(out, "\r") || strings.Contains(out, "\x1b[") {
		t.Fatalf("non-TTY output must not contain CR or ANSI escapes: %q", out)
	}
	if !strings.HasSuffix(out, "\n") || strings.Count(out, "\n") != 1 {
		t.Fatalf("expected single newline-terminated line, got %q", out)
	}
	assertContainsAll(t, out, "[active]", "25.0%", "250 B/1000 B", "250 B/s", "CN:2", "ETA:3s")
}

func TestDirectProgressRendererStates(t *testing.T) {
	defer goleak.VerifyNone(t)

	var buf bytes.Buffer
	r := cli.NewDirectProgressRenderer(&buf, false, termstyle.NewStyler(false))

	_ = r.Update(cli.DirectProgressSnapshot{
		ID:              "0123456789abcdef",
		Name:            "stream.bin",
		Protocol:        "http",
		State:           "active",
		TotalLength:     -1,
		CompletedLength: 2048,
		DownloadSpeed:   1024,
		Connections:     1,
		Elapsed:         2500 * time.Millisecond,
	})
	_ = r.Update(cli.DirectProgressSnapshot{
		ID:              "0123456789abcdef",
		Name:            "stream.bin",
		Protocol:        "http",
		State:           "active",
		TotalLength:     -1,
		CompletedLength: 4096,
		DownloadSpeed:   1024,
		Connections:     1,
		Elapsed:         3500 * time.Millisecond,
	})
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 2 || lines[0] == lines[1] {
		t.Fatalf("expected animated spinner frames, got %q", buf.String())
	}
	assertContainsAll(t, lines[0], "2.0 KiB", "2.5s")

	buf.Reset()
	_ = r.Update(cli.DirectProgressSnapshot{
		ID:              "0123456789abcdef",
		Name:            "iso.bin",
		Protocol:        "http",
		State:           "verifying",
		TotalLength:     1000,
		CompletedLength: 1000,
		VerifiedLength:  400,
	})
	assertContainsAll(t, buf.String(), "[verifying]", "40.0%")

	buf.Reset()
	_ = r.Update(cli.DirectProgressSnapshot{
		ID:              "0123456789abcdef",
		Name:            "linux.iso",
		Protocol:        "bt",
		State:           "seeding",
		TotalLength:     10 * 1024 * 1024,
		CompletedLength: 10 * 1024 * 1024,
		UploadedLength:  3 * 1024 * 1024,
		DownloadSpeed:   0,
		UploadSpeed:     512 * 1024,
		Connections:     7,
		NumSeeders:      3,
		Elapsed:         95 * time.Second,
	})
	assertContainsAll(t, buf.String(), "[seeding]", "DL:0 B/s UL:512.0 KiB/s", "CN:7 SD:3", "UP:3.0 MiB", "1m35s")
}

func TestDirectFormatETAAndElapsed(t *testing.T) {
	defer goleak.VerifyNone(t)

	etaCases := []struct {
		rem, spd int64
		want     string
	}{
		{0, 100, "0s"},
		{-5, 100, "0s"},
		{100, 0, "--"},
		{100, -1, "--"},
		{1, 100, "1s"},
		{59, 1, "59s"},
		{60, 1, "1m00s"},
		{125, 1, "2m05s"},
		{3661, 1, "1h01m01s"},
		{90000, 1, "1d01h"},
		{math.MaxInt64, 1, ">99d"},
	}
	for _, tc := range etaCases {
		if got := cli.FormatETA(tc.rem, tc.spd); got != tc.want {
			t.Errorf("FormatETA(%d, %d) = %q, want %q", tc.rem, tc.spd, got, tc.want)
		}
	}

	elapsedCases := []struct {
		d    time.Duration
		want string
	}{
		{0, "0.0s"},
		{-time.Second, "0.0s"},
		{250 * time.Millisecond, "0.2s"},
		{1500 * time.Millisecond, "1.5s"},
		{65 * time.Second, "1m05s"},
		{3665 * time.Second, "1h01m05s"},
	}
	for _, tc := range elapsedCases {
		if got := cli.FormatElapsed(tc.d); got != tc.want {
			t.Errorf("FormatElapsed(%v) = %q, want %q", tc.d, got, tc.want)
		}
	}
}

func TestRenderDirectCompletedAndUsage(t *testing.T) {
	defer goleak.VerifyNone(t)

	var buf bytes.Buffer
	err := cli.RenderDirectCompleted(&buf, cli.TaskDTO{
		ID:    "0123456789abcdef",
		Name:  "release.tar.gz",
		State: "completed",
		Dir:   "/downloads",
		Progress: cli.TaskProgressDTO{
			TotalLength:     4 * 1024 * 1024,
			CompletedLength: 4 * 1024 * 1024,
			UploadedLength:  1024 * 1024,
		},
		Files: []cli.TaskFileDTO{
			{Index: 0, Path: "/downloads/release.tar.gz", Length: 4 * 1024 * 1024, CompletedLength: 4 * 1024 * 1024, Selected: true},
		},
	}, 2*time.Second, termstyle.NewStyler(false))
	if err != nil {
		t.Fatalf("RenderDirectCompleted: %v", err)
	}
	out := buf.String()
	if strings.Contains(out, "\x1b[") {
		t.Fatalf("plain completion summary emitted ANSI escapes: %q", out)
	}
	assertContainsAll(t, out, "Completed", "release.tar.gz", "4.0 MiB", "2.0s", "2.0 MiB/s", "uploaded 1.0 MiB", "/downloads/release.tar.gz")

	usage := cli.FormatDirectUsage("")
	if strings.Contains(usage, "\x1b[") {
		t.Fatalf("FormatDirectUsage emitted ANSI escapes: %q", usage)
	}
	assertContainsAll(t, usage,
		"kakera [flags] <url|magnet|.torrent|.meta4>...",
		"kakera get [flags] <url|magnet|.torrent|.meta4>...",
		"-c, --config", "-d, --dir", "-o, --out", "--temp-dir",
		"-H, --header", "--load-cookies", "--netrc", "--no-netrc", "--netrc-path",
		"--track-selection", "--audio-lang", "--sub-lang",
		"--hls-live-duration", "--hls-live-max-bytes", "--hls-live-from-start",
		"-s, --split", "-x, --max-connection-per-server",
		"--max-download-limit", "--max-upload-limit", "--proxy-override",
		"-U, --user-agent", "--referer", "--checksum", "--select-file",
		"--bt-sequential", "--seed-ratio", "--seed-time",
		"--check-certificate", "--allow-overwrite", "--auto-file-renaming",
		"--continue", "--max-tries", "--retry-wait", "--timeout", "--connect-timeout",
		"--log-level", "-q, --quiet", "--json", "--color", "-h, --help",
	)
}

func assertContainsAll(t *testing.T, got string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(got, want) {
			t.Errorf("output missing %q:\n%s", want, got)
		}
	}
}

func TestDirectProgressAndCompletedSanitizesANSIAndC1(t *testing.T) {
	defer goleak.VerifyNone(t)

	const (
		ansiName = "\x1b[31mEvil\x1b[0m.iso"
		c1Name   = "\u009b31mC1Evil.iso"
		ansiPath = "/downloads/\x1b[32mEvil\x1b[0m/\u009b33mfile.iso"
	)

	var progressBuf bytes.Buffer
	renderer := cli.NewDirectProgressRenderer(&progressBuf, false, termstyle.NewStyler(false))
	for _, rawName := range []string{ansiName, c1Name} {
		if err := renderer.Update(cli.DirectProgressSnapshot{
			ID:              "0123456789abcdef",
			Name:            rawName,
			Protocol:        "http",
			State:           "active",
			TotalLength:     100,
			CompletedLength: 50,
			DownloadSpeed:   10,
		}); err != nil {
			t.Fatalf("renderer.Update(%q): %v", rawName, err)
		}
	}
	gotProgress := progressBuf.String()
	if strings.Contains(gotProgress, "\x1b") || strings.Contains(gotProgress, "[31m") || strings.ContainsRune(gotProgress, '\u009b') {
		t.Fatalf("progress renderer leaked ANSI or C1 control bytes: %q", gotProgress)
	}
	assertContainsAll(t, gotProgress, "Evil.iso", "31mC1Evil.iso")

	var doneBuf bytes.Buffer
	if err := cli.RenderDirectCompleted(&doneBuf, cli.TaskDTO{
		ID:    "0123456789abcdef",
		Name:  ansiName,
		State: "completed",
		Dir:   "/downloads",
		Progress: cli.TaskProgressDTO{
			TotalLength:     1024,
			CompletedLength: 1024,
		},
		Files: []cli.TaskFileDTO{
			{Index: 0, Path: ansiPath, Length: 1024, CompletedLength: 1024, Selected: true},
		},
	}, time.Second, termstyle.NewStyler(false)); err != nil {
		t.Fatalf("RenderDirectCompleted: %v", err)
	}
	gotDone := doneBuf.String()
	if strings.Contains(gotDone, "\x1b") || strings.Contains(gotDone, "[31m") || strings.Contains(gotDone, "[32m") || strings.ContainsRune(gotDone, '\u009b') {
		t.Fatalf("RenderDirectCompleted leaked ANSI or C1 control bytes: %q", gotDone)
	}
	assertContainsAll(t, gotDone, "Evil.iso", "/downloads/Evil/")

	if _, err := cli.ParseArgs([]string{"--seed-time", "10s\n", "https://example.com/a.bin"}); !errors.Is(err, cli.ErrInvalidFlag) {
		t.Fatalf("ParseArgs(--seed-time with newline) err = %v, want ErrInvalidFlag", err)
	}
}

func TestParseArgsDirectMetalinkStreamingAndAuthFlags(t *testing.T) {
	defer goleak.VerifyNone(t)

	// 1. 隐式顶层 .meta4 / .metalink 与 hls+/dash+ scheme 识别。
	for _, tc := range []struct {
		args       []string
		isMetalink bool
	}{
		{[]string{"distro.meta4"}, true},
		{[]string{"get", "/tmp/RELEASE.METALINK"}, true},
		{[]string{"hls+https://cdn.example.com/live/stream.m3u8"}, false},
		{[]string{"dash+https://cdn.example.com/vod/manifest.mpd"}, false},
		{[]string{"--track-selection", "all", "dash+http://cdn.example.com/a.mpd"}, false},
	} {
		cmd, err := cli.ParseArgs(tc.args)
		if err != nil {
			t.Fatalf("ParseArgs(%v) err = %v", tc.args, err)
		}
		if cmd.Kind != cli.CommandDownload || cmd.Download.IsMetalinkFile != tc.isMetalink {
			t.Fatalf("ParseArgs(%v) kind=%v isMetalink=%v, want CommandDownload/%v", tc.args, cmd.Kind, cmd.Download.IsMetalinkFile, tc.isMetalink)
		}
	}

	// 2. 全部新增认证与流媒体直下标志。
	cmd, err := cli.ParseArgs([]string{
		"get",
		"--load-cookies", "/tmp/cookies.txt",
		"--netrc",
		"--netrc-path", "/tmp/.netrc",
		"--track-selection", "ALL",
		"--audio-lang", "zh,en",
		"--audio-lang", "ja",
		"--sub-lang", "zh-CN",
		"--sub-lang", "en",
		"--hls-live-duration", "30m",
		"--hls-live-max-bytes", "500M",
		"--hls-live-from-start",
		"hls+https://live.example.com/ch1.m3u8",
	})
	if err != nil {
		t.Fatalf("ParseArgs(streaming/auth): %v", err)
	}
	d := cmd.Download
	assertOptionEqual(t, "LoadCookies", d.LoadCookies, "/tmp/cookies.txt")
	assertOptionEqual(t, "Netrc", d.Netrc, true)
	assertOptionEqual(t, "NetrcPath", d.NetrcPath, "/tmp/.netrc")
	assertOptionEqual(t, "TrackSelection", d.TrackSelection, "all")
	if strings.Join(d.AudioLanguages, ",") != "zh,en,ja" {
		t.Fatalf("AudioLanguages = %v", d.AudioLanguages)
	}
	if strings.Join(d.SubtitleLanguages, ",") != "zh-CN,en" {
		t.Fatalf("SubtitleLanguages = %v", d.SubtitleLanguages)
	}
	if dur, ok := d.HLSLiveDuration.Get(); !ok || dur.Std() != 30*time.Minute {
		t.Fatalf("HLSLiveDuration = (%v, %v)", dur, ok)
	}
	if sz, ok := d.HLSLiveMaxBytes.Get(); !ok || sz.Bytes() != 500*1024*1024 {
		t.Fatalf("HLSLiveMaxBytes = (%v, %v)", sz, ok)
	}
	assertOptionEqual(t, "HLSLiveFromStart", d.HLSLiveFromStart, true)

	// 3. --no-netrc 单独设置生效。
	noNetrcCmd, err := cli.ParseArgs([]string{"get", "--no-netrc", "https://example.com/a.bin"})
	if err != nil {
		t.Fatalf("ParseArgs(--no-netrc): %v", err)
	}
	assertOptionEqual(t, "Netrc(--no-netrc)", noNetrcCmd.Download.Netrc, false)

	// 4. Fail-closed 错误校验矩阵。
	badCases := []struct {
		name    string
		args    []string
		wantErr error
	}{
		{"netrc and no-netrc conflict", []string{"get", "--netrc", "--no-netrc", "https://example.com/a.bin"}, cli.ErrInvalidFlag},
		{"invalid track-selection", []string{"get", "--track-selection", "invalid", "https://example.com/a.m3u8"}, cli.ErrInvalidFlag},
		{"empty audio-lang item", []string{"get", "--audio-lang", "zh,", "https://example.com/a.m3u8"}, cli.ErrInvalidFlag},
		{"negative live duration", []string{"get", "--hls-live-duration", "-1m", "https://example.com/a.m3u8"}, cli.ErrInvalidFlag},
		{"invalid live max bytes", []string{"get", "--hls-live-max-bytes", "-10M", "https://example.com/a.m3u8"}, cli.ErrInvalidFlag},
		{"multiple targets with metalink", []string{"get", "a.meta4", "https://example.com/b.bin"}, cli.ErrInvalidArgs},
		{"url mixed with metalink", []string{"get", "https://example.com/a.bin", "b.meta4"}, cli.ErrInvalidArgs},
	}
	for _, tc := range badCases {
		if _, err := cli.ParseArgs(tc.args); !errors.Is(err, tc.wantErr) {
			t.Errorf("case %q: err = %v, want %v", tc.name, err, tc.wantErr)
		}
	}
}
