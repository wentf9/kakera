package tck

import (
	"bytes"
	"context"
	"maps"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/interval"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

func repoListTasks(t *testing.T, newRepo func(*testing.T) ports.TaskRepo) {
	ctx := context.Background()
	repo := openRepo(t, newRepo)
	base := repoBaseTime()

	t1 := makeSampleTask(t, 101, task.StatePending, 20, "https://example.com/101")
	t2 := makeSampleTask(t, 102, task.StatePending, 10, "https://example.com/102")
	t3 := makeSampleTask(t, 103, task.StatePending, 10, "https://example.com/103")
	t4 := makeSampleTask(t, 104, task.StateActive, 5, "https://example.com/104")

	t5 := makeSampleTask(t, 201, task.StateCompleted, 1, "https://example.com/201")
	t5.CompletedAt = algebraic.Some(base.Add(10 * time.Second))
	t5.UpdatedAt = base.Add(10 * time.Second)

	t6 := makeSampleTask(t, 202, task.StateError, 2, "https://example.com/202")
	t6.ErrorCode = 2
	t6.CompletedAt = algebraic.Some(base.Add(30 * time.Second))
	t6.UpdatedAt = base.Add(30 * time.Second)

	t7 := makeSampleTask(t, 203, task.StateCompleted, 3, "https://example.com/203")
	t7.CompletedAt = algebraic.Some(base.Add(30 * time.Second))
	t7.UpdatedAt = base.Add(30 * time.Second)

	t8 := makeSampleTask(t, 204, task.StateRemoved, 4, "https://example.com/204")
	t8.UpdatedAt = base.Add(5 * time.Second)

	for _, tk := range []*task.Task{t1, t3, t2, t4, t5, t6, t7, t8} {
		if err := repo.CreateTask(ctx, tk); err != nil {
			t.Fatalf("tck: CreateTask(%d): %v", tk.ID, err)
		}
	}

	pending, err := repo.ListTasks(ctx, ports.TaskQuery{
		States: []task.TaskStateKind{task.StatePending},
		Order:  ports.TaskOrderQueueAsc,
	})
	if err != nil {
		t.Fatalf("tck: ListTasks(pending): %v", err)
	}
	assertTaskIDs(t, "ListTasks(pending, QueueAsc)", pending, []task.TaskID{102, 103, 101})

	page, err := repo.ListTasks(ctx, ports.TaskQuery{
		States: []task.TaskStateKind{task.StatePending, task.StateActive},
		Order:  ports.TaskOrderQueueAsc,
		Offset: 1,
		Limit:  2,
	})
	if err != nil {
		t.Fatalf("tck: ListTasks(paginated): %v", err)
	}
	assertTaskIDs(t, "ListTasks(active+pending, offset=1, limit=2)", page, []task.TaskID{102, 103})

	beyond, err := repo.ListTasks(ctx, ports.TaskQuery{
		States: []task.TaskStateKind{task.StatePending},
		Order:  ports.TaskOrderQueueAsc,
		Offset: 99,
		Limit:  10,
	})
	if err != nil || len(beyond) != 0 {
		t.Errorf("tck: ListTasks(offset beyond end) = (%d, %v), want (0, nil)", len(beyond), err)
	}

	stopped, err := repo.ListTasks(ctx, ports.TaskQuery{
		States: []task.TaskStateKind{task.StateCompleted, task.StateError, task.StateRemoved},
		Order:  ports.TaskOrderCompletedDesc,
	})
	if err != nil {
		t.Fatalf("tck: ListTasks(stopped, CompletedDesc): %v", err)
	}
	assertTaskIDs(t, "ListTasks(stopped, CompletedDesc)", stopped, []task.TaskID{203, 202, 201, 204})

	all, err := repo.ListTasks(ctx, ports.TaskQuery{Order: ports.TaskOrderQueueAsc})
	if err != nil {
		t.Fatalf("tck: ListTasks(all): %v", err)
	}
	if len(all) != 8 {
		t.Errorf("tck: ListTasks(all) len = %d, want 8", len(all))
	}

	invalidQueries := []ports.TaskQuery{
		{},
		{Order: ports.TaskOrderQueueAsc, Offset: -1},
		{Order: ports.TaskOrderQueueAsc, Limit: -1},
		{Order: ports.TaskOrderQueueAsc, States: []task.TaskStateKind{task.StateInvalid}},
	}
	for i, q := range invalidQueries {
		_, qerr := repo.ListTasks(ctx, q)
		expectIs(t, "ListTasks(invalid query)", qerr, ports.ErrInvalidArgument)
		if qerr == nil {
			t.Errorf("tck: invalidQueries[%d] must fail", i)
		}
	}
}

func repoCountByState(t *testing.T, newRepo func(*testing.T) ports.TaskRepo) {
	ctx := context.Background()
	repo := openRepo(t, newRepo)

	emptyCounts, err := repo.CountByState(ctx)
	if err != nil {
		t.Fatalf("tck: CountByState(empty): %v", err)
	}
	for s, n := range emptyCounts {
		if n != 0 {
			t.Errorf("tck: empty repo CountByState[%v] = %d, want 0", s, n)
		}
	}

	seed := []struct {
		id    task.TaskID
		state task.TaskStateKind
	}{
		{1, task.StatePending},
		{2, task.StatePending},
		{3, task.StateActive},
		{4, task.StatePaused},
		{5, task.StateCompleted},
		{6, task.StateError},
	}
	for _, s := range seed {
		tk := makeSampleTask(t, s.id, s.state, int64(s.id), "https://example.com/"+s.id.String())
		if s.state == task.StateError {
			tk.ErrorCode = 1
		}
		if err := repo.CreateTask(ctx, tk); err != nil {
			t.Fatalf("tck: CreateTask(%d): %v", s.id, err)
		}
	}

	counts, err := repo.CountByState(ctx)
	if err != nil {
		t.Fatalf("tck: CountByState: %v", err)
	}
	want := map[task.TaskStateKind]int{
		task.StatePending:   2,
		task.StateActive:    1,
		task.StatePaused:    1,
		task.StateCompleted: 1,
		task.StateError:     1,
	}
	for st, wantN := range want {
		if counts[st] != wantN {
			t.Errorf("tck: CountByState[%v] = %d, want %d", st, counts[st], wantN)
		}
	}
	if counts[task.StateRemoved] != 0 || counts[task.StateSeeding] != 0 {
		t.Errorf("tck: unexpected non-zero count for absent states: %v", counts)
	}
}

func repoUpdateTaskAndPhase(t *testing.T, newRepo func(*testing.T) ports.TaskRepo) {
	ctx := context.Background()
	repo := openRepo(t, newRepo)
	now := repoBaseTime()

	t1 := makeSampleTask(t, 301, task.StatePending, 1, "https://example.com/u1")
	t2 := makeSampleTask(t, 302, task.StatePending, 2, "https://example.com/u2")
	for _, tk := range []*task.Task{t1, t2} {
		if err := repo.CreateTask(ctx, tk); err != nil {
			t.Fatalf("tck: CreateTask(%d): %v", tk.ID, err)
		}
	}

	updSegs, err := interval.New(interval.Range{Start: 0, End: 2048}, interval.Range{Start: 4096, End: 6144})
	if err != nil {
		t.Fatalf("tck: interval.New(updSegs): %v", err)
	}
	updFile1 := mustDest(t, "replaced/part1.bin", pathalg.LocalPathFlavorPOSIX)
	updFile2 := mustDest(t, "replaced/part2.bin", pathalg.LocalPathFlavorPOSIX)

	updated := t1.Clone()
	updated.State = task.StateFinalizing
	updated.Name = "renamed.bin"
	updated.URIs = []string{"https://mirror.example.com/u1-new"}
	updated.Options.MaxDownloadLimit = algebraic.Some(mustRate(t, 2<<20))
	updated.Files = []task.TaskFile{
		{Index: 1, RelPath: updFile1, Length: 4096, CompletedLength: 2048, Selected: true, Priority: 3},
		{Index: 2, RelPath: updFile2, Length: 4096, CompletedLength: 2048, Selected: false, Priority: 1},
	}
	updated.Progress = task.TaskProgress{
		TotalLength:     8192,
		CompletedLength: 4096,
		UploadedLength:  256,
		Segments:        updSegs,
		Bitfield:        []byte{0b1010_0000},
		PieceLength:     2048,
		NumPieces:       4,
		ETag:            `"updated-etag"`,
		LastModified:    "Wed, 17 Jun 2026 00:00:00 GMT",
		AcceptRanges:    true,
	}
	updated.UpdatedAt = now.Add(time.Minute)
	if err := repo.UpdateTask(ctx, &updated); err != nil {
		t.Fatalf("tck: UpdateTask(301): %v", err)
	}
	got, err := repo.GetTask(ctx, 301)
	if err != nil {
		t.Fatalf("tck: GetTask(301): %v", err)
	}
	if got.State != task.StateFinalizing || got.Name != "renamed.bin" || got.URIs[0] != "https://mirror.example.com/u1-new" {
		t.Errorf("tck: UpdateTask did not persist metadata changes: %+v", got)
	}
	if len(got.Files) != 2 || !got.Files[0].RelPath.Equal(updFile1) || got.Files[0].CompletedLength != 2048 ||
		got.Files[0].Priority != 3 || !got.Files[1].RelPath.Equal(updFile2) || got.Files[1].Selected {
		t.Errorf("tck: UpdateTask did not atomically replace Files: %+v", got.Files)
	}
	if got.Progress.TotalLength != 8192 || got.Progress.CompletedLength != 4096 || got.Progress.UploadedLength != 256 ||
		!got.Progress.Segments.Equal(updSegs) || !bytes.Equal(got.Progress.Bitfield, []byte{0b1010_0000}) ||
		got.Progress.PieceLength != 2048 || got.Progress.NumPieces != 4 || got.Progress.ETag != `"updated-etag"` ||
		got.Progress.LastModified != "Wed, 17 Jun 2026 00:00:00 GMT" || !got.Progress.AcceptRanges {
		t.Errorf("tck: UpdateTask did not atomically replace Progress: %+v", got.Progress)
	}

	conflict := t2.Clone()
	conflict.GID = t1.GID
	expectIs(t, "UpdateTask(GID conflict)", repo.UpdateTask(ctx, &conflict), ports.ErrDuplicateTask)

	missing := makeSampleTask(t, 999, task.StatePending, 9, "https://example.com/missing")
	expectIs(t, "UpdateTask(missing)", repo.UpdateTask(ctx, missing), ports.ErrNotFound)

	for _, phase := range []task.FinalizingPhase{task.FinalizingPhaseCopying, task.FinalizingPhaseCommitted, task.FinalizingPhaseNone} {
		ts := now.Add(2 * time.Minute)
		if err := repo.UpdateFinalizingPhase(ctx, 301, phase, ts); err != nil {
			t.Fatalf("tck: UpdateFinalizingPhase(%q): %v", phase, err)
		}
		cur, err := repo.GetTask(ctx, 301)
		if err != nil {
			t.Fatalf("tck: GetTask after UpdateFinalizingPhase(%q): %v", phase, err)
		}
		if cur.FinalizingPhase != phase {
			t.Errorf("tck: FinalizingPhase = %q, want %q", cur.FinalizingPhase, phase)
		}
	}
	expectIs(t, "UpdateFinalizingPhase(missing)", repo.UpdateFinalizingPhase(ctx, 999, task.FinalizingPhaseCopying, now), ports.ErrNotFound)
	expectIs(t, "UpdateFinalizingPhase(invalid phase)", repo.UpdateFinalizingPhase(ctx, 301, task.FinalizingPhase("bogus"), now), ports.ErrInvalidArgument)
}

func repoUpdateQueueOrder(t *testing.T, newRepo func(*testing.T) ports.TaskRepo) {
	ctx := context.Background()
	repo := openRepo(t, newRepo)
	now := repoBaseTime()

	for i := range 3 {
		id := task.TaskID(401 + i)
		tk := makeSampleTask(t, id, task.StatePending, int64(i+1), "https://example.com/q"+id.String())
		if err := repo.CreateTask(ctx, tk); err != nil {
			t.Fatalf("tck: CreateTask(%d): %v", id, err)
		}
	}

	err := repo.UpdateQueueOrder(ctx, []ports.QueueOrderUpdate{
		{ID: 403, QueueOrder: 1},
		{ID: 401, QueueOrder: 2},
		{ID: 402, QueueOrder: 3},
	}, now.Add(time.Minute))
	if err != nil {
		t.Fatalf("tck: UpdateQueueOrder: %v", err)
	}
	listed, err := repo.ListTasks(ctx, ports.TaskQuery{Order: ports.TaskOrderQueueAsc})
	if err != nil {
		t.Fatalf("tck: ListTasks after reorder: %v", err)
	}
	assertTaskIDs(t, "ListTasks after UpdateQueueOrder", listed, []task.TaskID{403, 401, 402})

	err = repo.UpdateQueueOrder(ctx, []ports.QueueOrderUpdate{
		{ID: 402, QueueOrder: 0},
		{ID: 999, QueueOrder: 1},
	}, now.Add(2*time.Minute))
	expectIs(t, "UpdateQueueOrder(with missing ID)", err, ports.ErrNotFound)

	listedAfter, err := repo.ListTasks(ctx, ports.TaskQuery{Order: ports.TaskOrderQueueAsc})
	if err != nil {
		t.Fatalf("tck: ListTasks after failed reorder: %v", err)
	}
	assertTaskIDs(t, "UpdateQueueOrder rollback check", listedAfter, []task.TaskID{403, 401, 402})
}

func repoBatchUpdateProgress(t *testing.T, newRepo func(*testing.T) ports.TaskRepo) {
	ctx := context.Background()
	repo := openRepo(t, newRepo)
	now := repoBaseTime()

	for _, id := range []task.TaskID{501, 502, 503} {
		tk := makeSampleTask(t, id, task.StateActive, int64(id), "https://example.com/p"+id.String())
		if err := repo.CreateTask(ctx, tk); err != nil {
			t.Fatalf("tck: CreateTask(%d): %v", id, err)
		}
	}

	segs1, err := interval.New(interval.Range{Start: 0, End: 2048})
	if err != nil {
		t.Fatalf("tck: interval.New(segs1): %v", err)
	}
	segs2, err := interval.New(interval.Range{Start: 0, End: 1024}, interval.Range{Start: 2048, End: 4096})
	if err != nil {
		t.Fatalf("tck: interval.New(segs2): %v", err)
	}

	batch := []ports.ProgressUpdate{
		{
			ID: 501,
			Progress: task.TaskProgress{
				TotalLength:     4096,
				CompletedLength: 2048,
				UploadedLength:  128,
				Segments:        segs1,
				Bitfield:        []byte{0b1100_0000},
				PieceLength:     1024,
				NumPieces:       4,
				ETag:            `"e1"`,
				LastModified:    "Tue, 16 Jun 2026 00:00:00 GMT",
				AcceptRanges:    true,
			},
			UpdatedAt: now.Add(10 * time.Second),
		},
		{
			ID: 502,
			Progress: task.TaskProgress{
				TotalLength:     4096,
				CompletedLength: 3072,
				Segments:        segs2,
				Bitfield:        []byte{0b1011_0000},
				PieceLength:     1024,
				NumPieces:       4,
				ETag:            `"e2"`,
				AcceptRanges:    true,
			},
			UpdatedAt: now.Add(10 * time.Second),
		},
	}
	if err := repo.BatchUpdateProgress(ctx, batch); err != nil {
		t.Fatalf("tck: BatchUpdateProgress: %v", err)
	}

	verifyBatchProgressResults(t, ctx, repo, segs1, segs2)

	err = repo.BatchUpdateProgress(ctx, []ports.ProgressUpdate{
		{ID: 501, Progress: task.TaskProgress{TotalLength: 4096, CompletedLength: 2560, Segments: segs1, ETag: `"e1b"`, AcceptRanges: true}, UpdatedAt: now.Add(20 * time.Second)},
		{ID: 9999, Progress: task.TaskProgress{TotalLength: 100, CompletedLength: 50}, UpdatedAt: now.Add(20 * time.Second)},
	})
	if err != nil {
		t.Fatalf("tck: BatchUpdateProgress with concurrently deleted valid ID must succeed: %v", err)
	}
	got501, err := repo.GetTask(ctx, 501)
	if err != nil || got501.Progress.CompletedLength != 2560 || got501.Progress.ETag != `"e1b"` {
		t.Fatalf("tck: live sibling not updated alongside deleted ID: err=%v prog=%+v", err, got501)
	}

	badIDBatch := []ports.ProgressUpdate{
		{ID: 501, Progress: task.TaskProgress{TotalLength: 4096, CompletedLength: 4000}, UpdatedAt: now.Add(30 * time.Second)},
		{ID: 0, Progress: task.TaskProgress{TotalLength: 100, CompletedLength: 10}, UpdatedAt: now.Add(30 * time.Second)},
	}
	expectIs(t, "BatchUpdateProgress(invalid TaskID)", repo.BatchUpdateProgress(ctx, badIDBatch), ports.ErrInvalidArgument)

	badProgBatch := []ports.ProgressUpdate{
		{ID: 501, Progress: task.TaskProgress{TotalLength: 4096, CompletedLength: 4000}, UpdatedAt: now.Add(30 * time.Second)},
		{ID: 502, Progress: task.TaskProgress{TotalLength: 100, CompletedLength: 200}, UpdatedAt: now.Add(30 * time.Second)},
	}
	expectIs(t, "BatchUpdateProgress(invalid progress)", repo.BatchUpdateProgress(ctx, badProgBatch), ports.ErrInvalidArgument)

	afterFail, err := repo.GetTask(ctx, 501)
	if err != nil {
		t.Fatalf("tck: GetTask(501) after failed batches: %v", err)
	}
	if afterFail.Progress.CompletedLength != 2560 {
		t.Errorf("tck: failed BatchUpdateProgress partially updated task 501: got %d, want 2560", afterFail.Progress.CompletedLength)
	}
}

func verifyBatchProgressResults(t *testing.T, ctx context.Context, repo ports.TaskRepo, segs1, segs2 interval.Set) {
	t.Helper()
	got1, err := repo.GetTask(ctx, 501)
	if err != nil {
		t.Fatalf("tck: GetTask(501): %v", err)
	}
	if got1.Progress.CompletedLength != 2048 || got1.Progress.UploadedLength != 128 ||
		!got1.Progress.Segments.Equal(segs1) || !bytes.Equal(got1.Progress.Bitfield, []byte{0b1100_0000}) ||
		got1.Progress.ETag != `"e1"` || !got1.Progress.AcceptRanges {
		t.Errorf("tck: task 501 progress mismatch: %+v", got1.Progress)
	}
	got2, err := repo.GetTask(ctx, 502)
	if err != nil {
		t.Fatalf("tck: GetTask(502): %v", err)
	}
	if got2.Progress.CompletedLength != 3072 || !got2.Progress.Segments.Equal(segs2) || got2.Progress.ETag != `"e2"` {
		t.Errorf("tck: task 502 progress mismatch: %+v", got2.Progress)
	}
	got3, err := repo.GetTask(ctx, 503)
	if err != nil {
		t.Fatalf("tck: GetTask(503): %v", err)
	}
	if got3.Progress.CompletedLength != 0 || got3.Progress.ETag != "" {
		t.Errorf("tck: untouched task 503 progress altered: %+v", got3.Progress)
	}
}

func repoDeleteAndPurge(t *testing.T, newRepo func(*testing.T) ports.TaskRepo) {
	ctx := context.Background()
	repo := openRepo(t, newRepo)

	ih := mustInfoHash(t, "cccccccccccccccccccccccccccccccccccccccc")
	delTarget := makeSampleTask(t, 600, task.StatePaused, 1, "https://example.com/del")
	delTarget.Protocol = task.ProtocolBitTorrent
	delTarget.InfoHash = algebraic.Some(ih)
	if err := repo.CreateTask(ctx, delTarget); err != nil {
		t.Fatalf("tck: CreateTask(600): %v", err)
	}
	if err := repo.DeleteTask(ctx, 600); err != nil {
		t.Fatalf("tck: DeleteTask(600): %v", err)
	}
	_, err := repo.GetTask(ctx, 600)
	expectIs(t, "GetTask(deleted)", err, ports.ErrNotFound)
	_, err = repo.GetTaskByGID(ctx, delTarget.GID)
	expectIs(t, "GetTaskByGID(deleted)", err, ports.ErrNotFound)
	if byIH, ierr := repo.FindByInfoHash(ctx, ih); ierr != nil || len(byIH) != 0 {
		t.Errorf("tck: FindByInfoHash after DeleteTask = (%d, %v), want (0, nil)", len(byIH), ierr)
	}
	expectIs(t, "DeleteTask(already deleted)", repo.DeleteTask(ctx, 600), ports.ErrNotFound)

	var nextID task.TaskID = 700
	var wantKept []task.TaskID
	var wantDeleted int64
	for _, st := range task.AllTaskStateKinds() {
		nextID++
		tk := makeSampleTask(t, nextID, st, int64(nextID), "https://example.com/s/"+st.String())
		if st == task.StateError {
			tk.ErrorCode = 4
		}
		if err := repo.CreateTask(ctx, tk); err != nil {
			t.Fatalf("tck: CreateTask(%v): %v", st, err)
		}
		if st.IsTerminal() {
			wantDeleted++
		} else {
			wantKept = append(wantKept, nextID)
		}
	}

	n, err := repo.PurgeStopped(ctx)
	if err != nil {
		t.Fatalf("tck: PurgeStopped: %v", err)
	}
	if n != wantDeleted {
		t.Errorf("tck: PurgeStopped deleted %d, want %d", n, wantDeleted)
	}
	remaining, err := repo.ListTasks(ctx, ports.TaskQuery{Order: ports.TaskOrderQueueAsc})
	if err != nil {
		t.Fatalf("tck: ListTasks after PurgeStopped: %v", err)
	}
	assertTaskIDs(t, "remaining after PurgeStopped", remaining, wantKept)

	n2, err := repo.PurgeStopped(ctx)
	if err != nil || n2 != 0 {
		t.Errorf("tck: second PurgeStopped = (%d, %v), want (0, nil)", n2, err)
	}
}

func repoGlobalOptions(t *testing.T, newRepo func(*testing.T) ports.TaskRepo) {
	ctx := context.Background()
	repo := openRepo(t, newRepo)
	now := repoBaseTime()

	initial, err := repo.GetGlobalOptions(ctx)
	if err != nil {
		t.Fatalf("tck: GetGlobalOptions(empty): %v", err)
	}
	if !initial.IsEmpty() {
		t.Errorf("tck: initial GlobalOptions must be empty, got set keys %v", initial.SetKeys())
	}

	first := option.GlobalOptionLayer{
		Dir:                     algebraic.Some("/srv/downloads"),
		MaxConcurrentDownloads:  algebraic.Some(10),
		MaxOverallDownloadLimit: algebraic.Some(option.UnlimitedByteRate()),
		AutoFileRenaming:        algebraic.Some(false),
		RetryWait:               algebraic.Some(algebraic.FromStdDuration(7 * time.Second)),
		LegacyPassthrough: map[string]string{
			"enable-mmap": "false",
		},
	}
	if err := repo.SaveGlobalOptions(ctx, first, now); err != nil {
		t.Fatalf("tck: SaveGlobalOptions(first): %v", err)
	}
	got1, err := repo.GetGlobalOptions(ctx)
	if err != nil {
		t.Fatalf("tck: GetGlobalOptions(first): %v", err)
	}
	if got1.TempDir.IsSome() || got1.UserAgent.IsSome() {
		t.Errorf("tck: unset global options must stay None")
	}
	if lim, ok := got1.MaxOverallDownloadLimit.Get(); !ok || !lim.IsUnlimited() {
		t.Errorf("tck: MaxOverallDownloadLimit must preserve Some(0), got (%v, %v)", lim, ok)
	}
	if mc, ok := got1.MaxConcurrentDownloads.Get(); !ok || mc != 10 {
		t.Errorf("tck: MaxConcurrentDownloads = (%d, %v), want (10, true)", mc, ok)
	}
	if !maps.Equal(got1.LegacyPassthrough, map[string]string{"enable-mmap": "false"}) {
		t.Errorf("tck: global LegacyPassthrough = %v", got1.LegacyPassthrough)
	}

	second := option.GlobalOptionLayer{
		MaxConcurrentDownloads: algebraic.Some(3),
	}
	if err := repo.SaveGlobalOptions(ctx, second, now.Add(time.Minute)); err != nil {
		t.Fatalf("tck: SaveGlobalOptions(second): %v", err)
	}
	got2, err := repo.GetGlobalOptions(ctx)
	if err != nil {
		t.Fatalf("tck: GetGlobalOptions(second): %v", err)
	}
	if got2.Dir.IsSome() || got2.MaxOverallDownloadLimit.IsSome() || len(got2.LegacyPassthrough) != 0 {
		t.Errorf("tck: SaveGlobalOptions must overwrite previous keys, got keys=%v lp=%v", got2.SetKeys(), got2.LegacyPassthrough)
	}
	if mc, ok := got2.MaxConcurrentDownloads.Get(); !ok || mc != 3 {
		t.Errorf("tck: overwritten MaxConcurrentDownloads = (%d, %v), want (3, true)", mc, ok)
	}

	badTaskOnly := option.GlobalOptionLayer{Out: algebraic.Some("bad.bin")}
	if err := repo.SaveGlobalOptions(ctx, badTaskOnly, now); err == nil {
		t.Error("tck: SaveGlobalOptions must reject task-only option Out")
	}
	badSecret := option.GlobalOptionLayer{LegacyPassthrough: map[string]string{"rpc-secret": "topsecret"}}
	if err := repo.SaveGlobalOptions(ctx, badSecret, now); err == nil {
		t.Error("tck: SaveGlobalOptions must reject forbidden credential passthrough key")
	}
}

func repoMaxTaskIDAndClose(t *testing.T, newRepo func(*testing.T) ports.TaskRepo) {
	ctx := context.Background()
	repo := openRepo(t, newRepo)

	maxID, err := repo.MaxTaskID(ctx)
	if err != nil || maxID != 0 {
		t.Fatalf("tck: MaxTaskID(empty) = (%d, %v), want (0, nil)", maxID, err)
	}

	for _, id := range []task.TaskID{50, 9001, 420} {
		if err := repo.CreateTask(ctx, makeSampleTask(t, id, task.StatePending, int64(id), "https://example.com/"+id.String())); err != nil {
			t.Fatalf("tck: CreateTask(%d): %v", id, err)
		}
	}
	maxID, err = repo.MaxTaskID(ctx)
	if err != nil || maxID != 9001 {
		t.Fatalf("tck: MaxTaskID = (%d, %v), want (9001, nil)", maxID, err)
	}

	if err := repo.Close(); err != nil {
		t.Fatalf("tck: first Close(): %v", err)
	}
	if err := repo.Close(); err != nil {
		t.Errorf("tck: second Close() must be idempotent: %v", err)
	}
}
