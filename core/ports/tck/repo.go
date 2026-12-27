package tck

import (
	"bytes"
	"context"
	"slices"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/interval"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

var (
	_ ports.TaskStore     = (ports.TaskRepo)(nil)
	_ ports.CategoryStore = (ports.TaskRepo)(nil)
	_ ports.TagStore      = (ports.TaskRepo)(nil)
)

func RunTaskRepoSuite(t *testing.T, newRepo func(t *testing.T) ports.TaskRepo) {
	t.Helper()
	if newRepo == nil {
		t.Fatal("tck: newRepo factory is required")
	}
	cases := []struct {
		name string
		fn   func(*testing.T, func(*testing.T) ports.TaskRepo)
	}{
		{"CreateGetRoundTripAndDeepCopy", repoCreateGetRoundTrip},
		{"DuplicateAndNotFound", repoDuplicateAndNotFound},
		{"FindByInfoHashAndURI", repoFindByInfoHashAndURI},
		{"ListTasksFilterSortPaginate", repoListTasks},
		{"CountByState", repoCountByState},
		{"UpdateTaskAndFinalizingPhase", repoUpdateTaskAndPhase},
		{"UpdateQueueOrderAtomic", repoUpdateQueueOrder},
		{"BatchUpdateProgress", repoBatchUpdateProgress},
		{"DeleteTaskAndPurgeStopped", repoDeleteAndPurge},
		{"MaxTaskIDAndClose", repoMaxTaskIDAndClose},
		{"CategoriesCRUDAndIsolation", repoCategoriesCRUDAndIsolation},
		{"CategoryFKCountsAndDeleteCascade", repoCategoryFKCountsAndDeleteCascade},
		{"TagsCRUDAutoRegisterAndCascade", repoTagsCRUDAutoRegisterAndCascade},
		{"ListTasksTaxonomyFilters", repoListTasksTaxonomyFilters},
	}
	for _, c := range cases {
		runCase(t, nil, c.name, func(t *testing.T) { c.fn(t, newRepo) })
	}
}

func openRepo(t *testing.T, newRepo func(*testing.T) ports.TaskRepo) ports.TaskRepo {
	t.Helper()
	r := newRepo(t)
	if r == nil {
		t.Fatal("tck: newRepo returned nil")
	}
	t.Cleanup(func() {
		if err := r.Close(); err != nil {
			t.Errorf("tck: TaskRepo.Close() cleanup: %v", err)
		}
	})
	return r
}

func mustSeedTime(t *testing.T, raw string) option.SeedTime {
	t.Helper()
	st, err := option.ParseSeedTime(raw)
	if err != nil {
		t.Fatalf("tck: ParseSeedTime(%q): %v", raw, err)
	}
	return st
}

func mustProxyOverride(t *testing.T, raw string) option.ProxyOverride {
	t.Helper()
	po, err := option.ParseProxyOverride(raw)
	if err != nil {
		t.Fatalf("tck: ParseProxyOverride(%q): %v", raw, err)
	}
	return po
}

func mustInfoHash(t *testing.T, raw string) task.InfoHash {
	t.Helper()
	h, err := task.ParseInfoHash(raw)
	if err != nil {
		t.Fatalf("tck: ParseInfoHash(%q): %v", raw, err)
	}
	return h
}

func mustRate(t *testing.T, bps int64) option.ByteRate {
	t.Helper()
	r, err := option.NewByteRate(bps)
	if err != nil {
		t.Fatalf("tck: NewByteRate(%d): %v", bps, err)
	}
	return r
}

func mustSize(t *testing.T, n int64) option.ByteSize {
	t.Helper()
	s, err := option.NewByteSize(n)
	if err != nil {
		t.Fatalf("tck: NewByteSize(%d): %v", n, err)
	}
	return s
}

func mustChecksum(t *testing.T, spec string) option.Checksum {
	t.Helper()
	c, err := option.ParseChecksum(spec)
	if err != nil {
		t.Fatalf("tck: ParseChecksum(%q): %v", spec, err)
	}
	return c
}

func mustSelection(t *testing.T, spec string) option.FileSelection {
	t.Helper()
	s, err := option.ParseFileSelection(spec)
	if err != nil {
		t.Fatalf("tck: ParseFileSelection(%q): %v", spec, err)
	}
	return s
}

func repoBaseTime() time.Time {
	return time.Date(2026, time.June, 15, 12, 0, 0, 0, time.UTC)
}

func makeSampleTask(t *testing.T, id task.TaskID, state task.TaskStateKind, queueOrder int64, uri string) *task.Task {
	t.Helper()
	now := repoBaseTime().Add(time.Duration(id) * time.Second)
	targetDir := mustDir(t, "/downloads/target", pathalg.LocalPathFlavorPOSIX)
	dest := mustDest(t, "dir/file.bin", pathalg.LocalPathFlavorPOSIX)
	return &task.Task{
		ID:         id,
		Protocol:   task.ProtocolHTTP,
		State:      state,
		QueueOrder: queueOrder,
		Name:       "file.bin",
		URIs:       []string{uri},
		TargetDir:  targetDir,
		Files: []task.TaskFile{
			{Index: 0, RelPath: dest, Length: 4096, CompletedLength: 0, Selected: true, Priority: 1},
		},
		Progress:  task.TaskProgress{TotalLength: 4096},
		CreatedAt: now,
		UpdatedAt: now,
	}
}

func repoCreateGetRoundTrip(t *testing.T, newRepo func(*testing.T) ports.TaskRepo) {
	ctx := context.Background()
	repo := openRepo(t, newRepo)

	created := repoBaseTime()
	updated := created.Add(5 * time.Second)
	completed := created.Add(30 * time.Second)

	segs, err := interval.New(interval.Range{Start: 0, End: 2048}, interval.Range{Start: 4096, End: 8192})
	if err != nil {
		t.Fatalf("tck: interval.New: %v", err)
	}
	ih := mustInfoHash(t, "0123456789abcdef0123456789abcdef01234567")
	targetDir := mustDir(t, "/downloads/complete", pathalg.LocalPathFlavorPOSIX)
	tempDir := mustDir(t, "/downloads/temp", pathalg.LocalPathFlavorPOSIX)
	file1 := mustDest(t, "pack/alpha.bin", pathalg.LocalPathFlavorPOSIX)
	file2 := mustDest(t, "pack/beta.bin", pathalg.LocalPathFlavorPOSIX)

	origHeaders := []string{"X-Test: one", "Accept: */*"}
	proxyOverride := mustProxyOverride(t, "http://u:p@127.0.0.1:8080")
	full := &task.Task{
		ID:              task.TaskID(1001),
		Protocol:        task.ProtocolBitTorrent,
		State:           task.StateError,
		FinalizingPhase: task.FinalizingPhaseCopying,
		QueueOrder:      42,
		Name:            "release-pack",
		URIs:            []string{"https://mirror1.example.com/pack.bin", "https://mirror2.example.com/pack.bin"},
		InfoHash:        algebraic.Some(ih),
		MetaBlob:        []byte("d8:announce19:http://tracker.test4:infod4:name4:testee"),
		TempDir:         algebraic.Some(tempDir),
		TargetDir:       targetDir,
		Options: option.TaskOptions{
			Out:                    algebraic.Some("custom.bin"),
			ProxyOverride:          algebraic.Some(proxyOverride),
			MaxConnectionPerServer: algebraic.Some(12),
			Split:                  algebraic.Some(8),
			MinSplitSize:           algebraic.Some(mustSize(t, 4<<20)),
			MaxDownloadLimit:       algebraic.Some(option.UnlimitedByteRate()),
			Header:                 algebraic.Some(origHeaders),
			UserAgent:              algebraic.Some("Kakera-tck/1.0"),
			Checksum:               algebraic.Some(mustChecksum(t, "sha-256=e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855")),
			SelectFile:             algebraic.Some(mustSelection(t, "0,1")),
			SeedRatio:              algebraic.Some(0.0),
			SeedTime:               algebraic.Some(mustSeedTime(t, "0s")),
			MaxTries:               algebraic.Some(0),
			RetryWait:              algebraic.Some(algebraic.FromStdDuration(3 * time.Second)),
			Timeout:                algebraic.Some(algebraic.FromStdDuration(45 * time.Second)),
			ConnectTimeout:         algebraic.Some(algebraic.FromStdDuration(15 * time.Second)),
			LowestSpeedLimit:       algebraic.Some(mustRate(t, 1024)),
			AutoFileRenaming:       algebraic.Some(false),
			AllowOverwrite:         algebraic.Some(true),
			Continue:               algebraic.Some(false),
		},
		Files: []task.TaskFile{
			{Index: 0, RelPath: file1, Length: 4096, CompletedLength: 2048, Selected: true, Priority: 2},
			{Index: 1, RelPath: file2, Length: 4096, CompletedLength: 4096, Selected: false, Priority: 0},
		},
		Progress: task.TaskProgress{
			TotalLength:     8192,
			CompletedLength: 6144,
			UploadedLength:  512,
			Segments:        segs,
			Bitfield:        []byte{0b1010_0000},
			PieceLength:     2048,
			NumPieces:       4,
			ETag:            `"etag-v1"`,
			LastModified:    "Mon, 15 Jun 2026 12:00:00 GMT",
			AcceptRanges:    true,
		},
		ErrorKind:    task.ErrorNotFound,
		ErrorMessage: "remote resource not found",
		CreatedAt:    created,
		UpdatedAt:    updated,
		CompletedAt:  algebraic.Some(completed),
	}

	if err := repo.CreateTask(ctx, full); err != nil {
		t.Fatalf("tck: CreateTask(full): %v", err)
	}
	full.URIs[0] = "https://mutated.invalid/x"
	full.MetaBlob[0] = 'X'
	full.Progress.Bitfield[0] = 0xff
	origHeaders[0] = "X-Test: mutated"

	gotByID, err := repo.GetTask(ctx, task.TaskID(1001))
	if err != nil {
		t.Fatalf("tck: GetTask(1001): %v", err)
	}
	assertFullTaskRoundTrip(t, gotByID, ih, tempDir, targetDir, segs, proxyOverride, created, updated, completed)

	gotByID.URIs[0] = "https://alias-check.invalid/"
	gotByID.Files[0].CompletedLength = 0
	if hdr, ok := gotByID.Options.Header.Get(); ok && len(hdr) > 0 {
		hdr[0] = "X-Test: caller-corrupt"
	}
	fresh, err := repo.GetTask(ctx, task.TaskID(1001))
	if err != nil {
		t.Fatalf("tck: GetTask after mutation: %v", err)
	}
	freshHdr, _ := fresh.Options.Header.Get()
	if fresh.URIs[0] != "https://mirror1.example.com/pack.bin" || fresh.Files[0].CompletedLength != 2048 ||
		!slices.Equal(freshHdr, []string{"X-Test: one", "Accept: */*"}) {
		t.Errorf("tck: GetTask returned aliased internal state")
	}

	minimal := makeSampleTask(t, 1002, task.StatePending, 1, "https://example.com/min.bin")
	if err := repo.CreateTask(ctx, minimal); err != nil {
		t.Fatalf("tck: CreateTask(minimal): %v", err)
	}
	gotMin, err := repo.GetTask(ctx, 1002)
	if err != nil {
		t.Fatalf("tck: GetTask(1002): %v", err)
	}
	if gotMin.InfoHash.IsSome() || gotMin.TempDir.IsSome() || gotMin.CompletedAt.IsSome() {
		t.Errorf("tck: expected None optional fields on minimal task, got infoHash=%v tempDir=%v completedAt=%v",
			gotMin.InfoHash.IsSome(), gotMin.TempDir.IsSome(), gotMin.CompletedAt.IsSome())
	}
}

func assertFullTaskRoundTrip(
	t *testing.T,
	got *task.Task,
	wantIH task.InfoHash,
	wantTemp, wantTarget pathalg.LocalDir,
	wantSegs interval.Set,
	wantProxy option.ProxyOverride,
	created, updated, completed time.Time,
) {
	t.Helper()
	if got.ID != 1001 || got.Protocol != task.ProtocolBitTorrent ||
		got.State != task.StateError || got.FinalizingPhase != task.FinalizingPhaseCopying ||
		got.QueueOrder != 42 || got.Name != "release-pack" {
		t.Errorf("tck: core identity/lifecycle mismatch: %+v", got)
	}
	wantURIs := []string{"https://mirror1.example.com/pack.bin", "https://mirror2.example.com/pack.bin"}
	if !slices.Equal(got.URIs, wantURIs) {
		t.Errorf("tck: URIs = %v, want %v", got.URIs, wantURIs)
	}
	if ih, ok := got.InfoHash.Get(); !ok || !ih.Equal(wantIH) {
		t.Errorf("tck: InfoHash = (%v, %v), want %v", ih, ok, wantIH)
	}
	if !bytes.Equal(got.MetaBlob, []byte("d8:announce19:http://tracker.test4:infod4:name4:testee")) {
		t.Errorf("tck: MetaBlob mismatch: %q", got.MetaBlob)
	}
	if td, ok := got.TempDir.Get(); !ok || !td.Equal(wantTemp) || !got.TargetDir.Equal(wantTarget) {
		t.Errorf("tck: dirs mismatch: temp=(%v,%v) target=%v", td, ok, got.TargetDir)
	}
	if got.ErrorKind != task.ErrorNotFound || got.ErrorMessage != "remote resource not found" {
		t.Errorf("tck: error fields = (%v, %q), want (%v, %q)", got.ErrorKind, got.ErrorMessage, task.ErrorNotFound, "remote resource not found")
	}
	if got.CreatedAt.UnixMilli() != created.UnixMilli() || got.UpdatedAt.UnixMilli() != updated.UnixMilli() {
		t.Errorf("tck: timestamps mismatch: created=%v updated=%v", got.CreatedAt, got.UpdatedAt)
	}
	if comp, ok := got.CompletedAt.Get(); !ok || comp.UnixMilli() != completed.UnixMilli() {
		t.Errorf("tck: CompletedAt = (%v, %v), want %v", comp, ok, completed)
	}
	assertTaskOptionsRoundTrip(t, got.Options, wantProxy)
	assertTaskFilesAndProgressRoundTrip(t, got, wantSegs)
}

func assertTaskOptionsRoundTrip(t *testing.T, opts option.TaskOptions, wantProxy option.ProxyOverride) {
	t.Helper()
	if opts.Referer.IsSome() || opts.Dir.IsSome() {
		t.Errorf("tck: unset options must remain None: referer=%v dir=%v",
			opts.Referer.IsSome(), opts.Dir.IsSome())
	}
	if po, ok := opts.ProxyOverride.Get(); !ok || !po.Equal(wantProxy) {
		t.Errorf("tck: ProxyOverride = (%v, %v), want %v", po, ok, wantProxy)
	}
	if rate, ok := opts.MaxDownloadLimit.Get(); !ok || !rate.IsUnlimited() {
		t.Errorf("tck: MaxDownloadLimit must preserve Some(0), got (%v, %v)", rate, ok)
	}
	if ratio, ok := opts.SeedRatio.Get(); !ok || ratio != 0.0 {
		t.Errorf("tck: SeedRatio must preserve Some(0.0), got (%v, %v)", ratio, ok)
	}
	if st, ok := opts.SeedTime.Get(); !ok {
		t.Errorf("tck: SeedTime must preserve Some(0s), got None")
	} else if dur, hasDur := st.Duration(); !hasDur || !dur.IsZero() {
		t.Errorf("tck: SeedTime must preserve Some(0s), got %v", st)
	}
	if tries, ok := opts.MaxTries.Get(); !ok || tries != 0 {
		t.Errorf("tck: MaxTries must preserve Some(0), got (%v, %v)", tries, ok)
	}
	if auto, ok := opts.AutoFileRenaming.Get(); !ok || auto {
		t.Errorf("tck: AutoFileRenaming must preserve Some(false), got (%v, %v)", auto, ok)
	}
	if hdr, ok := opts.Header.Get(); !ok || !slices.Equal(hdr, []string{"X-Test: one", "Accept: */*"}) {
		t.Errorf("tck: Header mismatch: (%v, %v)", hdr, ok)
	}
}

func assertTaskFilesAndProgressRoundTrip(t *testing.T, got *task.Task, wantSegs interval.Set) {
	t.Helper()
	if len(got.Files) != 2 || got.Files[0].Index != 0 || got.Files[0].RelPath.SlashPath() != "pack/alpha.bin" ||
		got.Files[0].CompletedLength != 2048 || !got.Files[0].Selected || got.Files[0].Priority != 2 ||
		got.Files[1].Index != 1 || got.Files[1].RelPath.SlashPath() != "pack/beta.bin" || got.Files[1].Selected {
		t.Errorf("tck: Files mismatch: %+v", got.Files)
	}
	p := got.Progress
	if p.TotalLength != 8192 || p.CompletedLength != 6144 || p.UploadedLength != 512 ||
		!p.Segments.Equal(wantSegs) || !bytes.Equal(p.Bitfield, []byte{0b1010_0000}) ||
		p.PieceLength != 2048 || p.NumPieces != 4 || p.ETag != `"etag-v1"` ||
		p.LastModified != "Mon, 15 Jun 2026 12:00:00 GMT" || !p.AcceptRanges {
		t.Errorf("tck: Progress mismatch: %+v", p)
	}
}

func repoDuplicateAndNotFound(t *testing.T, newRepo func(*testing.T) ports.TaskRepo) {
	ctx := context.Background()
	repo := openRepo(t, newRepo)

	t1 := makeSampleTask(t, 10, task.StatePending, 1, "https://example.com/a")
	if err := repo.CreateTask(ctx, t1); err != nil {
		t.Fatalf("tck: CreateTask(10): %v", err)
	}

	dupID := makeSampleTask(t, 10, task.StatePending, 2, "https://example.com/b")
	expectIs(t, "CreateTask(duplicate ID)", repo.CreateTask(ctx, dupID), ports.ErrDuplicateTask)

	expectIs(t, "CreateTask(nil)", repo.CreateTask(ctx, nil), ports.ErrInvalidArgument)
	var invalid task.Task
	expectIs(t, "CreateTask(invalid zero task)", repo.CreateTask(ctx, &invalid), ports.ErrInvalidArgument)

	_, err := repo.GetTask(ctx, task.TaskID(999))
	expectIs(t, "GetTask(missing)", err, ports.ErrNotFound)
}

func repoFindByInfoHashAndURI(t *testing.T, newRepo func(*testing.T) ports.TaskRepo) {
	ctx := context.Background()
	repo := openRepo(t, newRepo)

	ihA := mustInfoHash(t, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	ihB := mustInfoHash(t, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")

	t1 := makeSampleTask(t, 20, task.StateActive, 1, "https://cdn.example.com/shared.iso")
	t1.Protocol = task.ProtocolBitTorrent
	t1.InfoHash = algebraic.Some(ihA)
	t1.URIs = []string{"https://cdn.example.com/shared.iso", "https://mirror.example.com/only1.iso"}

	t2 := makeSampleTask(t, 30, task.StatePaused, 2, "https://cdn.example.com/shared.iso")
	t2.Protocol = task.ProtocolBitTorrent
	t2.InfoHash = algebraic.Some(ihA)

	t3 := makeSampleTask(t, 25, task.StatePending, 3, "https://cdn.example.com/other.iso")

	for _, tk := range []*task.Task{t2, t1, t3} {
		if err := repo.CreateTask(ctx, tk); err != nil {
			t.Fatalf("tck: CreateTask(%d): %v", tk.ID, err)
		}
	}

	byIH, err := repo.FindByInfoHash(ctx, ihA)
	if err != nil {
		t.Fatalf("tck: FindByInfoHash(ihA): %v", err)
	}
	assertTaskIDs(t, "FindByInfoHash(ihA)", byIH, []task.TaskID{20, 30})

	emptyIH, err := repo.FindByInfoHash(ctx, ihB)
	if err != nil || len(emptyIH) != 0 {
		t.Errorf("tck: FindByInfoHash(ihB) = (%d, %v), want (0, nil)", len(emptyIH), err)
	}

	byURI, err := repo.FindByURI(ctx, "https://cdn.example.com/shared.iso")
	if err != nil {
		t.Fatalf("tck: FindByURI(shared): %v", err)
	}
	assertTaskIDs(t, "FindByURI(shared)", byURI, []task.TaskID{20, 30})

	byMirror, err := repo.FindByURI(ctx, "https://mirror.example.com/only1.iso")
	if err != nil {
		t.Fatalf("tck: FindByURI(mirror): %v", err)
	}
	assertTaskIDs(t, "FindByURI(mirror)", byMirror, []task.TaskID{20})

	emptyURI, err := repo.FindByURI(ctx, "https://cdn.example.com/nonexistent.iso")
	if err != nil || len(emptyURI) != 0 {
		t.Errorf("tck: FindByURI(nonexistent) = (%d, %v), want (0, nil)", len(emptyURI), err)
	}
}

func assertTaskIDs(t *testing.T, label string, got []*task.Task, want []task.TaskID) {
	t.Helper()
	gotIDs := make([]task.TaskID, len(got))
	for i, tk := range got {
		gotIDs[i] = tk.ID
	}
	if !slices.Equal(gotIDs, want) {
		t.Errorf("tck: %s IDs = %v, want %v", label, gotIDs, want)
	}
}
