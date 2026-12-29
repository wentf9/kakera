package engine

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine/internal/assembly"
	"github.com/wentf9/kakera/core/events"
	"github.com/wentf9/kakera/core/internal/foundation/limiter"
	"github.com/wentf9/kakera/core/internal/rangesteal"
	"github.com/wentf9/kakera/core/internal/scheduler"
	"github.com/wentf9/kakera/core/internal/sim"
	"github.com/wentf9/kakera/core/ports"
	"go.uber.org/goleak"
)

func baseRollbackConfig(t *testing.T) Config {
	t.Helper()
	clk := sim.NewManualClock(time.Time{})
	rng := sim.NewSeededRand(101)
	fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
	repo := sim.NewSimTaskRepo()
	fetcher := sim.NewSimRangeFetcher(clk, rng)
	sinkFactory := sim.NewSimDiskSinkFactory(fs, sim.SimDiskSinkOptions{Clock: clk, Rand: rng})
	targetDir, err := pathalg.ParseLocalDirFor("/downloads", pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatalf("ParseLocalDirFor: %v", err)
	}
	return Config{
		Repo:             repo,
		FS:               fs,
		Clock:            clk,
		Entropy:          rng,
		DefaultTargetDir: targetDir,
		RangeFetcher:     fetcher,
		DiskSinkFactory:  sinkFactory,
	}
}

func runRollbackCase(t *testing.T, failStep string, expectStreamClosed bool) {
	t.Helper()
	var createdBus *events.SystemBus
	var createdStream *events.OperationStream

	factory := defaultInitFactory()
	factory.newBus = func(cfg events.SystemBusConfig) (*events.SystemBus, error) {
		b, err := events.NewSystemBus(cfg)
		createdBus = b
		return b, err
	}
	factory.newStream = func(cfg events.OperationStreamConfig) (*events.OperationStream, error) {
		if failStep == "stream" {
			return nil, events.ErrInvalidStreamConfig
		}
		s, err := events.NewOperationStream(cfg)
		createdStream = s
		return s, err
	}
	if failStep == "rangesteal" {
		factory.newRangeSteal = func(rangesteal.Config) (*rangesteal.Engine, error) {
			return nil, rangesteal.ErrInvalidConfig
		}
	}
	if failStep == "scheduler" {
		factory.newScheduler = func(scheduler.Config) (*scheduler.Scheduler, error) {
			return nil, scheduler.ErrInvalidConfig
		}
	}

	eng, err := newWithFactory(baseRollbackConfig(t), factory)
	if !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("newWithFactory(%s) err = %v, want ErrInvalidConfig", failStep, err)
	}
	if eng != nil {
		t.Fatalf("newWithFactory(%s) returned non-nil engine", failStep)
	}
	if createdBus == nil || !createdBus.IsClosed() {
		t.Fatalf("rollback(%s) must close SystemBus", failStep)
	}
	if expectStreamClosed && (createdStream == nil || !createdStream.IsClosed()) {
		t.Fatalf("rollback(%s) must close OperationStream", failStep)
	}
}

func TestNew_PartialInitRollback(t *testing.T) {
	defer goleak.VerifyNone(t)

	t.Run("stream failure closes bus", func(t *testing.T) {
		runRollbackCase(t, "stream", false)
	})
	t.Run("rangesteal failure closes stream and bus", func(t *testing.T) {
		runRollbackCase(t, "rangesteal", true)
	})
	t.Run("scheduler failure closes stream and bus", func(t *testing.T) {
		runRollbackCase(t, "scheduler", true)
	})
	t.Run("invalid part suffix triggers rollback cleanly via public New", func(t *testing.T) {
		cfg := baseRollbackConfig(t)
		cfg.PartSuffix = "/bad/suffix"
		eng, err := New(cfg)
		if !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("New with invalid PartSuffix = %v, want ErrInvalidConfig", err)
		}
		if eng != nil {
			t.Fatal("expected nil engine")
		}
	})
}

func TestMapError_AllSentinelsAndPrecedence(t *testing.T) {
	cases := []struct {
		name string
		in   error
		want error
	}{
		{name: "not found scheduler", in: scheduler.ErrNotFound, want: ErrNotFound},
		{name: "not found ports", in: ports.ErrNotFound, want: ErrNotFound},
		{name: "duplicate task", in: scheduler.ErrDuplicateTask, want: ErrDuplicateTask},
		{name: "category exists scheduler", in: scheduler.ErrCategoryExists, want: ErrCategoryExists},
		{name: "category exists ports", in: ports.ErrCategoryExists, want: ErrCategoryExists},
		{name: "invalid category name", in: task.ErrInvalidCategoryName, want: ErrInvalidOption},
		{name: "invalid tag name", in: task.ErrInvalidTagName, want: ErrInvalidOption},
		{name: "too many tags", in: task.ErrTooManyTags, want: ErrInvalidOption},
		{name: "invalid uri", in: scheduler.ErrInvalidURI, want: ErrInvalidURI},
		{name: "invalid uri task", in: task.ErrInvalidURI, want: ErrInvalidURI},
		{name: "unsupported http uri", in: rangesteal.ErrUnsupportedURI, want: ErrInvalidURI},
		{name: "invalid path scheduler", in: scheduler.ErrInvalidPath, want: ErrInvalidPath},
		{name: "invalid path pathalg", in: pathalg.ErrPathTraversal, want: ErrInvalidPath},
		{name: "invalid path escape", in: ports.ErrPathEscape, want: ErrInvalidPath},
		{name: "invalid option", in: scheduler.ErrInvalidOption, want: ErrInvalidOption},
		{name: "invalid seed time", in: option.ErrInvalidSeedTime, want: ErrInvalidOption},
		{name: "invalid proxy override", in: option.ErrInvalidProxyOverride, want: ErrInvalidOption},
		{name: "invalid error kind", in: task.ErrInvalidErrorKind, want: ErrInvalidOption},
		{name: "invalid task id", in: task.ErrInvalidTaskID, want: ErrInvalidTaskID},
		{name: "invalid task id events", in: events.ErrInvalidTaskID, want: ErrInvalidTaskID},
		{name: "invalid checksum", in: option.ErrInvalidChecksum, want: ErrInvalidChecksum},
		{name: "checksum precedence over option", in: fmt.Errorf("%w: %w", scheduler.ErrInvalidOption, option.ErrInvalidChecksum), want: ErrInvalidChecksum},
		{name: "task id precedence over not found", in: fmt.Errorf("%w: %w", scheduler.ErrNotFound, task.ErrInvalidTaskID), want: ErrInvalidTaskID},
		{name: "task id precedence over option", in: fmt.Errorf("%w: %w", scheduler.ErrInvalidOption, task.ErrInvalidTaskID), want: ErrInvalidTaskID},
		{name: "invalid config scheduler", in: scheduler.ErrInvalidConfig, want: ErrInvalidConfig},
		{name: "invalid config limiter", in: limiter.ErrInvalidLimit, want: ErrInvalidConfig},
		{name: "invalid config overrides nested pathalg", in: fmt.Errorf("%w: %w", rangesteal.ErrInvalidConfig, pathalg.ErrInvalidComponent), want: ErrInvalidConfig},
		{name: "nil context assembly", in: assembly.ErrNilContext, want: ErrInvalidConfig},
		{name: "illegal state", in: scheduler.ErrIllegalState, want: ErrIllegalState},
		{name: "illegal state fsm", in: fsm.ErrAlreadyPaused, want: ErrIllegalState},
		{name: "subscriber limit", in: events.ErrBusSubscriberLimit, want: ErrIllegalState},
		{name: "not interruptible", in: scheduler.ErrNotInterruptible, want: ErrNotInterruptible},
		{name: "not interruptible precedence over illegal", in: fmt.Errorf("%w: %w", scheduler.ErrIllegalState, fsm.ErrNotInterruptible), want: ErrNotInterruptible},
		{name: "insufficient space", in: ports.ErrInsufficientSpace, want: ErrInsufficientSpace},
		{name: "permission denied sentinel", in: ErrPermissionDenied, want: ErrPermissionDenied},
		{name: "permission denied fs", in: fs.ErrPermission, want: ErrPermissionDenied},
		{name: "permission denied wrapped fs", in: fmt.Errorf("open /mnt/ro: %w", fs.ErrPermission), want: ErrPermissionDenied},
		{name: "read-only ports", in: ports.ErrReadOnly, want: ErrPermissionDenied},
		{name: "read-only wrapped ports", in: fmt.Errorf("mkdir /mnt/ro: %w", ports.ErrReadOnly), want: ErrPermissionDenied},
		{name: "permission denied precedence over option", in: fmt.Errorf("%w: %w", ports.ErrInvalidArgument, fs.ErrPermission), want: ErrPermissionDenied},
		{name: "engine closed overrides permission denied", in: errors.Join(ErrEngineClosed, ports.ErrReadOnly), want: ErrEngineClosed},
		{name: "checksum mismatch", in: scheduler.ErrChecksumMismatch, want: ErrChecksumMismatch},
		{name: "file conflict", in: scheduler.ErrFileConflict, want: ErrFileConflict},
		{name: "source changed", in: ports.ErrSourceChanged, want: ErrSourceChanged},
		{name: "link expired", in: ports.ErrLinkExpired, want: ErrLinkExpired},
		{name: "remote fatal", in: ports.ErrFatalRemote, want: ErrRemoteFatal},
		{name: "remote transient", in: ports.ErrTransientRemote, want: ErrRemoteTransient},
		{name: "unsupported protocol", in: scheduler.ErrUnsupportedProtocol, want: ErrUnsupportedProtocol},
		{name: "unsupported protocol task", in: task.ErrUnsupportedProtocol, want: ErrUnsupportedProtocol},
		{name: "engine closed assembly", in: assembly.ErrClosed, want: ErrEngineClosed},
		{name: "engine closed scheduler", in: scheduler.ErrSchedulerClosed, want: ErrEngineClosed},
		{name: "engine closed overrides canceled", in: errors.Join(context.Canceled, ErrEngineClosed), want: ErrEngineClosed},
		{name: "scheduler closed overrides deadline", in: errors.Join(context.DeadlineExceeded, scheduler.ErrSchedulerClosed), want: ErrEngineClosed},
		{name: "plain canceled preserved", in: context.Canceled, want: context.Canceled},
		{name: "plain deadline preserved", in: context.DeadlineExceeded, want: context.DeadlineExceeded},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := mapError(tc.in)
			if !errors.Is(got, tc.want) {
				t.Fatalf("mapError(%v) = %v, want errors.Is(_, %v)", tc.in, got, tc.want)
			}
		})
	}
	if mapError(nil) != nil {
		t.Fatal("mapError(nil) must return nil")
	}
}

func TestFrozenSentinelExportInventory(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "errors.go", nil, 0)
	if err != nil {
		t.Fatalf("parse errors.go: %v", err)
	}
	var exported []string
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.VAR {
			continue
		}
		for _, spec := range gen.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for _, name := range vs.Names {
				if strings.HasPrefix(name.Name, "Err") {
					exported = append(exported, name.Name)
				}
			}
		}
	}
	want := []string{
		"ErrCategoryExists",
		"ErrChecksumMismatch",
		"ErrDuplicateTask",
		"ErrEngineClosed",
		"ErrFileConflict",
		"ErrIllegalState",
		"ErrInsufficientSpace",
		"ErrInvalidChecksum",
		"ErrInvalidConfig",
		"ErrInvalidOption",
		"ErrInvalidPath",
		"ErrInvalidTaskID",
		"ErrInvalidURI",
		"ErrLinkExpired",
		"ErrNotFound",
		"ErrNotInterruptible",
		"ErrPermissionDenied",
		"ErrRemoteFatal",
		"ErrRemoteTransient",
		"ErrSourceChanged",
		"ErrUnsupportedProtocol",
	}
	slices.Sort(exported)
	if !slices.Equal(exported, want) {
		t.Fatalf("exported sentinels in errors.go = %v, want %v", exported, want)
	}
}
