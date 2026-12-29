package engine

import (
	"errors"
	"fmt"
	"io/fs"

	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine/internal/assembly"
	"github.com/wentf9/kakera/core/events"
	"github.com/wentf9/kakera/core/internal/foundation/limiter"
	"github.com/wentf9/kakera/core/internal/rangesteal"
	"github.com/wentf9/kakera/core/internal/scheduler"
	"github.com/wentf9/kakera/core/ports"
)

// Exported Err* sentinels are frozen and AST-scanned for exhaustive mapping by inbound entry adapters (aria2rpc, api).
var (
	ErrNotFound            = errors.New("engine: not found")
	ErrDuplicateTask       = errors.New("engine: duplicate task")
	ErrCategoryExists      = errors.New("engine: category already exists")
	ErrInvalidURI          = errors.New("engine: invalid uri")
	ErrInvalidPath         = errors.New("engine: invalid path")
	ErrInvalidOption       = errors.New("engine: invalid option")
	ErrInvalidTaskID       = errors.New("engine: invalid task id")
	ErrInvalidChecksum     = errors.New("engine: invalid checksum")
	ErrInvalidConfig       = errors.New("engine: invalid config")
	ErrIllegalState        = errors.New("engine: illegal state")
	ErrNotInterruptible    = errors.New("engine: operation not interruptible")
	ErrInsufficientSpace   = errors.New("engine: insufficient disk space")
	ErrPermissionDenied    = errors.New("engine: permission denied")
	ErrChecksumMismatch    = errors.New("engine: checksum mismatch")
	ErrFileConflict        = errors.New("engine: destination file conflict")
	ErrSourceChanged       = errors.New("engine: remote source changed")
	ErrLinkExpired         = errors.New("engine: remote link expired")
	ErrRemoteFatal         = errors.New("engine: fatal remote error")
	ErrRemoteTransient     = errors.New("engine: transient remote error")
	ErrUnsupportedProtocol = errors.New("engine: unsupported protocol")
	ErrEngineClosed        = errors.New("engine: closed")
)

func wrapSentinel(sentinel, err error) error {
	if errors.Is(err, sentinel) {
		return err
	}
	return fmt.Errorf("%w: %w", sentinel, err)
}

// mapError enforces strict precedence (closed > config > specific > remote > task/path > option) so ErrEngineClosed and narrower sentinels win on wrapped/joined errors.
func mapError(err error) error {
	if err == nil {
		return nil
	}
	if mapped, ok := mapClosedError(err); ok {
		return mapped
	}
	if mapped, ok := mapConfigError(err); ok {
		return mapped
	}
	if mapped, ok := mapSpecificError(err); ok {
		return mapped
	}
	if mapped, ok := mapRemoteError(err); ok {
		return mapped
	}
	if mapped, ok := mapTaskAndPathError(err); ok {
		return mapped
	}
	if mapped, ok := mapOptionError(err); ok {
		return mapped
	}
	return err
}

func mapClosedError(err error) (error, bool) {
	if errors.Is(err, ErrEngineClosed) {
		return err, true
	}
	if errors.Is(err, assembly.ErrClosed) ||
		errors.Is(err, assembly.ErrNotInitialized) ||
		errors.Is(err, scheduler.ErrSchedulerClosed) ||
		errors.Is(err, events.ErrBusClosed) ||
		errors.Is(err, events.ErrStreamClosed) ||
		errors.Is(err, events.ErrBusNotInitialized) ||
		errors.Is(err, events.ErrStreamNotInitialized) ||
		errors.Is(err, rangesteal.ErrSessionClosed) {
		return wrapSentinel(ErrEngineClosed, err), true
	}
	return nil, false
}

func mapSpecificError(err error) (error, bool) {
	switch {
	case errors.Is(err, ErrInvalidChecksum), errors.Is(err, option.ErrInvalidChecksum):
		return wrapSentinel(ErrInvalidChecksum, err), true
	case errors.Is(err, ErrInvalidTaskID), errors.Is(err, task.ErrInvalidTaskID), errors.Is(err, events.ErrInvalidTaskID):
		return wrapSentinel(ErrInvalidTaskID, err), true
	case errors.Is(err, ErrNotInterruptible), errors.Is(err, scheduler.ErrNotInterruptible), errors.Is(err, fsm.ErrNotInterruptible):
		return wrapSentinel(ErrNotInterruptible, err), true
	case errors.Is(err, ErrChecksumMismatch), errors.Is(err, scheduler.ErrChecksumMismatch), errors.Is(err, ports.ErrChecksumMismatch):
		return wrapSentinel(ErrChecksumMismatch, err), true
	case errors.Is(err, ErrInsufficientSpace), errors.Is(err, scheduler.ErrInsufficientSpace), errors.Is(err, ports.ErrInsufficientSpace):
		return wrapSentinel(ErrInsufficientSpace, err), true
	case errors.Is(err, ErrPermissionDenied), errors.Is(err, ports.ErrReadOnly), errors.Is(err, fs.ErrPermission):
		return wrapSentinel(ErrPermissionDenied, err), true
	case errors.Is(err, ErrFileConflict), errors.Is(err, scheduler.ErrFileConflict), errors.Is(err, ports.ErrAlreadyExists):
		return wrapSentinel(ErrFileConflict, err), true
	default:
		return nil, false
	}
}

func mapRemoteError(err error) (error, bool) {
	switch {
	case errors.Is(err, ErrSourceChanged), errors.Is(err, ports.ErrSourceChanged):
		return wrapSentinel(ErrSourceChanged, err), true
	case errors.Is(err, ErrLinkExpired), errors.Is(err, ports.ErrLinkExpired):
		return wrapSentinel(ErrLinkExpired, err), true
	case errors.Is(err, ErrRemoteFatal), errors.Is(err, ports.ErrFatalRemote):
		return wrapSentinel(ErrRemoteFatal, err), true
	case errors.Is(err, ErrRemoteTransient), errors.Is(err, ports.ErrTransientRemote):
		return wrapSentinel(ErrRemoteTransient, err), true
	default:
		return nil, false
	}
}

func mapTaskAndPathError(err error) (error, bool) {
	switch {
	case errors.Is(err, ErrUnsupportedProtocol), errors.Is(err, scheduler.ErrUnsupportedProtocol),
		errors.Is(err, task.ErrInvalidProtocol), errors.Is(err, task.ErrUnsupportedProtocol):
		return wrapSentinel(ErrUnsupportedProtocol, err), true
	case errors.Is(err, ErrInvalidURI), errors.Is(err, scheduler.ErrInvalidURI),
		errors.Is(err, task.ErrInvalidURI), errors.Is(err, rangesteal.ErrUnsupportedURI):
		return wrapSentinel(ErrInvalidURI, err), true
	case errors.Is(err, ErrInvalidPath), errors.Is(err, scheduler.ErrInvalidPath), isPathAlgError(err),
		errors.Is(err, ports.ErrPathEscape), errors.Is(err, ports.ErrFlavorMismatch):
		return wrapSentinel(ErrInvalidPath, err), true
	case errors.Is(err, ErrDuplicateTask), errors.Is(err, scheduler.ErrDuplicateTask), errors.Is(err, ports.ErrDuplicateTask):
		return wrapSentinel(ErrDuplicateTask, err), true
	case errors.Is(err, ErrCategoryExists), errors.Is(err, scheduler.ErrCategoryExists), errors.Is(err, ports.ErrCategoryExists):
		return wrapSentinel(ErrCategoryExists, err), true
	case errors.Is(err, ErrNotFound), errors.Is(err, scheduler.ErrNotFound), errors.Is(err, ports.ErrNotFound):
		return wrapSentinel(ErrNotFound, err), true
	case errors.Is(err, ErrIllegalState), errors.Is(err, scheduler.ErrIllegalState), isFSMIllegalError(err),
		errors.Is(err, events.ErrBusSubscriberLimit):
		return wrapSentinel(ErrIllegalState, err), true
	default:
		return nil, false
	}
}

func mapConfigError(err error) (error, bool) {
	if errors.Is(err, ErrInvalidConfig) ||
		errors.Is(err, scheduler.ErrInvalidConfig) ||
		errors.Is(err, rangesteal.ErrInvalidConfig) ||
		errors.Is(err, events.ErrInvalidBusConfig) ||
		errors.Is(err, events.ErrInvalidStreamConfig) ||
		errors.Is(err, assembly.ErrNilContext) ||
		errors.Is(err, events.ErrNilContext) ||
		isLimiterConfigError(err) {
		return wrapSentinel(ErrInvalidConfig, err), true
	}
	return nil, false
}

func mapOptionError(err error) (error, bool) {
	if errors.Is(err, ErrInvalidOption) ||
		errors.Is(err, scheduler.ErrInvalidOption) ||
		isOptionError(err) ||
		isTaskModelError(err) ||
		errors.Is(err, ports.ErrInvalidArgument) {
		return wrapSentinel(ErrInvalidOption, err), true
	}
	return nil, false
}

func isPathAlgError(err error) bool {
	return errors.Is(err, pathalg.ErrInvalidFlavor) ||
		errors.Is(err, pathalg.ErrEmptyPath) ||
		errors.Is(err, pathalg.ErrInvalidUTF8) ||
		errors.Is(err, pathalg.ErrContainsNUL) ||
		errors.Is(err, pathalg.ErrNotAbsolute) ||
		errors.Is(err, pathalg.ErrInvalidDir) ||
		errors.Is(err, pathalg.ErrPathTraversal) ||
		errors.Is(err, pathalg.ErrInvalidComponent) ||
		errors.Is(err, pathalg.ErrReservedName) ||
		errors.Is(err, pathalg.ErrComponentTooLong) ||
		errors.Is(err, pathalg.ErrInvalidConflictAttempt) ||
		errors.Is(err, pathalg.ErrInvalidSuffix)
}

func isFSMIllegalError(err error) bool {
	return errors.Is(err, fsm.ErrIllegalTransition) ||
		errors.Is(err, fsm.ErrAlreadyPaused) ||
		errors.Is(err, fsm.ErrTerminalState) ||
		errors.Is(err, fsm.ErrInvalidState) ||
		errors.Is(err, fsm.ErrInvalidInput)
}

func isLimiterConfigError(err error) bool {
	return errors.Is(err, limiter.ErrNilClock) ||
		errors.Is(err, limiter.ErrInvalidLimit) ||
		errors.Is(err, limiter.ErrInvalidBurst) ||
		errors.Is(err, limiter.ErrBucketNotInitialized) ||
		errors.Is(err, limiter.ErrNilBucket)
}

func isOptionError(err error) bool {
	return errors.Is(err, option.ErrInvalidOption) ||
		errors.Is(err, option.ErrInvalidByteRate) ||
		errors.Is(err, option.ErrInvalidByteSize) ||
		errors.Is(err, option.ErrInvalidFileSelection) ||
		errors.Is(err, option.ErrInvalidSeedTime) ||
		errors.Is(err, option.ErrInvalidProxyOverride)
}

func isTaskModelError(err error) bool {
	return errors.Is(err, task.ErrInvalidTask) ||
		errors.Is(err, task.ErrInvalidInfoHash) ||
		errors.Is(err, task.ErrInvalidTorrent) ||
		errors.Is(err, task.ErrInvalidMetalink) ||
		errors.Is(err, task.ErrInvalidTaskState) ||
		errors.Is(err, task.ErrInvalidErrorKind) ||
		errors.Is(err, task.ErrInvalidFinalizingPhase) ||
		errors.Is(err, task.ErrInvalidCategoryName) ||
		errors.Is(err, task.ErrInvalidTagName) ||
		errors.Is(err, task.ErrTooManyTags)
}
