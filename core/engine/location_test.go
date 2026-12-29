package engine_test

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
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

		assertMoveLocationResumeFlow(t, ctx, eng, added.ID)

		if err := eng.Close(ctx); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if _, err := eng.Tasks().MoveLocation(ctx, added.ID, engine.MoveLocationRequest{Dir: "/mnt/other"}); !errors.Is(err, engine.ErrEngineClosed) {
			t.Fatalf("closed MoveLocation err = %v, want ErrEngineClosed", err)
		}
	})
}

func assertMoveLocationResumeFlow(t *testing.T, ctx context.Context, eng *engine.Engine, id task.TaskID) {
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

	// Resume: true atomically moves and resumes a paused task.
	resumed, err := eng.Tasks().MoveLocation(ctx, id, engine.MoveLocationRequest{
		Dir:       "/mnt/moved-and-resumed",
		MoveFiles: false,
		Resume:    true,
	})
	if err != nil {
		t.Fatalf("MoveLocation(Resume=true): %v", err)
	}
	if resumed.TargetDir.Raw() != "/mnt/moved-and-resumed" {
		t.Fatalf("resumed TargetDir = %q, want /mnt/moved-and-resumed", resumed.TargetDir.Raw())
	}
	if resumed.State == task.StatePaused {
		t.Fatalf("expected Resume=true to transition out of paused, got %v", resumed.State)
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
