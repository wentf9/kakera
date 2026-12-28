package conformance

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/osfs"
)

func mustExtE2EByteSize(t *testing.T, n int64) option.ByteSize {
	t.Helper()
	bs, err := option.NewByteSize(n)
	if err != nil {
		t.Fatalf("NewByteSize(%d): %v", n, err)
	}
	return bs
}

func makeExtE2EConcurrentTaskOpts(t *testing.T, split int, minSplitBytes int64) option.TaskOptions {
	t.Helper()
	return option.TaskOptions{
		Split:                  algebraic.Some(split),
		MaxConnectionPerServer: algebraic.Some(split),
		MinSplitSize:           algebraic.Some(mustExtE2EByteSize(t, minSplitBytes)),
		Continue:               algebraic.Some(true),
		MaxTries:               algebraic.Some(3),
		RetryWait:              algebraic.Some(algebraic.FromStdDuration(10 * time.Millisecond)),
	}
}

func buildExtE2ERecursiveDataset() map[string][]byte {
	return map[string][]byte{
		"alpha.bin":              makeDeterministicPayload(0x11, 24<<10),
		"nested/empty.txt":       {},
		"nested/deep/report.bin": makeDeterministicPayload(0x22, 48<<10),
		"big/blob.bin":           makeDeterministicPayload(0x33, 3<<20),
	}
}

func prefixDatasetMap(prefix string, files map[string][]byte) map[string][]byte {
	out := make(map[string][]byte, len(files))
	for rel, data := range files {
		out[prefix+rel] = data
	}
	return out
}

func TestExtProtoE2E_AllProtocolsRecursiveComplete(t *testing.T) {
	defer goleak.VerifyNone(t)

	dataset := buildExtE2ERecursiveDataset()
	s3Srv := startExtE2ES3Server(t, extE2ES3Bucket, prefixDatasetMap("pkg/", dataset), 2)
	defer s3Srv.Close()

	davSrv := startExtE2EWebDAVServer(t, extE2EUser, extE2EPass, prefixDatasetMap("/dav/pkg/", dataset))
	defer davSrv.Close()

	ftpSrv := startExtE2EFTPServer(t, extE2EUser, extE2EPass, prefixDatasetMap("/pub/pkg/", dataset), nil)
	defer ftpSrv.Close()

	srvTLS, cliTLS := generateLoopbackE2ETLS(t)
	ftpsSrv := startExtE2EFTPServer(t, extE2EUser, extE2EPass, prefixDatasetMap("/pub/pkg/", dataset), srvTLS)
	defer ftpsSrv.Close()

	sftpSrv := startExtE2ESFTPServer(t, extE2EUser, extE2EPass, prefixDatasetMap("/srv/pkg/", dataset), 16<<10)
	defer sftpSrv.Close()

	h := newExtE2EHarness(t, extE2EHarnessConfig{
		s3Endpoint:     s3Srv.URL(),
		ftpTLSClient:   cliTLS,
		sftpKnownHosts: sftpSrv.KnownHostsLine(),
	})
	defer h.close()

	rec := startExtE2EStateRecorder(t, h.eng)
	defer rec.close()

	cases := []struct {
		name      string
		uri       string
		outRoot   string
		wantProto task.Protocol
	}{
		{
			name:      "s3-prefix-recursive",
			uri:       "s3://" + extE2ES3Bucket + "/pkg/",
			outRoot:   "out-s3",
			wantProto: task.ProtocolS3,
		},
		{
			name:      "s3-auto-prefix-no-trailing-slash",
			uri:       "s3://" + extE2ES3Bucket + "/pkg",
			outRoot:   "out-s3-noslash",
			wantProto: task.ProtocolS3,
		},
		{
			name:      "webdav-collection-recursive",
			uri:       davSrv.WebDAVURL("/dav/pkg/"),
			outRoot:   "out-webdav",
			wantProto: task.ProtocolWebDAV,
		},
		{
			name:      "webdav-auto-collection-no-trailing-slash",
			uri:       davSrv.WebDAVURL("/dav/pkg"),
			outRoot:   "out-webdav-noslash",
			wantProto: task.ProtocolWebDAV,
		},
		{
			name:      "ftp-recursive",
			uri:       "ftp://" + ftpSrv.Addr() + "/pub/pkg/",
			outRoot:   "out-ftp",
			wantProto: task.ProtocolFTP,
		},
		{
			name:      "ftps-explicit-tls-recursive",
			uri:       "ftps://" + ftpsSrv.Addr() + "/pub/pkg/",
			outRoot:   "out-ftps",
			wantProto: task.ProtocolFTP,
		},
		{
			name:      "sftp-pipelined-recursive",
			uri:       "sftp://" + sftpSrv.Addr() + "/srv/pkg/",
			outRoot:   "out-sftp",
			wantProto: task.ProtocolSFTP,
		},
	}

	ctx := context.Background()
	wantLifecycle := []task.TaskStateKind{
		task.StateResolving,
		task.StateActive,
		task.StateFinalizing,
		task.StateCompleted,
	}

	var wantTotal int64
	for _, data := range dataset {
		wantTotal += int64(len(data))
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runExtProtoE2ERecursiveCase(t, ctx, h, rec, tc.uri, tc.outRoot, tc.wantProto, wantLifecycle, dataset, wantTotal)
		})
	}

	if !s3Srv.sawSigV4.Load() {
		t.Fatalf("expected S3 requests to carry AWS4-HMAC-SHA256 signature")
	}
	h.assertNoPartFiles(t, h.downloadDir)
}

func runExtProtoE2ERecursiveCase(
	t *testing.T,
	ctx context.Context,
	h *extE2EHarness,
	rec *extE2EStateRecorder,
	uri, outRoot string,
	wantProto task.Protocol,
	wantLifecycle []task.TaskStateKind,
	dataset map[string][]byte,
	wantTotal int64,
) {
	t.Helper()
	opts := makeExtE2EConcurrentTaskOpts(t, 4, 1<<20)
	opts.Out = algebraic.Some(outRoot)
	added, err := h.eng.Tasks().AddURI(ctx, engine.AddURIRequest{
		URIs:    []string{uri},
		Options: opts,
	})
	if err != nil {
		t.Fatalf("AddURI(%s): %v", uri, err)
	}
	if added.Protocol != wantProto {
		t.Fatalf("Protocol = %s, want %s", added.Protocol, wantProto)
	}

	done := h.waitState(t, added.ID, task.StateCompleted, 15*time.Second)
	rec.assertSubsequence(t, added.ID, wantLifecycle, 5*time.Second)

	if done.Progress.TotalLength != wantTotal || done.Progress.CompletedLength != wantTotal {
		t.Fatalf("progress = %d/%d, want %d/%d",
			done.Progress.CompletedLength, done.Progress.TotalLength, wantTotal, wantTotal)
	}
	if len(done.Files) != len(dataset) {
		t.Fatalf("len(Files) = %d, want %d", len(done.Files), len(dataset))
	}
	for _, f := range done.Files {
		if !f.Selected || f.CompletedLength != f.Length {
			t.Fatalf("file %s incomplete: selected=%v %d/%d",
				f.RelPath.SlashPath(), f.Selected, f.CompletedLength, f.Length)
		}
	}
	for rel, wantData := range dataset {
		h.assertFileSHA256(t, h.downloadDir, outRoot+"/"+rel, wantData)
	}
}

func TestExtProtoE2E_RootURIsAcrossProtocols(t *testing.T) {
	defer goleak.VerifyNone(t)

	rootFiles := map[string][]byte{
		"top.bin":       makeDeterministicPayload(0x41, 32<<10),
		"sub/child.bin": makeDeterministicPayload(0x42, 16<<10),
		"sub/zero.bin":  {},
	}
	s3Srv := startExtE2ES3Server(t, extE2ES3Bucket, rootFiles, 10)
	defer s3Srv.Close()
	davSrv := startExtE2EWebDAVServer(t, extE2EUser, extE2EPass, prefixDatasetMap("/", rootFiles))
	defer davSrv.Close()
	ftpSrv := startExtE2EFTPServer(t, extE2EUser, extE2EPass, prefixDatasetMap("/", rootFiles), nil)
	defer ftpSrv.Close()
	sftpSrv := startExtE2ESFTPServer(t, extE2EUser, extE2EPass, prefixDatasetMap("/", rootFiles), 0)
	defer sftpSrv.Close()

	h := newExtE2EHarness(t, extE2EHarnessConfig{
		s3Endpoint:     s3Srv.URL(),
		sftpKnownHosts: sftpSrv.KnownHostsLine(),
	})
	defer h.close()

	ctx := context.Background()
	roots := []struct {
		name string
		uri  string
		out  string
	}{
		{"s3-bucket-root", "s3://" + extE2ES3Bucket + "/", "root-s3"},
		{"webdav-root", davSrv.WebDAVURL("/"), "root-dav"},
		{"ftp-root", "ftp://" + ftpSrv.Addr() + "/", "root-ftp"},
		{"sftp-root", "sftp://" + sftpSrv.Addr() + "/", "root-sftp"},
	}
	for _, tc := range roots {
		opts := makeExtE2EConcurrentTaskOpts(t, 2, 1<<20)
		opts.Out = algebraic.Some(tc.out)
		added, err := h.eng.Tasks().AddURI(ctx, engine.AddURIRequest{
			URIs:    []string{tc.uri},
			Options: opts,
		})
		if err != nil {
			t.Fatalf("%s AddURI(%s): %v", tc.name, tc.uri, err)
		}
		_ = h.waitState(t, added.ID, task.StateCompleted, 15*time.Second)
		for rel, wantData := range rootFiles {
			h.assertFileSHA256(t, h.downloadDir, tc.out+"/"+rel, wantData)
		}
	}
	h.assertNoPartFiles(t, h.downloadDir)
}

func TestExtProtoE2E_OutSelectFileAndAutoRenaming(t *testing.T) {
	defer goleak.VerifyNone(t)

	// Sorted RemoteKey order (0-based):
	// 0: pack/01-keep.bin
	// 1: pack/02-skip.bin
	// 2: pack/sub/03-conflict.bin
	// 3: pack/sub/04-skip.bin
	objects := map[string][]byte{
		"pack/01-keep.bin":         makeDeterministicPayload(0x51, 32<<10),
		"pack/02-skip.bin":         makeDeterministicPayload(0x52, 24<<10),
		"pack/sub/03-conflict.bin": makeDeterministicPayload(0x53, 40<<10),
		"pack/sub/04-skip.bin":     makeDeterministicPayload(0x54, 16<<10),
	}
	s3Srv := startExtE2ES3Server(t, extE2ES3Bucket, objects, 10)
	defer s3Srv.Close()

	h := newExtE2EHarness(t, extE2EHarnessConfig{s3Endpoint: s3Srv.URL()})
	defer h.close()

	const customOut = "custom-root"
	const preExistingRel = customOut + "/sub/03-conflict.bin"
	preExistingData := []byte("pre-existing-sentinel-do-not-overwrite")
	preExistingFull := filepath.Join(h.downloadDir.Raw(), filepath.FromSlash(preExistingRel))
	if err := os.MkdirAll(filepath.Dir(preExistingFull), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(preExistingFull, preExistingData, 0o644); err != nil {
		t.Fatalf("WriteFile pre-existing: %v", err)
	}

	sel, err := option.ParseFileSelection("0,2")
	if err != nil {
		t.Fatalf("ParseFileSelection: %v", err)
	}
	opts := makeExtE2EConcurrentTaskOpts(t, 2, 1<<20)
	opts.Out = algebraic.Some(customOut)
	opts.SelectFile = algebraic.Some(sel)
	opts.AutoFileRenaming = algebraic.Some(true)
	opts.AllowOverwrite = algebraic.Some(false)

	ctx := context.Background()
	added, err := h.eng.Tasks().AddURI(ctx, engine.AddURIRequest{
		URIs:    []string{"s3://" + extE2ES3Bucket + "/pack/"},
		Options: opts,
	})
	if err != nil {
		t.Fatalf("AddURI: %v", err)
	}

	done := h.waitState(t, added.ID, task.StateCompleted, 15*time.Second)
	if len(done.Files) != 4 {
		t.Fatalf("len(Files) = %d, want 4", len(done.Files))
	}
	if !done.Files[0].Selected || done.Files[1].Selected || !done.Files[2].Selected || done.Files[3].Selected {
		t.Fatalf("unexpected file selection flags: %+v", done.Files)
	}

	// Unselected files must NOT exist on disk.
	for _, skippedRel := range []string{customOut + "/02-skip.bin", customOut + "/sub/04-skip.bin"} {
		if _, statErr := os.Stat(filepath.Join(h.downloadDir.Raw(), filepath.FromSlash(skippedRel))); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("unselected file %s should not exist on disk (err=%v)", skippedRel, statErr)
		}
	}

	// Pre-existing file must remain untouched, and conflict file must be auto-renamed.
	h.assertFileSHA256(t, h.downloadDir, preExistingRel, preExistingData)
	renamedRel := done.Files[2].RelPath.SlashPath()
	if renamedRel == preExistingRel {
		t.Fatalf("expected auto-renamed path different from %q", preExistingRel)
	}
	h.assertFileSHA256(t, h.downloadDir, done.Files[0].RelPath.SlashPath(), objects["pack/01-keep.bin"])
	h.assertFileSHA256(t, h.downloadDir, renamedRel, objects["pack/sub/03-conflict.bin"])
	h.assertNoPartFiles(t, h.downloadDir)
}

func TestExtProtoE2E_RemoveWithDeleteFilesCleansTree(t *testing.T) {
	defer goleak.VerifyNone(t)

	objects := map[string][]byte{
		"tree/a/b/file1.bin": makeDeterministicPayload(0x61, 32<<10),
		"tree/c/file2.bin":   makeDeterministicPayload(0x62, 48<<10),
		"tree/empty.txt":     {},
	}
	s3Srv := startExtE2ES3Server(t, extE2ES3Bucket, objects, 10)
	defer s3Srv.Close()

	h := newExtE2EHarness(t, extE2EHarnessConfig{s3Endpoint: s3Srv.URL()})
	defer h.close()

	ctx := context.Background()
	opts := makeExtE2EConcurrentTaskOpts(t, 2, 1<<20)
	opts.Out = algebraic.Some("del-root")
	added, err := h.eng.Tasks().AddURI(ctx, engine.AddURIRequest{
		URIs:    []string{"s3://" + extE2ES3Bucket + "/tree/"},
		Options: opts,
	})
	if err != nil {
		t.Fatalf("AddURI: %v", err)
	}
	_ = h.waitState(t, added.ID, task.StateCompleted, 15*time.Second)

	res, err := h.eng.Tasks().Remove(ctx, added.ID, engine.RemoveOptions{
		DeleteFiles: true,
		Purge:       true,
	})
	if err != nil {
		t.Fatalf("Remove(DeleteFiles): %v", err)
	}
	if len(res.DeletedFiles) != 3 {
		t.Fatalf("DeletedFiles = %v (len=%d), want 3", res.DeletedFiles, len(res.DeletedFiles))
	}
	if len(res.Warnings) != 0 {
		t.Fatalf("unexpected DeleteFiles warnings: %v", res.Warnings)
	}
	for _, gonePath := range []string{
		"del-root/a/b/file1.bin",
		"del-root/a/b",
		"del-root/a",
		"del-root/c/file2.bin",
		"del-root/c",
		"del-root/empty.txt",
		"del-root",
	} {
		if _, statErr := os.Stat(filepath.Join(h.downloadDir.Raw(), filepath.FromSlash(gonePath))); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected %s to be deleted (statErr=%v)", gonePath, statErr)
		}
	}
	if _, err := h.eng.Tasks().Get(ctx, added.ID); !errors.Is(err, engine.ErrNotFound) {
		t.Fatalf("Get after Purge = %v, want ErrNotFound", err)
	}
}

func TestExtProtoE2E_RecheckCompletedAndPausedRecursive(t *testing.T) {
	defer goleak.VerifyNone(t)

	t.Run("completed-pass-and-corrupt-detect", runExtProtoE2ERecheckCompleted)
	t.Run("paused-partial-pass-and-truncate-detect", runExtProtoE2ERecheckPausedPartial)
}

func runExtProtoE2ERecheckCompleted(t *testing.T) {
	objects := prefixDatasetMap("chk/", buildExtE2ERecursiveDataset())
	s3Srv := startExtE2ES3Server(t, extE2ES3Bucket, objects, 10)
	defer s3Srv.Close()

	h := newExtE2EHarness(t, extE2EHarnessConfig{s3Endpoint: s3Srv.URL()})
	defer h.close()

	ctx := context.Background()
	opts := makeExtE2EConcurrentTaskOpts(t, 4, 1<<20)
	opts.Out = algebraic.Some("recheck-done")
	added, err := h.eng.Tasks().AddURI(ctx, engine.AddURIRequest{
		URIs:    []string{"s3://" + extE2ES3Bucket + "/chk/"},
		Options: opts,
	})
	if err != nil {
		t.Fatalf("AddURI: %v", err)
	}
	done := h.waitState(t, added.ID, task.StateCompleted, 15*time.Second)

	if err := h.eng.Tasks().Recheck(ctx, added.ID); err != nil {
		t.Fatalf("Recheck(valid): %v", err)
	}
	rechecked := h.waitState(t, added.ID, task.StateCompleted, 15*time.Second)
	if rechecked.Progress.CompletedLength != done.Progress.TotalLength {
		t.Fatalf("rechecked completed = %d, want %d", rechecked.Progress.CompletedLength, done.Progress.TotalLength)
	}

	// Truncate one nested target file and recheck -> must fail into StateError.
	corruptPath := filepath.Join(h.downloadDir.Raw(), filepath.FromSlash("recheck-done/nested/deep/report.bin"))
	if err := os.Truncate(corruptPath, 1024); err != nil {
		t.Fatalf("Truncate(%s): %v", corruptPath, err)
	}
	if err := h.eng.Tasks().Recheck(ctx, added.ID); err != nil {
		t.Fatalf("Recheck(corrupt): %v", err)
	}
	failed := h.waitState(t, added.ID, task.StateError, 15*time.Second)
	if failed.ErrorKind == task.ErrorNone || failed.CompletedAt.IsSome() {
		t.Fatalf("expected failed recheck to clear CompletedAt and set ErrorKind: kind=%s completedAt=%v",
			failed.ErrorKind, failed.CompletedAt)
	}
}

func runExtProtoE2ERecheckPausedPartial(t *testing.T) {
	f1 := makeDeterministicPayload(0x71, 64<<10)
	f2 := makeDeterministicPayload(0x72, 128<<10)
	f3 := makeDeterministicPayload(0x73, 64<<10)
	objects := map[string][]byte{
		"part/01-first.bin":  f1,
		"part/02-second.bin": f2,
		"part/03-third.bin":  f3,
	}
	s3Srv := startExtE2ES3Server(t, extE2ES3Bucket, objects, 10)
	defer s3Srv.Close()

	// Gate file 2 so file 1 finishes & commits durably while file 3 is untouched.
	gate := newExtE2ES3Gate("part/02-second.bin", -1, 32<<10)
	s3Srv.setGate(gate)

	h := newExtE2EHarness(t, extE2EHarnessConfig{s3Endpoint: s3Srv.URL()})
	defer h.close()

	ctx := context.Background()
	// Split=1 guarantees strictly sequential file execution: file 1 finishes completely before file 2 starts, and file 3 has no .part file yet.
	opts := makeExtE2EConcurrentTaskOpts(t, 1, 1<<20)
	opts.Out = algebraic.Some("recheck-partial")
	added, err := h.eng.Tasks().AddURI(ctx, engine.AddURIRequest{
		URIs:    []string{"s3://" + extE2ES3Bucket + "/part/"},
		Options: opts,
	})
	if err != nil {
		t.Fatalf("AddURI: %v", err)
	}
	gate.waitReached(t, 10*time.Second)
	_ = h.waitCondition(t, added.ID, "file1 durable", 10*time.Second, func(tk *task.Task) bool {
		return tk.Progress.CompletedLength >= int64(len(f1))
	})
	h.waitPartFilePrefixMatches(t, h.downloadDir, "recheck-partial/02-second.bin"+extE2EPartSuffix, f2[:32<<10], 10*time.Second)

	if err := h.eng.Tasks().Pause(ctx, added.ID, engine.PauseOptions{}); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	paused := h.waitCondition(t, added.ID, "paused with flushed partial progress", 10*time.Second, func(tk *task.Task) bool {
		return tk.State == task.StatePaused && tk.Progress.CompletedLength > int64(len(f1)) && tk.Metrics.Connections == 0
	})
	if paused.Progress.CompletedLength >= paused.Progress.TotalLength {
		t.Fatalf("paused progress = %d/%d, want partial < total",
			paused.Progress.CompletedLength, paused.Progress.TotalLength)
	}
	f3Part := filepath.Join(h.downloadDir.Raw(), filepath.FromSlash("recheck-partial/03-third.bin"+extE2EPartSuffix))
	if _, statErr := os.Stat(f3Part); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected untouched file 3 .part %s not to exist yet (err=%v)", f3Part, statErr)
	}

	// Valid partial recheck must return cleanly to StatePaused.
	if err := h.eng.Tasks().Recheck(ctx, added.ID); err != nil {
		t.Fatalf("Recheck(paused partial): %v", err)
	}
	recheckedPaused := h.waitState(t, added.ID, task.StatePaused, 15*time.Second)
	if recheckedPaused.Progress.CompletedLength < int64(len(f1)) {
		t.Fatalf("recheck lost valid partial progress: %d", recheckedPaused.Progress.CompletedLength)
	}

	// Truncate file 1's .part file -> Recheck must detect corruption and transition to StateError.
	f1Part := filepath.Join(h.downloadDir.Raw(), filepath.FromSlash("recheck-partial/01-first.bin"+extE2EPartSuffix))
	if err := os.Truncate(f1Part, 1024); err != nil {
		t.Fatalf("Truncate(%s): %v", f1Part, err)
	}
	if err := h.eng.Tasks().Recheck(ctx, added.ID); err != nil {
		t.Fatalf("Recheck(truncated partial): %v", err)
	}
	_ = h.waitState(t, added.ID, task.StateError, 15*time.Second)
}

func TestExtProtoE2E_PauseRestartResumeRecursiveAndSingleRange(t *testing.T) {
	defer goleak.VerifyNone(t)

	t.Run("recursive-multi-file-restart-preserves-started-when-later-part-missing", runExtProtoE2ERecursiveRestart)
	t.Run("single-file-concurrent-range-non-contiguous-restart", runExtProtoE2ESingleRangeRestart)
}

func runExtProtoE2ERecursiveRestart(t *testing.T) {
	f1 := makeDeterministicPayload(0x81, 64<<10)
	f2 := makeDeterministicPayload(0x82, 128<<10)
	f3 := makeDeterministicPayload(0x83, 64<<10)
	objects := map[string][]byte{
		"res/01-done.bin":    f1,
		"res/02-partial.bin": f2,
		"res/03-later.bin":   f3,
	}
	s3Srv := startExtE2ES3Server(t, extE2ES3Bucket, objects, 10)
	defer s3Srv.Close()

	gate := newExtE2ES3Gate("res/02-partial.bin", -1, 32<<10)
	s3Srv.setGate(gate)

	h := newExtE2EHarness(t, extE2EHarnessConfig{s3Endpoint: s3Srv.URL()})
	defer h.close()

	ctx := context.Background()
	opts := makeExtE2EConcurrentTaskOpts(t, 1, 1<<20)
	opts.Out = algebraic.Some("restart-tree")
	added, err := h.eng.Tasks().AddURI(ctx, engine.AddURIRequest{
		URIs:    []string{"s3://" + extE2ES3Bucket + "/res/"},
		Options: opts,
	})
	if err != nil {
		t.Fatalf("AddURI: %v", err)
	}
	gate.waitReached(t, 10*time.Second)
	_ = h.waitCondition(t, added.ID, "file1 durable before pause", 10*time.Second, func(tk *task.Task) bool {
		return tk.Progress.CompletedLength >= int64(len(f1))
	})
	h.waitPartFilePrefixMatches(t, h.downloadDir, "restart-tree/02-partial.bin"+extE2EPartSuffix, f2[:32<<10], 10*time.Second)

	if err := h.eng.Tasks().Pause(ctx, added.ID, engine.PauseOptions{}); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	beforeRestart := h.waitCondition(t, added.ID, "paused with flushed partial progress before restart", 10*time.Second, func(tk *task.Task) bool {
		return tk.State == task.StatePaused && tk.Progress.CompletedLength > int64(len(f1)) && tk.Metrics.Connections == 0
	})
	if !strings.HasPrefix(beforeRestart.Progress.ETag, "manifest:sha256:") {
		t.Fatalf("expected manifest ETag before restart, got %q", beforeRestart.Progress.ETag)
	}
	f3Part := filepath.Join(h.downloadDir.Raw(), filepath.FromSlash("restart-tree/03-later.bin"+extE2EPartSuffix))
	if _, statErr := os.Stat(f3Part); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected 03-later.bin.part to be absent before restart (err=%v)", statErr)
	}

	// Full engine.Engine close + SQLite reopen + Bootstrap.
	h.restart()

	afterBoot, err := h.eng.Tasks().Get(ctx, added.ID)
	if err != nil {
		t.Fatalf("Get after restart: %v", err)
	}
	if afterBoot.State != task.StatePaused {
		t.Fatalf("State after Bootstrap = %s, want paused", afterBoot.State)
	}
	if afterBoot.Progress.CompletedLength < int64(len(f1)) || afterBoot.Progress.Segments.IsEmpty() {
		t.Fatalf("Bootstrap wiped valid partial progress (isAnyPartMissing regression): completed=%d segs=%v",
			afterBoot.Progress.CompletedLength, afterBoot.Progress.Segments.Ranges())
	}

	gate.release()
	s3Srv.resetMetrics()
	if err := h.eng.Tasks().Resume(ctx, added.ID); err != nil {
		t.Fatalf("Resume after restart: %v", err)
	}
	_ = h.waitState(t, added.ID, task.StateCompleted, 15*time.Second)

	if gotF1Fetches := s3Srv.fetchCount("res/01-done.bin"); gotF1Fetches != 0 {
		t.Fatalf("completed file 01-done.bin was re-fetched %d times after restart, want 0", gotF1Fetches)
	}
	h.assertFileSHA256(t, h.downloadDir, "restart-tree/01-done.bin", f1)
	h.assertFileSHA256(t, h.downloadDir, "restart-tree/02-partial.bin", f2)
	h.assertFileSHA256(t, h.downloadDir, "restart-tree/03-later.bin", f3)
	h.assertNoPartFiles(t, h.downloadDir)
}

func runExtProtoE2ESingleRangeRestart(t *testing.T) {
	payload := makeDeterministicPayload(0x91, 3<<20)
	objects := map[string][]byte{"single/large.bin": payload}
	s3Srv := startExtE2ES3Server(t, extE2ES3Bucket, objects, 10)
	defer s3Srv.Close()

	// Gate only the initial start=0 request after delivering 64 KiB so worker 2 steals and finishes the tail [mid, 3 MiB), creating non-contiguous durable segments on pause.
	gate := newExtE2ES3Gate("single/large.bin", 0, 64<<10)
	s3Srv.setGate(gate)

	h := newExtE2EHarness(t, extE2EHarnessConfig{s3Endpoint: s3Srv.URL()})
	defer h.close()

	ctx := context.Background()
	opts := makeExtE2EConcurrentTaskOpts(t, 2, 1<<20)
	opts.Out = algebraic.Some("single-nc.bin")
	added, err := h.eng.Tasks().AddURI(ctx, engine.AddURIRequest{
		URIs:    []string{"s3://" + extE2ES3Bucket + "/single/large.bin"},
		Options: opts,
	})
	if err != nil {
		t.Fatalf("AddURI: %v", err)
	}
	gate.waitReached(t, 10*time.Second)
	waitS3NonZeroStealCount(t, s3Srv, "single/large.bin", 2, 10*time.Second)

	if err := h.eng.Tasks().Pause(ctx, added.ID, engine.PauseOptions{}); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	paused := h.waitCondition(t, added.ID, "paused with non-contiguous durable segments", 10*time.Second, func(tk *task.Task) bool {
		return tk.State == task.StatePaused && len(tk.Progress.Segments.Ranges()) >= 2
	})
	rangesBefore := paused.Progress.Segments.Ranges()

	// Full close + SQLite reopen + Bootstrap.
	h.restart()

	afterBoot, err := h.eng.Tasks().Get(ctx, added.ID)
	if err != nil {
		t.Fatalf("Get after restart: %v", err)
	}
	if afterBoot.State != task.StatePaused {
		t.Fatalf("State after Bootstrap = %s, want paused", afterBoot.State)
	}
	rangesAfter := afterBoot.Progress.Segments.Ranges()
	if !slices.Equal(rangesAfter, rangesBefore) {
		t.Fatalf("non-contiguous segments changed across restart: got %v, want %v", rangesAfter, rangesBefore)
	}

	tailStart := rangesAfter[len(rangesAfter)-1].Start
	gate.release()
	s3Srv.resetMetrics()
	if err := h.eng.Tasks().Resume(ctx, added.ID); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	_ = h.waitState(t, added.ID, task.StateCompleted, 15*time.Second)

	for _, sp := range s3Srv.requestedSpans("single/large.bin") {
		if sp.start >= tailStart {
			t.Fatalf("post-restart range %+v overlapped already-durable tail starting at %d", sp, tailStart)
		}
	}
	h.assertFileSHA256(t, h.downloadDir, "single-nc.bin", payload)
	h.assertNoPartFiles(t, h.downloadDir)
}

func waitS3NonZeroStealCount(t *testing.T, srv *extE2ES3Server, key string, want int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		nonZero := 0
		for _, sp := range srv.requestedSpans(key) {
			if sp.start > 0 {
				nonZero++
			}
		}
		if nonZero >= want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d non-zero range requests on %q; got %v", want, key, srv.requestedSpans(key))
}

func TestExtProtoE2E_MultiFileChecksumRejection(t *testing.T) {
	defer goleak.VerifyNone(t)

	objects := map[string][]byte{
		"cs/a.bin": makeDeterministicPayload(0xA1, 16<<10),
		"cs/b.bin": makeDeterministicPayload(0xA2, 16<<10),
	}
	s3Srv := startExtE2ES3Server(t, extE2ES3Bucket, objects, 10)
	defer s3Srv.Close()

	h := newExtE2EHarness(t, extE2EHarnessConfig{s3Endpoint: s3Srv.URL()})
	defer h.close()

	cs, err := option.ParseChecksum("sha-256=" + strings.Repeat("0", 64))
	if err != nil {
		t.Fatalf("ParseChecksum: %v", err)
	}
	ctx := context.Background()

	// Case 1: Checksum supplied at initial AddURI for multi-file recursive download -> fail-closed StateError.
	t.Run("initial-start-rejected", func(t *testing.T) {
		opts := makeExtE2EConcurrentTaskOpts(t, 2, 1<<20)
		opts.Out = algebraic.Some("cs-initial")
		opts.Checksum = algebraic.Some(cs)
		added, addErr := h.eng.Tasks().AddURI(ctx, engine.AddURIRequest{
			URIs:    []string{"s3://" + extE2ES3Bucket + "/cs/"},
			Options: opts,
		})
		if addErr != nil {
			t.Fatalf("AddURI: %v", addErr)
		}
		failed := h.waitState(t, added.ID, task.StateError, 15*time.Second)
		if !strings.Contains(strings.ToLower(failed.ErrorMessage), "checksum") {
			t.Fatalf("expected checksum error message, got %q", failed.ErrorMessage)
		}
		if _, statErr := os.Stat(filepath.Join(h.downloadDir.Raw(), "cs-initial")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected no finalized files for rejected checksum task (err=%v)", statErr)
		}
	})

	// Case 2: PatchOptions(Checksum) after metadata resolved -> rejected with ErrInvalidOption.
	t.Run("change-option-after-metadata-rejected", func(t *testing.T) {
		gate := newExtE2ES3Gate("cs/b.bin", -1, 4<<10)
		s3Srv.setGate(gate)
		defer gate.release()

		opts := makeExtE2EConcurrentTaskOpts(t, 1, 1<<20)
		opts.Out = algebraic.Some("cs-changeopt")
		added, addErr := h.eng.Tasks().AddURI(ctx, engine.AddURIRequest{
			URIs:    []string{"s3://" + extE2ES3Bucket + "/cs/"},
			Options: opts,
		})
		if addErr != nil {
			t.Fatalf("AddURI: %v", addErr)
		}
		gate.waitReached(t, 10*time.Second)
		_ = h.waitCondition(t, added.ID, "metadata resolved with >1 files", 10*time.Second, func(tk *task.Task) bool {
			return len(tk.Files) > 1
		})

		changeErr := h.eng.Tasks().PatchOptions(ctx, added.ID, option.TaskOptionsPatch{
			Checksum: algebraic.SetPatch(cs),
		})
		if !errors.Is(changeErr, engine.ErrInvalidOption) {
			t.Fatalf("PatchOptions(Checksum on multi-file) = %v, want ErrInvalidOption", changeErr)
		}

		gate.release()
		_ = h.waitState(t, added.ID, task.StateCompleted, 15*time.Second)
		h.assertFileSHA256(t, h.downloadDir, "cs-changeopt/a.bin", objects["cs/a.bin"])
		h.assertFileSHA256(t, h.downloadDir, "cs-changeopt/b.bin", objects["cs/b.bin"])
	})
}

func TestExtProtoE2E_MoveLocationCompletedRecursive(t *testing.T) {
	defer goleak.VerifyNone(t)

	dataset := buildExtE2ERecursiveDataset()
	s3Srv := startExtE2ES3Server(t, extE2ES3Bucket, prefixDatasetMap("mv/", dataset), 10)
	defer s3Srv.Close()

	h := newExtE2EHarness(t, extE2EHarnessConfig{s3Endpoint: s3Srv.URL()})
	defer h.close()

	ctx := context.Background()
	opts := makeExtE2EConcurrentTaskOpts(t, 4, 1<<20)
	opts.Out = algebraic.Some("move-tree")
	added, err := h.eng.Tasks().AddURI(ctx, engine.AddURIRequest{
		URIs:    []string{"s3://" + extE2ES3Bucket + "/mv/"},
		Options: opts,
	})
	if err != nil {
		t.Fatalf("AddURI: %v", err)
	}
	_ = h.waitState(t, added.ID, task.StateCompleted, 15*time.Second)

	movedDir, err := osfs.ResolveLocalDir(filepath.Join(t.TempDir(), "moved-dest"))
	if err != nil {
		t.Fatalf("ResolveLocalDir: %v", err)
	}
	moved, err := h.eng.Tasks().MoveLocation(ctx, added.ID, engine.MoveLocationRequest{
		Dir:       movedDir.Raw(),
		MoveFiles: true,
	})
	if err != nil {
		t.Fatalf("MoveLocation: %v", err)
	}
	if moved.State != task.StateCompleted || !moved.TargetDir.Equal(movedDir) {
		t.Fatalf("moved task = (state=%s dir=%s), want (completed %s)", moved.State, moved.TargetDir.Raw(), movedDir.Raw())
	}

	for rel, wantData := range dataset {
		h.assertFileSHA256(t, movedDir, "move-tree/"+rel, wantData)
		oldFull := filepath.Join(h.downloadDir.Raw(), filepath.FromSlash("move-tree/"+rel))
		if _, statErr := os.Stat(oldFull); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected old file %s to be moved away (err=%v)", oldFull, statErr)
		}
	}
	if _, statErr := os.Stat(filepath.Join(h.downloadDir.Raw(), "move-tree")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected old empty directory move-tree to be cleaned up (err=%v)", statErr)
	}

	// Recheck after MoveLocation must still succeed against the new TargetDir.
	if err := h.eng.Tasks().Recheck(ctx, added.ID); err != nil {
		t.Fatalf("Recheck after MoveLocation: %v", err)
	}
	_ = h.waitState(t, added.ID, task.StateCompleted, 15*time.Second)
	h.assertNoPartFiles(t, movedDir)
}
