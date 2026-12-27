package engine_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/internal/sim"
	"github.com/wentf9/kakera/core/ports"
)

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func TestTasksFacade_AddMetalink_MultiFileSelectPositionAndDownload(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		assertZeroMetalinkAndLiveFailClosed(t, ctx)

		h := newTestHarness(t, 4501)
		payloadA := bytes.Repeat([]byte("A1234567"), 512)
		payloadB := bytes.Repeat([]byte("B8901234"), 512)
		payloadC := bytes.Repeat([]byte("C5556666"), 256)

		h.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{"https://m1.example/a.bin", "http://m2.example/a.bin"},
			Body:         payloadA,
			AcceptRanges: true,
		})
		h.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{"https://m1.example/b.bin"},
			Body:         payloadB,
			AcceptRanges: true,
		})
		h.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{"https://m1.example/c.bin"},
			Body:         payloadC,
			AcceptRanges: true,
		})

		eng, err := engine.New(h.baseConfig())
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer func() { _ = eng.Close(context.Background()) }()

		doc := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<metalink xmlns="urn:ietf:params:xml:ns:metalink">
  <file name="pack/a.bin">
    <size>%d</size>
    <hash type="sha-256">%s</hash>
    <url priority="2">http://m2.example/a.bin</url>
    <url priority="1">https://m1.example/a.bin</url>
    <url priority="3">ftp://ftp.example/a.bin</url>
  </file>
  <file name="pack/b.bin">
    <size>%d</size>
    <hash type="sha-256">%s</hash>
    <url priority="1">https://m1.example/b.bin</url>
  </file>
  <file name="pack/c.bin">
    <size>%d</size>
    <hash type="sha-256">%s</hash>
    <url priority="1">https://m1.example/c.bin</url>
  </file>
</metalink>`, len(payloadA), sha256Hex(payloadA), len(payloadB), sha256Hex(payloadB), len(payloadC), sha256Hex(payloadC))

		// 先创建一个占位暂停任务，测试 Position=0 递进插入到队头前部。
		existing, err := eng.Tasks().AddURI(ctx, engine.AddURIRequest{
			URIs:   []string{"https://m1.example/existing.bin"},
			Paused: true,
		})
		if err != nil {
			t.Fatalf("AddURI existing: %v", err)
		}

		// 使用 0-based select-file=0,2 筛选第 1 和第 3 个文件，验证位置递进、自动注入 Out/Checksum 且不透传 select-file。
		sel, err := option.ParseFileSelection("0,2")
		if err != nil {
			t.Fatalf("ParseFileSelection: %v", err)
		}
		tagRelease, _ := task.ParseTagName("release")
		created, err := eng.Tasks().AddMetalink(ctx, engine.AddMetalinkRequest{
			MetaBlob: []byte(doc),
			Options: option.TaskOptions{
				SelectFile: algebraic.Some(sel),
			},
			Tags:     []task.TagName{tagRelease},
			Position: algebraic.Some(0),
			Paused:   true,
		})
		if err != nil {
			t.Fatalf("AddMetalink: %v", err)
		}
		assertMetalinkSelectedTasks(t, created, payloadA, tagRelease)
		assertMetalinkQueueOrder(t, ctx, eng, created[0].ID, created[1].ID, existing.ID)

		// 恢复第 1 个子任务并验证多镜像下载 + 自动注入 SHA-256 校验通过并交付到相对子路径 pack/a.bin。
		if err := eng.Tasks().Resume(ctx, created[0].ID); err != nil {
			t.Fatalf("Resume: %v", err)
		}
		done := waitTaskState(t, eng, h.clk, created[0].ID, task.StateCompleted)
		if done.Progress.CompletedLength != int64(len(payloadA)) {
			t.Fatalf("completed length = %d, want %d", done.Progress.CompletedLength, len(payloadA))
		}
		gotBytes := readFileMust(t, h.fs, h.targetDir, mustLocalDest(t, "pack/a.bin"))
		if !bytes.Equal(gotBytes, payloadA) {
			t.Fatal("delivered file content mismatch")
		}
	})
}

func assertMetalinkSelectedTasks(t *testing.T, created []*task.Task, payloadA []byte, tagRelease task.TagName) {
	t.Helper()
	if len(created) != 2 {
		t.Fatalf("len(created) = %d, want 2", len(created))
	}
	if !slices.Equal(created[0].URIs, []string{"https://m1.example/a.bin", "http://m2.example/a.bin"}) {
		t.Fatalf("created[0].URIs = %v, want prioritized HTTP mirrors", created[0].URIs)
	}
	if out0, ok := created[0].Options.Out.Get(); !ok || out0 != "pack/a.bin" {
		t.Fatalf("created[0].Options.Out = (%q, %v), want pack/a.bin", out0, ok)
	}
	if cs0, ok := created[0].Options.Checksum.Get(); !ok || cs0.HexDigest() != sha256Hex(payloadA) {
		t.Fatalf("created[0].Options.Checksum = (%v, %v), want sha-256 of payloadA", cs0, ok)
	}
	if created[0].Options.SelectFile.IsSome() || created[1].Options.SelectFile.IsSome() {
		t.Fatal("SelectFile must not leak into single-file child tasks")
	}
	if len(created[0].Tags) != 1 || created[0].Tags[0] != tagRelease {
		t.Fatalf("created[0].Tags = %v, want [release]", created[0].Tags)
	}
}

func assertMetalinkQueueOrder(t *testing.T, ctx context.Context, eng *engine.Engine, first, second, third task.TaskID) {
	t.Helper()
	res, err := eng.Tasks().Search(ctx, engine.TaskFilter{
		States: []task.TaskStateKind{task.StatePending, task.StatePaused},
	})
	if err != nil {
		t.Fatalf("Search(waiting): %v", err)
	}
	if len(res.Items) != 3 ||
		res.Items[0].ID != first ||
		res.Items[1].ID != second ||
		res.Items[2].ID != third {
		t.Fatalf("queue order mismatch: got %d tasks, want [%s, %s, %s]", len(res.Items), first, second, third)
	}
}

func TestTasksFacade_AddMetalink_PrecheckOverridesAndErrors(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		h := newTestHarness(t, 4502)
		eng, err := engine.New(h.baseConfig())
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer func() { _ = eng.Close(context.Background()) }()

		twoHTTPDoc := `<metalink xmlns="urn:ietf:params:xml:ns:metalink">
  <file name="one.bin"><url>https://m1.example/one.bin</url></file>
  <file name="two.bin"><url>https://m1.example/two.bin</url></file>
</metalink>`
		customCS := sha256Checksum(t, []byte("custom"))

		assertMetalinkProtoPrecheckAtomic(t, ctx, eng)
		assertMetalinkMultiFileOptionGuard(t, ctx, eng, twoHTTPDoc, customCS)
		assertMetalinkSingleFileOverride(t, ctx, eng, twoHTTPDoc, customCS)
		assertMetalinkErrorMappingsAndDupPrecheck(t, ctx, eng, twoHTTPDoc)
	})
}

func assertMetalinkProtoPrecheckAtomic(t *testing.T, ctx context.Context, eng *engine.Engine) {
	t.Helper()
	mixedDoc := `<metalink xmlns="urn:ietf:params:xml:ns:metalink">
  <file name="ok.bin"><url priority="1">https://m1.example/ok.bin</url></file>
  <file name="ftp-only.bin"><url priority="1">ftp://ftp.example/ftp-only.bin</url></file>
</metalink>`
	if created, err := eng.Tasks().AddMetalink(ctx, engine.AddMetalinkRequest{
		MetaBlob: []byte(mixedDoc),
		Paused:   true,
	}); !errors.Is(err, engine.ErrUnsupportedProtocol) || len(created) != 0 {
		t.Fatalf("AddMetalink(second file unsupported proto) = (%v, %v), want (nil, ErrUnsupportedProtocol)", created, err)
	}
	res, err := eng.Tasks().Search(ctx, engine.TaskFilter{
		States: []task.TaskStateKind{task.StatePending, task.StatePaused},
	})
	if err != nil || len(res.Items) != 0 {
		t.Fatalf("precheck failure must enqueue zero tasks, got waiting=%d err=%v", len(res.Items), err)
	}
}

func assertMetalinkMultiFileOptionGuard(t *testing.T, ctx context.Context, eng *engine.Engine, doc string, cs option.Checksum) {
	t.Helper()
	if _, err := eng.Tasks().AddMetalink(ctx, engine.AddMetalinkRequest{
		MetaBlob: []byte(doc),
		Options:  option.TaskOptions{Out: algebraic.Some("override.bin")},
		Paused:   true,
	}); !errors.Is(err, engine.ErrInvalidOption) {
		t.Fatalf("multi-file Out err = %v, want ErrInvalidOption", err)
	}
	if _, err := eng.Tasks().AddMetalink(ctx, engine.AddMetalinkRequest{
		MetaBlob: []byte(doc),
		Options:  option.TaskOptions{Checksum: algebraic.Some(cs)},
		Paused:   true,
	}); !errors.Is(err, engine.ErrInvalidOption) {
		t.Fatalf("multi-file Checksum err = %v, want ErrInvalidOption", err)
	}
}

func assertMetalinkSingleFileOverride(t *testing.T, ctx context.Context, eng *engine.Engine, doc string, cs option.Checksum) {
	t.Helper()
	sel1, _ := option.ParseFileSelection("1")
	single, err := eng.Tasks().AddMetalink(ctx, engine.AddMetalinkRequest{
		MetaBlob: []byte(doc),
		Options: option.TaskOptions{
			SelectFile: algebraic.Some(sel1),
			Out:        algebraic.Some("custom/two-renamed.bin"),
			Checksum:   algebraic.Some(cs),
		},
		Paused: true,
	})
	if err != nil || len(single) != 1 {
		t.Fatalf("single-file override AddMetalink = (%v, %v), want 1 task", single, err)
	}
	if outVal, ok := single[0].Options.Out.Get(); !ok || outVal != "custom/two-renamed.bin" {
		t.Fatalf("single-file Out = (%q, %v), want custom/two-renamed.bin", outVal, ok)
	}
	if csVal, ok := single[0].Options.Checksum.Get(); !ok || !csVal.Equal(cs) {
		t.Fatalf("single-file Checksum = (%v, %v), want %v", csVal, ok, cs)
	}
}

func assertMetalinkErrorMappingsAndDupPrecheck(t *testing.T, ctx context.Context, eng *engine.Engine, doc string) {
	t.Helper()
	sel9, _ := option.ParseFileSelection("9")
	if _, err := eng.Tasks().AddMetalink(ctx, engine.AddMetalinkRequest{
		MetaBlob: []byte(doc),
		Options:  option.TaskOptions{SelectFile: algebraic.Some(sel9)},
	}); !errors.Is(err, engine.ErrInvalidOption) {
		t.Fatalf("unmatched select-file err = %v, want ErrInvalidOption", err)
	}
	selPartialOOB, _ := option.ParseFileSelection("0,2")
	if _, err := eng.Tasks().AddMetalink(ctx, engine.AddMetalinkRequest{
		MetaBlob: []byte(doc),
		Options:  option.TaskOptions{SelectFile: algebraic.Some(selPartialOOB)},
	}); !errors.Is(err, engine.ErrInvalidOption) {
		t.Fatalf("partial out-of-bounds select-file err = %v, want ErrInvalidOption", err)
	}
	if _, err := eng.Tasks().AddMetalink(ctx, engine.AddMetalinkRequest{
		MetaBlob: []byte(`<metalink><file name="../escape.bin"><url>https://m1.example/x</url></file></metalink>`),
	}); !errors.Is(err, engine.ErrInvalidPath) {
		t.Fatalf("path traversal err = %v, want ErrInvalidPath", err)
	}
	if _, err := eng.Tasks().AddMetalink(ctx, engine.AddMetalinkRequest{
		MetaBlob: []byte(`<!DOCTYPE x><metalink><file name="a.bin"><url>https://m1.example/a</url></file></metalink>`),
	}); !errors.Is(err, engine.ErrInvalidOption) {
		t.Fatalf("XXE doctype err = %v, want ErrInvalidOption", err)
	}
	var zeroCS option.Checksum
	if _, err := eng.Tasks().AddMetalink(ctx, engine.AddMetalinkRequest{
		MetaBlob: []byte(doc),
		Options:  option.TaskOptions{Checksum: algebraic.Some(zeroCS)},
	}); !errors.Is(err, engine.ErrInvalidChecksum) {
		t.Fatalf("unparsed Checksum err = %v, want ErrInvalidChecksum", err)
	}

	dupDoc := `<metalink xmlns="urn:ietf:params:xml:ns:metalink">
  <file name="fresh.bin"><url>https://m1.example/fresh.bin</url></file>
  <file name="dup.bin"><url>https://m1.example/two.bin</url></file>
</metalink>`
	if created, err := eng.Tasks().AddMetalink(ctx, engine.AddMetalinkRequest{
		MetaBlob: []byte(dupDoc),
		Paused:   true,
	}); !errors.Is(err, engine.ErrDuplicateTask) || len(created) != 0 {
		t.Fatalf("duplicate precheck = (%v, %v), want (nil, ErrDuplicateTask)", created, err)
	}
	waitingAfterDup, err := eng.Tasks().Search(ctx, engine.TaskFilter{
		States: []task.TaskStateKind{task.StatePending, task.StatePaused},
	})
	if err != nil || len(waitingAfterDup.Items) != 1 {
		t.Fatalf("duplicate precheck must not enqueue fresh.bin, got waiting=%d err=%v", len(waitingAfterDup.Items), err)
	}
}

type engineLiveHLSEngine struct {
	fs      *sim.SimScopedFS
	mu      sync.Mutex
	vodOnly bool
	payload []byte
}

func (*engineLiveHLSEngine) Protocol() task.Protocol { return task.ProtocolHLS }

func (*engineLiveHLSEngine) CanHandle(uri string) bool {
	return strings.HasPrefix(strings.ToLower(uri), "hls+https://")
}

func (e *engineLiveHLSEngine) Start(
	ctx context.Context,
	t *task.Task,
	_ option.EffectiveTaskOptions,
	cb ports.SessionCallbacks,
) (ports.ProtocolSession, error) {
	e.mu.Lock()
	vodOnly := e.vodOnly
	payload := slices.Clone(e.payload)
	e.mu.Unlock()

	nursery, err := conc.NewNursery(ctx)
	if err != nil {
		return nil, err
	}
	sess := &engineLiveHLSSession{
		fs:       e.fs,
		task:     t.Clone(),
		cb:       cb,
		vodOnly:  vodOnly,
		payload:  payload,
		nursery:  nursery,
		finishCh: make(chan struct{}),
	}
	if err := nursery.Go(sess.run); err != nil {
		_ = nursery.Close()
		return nil, err
	}
	return sess, nil
}

type engineLiveHLSSession struct {
	fs         *sim.SimScopedFS
	task       task.Task
	cb         ports.SessionCallbacks
	vodOnly    bool
	payload    []byte
	nursery    *conc.Nursery
	finishOnce sync.Once
	finishCh   chan struct{}
}

func (s *engineLiveHLSSession) Pause(context.Context) error             { return s.nursery.Close() }
func (s *engineLiveHLSSession) Cancel(context.Context) error            { return s.nursery.Close() }
func (s *engineLiveHLSSession) UpdateOptions(ports.SessionUpdate) error { return nil }
func (s *engineLiveHLSSession) Snapshot() (task.TaskProgress, task.TaskLiveMetrics) {
	return task.TaskProgress{}, task.TaskLiveMetrics{}
}
func (s *engineLiveHLSSession) Peers() []ports.PeerInfo { return nil }

func (s *engineLiveHLSSession) FinishRecording(_ context.Context) error {
	if s.vodOnly {
		return fmt.Errorf("not a live recording: %w", fsm.ErrIllegalTransition)
	}
	s.finishOnce.Do(func() { close(s.finishCh) })
	return nil
}

func (s *engineLiveHLSSession) run(ctx context.Context) error {
	defer s.nursery.Cancel(nil)

	dest, err := pathalg.ParseLocalRootedDestFor("live.ts", pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		s.cb.OnError(task.ErrorDiskIO, err)
		return nil
	}
	partDest, err := dest.WithSuffix(".part")
	if err != nil {
		s.cb.OnError(task.ErrorDiskIO, err)
		return nil
	}
	workDir := s.task.TempDir.OrElse(s.task.TargetDir)
	if err := s.fs.EnsureRoot(workDir, 0o755); err != nil {
		s.cb.OnError(task.ErrorDiskIO, err)
		return nil
	}
	if err := s.fs.WithRoot(workDir, func(root ports.RootHandle) error {
		return root.AtomicReplace(partDest, s.payload, 0o644)
	}); err != nil {
		s.cb.OnError(task.ErrorDiskIO, err)
		return nil
	}
	if err := s.cb.OnMetadataResolved(ctx, ports.ResolvedMetadata{
		Name:        "live.ts",
		TotalLength: task.UnknownLength,
		Files:       []task.TaskFile{{Index: 0, RelPath: dest, Length: task.UnknownLength, Selected: true}},
	}); err != nil {
		return nil
	}
	s.cb.OnStateHint(task.StateActive)

	select {
	case <-s.finishCh:
		n := int64(len(s.payload))
		if err := s.cb.OnMetadataResolved(ctx, ports.ResolvedMetadata{
			Name:        "live.ts",
			TotalLength: n,
			Files:       []task.TaskFile{{Index: 0, RelPath: dest, Length: n, CompletedLength: n, Selected: true}},
		}); err != nil {
			return nil
		}
		s.cb.OnProgress(task.TaskProgress{TotalLength: n, CompletedLength: n}, task.TaskLiveMetrics{Connections: 1})
		s.cb.OnCompleted()
	case <-ctx.Done():
	}
	return nil
}

func TestTasksFacade_FinishRecording_EndToEndFinalizeAndErrors(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		h := newTestHarness(t, 4503)
		livePayload := []byte("recorded-hls-live-stream-bytes")
		hlsEng := &engineLiveHLSEngine{fs: h.fs, payload: livePayload}
		cfg := h.baseConfig()
		cfg.ExtraEngines = []ports.ProtocolEngine{hlsEng}

		eng, err := engine.New(cfg)
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer func() { _ = eng.Close(context.Background()) }()

		// 无效 TaskID 返回 ErrInvalidTaskID。
		var invalidID task.TaskID
		if err := eng.Tasks().FinishRecording(ctx, invalidID); !errors.Is(err, engine.ErrInvalidTaskID) {
			t.Fatalf("FinishRecording(invalid id) = %v, want ErrInvalidTaskID", err)
		}

		// 直播录制：调用 FinishRecording 后自动走完 Active -> Finalizing -> Completed 并落盘 live.ts。
		liveTask, err := eng.Tasks().AddURI(ctx, engine.AddURIRequest{
			URIs: []string{"hls+https://live.example/channel.m3u8"},
		})
		if err != nil {
			t.Fatalf("AddURI live: %v", err)
		}
		waitTaskState(t, eng, h.clk, liveTask.ID, task.StateActive)

		if err := eng.Tasks().FinishRecording(ctx, liveTask.ID); err != nil {
			t.Fatalf("FinishRecording(live): %v", err)
		}
		done := waitTaskState(t, eng, h.clk, liveTask.ID, task.StateCompleted)
		if done.Progress.TotalLength != int64(len(livePayload)) || done.Progress.CompletedLength != int64(len(livePayload)) {
			t.Fatalf("unexpected live completed progress: %+v", done.Progress)
		}
		got := readFileMust(t, h.fs, h.targetDir, mustLocalDest(t, "live.ts"))
		if !bytes.Equal(got, livePayload) {
			t.Fatalf("live.ts content = %q, want %q", got, livePayload)
		}

		// VOD 会话返回 ErrIllegalState。
		hlsEng.mu.Lock()
		hlsEng.vodOnly = true
		hlsEng.mu.Unlock()
		vodTask, err := eng.Tasks().AddURI(ctx, engine.AddURIRequest{
			URIs: []string{"hls+https://live.example/vod.m3u8"},
		})
		if err != nil {
			t.Fatalf("AddURI vod: %v", err)
		}
		waitTaskState(t, eng, h.clk, vodTask.ID, task.StateActive)
		if err := eng.Tasks().FinishRecording(ctx, vodTask.ID); !errors.Is(err, engine.ErrIllegalState) {
			t.Fatalf("FinishRecording(vod) = %v, want ErrIllegalState", err)
		}

		// 关闭后调用返回 ErrEngineClosed。
		if err := eng.Close(context.Background()); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if err := eng.Tasks().FinishRecording(ctx, liveTask.ID); !errors.Is(err, engine.ErrEngineClosed) {
			t.Fatalf("closed FinishRecording = %v, want ErrEngineClosed", err)
		}
		if _, err := eng.Tasks().AddMetalink(ctx, engine.AddMetalinkRequest{MetaBlob: []byte("<metalink/>")}); !errors.Is(err, engine.ErrEngineClosed) {
			t.Fatalf("closed AddMetalink = %v, want ErrEngineClosed", err)
		}
	})
}

func assertZeroMetalinkAndLiveFailClosed(t *testing.T, ctx context.Context) {
	t.Helper()
	var zero engine.TasksFacade
	var zeroID task.TaskID
	if _, err := zero.AddMetalink(ctx, engine.AddMetalinkRequest{}); !errors.Is(err, engine.ErrEngineClosed) {
		t.Fatalf("zero AddMetalink = %v, want ErrEngineClosed", err)
	}
	if err := zero.FinishRecording(ctx, zeroID); !errors.Is(err, engine.ErrEngineClosed) {
		t.Fatalf("zero FinishRecording = %v, want ErrEngineClosed", err)
	}
}
