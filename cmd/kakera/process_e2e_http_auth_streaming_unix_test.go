//go:build e2e && !windows

package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"go.uber.org/goleak"
)

func sendReloadSIGHUP(proc *os.Process) error {
	return proc.Signal(syscall.SIGHUP)
}

// TestProcessE2E_DirectMode_HLSLiveFirstSIGINTGracefulFinish 编译真实 kakera 二进制，
// 验证前台直下模式（kakera get）录制直播 HLS 时收到首次 SIGINT 优雅交付并退出码 0。
func TestProcessE2E_DirectMode_HLSLiveFirstSIGINTGracefulFinish(t *testing.T) {
	t.Cleanup(func() { goleak.VerifyNone(t) })

	binPath, _ := e2eBinaryPath(t)
	seg0 := makeDeterministicTile(2201, 2048)
	seg1 := makeDeterministicTile(2202, 2048)

	var pollCount atomic.Int32
	secondPollSeen := make(chan struct{})
	var seenOnce sync.Once

	mux := http.NewServeMux()
	mux.HandleFunc("/live/sigint.m3u8", func(w http.ResponseWriter, _ *http.Request) {
		if pollCount.Add(1) >= 2 {
			// 第 2 次轮询说明首轮 seg0 与 seg1 已完整写入，此时发送 SIGINT 必然命中稳定录制期。
			seenOnce.Do(func() { close(secondPollSeen) })
		}
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:0\n#EXTINF:1.0,\ns0.ts\n#EXTINF:1.0,\ns1.ts\n")
	})
	mux.HandleFunc("/live/s0.ts", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(seg0) })
	mux.HandleFunc("/live/s1.ts", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(seg1) })

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	root := t.TempDir()
	isolatedTmp := filepath.Join(root, "direct-tmp")
	directDir := filepath.Join(root, "direct-downloads")
	for _, d := range []string{isolatedTmp, directDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, binPath, "get", "-d", directDir, "-o", "live-sigint.ts", srv.URL+"/live/sigint.m3u8")
	cmd.Env = buildCLI23E2EEnv(true, "KAKERA_API_URL=", "TMPDIR="+isolatedTmp)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf

	if err := cmd.Start(); err != nil {
		t.Fatalf("start kakera get live: %v", err)
	}
	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("NewNursery: %v", err)
	}
	defer func() { _ = nursery.Close() }()

	waitCh := make(chan error, 1)
	if err := nursery.Go(func(context.Context) error {
		waitCh <- cmd.Wait()
		return nil
	}); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("nursery.Go(wait): %v", err)
	}

	select {
	case <-secondPollSeen:
	case waitErr := <-waitCh:
		t.Fatalf("kakera get exited before live segments stabilized (err=%v)\nstdout:\n%s\nstderr:\n%s",
			waitErr, outBuf.String(), errBuf.String())
	case <-time.After(15 * time.Second):
		_ = cmd.Process.Kill()
		<-waitCh
		t.Fatalf("timed out waiting for second live playlist poll\nstderr:\n%s", errBuf.String())
	}

	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		_ = cmd.Process.Kill()
		<-waitCh
		t.Fatalf("send SIGINT: %v", err)
	}

	select {
	case waitErr := <-waitCh:
		if waitErr != nil {
			t.Fatalf("kakera get live exited non-zero after first SIGINT: %v\nstdout:\n%s\nstderr:\n%s",
				waitErr, outBuf.String(), errBuf.String())
		}
	case <-time.After(15 * time.Second):
		_ = cmd.Process.Kill()
		<-waitCh
		t.Fatalf("kakera get live did not exit gracefully after first SIGINT\nstderr:\n%s", errBuf.String())
	}

	if !strings.Contains(errBuf.String(), "stopping live recording gracefully") {
		t.Fatalf("expected graceful live finish notice in stderr, got:\n%s", errBuf.String())
	}
	if !strings.Contains(outBuf.String(), "Completed") {
		t.Fatalf("expected Completed summary in stdout, got:\n%s", outBuf.String())
	}
	assertBytesEqualFileE2E(t, filepath.Join(directDir, "live-sigint.ts"), append(append([]byte(nil), seg0...), seg1...))
	assertNoDirectTempDirsRemain(t, isolatedTmp)
}
