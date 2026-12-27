package task_test

import (
	"errors"
	"testing"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
)

func mustFileDest(t *testing.T, raw string) pathalg.LocalRootedDest {
	t.Helper()
	d, err := pathalg.ParseLocalRootedDestFor(raw, pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestTaskFileValidate_PriorityBounds(t *testing.T) {
	defer goleak.VerifyNone(t)

	if task.FilePriorityMaxAllowed != task.FilePriorityHighest || task.FilePriorityHighest != 2 {
		t.Fatalf("FilePriorityMaxAllowed = %d, FilePriorityHighest = %d, want 2", task.FilePriorityMaxAllowed, task.FilePriorityHighest)
	}
	dest := mustFileDest(t, "a.bin")
	for _, prio := range []int{task.FilePriorityMinAllowed, 0, 1, task.FilePriorityMaxAllowed} {
		f := task.TaskFile{Index: 0, RelPath: dest, Length: 100, Selected: true, Priority: prio}
		if err := f.Validate(); err != nil {
			t.Errorf("priority %d unexpectedly failed Validate: %v", prio, err)
		}
	}
	for _, prio := range []int{task.FilePriorityMinAllowed - 1, 3, task.FilePriorityMaxAllowed + 1} {
		f := task.TaskFile{Index: 0, RelPath: dest, Length: 100, Selected: true, Priority: prio}
		if err := f.Validate(); !errors.Is(err, task.ErrInvalidTask) {
			t.Errorf("priority %d err = %v, want ErrInvalidTask", prio, err)
		}
	}
	if err := (task.TaskFile{Index: -1, RelPath: dest, Length: 100, Selected: true}).Validate(); !errors.Is(err, task.ErrInvalidTask) {
		t.Errorf("negative file index err = %v, want ErrInvalidTask", err)
	}
}

func TestApplyTaskFilePriorities(t *testing.T) {
	defer goleak.VerifyNone(t)

	files := []task.TaskFile{
		{Index: 0, RelPath: mustFileDest(t, "album/a.bin"), Length: 1024, CompletedLength: 512, Selected: true, Priority: 0},
		{Index: 1, RelPath: mustFileDest(t, "album/.pad/64"), Length: 64, CompletedLength: 0, Selected: false, Priority: 0},
		{Index: 2, RelPath: mustFileDest(t, "album/b.bin"), Length: 2048, CompletedLength: 0, Selected: false, Priority: 1},
	}
	meta := &task.TorrentMeta{
		Files: []task.TorrentFileMeta{
			{Path: []string{"album", "a.bin"}, Length: 1024},
			{Path: []string{"album", ".pad", "64"}, Length: 64, Padding: true},
			{Path: []string{"album", "b.bin"}, Length: 2048},
		},
	}

	got, err := task.ApplyTaskFilePriorities(files, meta, map[int]int{
		0: task.FilePriorityHighest,
		1: task.FilePriorityNormal,
		2: task.FilePriorityLow,
	})
	if err != nil {
		t.Fatalf("ApplyTaskFilePriorities: %v", err)
	}
	if got[0].Priority != task.FilePriorityHighest || got[1].Priority != task.FilePriorityNormal || got[2].Priority != task.FilePriorityLow {
		t.Fatalf("unexpected priorities: %+v", got)
	}
	if got[0].Selected != true || got[0].CompletedLength != 512 || got[2].Selected != false {
		t.Fatalf("unexpected mutation of Selected/CompletedLength: %+v", got)
	}
	if files[0].Priority != 0 || files[2].Priority != 1 {
		t.Fatalf("original slice was mutated: %+v", files)
	}

	cases := []struct {
		name    string
		files   []task.TaskFile
		updates map[int]int
	}{
		{name: "empty updates", files: files, updates: nil},
		{name: "negative index", files: files, updates: map[int]int{-1: 1}},
		{name: "index out of range", files: files, updates: map[int]int{3: 1}},
		{name: "priority below low", files: files, updates: map[int]int{0: -2}},
		{name: "priority above highest", files: files, updates: map[int]int{0: 3}},
		{name: "non-zero on padding file", files: files, updates: map[int]int{1: 1}},
		{
			name: "non-contiguous index",
			files: []task.TaskFile{
				{Index: 1, RelPath: mustFileDest(t, "x.bin"), Length: 10, Selected: true},
			},
			updates: map[int]int{0: 1},
		},
	}
	for _, tc := range cases {
		if _, err := task.ApplyTaskFilePriorities(tc.files, meta, tc.updates); !errors.Is(err, task.ErrInvalidTask) {
			t.Errorf("%s: err = %v, want ErrInvalidTask", tc.name, err)
		}
	}
}
