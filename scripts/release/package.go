//go:build ignore

package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"cmp"
	"compress/flate"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	binaryName            = "kakera"
	cmdPackagePath        = "./cmd/kakera"
	defaultGCFlags        = ""
	maxReleaseBinaryBytes = 40 << 20
)

type releaseTarget struct {
	id      string
	goos    string
	goarch  string
	goarm   string
	archive string
	entry   string
}

type archiveEntry struct {
	srcPath string
	name    string
	mode    int64
}

var (
	allTargets = []releaseTarget{
		{id: "linux-amd64", goos: "linux", goarch: "amd64", archive: "kakera-linux-amd64.tar.gz", entry: "kakera"},
		{id: "linux-arm64", goos: "linux", goarch: "arm64", archive: "kakera-linux-arm64.tar.gz", entry: "kakera"},
		{id: "linux-armv7", goos: "linux", goarch: "arm", goarm: "7", archive: "kakera-linux-armv7.tar.gz", entry: "kakera"},
		{id: "darwin-amd64", goos: "darwin", goarch: "amd64", archive: "kakera-darwin-amd64.tar.gz", entry: "kakera"},
		{id: "darwin-arm64", goos: "darwin", goarch: "arm64", archive: "kakera-darwin-arm64.tar.gz", entry: "kakera"},
		{id: "windows-amd64", goos: "windows", goarch: "amd64", archive: "kakera-windows-amd64.zip", entry: "kakera.exe"},
		{id: "windows-arm64", goos: "windows", goarch: "arm64", archive: "kakera-windows-arm64.zip", entry: "kakera.exe"},
		{id: "freebsd-amd64", goos: "freebsd", goarch: "amd64", archive: "kakera-freebsd-amd64.tar.gz", entry: "kakera"},
		{id: "freebsd-arm64", goos: "freebsd", goarch: "arm64", archive: "kakera-freebsd-arm64.tar.gz", entry: "kakera"},
	}
	makeTargetFlagRE = regexp.MustCompile(`--target=([a-z0-9-]+)`)
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "[package] ERROR: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: package.go <build|checksums|self-test> [flags]")
	}
	switch args[0] {
	case "build":
		return runBuild(args[1:])
	case "checksums":
		return runChecksums(args[1:])
	case "self-test":
		if len(args) > 1 {
			return fmt.Errorf("self-test does not accept arguments: %v", args[1:])
		}
		return runSelfTest()
	default:
		return fmt.Errorf("unknown subcommand %q (expected build|checksums|self-test)", args[0])
	}
}

func buildLDFlags(version, commit, date string) (string, error) {
	for _, field := range []struct {
		name string
		val  string
	}{
		{"version", version},
		{"commit", commit},
		{"date", date},
	} {
		if strings.ContainsAny(field.val, "'\x00\r\n") {
			return "", fmt.Errorf("invalid %s value %q: contains forbidden quote or control character", field.name, field.val)
		}
	}
	return fmt.Sprintf(
		"-s -w -X 'main.buildVersion=%s' -X 'main.buildCommit=%s' -X 'main.buildTime=%s'",
		version, commit, date,
	), nil
}

func buildGoArgs(gcflags, ldflags, outBin, pkg string) []string {
	args := []string{"build", "-trimpath"}
	if trimmed := strings.TrimSpace(gcflags); trimmed != "" {
		args = append(args, "-gcflags", trimmed)
	}
	args = append(args, "-ldflags", ldflags, "-o", outBin, pkg)
	return args
}

func buildGoEnv(base []string, tgt releaseTarget) []string {
	overrides := map[string]string{
		"CGO_ENABLED": "0",
		"GOOS":        tgt.goos,
		"GOARCH":      tgt.goarch,
	}
	var removeKeys []string
	if tgt.goarm != "" {
		overrides["GOARM"] = tgt.goarm
	} else {
		removeKeys = append(removeKeys, "GOARM")
	}
	return withEnv(base, overrides, removeKeys)
}

func runBuild(args []string) error {
	fs := flag.NewFlagSet("build", flag.ContinueOnError)
	var targetID, distDir, version, commit, date, gcflags string
	var writeChecksums bool
	fs.StringVar(&targetID, "target", "all", "target platform ID (all or linux-amd64/...)")
	fs.StringVar(&distDir, "dist", "dist", "output directory for release archives")
	fs.StringVar(&version, "version", "unknown", "injected main.buildVersion")
	fs.StringVar(&commit, "commit", "unknown", "injected main.buildCommit")
	fs.StringVar(&date, "date", "unknown", "injected main.buildTime")
	fs.StringVar(&gcflags, "gcflags", defaultGCFlags, "optional -gcflags passed to go build")
	fs.BoolVar(&writeChecksums, "checksums", false, "generate checksums.txt after building archives")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected positional arguments: %v", fs.Args())
	}
	targets, err := selectTargets(targetID)
	if err != nil {
		return err
	}
	ldflags, err := buildLDFlags(version, commit, date)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(distDir, 0o755); err != nil {
		return fmt.Errorf("create dist dir: %w", err)
	}
	for _, tgt := range targets {
		archLabel := tgt.goarch
		if tgt.goarm != "" {
			archLabel += "v" + tgt.goarm
		}
		fmt.Printf("Compiling & packaging %s for %s/%s -> %s...\n", binaryName, tgt.goos, archLabel, tgt.archive)
		if err := buildAndPackTarget(tgt, distDir, gcflags, ldflags); err != nil {
			return err
		}
	}
	if writeChecksums {
		return generateChecksums(distDir, archiveNamesFor(targets))
	}
	return nil
}

func runChecksums(args []string) error {
	fs := flag.NewFlagSet("checksums", flag.ContinueOnError)
	var distDir string
	fs.StringVar(&distDir, "dist", "dist", "output directory containing release archives")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected positional arguments: %v", fs.Args())
	}
	return generateChecksums(distDir, expectedArchiveNames())
}

func selectTargets(id string) ([]releaseTarget, error) {
	if id == "all" {
		out := make([]releaseTarget, len(allTargets))
		copy(out, allTargets)
		return out, nil
	}
	for _, t := range allTargets {
		if t.id == id {
			return []releaseTarget{t}, nil
		}
	}
	return nil, fmt.Errorf("unknown release target %q", id)
}

func expectedArchiveNames() []string {
	return archiveNamesFor(allTargets)
}

func archiveNamesFor(targets []releaseTarget) []string {
	names := make([]string, 0, len(targets))
	for _, t := range targets {
		names = append(names, t.archive)
	}
	slices.Sort(names)
	return names
}

func buildAndPackTarget(tgt releaseTarget, distDir, gcflags, ldflags string) error {
	stageDir, err := os.MkdirTemp("", "kakera-release-stage-*")
	if err != nil {
		return fmt.Errorf("create temp stage dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(stageDir) }()

	binPath := filepath.Join(stageDir, tgt.entry)
	if err := runGoBuild(tgt, gcflags, ldflags, binPath, cmdPackagePath); err != nil {
		return err
	}
	fi, err := os.Stat(binPath)
	if err != nil {
		return fmt.Errorf("stat %s: %w", binPath, err)
	}
	if err := checkReleaseBinarySize(tgt.id, fi.Size()); err != nil {
		return err
	}
	outPath := filepath.Join(distDir, tgt.archive)
	if err := packArchive(binPath, outPath, tgt.entry); err != nil {
		return fmt.Errorf("pack %s: %w", tgt.archive, err)
	}
	return nil
}

func checkReleaseBinarySize(targetID string, sizeBytes int64) error {
	if sizeBytes > maxReleaseBinaryBytes {
		return fmt.Errorf("release binary %s size %d bytes exceeds ceiling %d bytes (40 MiB)", targetID, sizeBytes, maxReleaseBinaryBytes)
	}
	return nil
}

func runGoBuild(tgt releaseTarget, gcflags, ldflags, outBin, pkg string) error {
	args := buildGoArgs(gcflags, ldflags, outBin, pkg)
	cmd := exec.Command("go", args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = buildGoEnv(os.Environ(), tgt)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("go build %s (%s): %w", pkg, tgt.id, err)
	}
	return nil
}

func withEnv(base []string, overrides map[string]string, removeKeys []string) []string {
	out := make([]string, 0, len(base)+len(overrides))
	for _, entry := range base {
		k, _, ok := strings.Cut(entry, "=")
		if ok {
			if _, replaced := overrides[k]; replaced {
				continue
			}
			if slices.Contains(removeKeys, k) {
				continue
			}
		}
		out = append(out, entry)
	}
	keys := make([]string, 0, len(overrides))
	for k := range overrides {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		out = append(out, k+"="+overrides[k])
	}
	return out
}

func packArchive(srcPath, outPath, entryName string) error {
	return packArchiveEntries([]archiveEntry{{srcPath: srcPath, name: entryName, mode: 0o755}}, outPath)
}

func packArchiveEntries(entries []archiveEntry, outPath string) error {
	if len(entries) == 0 {
		return errors.New("archive requires at least one entry")
	}
	sorted := make([]archiveEntry, len(entries))
	copy(sorted, entries)
	slices.SortFunc(sorted, func(a, b archiveEntry) int {
		return cmp.Compare(a.name, b.name)
	})
	for i, e := range sorted {
		if err := validateEntryName(e.name); err != nil {
			return err
		}
		if i > 0 && sorted[i-1].name == e.name {
			return fmt.Errorf("duplicate archive entry %q", e.name)
		}
	}

	tmp, err := os.CreateTemp(filepath.Dir(outPath), ".kakera-pkg-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	success := false
	defer func() {
		if !success {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
		}
	}()

	switch {
	case strings.HasSuffix(outPath, ".tar.gz"):
		err = writeTarGz(tmp, sorted)
	case strings.HasSuffix(outPath, ".zip"):
		err = writeZip(tmp, sorted)
	default:
		err = fmt.Errorf("unsupported archive extension for %q", outPath)
	}
	if err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpPath, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, outPath); err != nil {
		return err
	}
	success = true
	return nil
}

func validateEntryName(entryName string) error {
	if entryName == "" || strings.ContainsAny(entryName, `/\`) || entryName == "." || entryName == ".." || strings.ContainsRune(entryName, '\x00') {
		return fmt.Errorf("invalid archive entry name %q", entryName)
	}
	return nil
}

func writeTarGz(w io.Writer, entries []archiveEntry) error {
	gz, err := gzip.NewWriterLevel(w, gzip.BestCompression)
	if err != nil {
		return err
	}
	gz.ModTime = time.Unix(0, 0).UTC()
	gz.Name = ""
	gz.Comment = ""
	gz.OS = 255

	tw := tar.NewWriter(gz)
	for _, item := range entries {
		if err := writeTarEntry(tw, item); err != nil {
			_ = tw.Close()
			_ = gz.Close()
			return err
		}
	}
	if err := tw.Close(); err != nil {
		_ = gz.Close()
		return err
	}
	return gz.Close()
}

func writeTarEntry(tw *tar.Writer, item archiveEntry) error {
	src, err := os.Open(item.srcPath)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()
	info, err := src.Stat()
	if err != nil {
		return err
	}
	mode := item.mode
	if mode == 0 {
		mode = 0o755
	}
	hdr := &tar.Header{
		Typeflag: tar.TypeReg,
		Name:     item.name,
		Size:     info.Size(),
		Mode:     mode,
		ModTime:  time.Unix(0, 0).UTC(),
		Format:   tar.FormatUSTAR,
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	_, err = io.Copy(tw, src)
	return err
}

func writeZip(w io.Writer, entries []archiveEntry) error {
	zw := zip.NewWriter(w)
	zw.RegisterCompressor(zip.Deflate, func(out io.Writer) (io.WriteCloser, error) {
		return flate.NewWriter(out, flate.BestCompression)
	})
	for _, item := range entries {
		if err := writeZipEntry(zw, item); err != nil {
			_ = zw.Close()
			return err
		}
	}
	return zw.Close()
}

func writeZipEntry(zw *zip.Writer, item archiveEntry) error {
	src, err := os.Open(item.srcPath)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()
	mode := item.mode
	if mode == 0 {
		mode = 0o755
	}
	hdr := &zip.FileHeader{
		Name:     item.name,
		Method:   zip.Deflate,
		Modified: time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC),
	}
	hdr.SetMode(os.FileMode(mode))
	entry, err := zw.CreateHeader(hdr)
	if err != nil {
		return err
	}
	_, err = io.Copy(entry, src)
	return err
}

func generateChecksums(distDir string, expected []string) error {
	entries, err := os.ReadDir(distDir)
	if err != nil {
		return fmt.Errorf("read dist dir: %w", err)
	}
	sortedExpected := make([]string, len(expected))
	copy(sortedExpected, expected)
	slices.Sort(sortedExpected)

	allowed := make(map[string]struct{}, len(sortedExpected)+1)
	for _, name := range sortedExpected {
		allowed[name] = struct{}{}
	}
	allowed["checksums.txt"] = struct{}{}

	for _, e := range entries {
		if strings.Contains(e.Name(), "kakeravet") {
			return fmt.Errorf("kakeravet artifact detected in %s: %s", distDir, e.Name())
		}
		if _, ok := allowed[e.Name()]; !ok {
			return fmt.Errorf("unexpected file detected in %s: %s", distDir, e.Name())
		}
	}

	var buf bytes.Buffer
	for _, name := range sortedExpected {
		p := filepath.Join(distDir, name)
		st, err := os.Stat(p)
		if err != nil || !st.Mode().IsRegular() || st.Size() == 0 {
			return fmt.Errorf("missing or empty release artifact: %s", p)
		}
		sum, err := sha256File(p)
		if err != nil {
			return err
		}
		fmt.Fprintf(&buf, "%s  %s\n", sum, name)
	}
	outPath := filepath.Join(distDir, "checksums.txt")
	return os.WriteFile(outPath, buf.Bytes(), 0o644)
}

func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func runSelfTest() error {
	if err := verifyTargetSelection(); err != nil {
		return err
	}
	if err := verifyGoEnvAndFlags(); err != nil {
		return err
	}
	if err := verifyArchiveAndChecksumsRoundTrip(); err != nil {
		return err
	}
	if err := verifyMakefileSync(); err != nil {
		return err
	}
	if err := verifyMakefileSyncSelfChecks(); err != nil {
		return err
	}
	if err := checkReleaseBinarySize("self-test", maxReleaseBinaryBytes); err != nil {
		return fmt.Errorf("expected exact 40 MiB ceiling to pass: %w", err)
	}
	if err := checkReleaseBinarySize("self-test", maxReleaseBinaryBytes+1); err == nil {
		return errors.New("expected oversized release binary (> 40 MiB) to fail")
	}
	fmt.Println("[package] self-test PASS")
	return nil
}

func verifyTargetSelection() error {
	targets, err := selectTargets("all")
	if err != nil {
		return fmt.Errorf("selectTargets(all): %w", err)
	}
	if len(targets) != 9 {
		return fmt.Errorf("expected 9 release targets, got %d", len(targets))
	}
	wantByID := map[string]releaseTarget{
		"linux-amd64":   {id: "linux-amd64", goos: "linux", goarch: "amd64", archive: "kakera-linux-amd64.tar.gz", entry: "kakera"},
		"linux-arm64":   {id: "linux-arm64", goos: "linux", goarch: "arm64", archive: "kakera-linux-arm64.tar.gz", entry: "kakera"},
		"linux-armv7":   {id: "linux-armv7", goos: "linux", goarch: "arm", goarm: "7", archive: "kakera-linux-armv7.tar.gz", entry: "kakera"},
		"darwin-amd64":  {id: "darwin-amd64", goos: "darwin", goarch: "amd64", archive: "kakera-darwin-amd64.tar.gz", entry: "kakera"},
		"darwin-arm64":  {id: "darwin-arm64", goos: "darwin", goarch: "arm64", archive: "kakera-darwin-arm64.tar.gz", entry: "kakera"},
		"windows-amd64": {id: "windows-amd64", goos: "windows", goarch: "amd64", archive: "kakera-windows-amd64.zip", entry: "kakera.exe"},
		"windows-arm64": {id: "windows-arm64", goos: "windows", goarch: "arm64", archive: "kakera-windows-arm64.zip", entry: "kakera.exe"},
		"freebsd-amd64": {id: "freebsd-amd64", goos: "freebsd", goarch: "amd64", archive: "kakera-freebsd-amd64.tar.gz", entry: "kakera"},
		"freebsd-arm64": {id: "freebsd-arm64", goos: "freebsd", goarch: "arm64", archive: "kakera-freebsd-arm64.tar.gz", entry: "kakera"},
	}
	seenArchive := make(map[string]bool, len(targets))
	for _, tgt := range targets {
		want, ok := wantByID[tgt.id]
		if !ok {
			return fmt.Errorf("unexpected target ID %q", tgt.id)
		}
		if tgt != want {
			return fmt.Errorf("target %s mismatch: got %+v want %+v", tgt.id, tgt, want)
		}
		if seenArchive[tgt.archive] {
			return fmt.Errorf("duplicate archive name %q", tgt.archive)
		}
		seenArchive[tgt.archive] = true

		single, err := selectTargets(tgt.id)
		if err != nil || len(single) != 1 || single[0] != want {
			return fmt.Errorf("selectTargets(%q) failed: single=%+v err=%v", tgt.id, single, err)
		}
	}
	for _, bad := range []string{"", "plan9-386", "linux-386"} {
		if _, err := selectTargets(bad); err == nil {
			return fmt.Errorf("expected selectTargets(%q) to fail", bad)
		}
	}
	return nil
}

func verifyGoEnvAndFlags() error {
	base := []string{"PATH=/usr/bin", "CGO_ENABLED=1", "GOOS=plan9", "GOARCH=386", "GOARM=6", "GOWORK=/repo/go.work"}

	armv7, err := selectTargets("linux-armv7")
	if err != nil {
		return err
	}
	armEnv := envToMap(buildGoEnv(base, armv7[0]))
	if armEnv["CGO_ENABLED"] != "0" || armEnv["GOOS"] != "linux" || armEnv["GOARCH"] != "arm" || armEnv["GOARM"] != "7" {
		return fmt.Errorf("linux-armv7 env mismatch: %v", armEnv)
	}
	if armEnv["GOWORK"] != "/repo/go.work" || armEnv["PATH"] != "/usr/bin" {
		return fmt.Errorf("linux-armv7 env dropped inherited vars: %v", armEnv)
	}

	amd64, err := selectTargets("linux-amd64")
	if err != nil {
		return err
	}
	amdEnv := envToMap(buildGoEnv(base, amd64[0]))
	if amdEnv["CGO_ENABLED"] != "0" || amdEnv["GOOS"] != "linux" || amdEnv["GOARCH"] != "amd64" {
		return fmt.Errorf("linux-amd64 env mismatch: %v", amdEnv)
	}
	if _, hasGOARM := amdEnv["GOARM"]; hasGOARM {
		return fmt.Errorf("linux-amd64 env must strip inherited GOARM, got %q", amdEnv["GOARM"])
	}

	ldflags, err := buildLDFlags("v1.0.0", "abc1234", "2026-12-13T00:00:00Z")
	if err != nil {
		return fmt.Errorf("buildLDFlags valid: %w", err)
	}
	wantLD := "-s -w -X 'main.buildVersion=v1.0.0' -X 'main.buildCommit=abc1234' -X 'main.buildTime=2026-12-13T00:00:00Z'"
	if ldflags != wantLD {
		return fmt.Errorf("ldflags mismatch:\n  got:  %q\n  want: %q", ldflags, wantLD)
	}
	if _, err := buildLDFlags("v1.0'bad", "abc", "2026"); err == nil {
		return errors.New("expected buildLDFlags to reject single quote in version")
	}

	argsNoGC := buildGoArgs("", ldflags, "/tmp/kakera", cmdPackagePath)
	wantNoGC := []string{"build", "-trimpath", "-ldflags", ldflags, "-o", "/tmp/kakera", cmdPackagePath}
	if !slices.Equal(argsNoGC, wantNoGC) {
		return fmt.Errorf("buildGoArgs mismatch: got %v want %v", argsNoGC, wantNoGC)
	}
	argsWithGC := buildGoArgs("all=-l", ldflags, "/tmp/kakera", cmdPackagePath)
	wantWithGC := []string{"build", "-trimpath", "-gcflags", "all=-l", "-ldflags", ldflags, "-o", "/tmp/kakera", cmdPackagePath}
	if !slices.Equal(argsWithGC, wantWithGC) {
		return fmt.Errorf("buildGoArgs with gcflags mismatch: got %v want %v", argsWithGC, wantWithGC)
	}
	return nil
}

func envToMap(entries []string) map[string]string {
	out := make(map[string]string, len(entries))
	for _, e := range entries {
		if k, v, ok := strings.Cut(e, "="); ok {
			out[k] = v
		}
	}
	return out
}

func verifyArchiveAndChecksumsRoundTrip() error {
	dir, err := os.MkdirTemp("", "kakera-pkg-selftest-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()

	payload := bytes.Repeat([]byte("kakera-deterministic-release-payload\n"), 256)
	src := filepath.Join(dir, "kakera")
	if err := os.WriteFile(src, payload, 0o755); err != nil {
		return err
	}

	if err := verifyRejectInvalidArchiveEntryNames(src, dir); err != nil {
		return err
	}
	h1, err := verifyDeterministicTarGzRoundTrip(src, dir, payload)
	if err != nil {
		return err
	}
	zh1, err := verifyDeterministicZipRoundTrip(src, dir, payload)
	if err != nil {
		return err
	}
	if err := verifyMultiEntryOrderIndependentTarGz(src, dir); err != nil {
		return err
	}
	return verifyChecksumsHygieneAndGeneration(src, dir, h1, zh1)
}

func verifyRejectInvalidArchiveEntryNames(src, dir string) error {
	for _, badEntry := range []string{"", ".", "..", "../kakera", "sub/kakera", `sub\kakera`} {
		if err := packArchive(src, filepath.Join(dir, "bad.tar.gz"), badEntry); err == nil {
			return fmt.Errorf("expected packArchive to reject entry name %q", badEntry)
		}
	}
	return nil
}

func verifyDeterministicTarGzRoundTrip(src, dir string, payload []byte) (string, error) {
	tgz1, tgz2 := filepath.Join(dir, "a1.tar.gz"), filepath.Join(dir, "a2.tar.gz")
	if err := packArchive(src, tgz1, "kakera"); err != nil {
		return "", err
	}
	if err := packArchive(src, tgz2, "kakera"); err != nil {
		return "", err
	}
	h1, err := sha256File(tgz1)
	if err != nil {
		return "", err
	}
	h2, err := sha256File(tgz2)
	if err != nil {
		return "", err
	}
	if h1 != h2 {
		return "", fmt.Errorf("tar.gz not deterministic: %s != %s", h1, h2)
	}
	if err := verifyTarGzPayload(tgz1, "kakera", payload); err != nil {
		return "", err
	}
	return h1, nil
}

func verifyDeterministicZipRoundTrip(src, dir string, payload []byte) (string, error) {
	z1, z2 := filepath.Join(dir, "b1.zip"), filepath.Join(dir, "b2.zip")
	if err := packArchive(src, z1, "kakera.exe"); err != nil {
		return "", err
	}
	if err := packArchive(src, z2, "kakera.exe"); err != nil {
		return "", err
	}
	zh1, err := sha256File(z1)
	if err != nil {
		return "", err
	}
	zh2, err := sha256File(z2)
	if err != nil {
		return "", err
	}
	if zh1 != zh2 {
		return "", fmt.Errorf("zip not deterministic: %s != %s", zh1, zh2)
	}
	if err := verifyZipPayload(z1, "kakera.exe", payload); err != nil {
		return "", err
	}
	return zh1, nil
}

func verifyMultiEntryOrderIndependentTarGz(src, dir string) error {
	extra := filepath.Join(dir, "README.txt")
	if err := os.WriteFile(extra, []byte("kakera release notes\n"), 0o644); err != nil {
		return err
	}
	multi1 := filepath.Join(dir, "m1.tar.gz")
	multi2 := filepath.Join(dir, "m2.tar.gz")
	if err := packArchiveEntries([]archiveEntry{
		{srcPath: extra, name: "README.txt", mode: 0o644},
		{srcPath: src, name: "kakera", mode: 0o755},
	}, multi1); err != nil {
		return err
	}
	if err := packArchiveEntries([]archiveEntry{
		{srcPath: src, name: "kakera", mode: 0o755},
		{srcPath: extra, name: "README.txt", mode: 0o644},
	}, multi2); err != nil {
		return err
	}
	mh1, err := sha256File(multi1)
	if err != nil {
		return err
	}
	mh2, err := sha256File(multi2)
	if err != nil {
		return err
	}
	if mh1 != mh2 {
		return fmt.Errorf("multi-entry tar.gz not order-independent: %s != %s", mh1, mh2)
	}
	return nil
}

func verifyChecksumsHygieneAndGeneration(src, dir, h1, zh1 string) error {
	distDir := filepath.Join(dir, "dist")
	if err := os.MkdirAll(distDir, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(distDir, "kakeravet"), []byte("bad"), 0o644); err != nil {
		return err
	}
	if err := generateChecksums(distDir, []string{"kakera-linux-amd64.tar.gz"}); err == nil {
		return errors.New("expected kakeravet hygiene check to fail")
	}
	_ = os.Remove(filepath.Join(distDir, "kakeravet"))

	if err := os.WriteFile(filepath.Join(distDir, "stray.txt"), []byte("unexpected"), 0o644); err != nil {
		return err
	}
	if err := generateChecksums(distDir, []string{"kakera-linux-amd64.tar.gz"}); err == nil {
		return errors.New("expected unexpected file check to fail")
	}
	_ = os.Remove(filepath.Join(distDir, "stray.txt"))

	if err := packArchive(src, filepath.Join(distDir, "kakera-linux-amd64.tar.gz"), "kakera"); err != nil {
		return err
	}
	if err := packArchive(src, filepath.Join(distDir, "kakera-windows-amd64.zip"), "kakera.exe"); err != nil {
		return err
	}
	if err := generateChecksums(distDir, []string{"kakera-windows-amd64.zip", "kakera-linux-amd64.tar.gz"}); err != nil {
		return err
	}
	cs, err := os.ReadFile(filepath.Join(distDir, "checksums.txt"))
	if err != nil {
		return err
	}
	wantCS := h1 + "  kakera-linux-amd64.tar.gz\n" + zh1 + "  kakera-windows-amd64.zip\n"
	if string(cs) != wantCS {
		return fmt.Errorf("checksums mismatch:\n  got:  %q\n  want: %q", string(cs), wantCS)
	}
	return nil
}

func verifyMakefileSync() error {
	makefilePath, err := locateRepoMakefile()
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(makefilePath)
	if err != nil {
		return fmt.Errorf("read Makefile %s: %w", makefilePath, err)
	}
	return verifyMakefileSyncContent(string(raw))
}

func locateRepoMakefile() (string, error) {
	wd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("getwd: %w", err)
	}
	cur := wd
	for {
		mf := filepath.Join(cur, "Makefile")
		pkg := filepath.Join(cur, "scripts", "release", "package.go")
		if _, err := os.Stat(mf); err == nil {
			if _, err2 := os.Stat(pkg); err2 == nil {
				return mf, nil
			}
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", fmt.Errorf("Makefile not found from %s", wd)
		}
		cur = parent
	}
}

func verifyMakefileSyncContent(content string) error {
	vars := parseMakefileVars(content)
	if gotBin := strings.TrimSpace(vars["BINARY_NAME"]); gotBin != binaryName {
		return fmt.Errorf("Makefile BINARY_NAME drift: got %q, want %q", gotBin, binaryName)
	}
	if gotGCFlags := normalizeWhitespace(vars["GCFLAGS"]); gotGCFlags != defaultGCFlags {
		return fmt.Errorf("Makefile GCFLAGS drift: got %q, want %q", gotGCFlags, defaultGCFlags)
	}
	wantLDFlags, err := buildLDFlags("$(VERSION)", "$(COMMIT)", "$(DATE)")
	if err != nil {
		return err
	}
	if gotLDFlags := normalizeWhitespace(vars["LDFLAGS"]); gotLDFlags != wantLDFlags {
		return fmt.Errorf("Makefile LDFLAGS drift:\n  got:  %q\n  want: %q", gotLDFlags, wantLDFlags)
	}

	gotTargets := extractMakefileTargetIDs(content)
	wantTargets := make([]string, 0, len(allTargets))
	for _, t := range allTargets {
		wantTargets = append(wantTargets, t.id)
	}
	slices.Sort(wantTargets)
	if !slices.Equal(gotTargets, wantTargets) {
		return fmt.Errorf("Makefile release targets drift:\n  got:  %v\n  want: %v", gotTargets, wantTargets)
	}
	return nil
}

func extractMakefileTargetIDs(content string) []string {
	matches := makeTargetFlagRE.FindAllStringSubmatch(content, -1)
	seen := make(map[string]bool, len(matches))
	var out []string
	for _, m := range matches {
		id := m[1]
		if id == "all" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	slices.Sort(out)
	return out
}

func parseMakefileVars(content string) map[string]string {
	lines := joinMakefileContinuations(content)
	vars := make(map[string]string)
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(line, "\t") {
			continue
		}
		name, val, ok := splitMakefileAssign(trimmed)
		if !ok {
			continue
		}
		if _, exists := vars[name]; !exists {
			vars[name] = strings.TrimSpace(val)
		}
	}
	return vars
}

func joinMakefileContinuations(content string) []string {
	rawLines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	var out []string
	var buf strings.Builder
	continuing := false
	for _, line := range rawLines {
		if continuing {
			buf.WriteByte(' ')
		}
		if before, hasSlash := strings.CutSuffix(line, `\`); hasSlash {
			buf.WriteString(before)
			continuing = true
			continue
		}
		buf.WriteString(line)
		out = append(out, buf.String())
		buf.Reset()
		continuing = false
	}
	if continuing {
		out = append(out, buf.String())
	}
	return out
}

func splitMakefileAssign(line string) (name, val string, ok bool) {
	for _, op := range []string{":=", "?=", "="} {
		idx := strings.Index(line, op)
		if idx <= 0 {
			continue
		}
		lhs := strings.TrimSpace(line[:idx])
		if isMakeVarIdent(lhs) {
			return lhs, line[idx+len(op):], true
		}
	}
	return "", "", false
}

func isMakeVarIdent(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '_' {
			return false
		}
	}
	return true
}

func normalizeWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func verifyMakefileSyncSelfChecks() error {
	wantLD, err := buildLDFlags("$(VERSION)", "$(COMMIT)", "$(DATE)")
	if err != nil {
		return err
	}
	var targetLines strings.Builder
	for _, t := range allTargets {
		fmt.Fprintf(&targetLines, "\tgo run ./scripts/release/package.go build --target=%s\n", t.id)
	}
	valid := fmt.Sprintf("BINARY_NAME=%s\nGCFLAGS := %s\nLDFLAGS := %s\nrelease:\n%s",
		binaryName, defaultGCFlags, wantLD, targetLines.String())
	if err := verifyMakefileSyncContent(valid); err != nil {
		return fmt.Errorf("Makefile sync self-check failed on valid sample: %w", err)
	}
	driftCases := []struct {
		name string
		body string
	}{
		{"missing target", strings.Replace(valid, "--target=linux-armv7", "", 1)},
		{"drifted gcflags", strings.Replace(valid, "GCFLAGS :=", "GCFLAGS := all=-N", 1)},
		{"drifted ldflags", strings.Replace(valid, "-s -w", "-w", 1)},
	}
	for _, tc := range driftCases {
		if err := verifyMakefileSyncContent(tc.body); err == nil {
			return fmt.Errorf("Makefile sync self-check failed to reject %s", tc.name)
		}
	}
	return nil
}

func verifyTarGzPayload(path, wantName string, wantBody []byte) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer func() { _ = gz.Close() }()
	if gz.OS != 255 || !gz.ModTime.IsZero() || gz.Name != "" || gz.Comment != "" {
		return fmt.Errorf("gzip header not deterministic: os=%d modtime=%v name=%q comment=%q", gz.OS, gz.ModTime, gz.Name, gz.Comment)
	}
	tr := tar.NewReader(gz)
	hdr, err := tr.Next()
	if err != nil {
		return err
	}
	if hdr.Name != wantName || hdr.Mode != 0o755 || !hdr.ModTime.Equal(time.Unix(0, 0).UTC()) {
		return fmt.Errorf("tar header mismatch: name=%q mode=%o modtime=%v", hdr.Name, hdr.Mode, hdr.ModTime)
	}
	got, err := io.ReadAll(tr)
	if err != nil {
		return err
	}
	if !bytes.Equal(got, wantBody) {
		return errors.New("tar payload mismatch")
	}
	if _, err := tr.Next(); !errors.Is(err, io.EOF) {
		return fmt.Errorf("expected single tar entry, got err=%v", err)
	}
	return nil
}

func verifyZipPayload(path, wantName string, wantBody []byte) error {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return err
	}
	defer func() { _ = zr.Close() }()
	if len(zr.File) != 1 || zr.File[0].Name != wantName {
		return fmt.Errorf("zip entry mismatch: count=%d", len(zr.File))
	}
	if zr.File[0].Mode()&0o777 != 0o755 {
		return fmt.Errorf("zip entry mode mismatch: got %o want 755", zr.File[0].Mode()&0o777)
	}
	rc, err := zr.File[0].Open()
	if err != nil {
		return err
	}
	defer func() { _ = rc.Close() }()
	got, err := io.ReadAll(rc)
	if err != nil {
		return err
	}
	if !bytes.Equal(got, wantBody) {
		return errors.New("zip payload mismatch")
	}
	return nil
}
