package compat_test

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/internal/entry/compat"
)

func TestCredentials_VerificationSecretAndRotationEquality(t *testing.T) {
	defer goleak.VerifyNone(t)

	// No password -> auth disabled.
	noAuth := compat.Credentials{Username: "admin"}
	if noAuth.AuthRequired() {
		t.Fatal("AuthRequired() = true with empty Password, want false")
	}
	if !noAuth.Verify("anyone", "anything") {
		t.Fatal("Verify() must allow when AuthRequired() is false")
	}
	if !noAuth.VerifySecret("anything") {
		t.Fatal("VerifySecret() must allow when AuthRequired() is false")
	}

	// Dedicated password enforces both Verify and VerifySecret in constant time.
	dedicated := compat.Credentials{
		Username: "sonarr",
		Password: secret.New("qb-pass-1"),
	}
	if !dedicated.AuthRequired() {
		t.Fatal("AuthRequired() = false with Password, want true")
	}
	if !dedicated.Verify("sonarr", "qb-pass-1") {
		t.Fatal("Verify() failed for valid credentials")
	}
	if dedicated.Verify("sonarr", "wrong") || dedicated.Verify("admin", "qb-pass-1") {
		t.Fatal("Verify() accepted invalid username or password")
	}
	if !dedicated.VerifySecret("qb-pass-1") {
		t.Fatal("VerifySecret() failed for matching secret")
	}
	if dedicated.VerifySecret("wrong") || dedicated.VerifySecret("") {
		t.Fatal("VerifySecret() accepted non-matching secret")
	}

	// Empty username with secret fails closed on Verify while VerifySecret still works for token-only plugins.
	emptyUser := compat.Credentials{Password: secret.New("pw")}
	if emptyUser.Verify("", "pw") {
		t.Fatal("Verify() must fail closed when configured Username is empty")
	}
	if !emptyUser.VerifySecret("pw") || emptyUser.VerifySecret("bad") {
		t.Fatal("VerifySecret() mismatch on token-only credentials")
	}

	// Equal detects username and password rotations.
	if !dedicated.Equal(compat.Credentials{
		Username: "sonarr",
		Password: secret.New("qb-pass-1"),
	}) {
		t.Fatal("Equal() = false for identical credentials")
	}
	if !noAuth.Equal(compat.Credentials{Username: "admin"}) {
		t.Fatal("Equal() = false for identical empty-secret credentials")
	}
	if dedicated.Equal(compat.Credentials{Username: "radarr", Password: secret.New("qb-pass-1")}) {
		t.Fatal("Equal() ignored username change")
	}
	if dedicated.Equal(compat.Credentials{Username: "sonarr", Password: secret.New("qb-pass-2")}) {
		t.Fatal("Equal() ignored password change")
	}
	if noAuth.Equal(dedicated) {
		t.Fatal("Equal() ignored transition from unauthenticated to authenticated")
	}
}

func TestIPBanTracker_FailClosed(t *testing.T) {
	defer goleak.VerifyNone(t)

	var nilTracker *compat.IPBanTracker
	var zeroTracker compat.IPBanTracker
	if nilTracker.IsValid() || zeroTracker.IsValid() {
		t.Fatal("nil/zero IPBanTracker must not be valid")
	}
	if !nilTracker.IsBanned("127.0.0.1") || !zeroTracker.IsBanned("127.0.0.1") {
		t.Fatal("nil/zero IPBanTracker.IsBanned must fail closed returning true")
	}
	if !nilTracker.RecordFailure("127.0.0.1") || !zeroTracker.RecordFailure("127.0.0.1") {
		t.Fatal("nil/zero IPBanTracker.RecordFailure must fail closed returning true")
	}
	nilTracker.RecordSuccess("127.0.0.1")
	zeroTracker.RecordSuccess("127.0.0.1")
	nilTracker.Clear()
	zeroTracker.Clear()
}

func TestIPBanTracker_ExpiryAndReset(t *testing.T) {
	defer goleak.VerifyNone(t)

	now := time.Date(2026, time.December, 25, 12, 0, 0, 0, time.UTC)
	tracker := compat.NewIPBanTracker(3, 5*time.Minute, 3, func() time.Time { return now })
	if !tracker.IsValid() {
		t.Fatal("NewIPBanTracker.IsValid() = false")
	}
	if tracker.RecordFailure("") || tracker.IsBanned("") {
		t.Fatal("empty IP must not be banned")
	}

	// 2 failures do not ban; 3rd failure bans.
	for i := range 2 {
		if tracker.RecordFailure("10.0.0.1") || tracker.IsBanned("10.0.0.1") {
			t.Fatalf("failure %d must not ban", i+1)
		}
	}
	if !tracker.RecordFailure("10.0.0.1") || !tracker.IsBanned("10.0.0.1") {
		t.Fatal("3rd failure must ban")
	}

	// Ban remains active before expiry and expires lazily at banDuration.
	now = now.Add(4*time.Minute + 59*time.Second)
	if !tracker.IsBanned("10.0.0.1") || !tracker.RecordFailure("10.0.0.1") {
		t.Fatal("ban must remain active prior to expiry")
	}
	now = now.Add(time.Second)
	if tracker.IsBanned("10.0.0.1") {
		t.Fatal("ban must expire at banDuration")
	}

	// Stale failure window resets after banDuration without banning.
	for range 2 {
		if tracker.RecordFailure("10.0.0.2") {
			t.Fatal("first 2 failures must not ban 10.0.0.2")
		}
	}
	now = now.Add(5 * time.Minute)
	for range 2 {
		if tracker.RecordFailure("10.0.0.2") {
			t.Fatal("stale failure count should have reset after window elapsed")
		}
	}
	tracker.RecordSuccess("10.0.0.2")
	for range 2 {
		if tracker.RecordFailure("10.0.0.2") {
			t.Fatal("RecordSuccess must clear prior failures")
		}
	}
}

func TestIPBanTracker_EvictionDefaultsAndClientIP(t *testing.T) {
	defer goleak.VerifyNone(t)

	now := time.Date(2026, time.December, 25, 12, 0, 0, 0, time.UTC)
	tracker := compat.NewIPBanTracker(3, 5*time.Minute, 3, func() time.Time { return now })

	// Capacity eviction prefers evicting oldest non-banned IP over active ban.
	for range 3 {
		tracker.RecordFailure("192.0.2.1") // banned at t+0
	}
	now = now.Add(time.Second)
	tracker.RecordFailure("192.0.2.2") // non-banned at t+1
	now = now.Add(time.Second)
	tracker.RecordFailure("192.0.2.3") // non-banned at t+2
	now = now.Add(time.Second)
	// Map is at capacity (3); inserting 192.0.2.4 must evict 192.0.2.2, NOT active ban 192.0.2.1.
	tracker.RecordFailure("192.0.2.4")
	if !tracker.IsBanned("192.0.2.1") {
		t.Fatal("capacity eviction dropped active ban instead of non-banned entry")
	}

	// Default clamping when zero/negative values and nil clock are passed.
	defTracker := compat.NewIPBanTracker(0, 0, 0, nil)
	if !defTracker.IsValid() || defTracker.IsBanned("127.0.0.1") {
		t.Fatal("NewIPBanTracker defaults should be valid and unbanned")
	}

	// Eviction when all entries are banned drops the oldest banned IP.
	tracker.Clear()
	for _, ip := range []string{"198.51.100.1", "198.51.100.2", "198.51.100.3"} {
		for range 3 {
			tracker.RecordFailure(ip)
		}
		now = now.Add(time.Second)
	}
	tracker.RecordFailure("198.51.100.4")
	if tracker.IsBanned("198.51.100.1") || !tracker.IsBanned("198.51.100.2") || !tracker.IsBanned("198.51.100.3") {
		t.Fatal("when all entries are banned, oldest banned entry must be evicted")
	}

	// ClientIP canonicalization (IPv4, IPv6, IPv4-mapped IPv6, zone stripping, empty).
	ipCases := []struct {
		in, want string
	}{
		{"", ""},
		{"127.0.0.1:54321", "127.0.0.1"},
		{"[::1]:8080", "::1"},
		{"[::ffff:127.0.0.1]:9000", "127.0.0.1"},
		{"[fe80::1%eth0]:443", "fe80::1"},
		{"10.1.2.3", "10.1.2.3"},
		{"unix-peer", "unix-peer"},
	}
	for _, tc := range ipCases {
		if got := compat.ClientIP(tc.in); got != tc.want {
			t.Errorf("ClientIP(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

type fakeTaskLookup struct {
	items             []*task.Task
	byID              map[task.TaskID]*task.Task
	byInfoHash        map[string][]*task.Task
	lastFilter        engine.TaskFilter
	searchCalls       int
	findInfoHashCalls int
	getCalls          int
	err               error
	getErr            error
}

func (f *fakeTaskLookup) Search(_ context.Context, filter engine.TaskFilter) (engine.SearchResult, error) {
	f.searchCalls++
	f.lastFilter = filter
	if f.err != nil {
		return engine.SearchResult{}, f.err
	}
	return engine.SearchResult{Items: f.items, Total: len(f.items)}, nil
}

func (f *fakeTaskLookup) Get(_ context.Context, id task.TaskID) (*task.Task, error) {
	f.getCalls++
	if f.getErr != nil {
		return nil, f.getErr
	}
	if t, ok := f.byID[id]; ok {
		return t, nil
	}
	return nil, engine.ErrNotFound
}

func (f *fakeTaskLookup) FindByInfoHash(_ context.Context, ih task.InfoHash) ([]*task.Task, error) {
	f.findInfoHashCalls++
	if f.err != nil {
		return nil, f.err
	}
	return f.byInfoHash[strings.ToLower(ih.String())], nil
}

type fakeCategoryCreator struct {
	mu      sync.Mutex
	created map[task.CategoryName]engine.CreateCategoryRequest
	calls   atomic.Int32
	err     error
}

func (f *fakeCategoryCreator) Create(_ context.Context, req engine.CreateCategoryRequest) (engine.CategorySummary, error) {
	f.calls.Add(1)
	if f.err != nil {
		return engine.CategorySummary{}, f.err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.created == nil {
		f.created = make(map[task.CategoryName]engine.CreateCategoryRequest)
	}
	if _, exists := f.created[req.Name]; exists {
		return engine.CategorySummary{}, engine.ErrCategoryExists
	}
	f.created[req.Name] = req
	return engine.CategorySummary{
		Category: task.Category{Name: req.Name, Options: req.Options.Clone()},
	}, nil
}

func mustInfoHash(t *testing.T, hexStr string) task.InfoHash {
	t.Helper()
	ih, err := task.ParseInfoHash(hexStr)
	if err != nil {
		t.Fatalf("ParseInfoHash(%q): %v", hexStr, err)
	}
	return ih
}

func TestListAndResolveBTTasksByHashes(t *testing.T) {
	defer goleak.VerifyNone(t)

	if _, err := compat.ListBTTasks(context.Background(), nil); !errors.Is(err, engine.ErrEngineClosed) {
		t.Fatalf("ListBTTasks(nil) err = %v, want ErrEngineClosed", err)
	}
	if _, err := compat.ResolveBTTasksByHashes(context.Background(), nil, "all"); !errors.Is(err, engine.ErrEngineClosed) {
		t.Fatalf("ResolveBTTasksByHashes(nil) err = %v, want ErrEngineClosed", err)
	}

	ihA := mustInfoHash(t, "0123456789abcdef0123456789abcdef01234567")
	ihB := mustInfoHash(t, "fedcba9876543210fedcba9876543210fedcba98")
	ihV2 := mustInfoHash(t, "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	ihRemoved := mustInfoHash(t, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")

	btActive := &task.Task{ID: 1001, Protocol: task.ProtocolBitTorrent, State: task.StateActive, InfoHash: algebraic.Some(ihA)}
	btCompleted := &task.Task{ID: 1002, Protocol: task.ProtocolBitTorrent, State: task.StateCompleted, InfoHash: algebraic.Some(ihB)}
	btNoHash := &task.Task{ID: 1003, Protocol: task.ProtocolBitTorrent, State: task.StateResolving}
	btRemoved := &task.Task{ID: 1004, Protocol: task.ProtocolBitTorrent, State: task.StateRemoved, InfoHash: algebraic.Some(ihRemoved)}
	httpTask := &task.Task{ID: 1005, Protocol: task.ProtocolHTTP, State: task.StateActive}
	btV2 := &task.Task{ID: 1006, Protocol: task.ProtocolBitTorrent, State: task.StateSeeding, InfoHash: algebraic.Some(ihV2)}

	lookup := &fakeTaskLookup{
		items: []*task.Task{nil, btActive, btCompleted, btNoHash, btRemoved, httpTask, btV2},
		byID: map[task.TaskID]*task.Task{
			btActive.ID:    btActive,
			btCompleted.ID: btCompleted,
			btNoHash.ID:    btNoHash,
			btRemoved.ID:   btRemoved,
			httpTask.ID:    httpTask,
		},
		byInfoHash: map[string][]*task.Task{
			ihA.String():       {nil, btActive, httpTask, btRemoved},
			ihB.String():       {btCompleted, btCompleted},
			ihV2.String():      {btV2},
			ihRemoved.String(): {btRemoved},
		},
	}

	got, err := compat.ListBTTasks(context.Background(), lookup)
	if err != nil {
		t.Fatalf("ListBTTasks: %v", err)
	}
	if !slices.Equal(lookup.lastFilter.Protocols, []task.Protocol{task.ProtocolBitTorrent}) {
		t.Fatalf("filter.Protocols = %v, want [bt]", lookup.lastFilter.Protocols)
	}
	if len(got) != 4 || got[0] != btActive || got[1] != btCompleted || got[2] != btNoHash || got[3] != btV2 {
		t.Fatalf("ListBTTasks returned %d items, want 4 non-removed BT tasks", len(got))
	}

	if compat.TaskHash(nil) != "" || compat.TaskHash(&task.Task{}) != "" {
		t.Fatal("TaskHash on nil/zero task must return empty string")
	}
	if gotH := compat.TaskHash(btActive); gotH != ihA.String() {
		t.Fatalf("TaskHash(btActive) = %q, want %q", gotH, ihA.String())
	}
	if gotH := compat.TaskHash(btNoHash); gotH != btNoHash.ID.String() {
		t.Fatalf("TaskHash(btNoHash) = %q, want %q", gotH, btNoHash.ID.String())
	}

	// O(1) lookup by InfoHash (v1 & v2) and TaskID fallback must NEVER call Search!
	lookup.searchCalls = 0
	lookup.findInfoHashCalls = 0
	lookup.getCalls = 0
	rawHashes := strings.Join([]string{
		strings.ToUpper(ihB.String()),
		strings.ToUpper(btNoHash.ID.String()),
		ihA.String(),
		ihB.String(),         // duplicate token
		ihV2.String(),        // 64-hex v2 InfoHash
		ihRemoved.String(),   // removed BT task must be filtered out
		btActive.ID.String(), // has InfoHash so TaskHash != TaskID -> ignored
		httpTask.ID.String(), // non-BT -> filtered out
		"000000000000270f",   // non-existent TaskID -> ErrNotFound ignored
		"not-a-valid-hash",   // malformed -> skipped without Search
	}, "|")
	pipeRes, err := compat.ResolveBTTasksByHashes(context.Background(), lookup, rawHashes)
	if err != nil {
		t.Fatalf("ResolveBTTasksByHashes: %v", err)
	}
	if lookup.searchCalls != 0 {
		t.Fatalf("O(1) ResolveBTTasksByHashes called Search %d times, want 0", lookup.searchCalls)
	}
	if lookup.findInfoHashCalls != 4 || lookup.getCalls != 4 {
		t.Fatalf("lookup counts = (find=%d, get=%d), want (4, 4)", lookup.findInfoHashCalls, lookup.getCalls)
	}
	if len(pipeRes) != 4 || pipeRes[0] != btCompleted || pipeRes[1] != btNoHash || pipeRes[2] != btActive || pipeRes[3] != btV2 {
		t.Fatalf("Resolve(pipe) = %v, want [btCompleted btNoHash btActive btV2]", pipeRes)
	}

	// Resolve "all" (case-insensitive) uses Search.
	allRes, err := compat.ResolveBTTasksByHashes(context.Background(), lookup, " ALL ")
	if err != nil || len(allRes) != 4 || lookup.searchCalls != 1 {
		t.Fatalf("Resolve(all) = (%d, %v, searchCalls=%d), want (4, nil, 1)", len(allRes), err, lookup.searchCalls)
	}

	// Empty hashes returns empty non-nil slice without Search.
	lookup.searchCalls = 0
	emptyRes, err := compat.ResolveBTTasksByHashes(context.Background(), lookup, " | ")
	if err != nil || emptyRes == nil || len(emptyRes) != 0 || lookup.searchCalls != 0 {
		t.Fatalf("Resolve(empty) = (%#v, %v, search=%d), want empty non-nil slice & 0 searches", emptyRes, err, lookup.searchCalls)
	}

	// Non-ErrNotFound error from Get propagates.
	boom := errors.New("storage failure")
	lookup.getErr = boom
	if _, err := compat.ResolveBTTasksByHashes(context.Background(), lookup, btNoHash.ID.String()); !errors.Is(err, boom) {
		t.Fatalf("Get error = %v, want %v", err, boom)
	}
}

func TestEnsureCategoryExists_RaceIdempotencyAndValidation(t *testing.T) {
	defer goleak.VerifyNone(t)

	if _, err := compat.EnsureCategoryExists(context.Background(), nil, "tv", ""); !errors.Is(err, engine.ErrEngineClosed) {
		t.Fatalf("nil cats err = %v, want ErrEngineClosed", err)
	}
	creator := &fakeCategoryCreator{}
	if _, err := compat.EnsureCategoryExists(context.Background(), creator, "", ""); !errors.Is(err, engine.ErrInvalidOption) {
		t.Fatalf("empty category err = %v, want ErrInvalidOption", err)
	}

	// Concurrent creation race: one creates, others hit ErrCategoryExists and all succeed.
	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		t.Fatalf("NewNursery: %v", err)
	}
	const workers = 8
	errs := make(chan error, workers)
	for range workers {
		if goErr := nursery.Go(func(ctx context.Context) error {
			cat, cErr := compat.EnsureCategoryExists(ctx, creator, "tv-sonarr", "/downloads/tv")
			if cErr != nil {
				errs <- cErr
				return nil
			}
			if cat.String() != "tv-sonarr" {
				errs <- fmt.Errorf("got category %q, want tv-sonarr", cat.String())
				return nil
			}
			errs <- nil
			return nil
		}); goErr != nil {
			t.Fatalf("nursery.Go: %v", goErr)
		}
	}
	_ = nursery.Close()
	for range workers {
		if wErr := <-errs; wErr != nil {
			t.Fatalf("concurrent EnsureCategoryExists failed: %v", wErr)
		}
	}
	if creator.calls.Load() != workers {
		t.Fatalf("Create calls = %d, want %d", creator.calls.Load(), workers)
	}
	gotCat, _ := task.ParseCategoryName("tv-sonarr")
	if gotDir := creator.created[gotCat].Options.Dir.OrElse(""); gotDir != "/downloads/tv" {
		t.Fatalf("saved category Dir = %q, want /downloads/tv", gotDir)
	}

	// Non-ErrCategoryExists errors propagate.
	boom := errors.New("db unavailable")
	failCreator := &fakeCategoryCreator{err: boom}
	if _, err := compat.EnsureCategoryExists(context.Background(), failCreator, "movies", ""); !errors.Is(err, boom) {
		t.Fatalf("propagated err = %v, want %v", err, boom)
	}
}

func mustDir(t *testing.T, raw string, flavor pathalg.LocalPathFlavor) pathalg.LocalDir {
	t.Helper()
	d, err := pathalg.ParseLocalDirFor(raw, flavor)
	if err != nil {
		t.Fatalf("ParseLocalDirFor(%q): %v", raw, err)
	}
	return d
}

func mustDest(t *testing.T, raw string, flavor pathalg.LocalPathFlavor) pathalg.LocalRootedDest {
	t.Helper()
	d, err := pathalg.ParseLocalRootedDestFor(raw, flavor)
	if err != nil {
		t.Fatalf("ParseLocalRootedDestFor(%q): %v", raw, err)
	}
	return d
}

func TestComputeContentAndRootPath_POSIXAndWindows(t *testing.T) {
	defer goleak.VerifyNone(t)

	if cp, rp := compat.ComputeContentAndRootPath(nil); cp != "" || rp != "" {
		t.Fatalf("nil task = (%q, %q), want empty", cp, rp)
	}
	if cp, rp := compat.ComputeContentAndRootPath(&task.Task{}); cp != "" || rp != "" {
		t.Fatalf("invalid TargetDir = (%q, %q), want empty", cp, rp)
	}

	posixDir := mustDir(t, "/downloads", pathalg.LocalPathFlavorPOSIX)
	posixRoot := mustDir(t, "/", pathalg.LocalPathFlavorPOSIX)
	winDir := mustDir(t, `C:\Downloads`, pathalg.LocalPathFlavorWindows)
	winRoot := mustDir(t, `C:\`, pathalg.LocalPathFlavorWindows)

	cases := []struct {
		name        string
		task        *task.Task
		wantContent string
		wantRoot    string
	}{
		{
			name:        "posix_pre_metadata_empty",
			task:        &task.Task{TargetDir: posixDir},
			wantContent: "/downloads",
			wantRoot:    "",
		},
		{
			name: "posix_single_flat_file",
			task: &task.Task{
				TargetDir: posixDir,
				Files:     []task.TaskFile{{Index: 0, RelPath: mustDest(t, "movie.mkv", pathalg.LocalPathFlavorPOSIX)}},
			},
			wantContent: "/downloads/movie.mkv",
			wantRoot:    "",
		},
		{
			name: "posix_single_file_in_subdir",
			task: &task.Task{
				TargetDir: posixDir,
				Files:     []task.TaskFile{{Index: 0, RelPath: mustDest(t, "MovieDir/movie.mkv", pathalg.LocalPathFlavorPOSIX)}},
			},
			wantContent: "/downloads/MovieDir/movie.mkv",
			wantRoot:    "/downloads/MovieDir",
		},
		{
			name: "posix_multi_common_top_dir",
			task: &task.Task{
				TargetDir: posixDir,
				Files: []task.TaskFile{
					{Index: 0, RelPath: mustDest(t, "Season1/ep01.mkv", pathalg.LocalPathFlavorPOSIX)},
					{Index: 1, RelPath: mustDest(t, "Season1/subs/ep01.srt", pathalg.LocalPathFlavorPOSIX)},
				},
			},
			wantContent: "/downloads/Season1",
			wantRoot:    "/downloads/Season1",
		},
		{
			name: "posix_multi_flat_no_common_dir",
			task: &task.Task{
				TargetDir: posixDir,
				Files: []task.TaskFile{
					{Index: 0, RelPath: mustDest(t, "ep01.mkv", pathalg.LocalPathFlavorPOSIX)},
					{Index: 1, RelPath: mustDest(t, "ep02.mkv", pathalg.LocalPathFlavorPOSIX)},
				},
			},
			wantContent: "/downloads",
			wantRoot:    "",
		},
		{
			name: "posix_multi_differing_top_dirs",
			task: &task.Task{
				TargetDir: posixDir,
				Files: []task.TaskFile{
					{Index: 0, RelPath: mustDest(t, "DirA/a.mkv", pathalg.LocalPathFlavorPOSIX)},
					{Index: 1, RelPath: mustDest(t, "DirB/b.mkv", pathalg.LocalPathFlavorPOSIX)},
				},
			},
			wantContent: "/downloads",
			wantRoot:    "",
		},
		{
			name: "posix_root_dir_single_file",
			task: &task.Task{
				TargetDir: posixRoot,
				Files:     []task.TaskFile{{Index: 0, RelPath: mustDest(t, "file.iso", pathalg.LocalPathFlavorPOSIX)}},
			},
			wantContent: "/file.iso",
			wantRoot:    "",
		},
		{
			name: "windows_single_flat_file",
			task: &task.Task{
				TargetDir: winDir,
				Files:     []task.TaskFile{{Index: 0, RelPath: mustDest(t, "movie.mkv", pathalg.LocalPathFlavorWindows)}},
			},
			wantContent: `C:\Downloads\movie.mkv`,
			wantRoot:    "",
		},
		{
			name: "windows_multi_common_top_dir",
			task: &task.Task{
				TargetDir: winDir,
				Files: []task.TaskFile{
					{Index: 0, RelPath: mustDest(t, `Season1\ep01.mkv`, pathalg.LocalPathFlavorWindows)},
					{Index: 1, RelPath: mustDest(t, `Season1\subs\ep01.srt`, pathalg.LocalPathFlavorWindows)},
				},
			},
			wantContent: `C:\Downloads\Season1`,
			wantRoot:    `C:\Downloads\Season1`,
		},
		{
			name: "windows_root_drive_multi",
			task: &task.Task{
				TargetDir: winRoot,
				Files: []task.TaskFile{
					{Index: 0, RelPath: mustDest(t, `Show\ep01.mkv`, pathalg.LocalPathFlavorWindows)},
					{Index: 1, RelPath: mustDest(t, `Show\ep02.mkv`, pathalg.LocalPathFlavorWindows)},
				},
			},
			wantContent: `C:\Show`,
			wantRoot:    `C:\Show`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotContent, gotRoot := compat.ComputeContentAndRootPath(tc.task)
			if gotContent != tc.wantContent || gotRoot != tc.wantRoot {
				t.Fatalf("ComputeContentAndRootPath = (%q, %q), want (%q, %q)", gotContent, gotRoot, tc.wantContent, tc.wantRoot)
			}
		})
	}
}

func TestRedactedMagnetURI(t *testing.T) {
	defer goleak.VerifyNone(t)

	const passkey = "deadbeefcafebabe1122334455667788"

	// Existing magnet URI has tracker passkey redacted.
	rawMagnet := "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567&dn=Sample&tr=https%3A%2F%2Fpt.example%2Fannounce%3Fpasskey%3D" + passkey
	got := compat.RedactedMagnetURI(&task.Task{URIs: []string{rawMagnet}})
	if strings.Contains(got, passkey) || !strings.Contains(got, redact.Placeholder) {
		t.Fatalf("RedactedMagnetURI(magnet) did not scrub passkey: %q", got)
	}

	// Synthesized magnet from InfoHash + MetaBlob redacts path & query passkeys.
	announce := "https://pt.example/" + passkey + "/announce?authkey=" + passkey
	metaBlob := []byte(fmt.Sprintf("d8:announce%d:%s4:infod6:lengthi10e4:name4:demoee", len(announce), announce))
	ih := mustInfoHash(t, "0123456789abcdef0123456789abcdef01234567")
	synth := compat.RedactedMagnetURI(&task.Task{
		Name:     "Demo Show",
		InfoHash: algebraic.Some(ih),
		MetaBlob: metaBlob,
	})
	if !strings.HasPrefix(synth, "magnet:?xt=urn:btih:"+ih.String()) || !strings.Contains(synth, "dn=Demo+Show") {
		t.Fatalf("synthesized magnet unexpected: %q", synth)
	}
	if strings.Contains(synth, passkey) || !strings.Contains(synth, "pt.example") {
		t.Fatalf("synthesized magnet leaked passkey or dropped tracker host: %q", synth)
	}

	// Synthesized v2 magnet uses urn:btmh:1220.
	ihV2 := mustInfoHash(t, "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	synthV2 := compat.RedactedMagnetURI(&task.Task{Name: "V2", InfoHash: algebraic.Some(ihV2)})
	if !strings.HasPrefix(synthV2, "magnet:?xt=urn:btmh:1220"+ihV2.String()) {
		t.Fatalf("synthesized v2 magnet unexpected: %q", synthV2)
	}

	if compat.RedactedMagnetURI(nil) != "" || compat.RedactedMagnetURI(&task.Task{}) != "" {
		t.Fatal("RedactedMagnetURI on nil/empty task must be empty")
	}
}

func TestURLHelpersAndCORS(t *testing.T) {
	defer goleak.VerifyNone(t)

	// IsHTTPURL / IsMagnetURI.
	for _, good := range []string{
		"https://tracker.example/file.torrent",
		"  HTTP://127.0.0.1:8080/a.torrent  ",
		"http://[::1]:8080/a.torrent",
		"https://user:pass@tracker.example/x.torrent",
	} {
		if !compat.IsHTTPURL(good) {
			t.Errorf("IsHTTPURL(%q) = false, want true", good)
		}
	}
	for _, bad := range []string{"", "ftp://a/b", "magnet:?xt=urn:btih:abc", "http://", "http:///path", "http://:8080/x", "http://[]/x", "http://user:pass@/x", "http://a b/x", "http://a/b\n"} {
		if compat.IsHTTPURL(bad) {
			t.Errorf("IsHTTPURL(%q) = true, want false", bad)
		}
	}
	if !compat.IsMagnetURI("magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567") || !compat.IsMagnetURI("  MAGNET:?xt=1 ") {
		t.Fatal("IsMagnetURI rejected valid magnet")
	}
	for _, bad := range []string{"", "magnet:", "http://example.com", "magnet:?xt=1\n"} {
		if compat.IsMagnetURI(bad) {
			t.Errorf("IsMagnetURI(%q) = true, want false", bad)
		}
	}

	// ValidateCORSAllowOrigin & SetCORSHeaders.
	if orig, err := compat.ValidateCORSAllowOrigin("  https://ui.example  "); err != nil || orig != "https://ui.example" {
		t.Fatalf("ValidateCORSAllowOrigin valid = (%q, %v)", orig, err)
	}
	for _, bad := range []string{"https://a\r\nb", "https://a\x00b", "https://a\tb", "https://a\x7fb"} {
		if _, err := compat.ValidateCORSAllowOrigin(bad); !errors.Is(err, compat.ErrInvalidConfig) {
			t.Errorf("ValidateCORSAllowOrigin(%q) err = %v, want ErrInvalidConfig", bad, err)
		}
	}
	rec := httptest.NewRecorder()
	compat.SetCORSHeaders(rec, "https://ui.example", "GET, POST, OPTIONS", "Content-Type, Authorization", "X-Transmission-Session-Id")
	if rec.Header().Get("Access-Control-Allow-Origin") != "https://ui.example" ||
		rec.Header().Get("Access-Control-Allow-Methods") != "GET, POST, OPTIONS" ||
		rec.Header().Get("Access-Control-Allow-Headers") != "Content-Type, Authorization" ||
		rec.Header().Get("Access-Control-Expose-Headers") != "X-Transmission-Session-Id" {
		t.Fatalf("SetCORSHeaders mismatch: %+v", rec.Header())
	}
	emptyRec := httptest.NewRecorder()
	compat.SetCORSHeaders(emptyRec, "", "GET", "Authorization", "X-Transmission-Session-Id")
	if len(emptyRec.Header()) != 0 {
		t.Fatalf("SetCORSHeaders with empty origin emitted headers: %+v", emptyRec.Header())
	}
}
