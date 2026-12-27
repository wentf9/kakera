package sqlite_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/core/ports/tck"
	"github.com/wentf9/kakera/internal/host/storage/sqlite"
)

func TestSQLiteTaskRepoTCK(t *testing.T) {
	tck.RunTaskRepoSuite(t, func(t *testing.T) ports.TaskRepo {
		t.Helper()
		stateDir, err := osfs.ResolveLocalDir(filepath.Join(t.TempDir(), "state"))
		if err != nil {
			t.Fatalf("ResolveLocalDir: %v", err)
		}
		store, err := sqlite.Open(context.Background(), sqlite.Config{
			FS:     osfs.NewScopedFS(),
			Dir:    stateDir,
			Flavor: pathalg.LocalPathFlavorPOSIX,
		})
		if err != nil {
			t.Fatalf("sqlite.Open: %v", err)
		}
		return store
	})
}
