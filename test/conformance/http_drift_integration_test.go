package conformance

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	nethttp "net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/events"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/disk"
	hosthttp "github.com/wentf9/kakera/internal/host/engine/http"
	"github.com/wentf9/kakera/internal/host/storage/sqlite"
	"github.com/wentf9/kakera/internal/host/sys"
	"go.uber.org/goleak"
)

func TestIntegration_RS15_MidDownloadTotalDriftAbortsWithoutMixedOutput(t *testing.T) {
	t.Run("Growth_128KiBTo256KiB", func(t *testing.T) {
		testIntegrationRS15TotalDrift(t, 128<<10, 64<<10, 256<<10)
	})
	t.Run("Shrink_128KiBTo96KiB", func(t *testing.T) {
		testIntegrationRS15TotalDrift(t, 128<<10, 64<<10, 96<<10)
	})
}

func newDriftTestEngine(t *testing.T, ctx context.Context, tmpDir string) *engine.Engine {
	t.Helper()
	sfs := osfs.NewScopedFS()
	flavor := sfs.LocalPathFlavor()
	dir, err := pathalg.ParseLocalDirFor(tmpDir, flavor)
	if err != nil {
		t.Fatalf("ParseLocalDirFor: %v", err)
	}
	dbName, err := pathalg.ParseLocalRootedDestFor("state.db", flavor)
	if err != nil {
		t.Fatalf("ParseLocalRootedDestFor: %v", err)
	}
	st, err := sqlite.Open(ctx, sqlite.Config{FS: sfs, Dir: dir, DBName: dbName})
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	clk := sys.NewRealClock()
	budget, err := disk.NewGlobalBufferBudget(4 << 20)
	if err != nil {
		t.Fatalf("NewGlobalBufferBudget: %v", err)
	}
	sinkFactory, err := disk.NewSinkFactory(disk.FactoryConfig{FS: sfs, Clock: clk, Budget: budget})
	if err != nil {
		t.Fatalf("NewSinkFactory: %v", err)
	}
	fetcher, err := hosthttp.NewFetcher(hosthttp.Config{})
	if err != nil {
		t.Fatalf("hosthttp.NewFetcher: %v", err)
	}
	t.Cleanup(func() { _ = fetcher.Close() })

	eng, err := engine.New(engine.Config{
		Repo:             st,
		FS:               sfs,
		Clock:            clk,
		Entropy:          sys.NewCryptoEntropy(),
		DefaultTargetDir: dir,
		RangeFetcher:     fetcher,
		DiskSinkFactory:  sinkFactory,
		PartSuffix:       ".part",
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close(context.Background()) })
	return eng
}

func waitDriftTerminalEvent(t *testing.T, ctx context.Context, sub *events.SystemSubscription, id task.TaskID) events.Event {
	t.Helper()
	for {
		ev, ok, err := sub.Next(ctx)
		if err != nil {
			t.Fatalf("sub.Next: %v", err)
		}
		if !ok {
			t.Fatal("event subscription closed before task terminated")
		}
		if ev.TaskID() != id {
			continue
		}
		if ev.Kind() == events.EventKindTaskCompleted || ev.Kind() == events.EventKindTaskErrored {
			return ev
		}
	}
}

func testIntegrationRS15TotalDrift(t *testing.T, v1Size, splitAt, v2Size int) {
	t.Cleanup(func() { goleak.VerifyNone(t) })

	v1Body := bytes.Repeat([]byte{0xAA}, v1Size)
	v2Body := bytes.Repeat([]byte{0xBB}, v2Size)

	var getCalls atomic.Int64
	srv := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		if r.Method == nethttp.MethodHead {
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Length", strconv.Itoa(v1Size))
			w.WriteHeader(nethttp.StatusOK)
			return
		}
		if getCalls.Add(1) == 1 {
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", v1Size-1, v1Size))
			w.Header().Set("Content-Length", strconv.Itoa(v1Size))
			w.WriteHeader(nethttp.StatusPartialContent)
			_, _ = w.Write(v1Body[:splitAt])
			if fl, ok := w.(nethttp.Flusher); ok {
				fl.Flush()
			}
			return
		}
		endExcl := min(v1Size, v2Size)
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", splitAt, endExcl-1, v2Size))
		w.Header().Set("Content-Length", strconv.Itoa(endExcl-splitAt))
		w.WriteHeader(nethttp.StatusPartialContent)
		_, _ = w.Write(v2Body[splitAt:endExcl])
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	tmpDir := t.TempDir()
	eng := newDriftTestEngine(t, ctx, tmpDir)

	sub, err := eng.Events().Subscribe(ctx)
	if err != nil {
		t.Fatalf("Events.Subscribe: %v", err)
	}
	defer sub.Close()

	if err := eng.Bootstrap(ctx); err != nil {
		t.Fatalf("Bootstrap: %v", err)
	}

	added, err := eng.Tasks().AddURI(ctx, engine.AddURIRequest{
		URIs: []string{srv.URL + "/drift.bin"},
		Options: option.TaskOptions{
			Out:                    algebraic.Some("drift.bin"),
			Split:                  algebraic.Some(1),
			MaxConnectionPerServer: algebraic.Some(1),
			MaxTries:               algebraic.Some(3),
			RetryWait:              algebraic.Some(algebraic.FromStdDuration(10 * time.Millisecond)),
		},
	})
	if err != nil {
		t.Fatalf("AddURI: %v", err)
	}

	terminal := waitDriftTerminalEvent(t, ctx, sub, added.ID)
	errored, ok := terminal.(*events.TaskErrored)
	if !ok {
		t.Fatalf("terminal event = %T (%v), want *events.TaskErrored", terminal, terminal.Kind())
	}
	if errored.ErrorKind() != task.ErrorSourceChanged || !strings.Contains(errored.Message(), ports.ErrSourceChanged.Error()) {
		t.Fatalf("TaskErrored = (kind=%s, msg=%q), want kind=%s containing %q",
			errored.ErrorKind(), errored.Message(), task.ErrorSourceChanged, ports.ErrSourceChanged.Error())
	}
	if calls := getCalls.Load(); calls != 2 {
		t.Fatalf("GET calls = %d, want 2 (must abort immediately on ErrSourceChanged without retrying)", calls)
	}
	if _, statErr := os.Stat(filepath.Join(tmpDir, "drift.bin")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("target drift.bin stat err = %v, want os.ErrNotExist (mixed-version file must never be delivered)", statErr)
	}
}
