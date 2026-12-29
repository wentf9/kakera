package engine_test

import (
	"context"
	"errors"
	"io/fs"
	"testing"
	"testing/synctest"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/internal/sim"
	"github.com/wentf9/kakera/core/ports"
)

func TestTasksFacade_Rename(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()

		var zeroFacade engine.TasksFacade
		id1 := task.TaskID(1)
		missingID := task.TaskID(999)
		if _, err := zeroFacade.Rename(ctx, id1, "x"); !errors.Is(err, engine.ErrEngineClosed) {
			t.Fatalf("zero facade Rename err = %v, want ErrEngineClosed", err)
		}

		h := newTestHarness(t, 4280)
		eng, err := engine.New(h.baseConfig())
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer func() { _ = eng.Close(context.Background()) }()

		var zeroID task.TaskID
		if _, err := eng.Tasks().Rename(ctx, zeroID, "x"); !errors.Is(err, engine.ErrInvalidTaskID) {
			t.Fatalf("empty id Rename err = %v, want ErrInvalidTaskID", err)
		}
		if _, err := eng.Tasks().Rename(ctx, missingID, "x"); !errors.Is(err, engine.ErrNotFound) {
			t.Fatalf("missing id Rename err = %v, want ErrNotFound", err)
		}

		added, err := eng.Tasks().AddURI(ctx, engine.AddURIRequest{
			URIs:   []string{"https://example.com/archive.tar.gz"},
			Paused: true,
		})
		if err != nil {
			t.Fatalf("AddURI: %v", err)
		}
		if _, err := eng.Tasks().Rename(ctx, added.ID, "bad\nname"); !errors.Is(err, engine.ErrInvalidOption) {
			t.Fatalf("bad name Rename err = %v, want ErrInvalidOption", err)
		}

		renamed, err := eng.Tasks().Rename(ctx, added.ID, "  Linux ISO 2026  ")
		if err != nil {
			t.Fatalf("Rename: %v", err)
		}
		if renamed.Name != "Linux ISO 2026" {
			t.Fatalf("renamed.Name = %q, want %q", renamed.Name, "Linux ISO 2026")
		}
		fetched, err := eng.Tasks().Get(ctx, added.ID)
		if err != nil || fetched.Name != "Linux ISO 2026" {
			t.Fatalf("Get after Rename = %+v err=%v", fetched, err)
		}

		if err := eng.Close(ctx); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if _, err := eng.Tasks().Rename(ctx, added.ID, "after close"); !errors.Is(err, engine.ErrEngineClosed) {
			t.Fatalf("closed Rename err = %v, want ErrEngineClosed", err)
		}
	})
}

func TestTasksFacade_MoveLocation(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()

		var zeroFacade engine.TasksFacade
		id1 := task.TaskID(1)
		if _, err := zeroFacade.MoveLocation(ctx, id1, engine.MoveLocationRequest{Dir: "/mnt/new"}); !errors.Is(err, engine.ErrEngineClosed) {
			t.Fatalf("zero facade MoveLocation err = %v, want ErrEngineClosed", err)
		}

		h := newTestHarness(t, 4281)
		eng, err := engine.New(h.baseConfig())
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer func() { _ = eng.Close(context.Background()) }()

		var zeroID task.TaskID
		if _, err := eng.Tasks().MoveLocation(ctx, zeroID, engine.MoveLocationRequest{Dir: "/mnt/new"}); !errors.Is(err, engine.ErrInvalidTaskID) {
			t.Fatalf("empty id MoveLocation err = %v, want ErrInvalidTaskID", err)
		}

		added, err := eng.Tasks().AddURI(ctx, engine.AddURIRequest{
			URIs:   []string{"https://example.com/release.iso"},
			Paused: true,
		})
		if err != nil {
			t.Fatalf("AddURI: %v", err)
		}
		if _, err := eng.Tasks().MoveLocation(ctx, added.ID, engine.MoveLocationRequest{Dir: "relative/bad"}); !errors.Is(err, engine.ErrInvalidPath) {
			t.Fatalf("invalid path MoveLocation err = %v, want ErrInvalidPath", err)
		}

		assertMoveLocationResumeFlow(t, ctx, h, eng, added.ID)
		assertMoveLocationPermissionErrors(t, ctx, h, eng, added.ID)

		if err := eng.Close(ctx); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if _, err := eng.Tasks().MoveLocation(ctx, added.ID, engine.MoveLocationRequest{Dir: "/mnt/other"}); !errors.Is(err, engine.ErrEngineClosed) {
			t.Fatalf("closed MoveLocation err = %v, want ErrEngineClosed", err)
		}
	})
}

func assertMoveLocationResumeFlow(t *testing.T, ctx context.Context, h *testHarness, eng *engine.Engine, id task.TaskID) {
	t.Helper()
	moved, err := eng.Tasks().MoveLocation(ctx, id, engine.MoveLocationRequest{
		Dir:       "/mnt/moved-isos",
		MoveFiles: true,
	})
	if err != nil {
		t.Fatalf("MoveLocation: %v", err)
	}
	if moved.TargetDir.Raw() != "/mnt/moved-isos" || moved.State != task.StatePaused {
		t.Fatalf("moved = (dir=%q state=%v), want (/mnt/moved-isos, paused)", moved.TargetDir.Raw(), moved.State)
	}
	if raw, ok := moved.Options.Dir.Get(); !ok || raw != "/mnt/moved-isos" {
		t.Fatalf("Options.Dir = (%q, %v), want /mnt/moved-isos", raw, ok)
	}

	// MoveFiles: false on a non-existent dir fails ErrNotFound and must not create it.
	missingDir, err := pathalg.ParseLocalDirFor("/mnt/missing-repoint", pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Tasks().MoveLocation(ctx, id, engine.MoveLocationRequest{
		Dir:       missingDir.Raw(),
		MoveFiles: false,
		Resume:    true,
	}); !errors.Is(err, engine.ErrNotFound) {
		t.Fatalf("MoveLocation(MoveFiles=false, missing) err = %v, want ErrNotFound", err)
	}
	if err := h.fs.WithRoot(missingDir, func(ports.RootHandle) error { return nil }); !errors.Is(err, ports.ErrNotFound) {
		t.Fatalf("MoveFiles=false created missingDir: %v", err)
	}

	// Pre-create target dir; Resume: true atomically moves and resumes a paused task.
	resumedDir, err := pathalg.ParseLocalDirFor("/mnt/moved-and-resumed", pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.fs.EnsureRoot(resumedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	resumed, err := eng.Tasks().MoveLocation(ctx, id, engine.MoveLocationRequest{
		Dir:       resumedDir.Raw(),
		MoveFiles: false,
		Resume:    true,
	})
	if err != nil {
		t.Fatalf("MoveLocation(Resume=true): %v", err)
	}
	if resumed.TargetDir.Raw() != resumedDir.Raw() {
		t.Fatalf("resumed TargetDir = %q, want %q", resumed.TargetDir.Raw(), resumedDir.Raw())
	}
	if resumed.State == task.StatePaused {
		t.Fatalf("expected Resume=true to transition out of paused, got %v", resumed.State)
	}
}

func assertMoveLocationPermissionErrors(t *testing.T, ctx context.Context, h *testHarness, eng *engine.Engine, id task.TaskID) {
	t.Helper()
	if err := eng.Tasks().Pause(ctx, id, engine.PauseOptions{Force: true}); err != nil && !errors.Is(err, engine.ErrIllegalState) {
		t.Fatalf("Pause: %v", err)
	}
	synctest.Wait()

	// Existing regular file at target Dir maps to ErrInvalidPath (not ErrInvalidOption) for both MoveFiles=true and MoveFiles=false.
	existingParent, err := pathalg.ParseLocalDirFor("/mnt/existing-file-parent", pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.fs.EnsureRoot(existingParent, 0o755); err != nil {
		t.Fatal(err)
	}
	regularDest, err := pathalg.ParseLocalRootedDestFor("notadir.bin", pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.fs.WithRoot(existingParent, func(root ports.RootHandle) error {
		return root.AtomicReplace(regularDest, []byte("file-payload"), 0o644)
	}); err != nil {
		t.Fatal(err)
	}
	for _, moveFiles := range []bool{false, true} {
		_, err := eng.Tasks().MoveLocation(ctx, id, engine.MoveLocationRequest{
			Dir:       "/mnt/existing-file-parent/notadir.bin",
			MoveFiles: moveFiles,
		})
		if !errors.Is(err, engine.ErrInvalidPath) || !errors.Is(err, ports.ErrInvalidArgument) || errors.Is(err, engine.ErrInvalidOption) {
			t.Fatalf("MoveLocation(regular file, MoveFiles=%v) err = %v, want ErrInvalidPath + ErrInvalidArgument (and not ErrInvalidOption)", moveFiles, err)
		}
	}

	h.fs.SetFaultHook(func(op sim.FSOp, _ pathalg.LocalDir, _ pathalg.LocalRootedDest) error {
		if op == sim.FSOpEnsureRoot {
			return ports.ErrReadOnly
		}
		if op == sim.FSOpWithRoot {
			return fs.ErrPermission
		}
		return nil
	})
	defer h.fs.SetFaultHook(nil)

	if _, err := eng.Tasks().MoveLocation(ctx, id, engine.MoveLocationRequest{
		Dir: "/mnt/ro-fs", MoveFiles: true,
	}); !errors.Is(err, engine.ErrPermissionDenied) || !errors.Is(err, ports.ErrReadOnly) {
		t.Fatalf("MoveLocation(ErrReadOnly) err = %v, want ErrPermissionDenied + ErrReadOnly", err)
	}
	if _, err := eng.Tasks().MoveLocation(ctx, id, engine.MoveLocationRequest{
		Dir: "/mnt/no-perm", MoveFiles: false,
	}); !errors.Is(err, engine.ErrPermissionDenied) || !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("MoveLocation(ErrPermission) err = %v, want ErrPermissionDenied + fs.ErrPermission", err)
	}
}

func TestTasksFacade_RenamePath(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()

		var zeroFacade engine.TasksFacade
		id1 := task.TaskID(1)
		if _, err := zeroFacade.RenamePath(ctx, id1, engine.RenamePathRequest{OldPath: "a", NewPath: "b"}); !errors.Is(err, engine.ErrEngineClosed) {
			t.Fatalf("zero facade RenamePath err = %v, want ErrEngineClosed", err)
		}

		h := newTestHarness(t, 4282)
		cfg := h.baseConfig()
		cfg.ExtraEngines = []ports.ProtocolEngine{&trackerTestBTEngine{}}
		eng, err := engine.New(cfg)
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer func() { _ = eng.Close(context.Background()) }()

		var zeroID task.TaskID
		if _, err := eng.Tasks().RenamePath(ctx, zeroID, engine.RenamePathRequest{OldPath: "a", NewPath: "b"}); !errors.Is(err, engine.ErrInvalidTaskID) {
			t.Fatalf("empty id RenamePath err = %v, want ErrInvalidTaskID", err)
		}

		added, err := eng.Tasks().AddTorrent(ctx, engine.AddTorrentRequest{
			MetaBlob: makeEngineTestTorrent("old.iso", "https://tracker.example/announce"),
			Paused:   true,
		})
		if err != nil {
			t.Fatalf("AddTorrent: %v", err)
		}
		if _, err := eng.Tasks().RenamePath(ctx, added.ID, engine.RenamePathRequest{
			OldPath: "old.iso", NewPath: "../escape.iso",
		}); !errors.Is(err, engine.ErrInvalidPath) {
			t.Fatalf("traversal RenamePath err = %v, want ErrInvalidPath", err)
		}
		if _, err := eng.Tasks().RenamePath(ctx, added.ID, engine.RenamePathRequest{
			OldPath: "missing.iso", NewPath: "new.iso",
		}); !errors.Is(err, engine.ErrNotFound) {
			t.Fatalf("missing path RenamePath err = %v, want ErrNotFound", err)
		}

		renamed, err := eng.Tasks().RenamePath(ctx, added.ID, engine.RenamePathRequest{
			OldPath: added.Files[0].RelPath.SlashPath(),
			NewPath: "isos/ubuntu.iso",
		})
		if err != nil {
			t.Fatalf("RenamePath: %v", err)
		}
		if renamed.Files[0].RelPath.SlashPath() != "isos/ubuntu.iso" {
			t.Fatalf("RelPath = %q, want isos/ubuntu.iso", renamed.Files[0].RelPath.SlashPath())
		}

		if err := eng.Close(ctx); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if _, err := eng.Tasks().RenamePath(ctx, added.ID, engine.RenamePathRequest{OldPath: "a", NewPath: "b"}); !errors.Is(err, engine.ErrEngineClosed) {
			t.Fatalf("closed RenamePath err = %v, want ErrEngineClosed", err)
		}
	})
}
