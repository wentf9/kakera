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
		gid1, _ := task.GIDFromTaskID(task.TaskID(1))
		missingGID, _ := task.GIDFromTaskID(task.TaskID(999))
		if _, err := zeroFacade.Rename(ctx, gid1, "x"); !errors.Is(err, engine.ErrEngineClosed) {
			t.Fatalf("zero facade Rename err = %v, want ErrEngineClosed", err)
		}

		h := newTestHarness(t, 4280)
		eng, err := engine.New(h.baseConfig())
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer func() { _ = eng.Close(context.Background()) }()

		var zeroGID task.GID
		if _, err := eng.Tasks().Rename(ctx, zeroGID, "x"); !errors.Is(err, engine.ErrInvalidGID) {
			t.Fatalf("empty gid Rename err = %v, want ErrInvalidGID", err)
		}
		if _, err := eng.Tasks().Rename(ctx, missingGID, "x"); !errors.Is(err, engine.ErrNotFound) {
			t.Fatalf("missing gid Rename err = %v, want ErrNotFound", err)
		}

		added, err := eng.Tasks().AddURI(ctx, engine.AddURIRequest{
			URIs:   []string{"https://example.com/archive.tar.gz"},
			Paused: true,
		})
		if err != nil {
			t.Fatalf("AddURI: %v", err)
		}
		if _, err := eng.Tasks().Rename(ctx, added.GID, "bad\nname"); !errors.Is(err, engine.ErrInvalidOption) {
			t.Fatalf("bad name Rename err = %v, want ErrInvalidOption", err)
		}

		renamed, err := eng.Tasks().Rename(ctx, added.GID, "  Linux ISO 2026  ")
		if err != nil {
			t.Fatalf("Rename: %v", err)
		}
		if renamed.Name != "Linux ISO 2026" {
			t.Fatalf("renamed.Name = %q, want %q", renamed.Name, "Linux ISO 2026")
		}
		fetched, err := eng.Tasks().Get(ctx, added.GID)
		if err != nil || fetched.Name != "Linux ISO 2026" {
			t.Fatalf("Get after Rename = %+v err=%v", fetched, err)
		}

		if err := eng.Close(ctx); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if _, err := eng.Tasks().Rename(ctx, added.GID, "after close"); !errors.Is(err, engine.ErrEngineClosed) {
			t.Fatalf("closed Rename err = %v, want ErrEngineClosed", err)
		}
	})
}

func TestTasksFacade_MoveLocation(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()

		var zeroFacade engine.TasksFacade
		gid1, _ := task.GIDFromTaskID(task.TaskID(1))
		if _, err := zeroFacade.MoveLocation(ctx, gid1, engine.MoveLocationRequest{Dir: "/mnt/new"}); !errors.Is(err, engine.ErrEngineClosed) {
			t.Fatalf("zero facade MoveLocation err = %v, want ErrEngineClosed", err)
		}

		h := newTestHarness(t, 4281)
		eng, err := engine.New(h.baseConfig())
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer func() { _ = eng.Close(context.Background()) }()

		var zeroGID task.GID
		if _, err := eng.Tasks().MoveLocation(ctx, zeroGID, engine.MoveLocationRequest{Dir: "/mnt/new"}); !errors.Is(err, engine.ErrInvalidGID) {
			t.Fatalf("empty gid MoveLocation err = %v, want ErrInvalidGID", err)
		}

		added, err := eng.Tasks().AddURI(ctx, engine.AddURIRequest{
			URIs:   []string{"https://example.com/release.iso"},
			Paused: true,
		})
		if err != nil {
			t.Fatalf("AddURI: %v", err)
		}
		if _, err := eng.Tasks().MoveLocation(ctx, added.GID, engine.MoveLocationRequest{Dir: "relative/bad"}); !errors.Is(err, engine.ErrInvalidPath) {
			t.Fatalf("invalid path MoveLocation err = %v, want ErrInvalidPath", err)
		}

		moved, err := eng.Tasks().MoveLocation(ctx, added.GID, engine.MoveLocationRequest{
			Dir:       "/mnt/moved-isos",
			MoveFiles: true,
		})
		if err != nil {
			t.Fatalf("MoveLocation: %v", err)
		}
		if moved.TargetDir.Raw() != "/mnt/moved-isos" {
			t.Fatalf("TargetDir = %q, want /mnt/moved-isos", moved.TargetDir.Raw())
		}
		if raw, ok := moved.Options.Dir.Get(); !ok || raw != "/mnt/moved-isos" {
			t.Fatalf("Options.Dir = (%q, %v), want /mnt/moved-isos", raw, ok)
		}

		if err := eng.Close(ctx); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if _, err := eng.Tasks().MoveLocation(ctx, added.GID, engine.MoveLocationRequest{Dir: "/mnt/other"}); !errors.Is(err, engine.ErrEngineClosed) {
			t.Fatalf("closed MoveLocation err = %v, want ErrEngineClosed", err)
		}
	})
}

func TestTasksFacade_RenamePath(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()

		var zeroFacade engine.TasksFacade
		gid1, _ := task.GIDFromTaskID(task.TaskID(1))
		if _, err := zeroFacade.RenamePath(ctx, gid1, engine.RenamePathRequest{OldPath: "a", NewPath: "b"}); !errors.Is(err, engine.ErrEngineClosed) {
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

		var zeroGID task.GID
		if _, err := eng.Tasks().RenamePath(ctx, zeroGID, engine.RenamePathRequest{OldPath: "a", NewPath: "b"}); !errors.Is(err, engine.ErrInvalidGID) {
			t.Fatalf("empty gid RenamePath err = %v, want ErrInvalidGID", err)
		}

		added, err := eng.Tasks().AddTorrent(ctx, engine.AddTorrentRequest{
			MetaBlob: makeEngineTestTorrent("old.iso", "https://tracker.example/announce"),
			Paused:   true,
		})
		if err != nil {
			t.Fatalf("AddTorrent: %v", err)
		}
		if _, err := eng.Tasks().RenamePath(ctx, added.GID, engine.RenamePathRequest{
			OldPath: "old.iso", NewPath: "../escape.iso",
		}); !errors.Is(err, engine.ErrInvalidPath) {
			t.Fatalf("traversal RenamePath err = %v, want ErrInvalidPath", err)
		}
		if _, err := eng.Tasks().RenamePath(ctx, added.GID, engine.RenamePathRequest{
			OldPath: "missing.iso", NewPath: "new.iso",
		}); !errors.Is(err, engine.ErrNotFound) {
			t.Fatalf("missing path RenamePath err = %v, want ErrNotFound", err)
		}

		renamed, err := eng.Tasks().RenamePath(ctx, added.GID, engine.RenamePathRequest{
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
		if _, err := eng.Tasks().RenamePath(ctx, added.GID, engine.RenamePathRequest{OldPath: "a", NewPath: "b"}); !errors.Is(err, engine.ErrEngineClosed) {
			t.Fatalf("closed RenamePath err = %v, want ErrEngineClosed", err)
		}
	})
}
