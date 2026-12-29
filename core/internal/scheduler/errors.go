package scheduler

import (
	"context"
	"errors"
	"fmt"
	"io/fs"

	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

var (
	ErrNotFound            = errors.New("scheduler: task not found")
	ErrDuplicateTask       = errors.New("scheduler: duplicate task")
	ErrCategoryExists      = errors.New("scheduler: category already exists")
	ErrInvalidURI          = errors.New("scheduler: invalid uri")
	ErrInvalidPath         = errors.New("scheduler: invalid path")
	ErrInvalidOption       = errors.New("scheduler: invalid option")
	ErrUnsupportedProtocol = errors.New("scheduler: unsupported protocol")
	ErrIllegalState        = errors.New("scheduler: illegal task state")
	ErrNotInterruptible    = errors.New("scheduler: task finalization is not interruptible")
	ErrChecksumMismatch    = errors.New("scheduler: checksum mismatch")
	ErrSchedulerClosed     = errors.New("scheduler: closed")
	ErrInvalidConfig       = errors.New("scheduler: invalid config")
	ErrFileConflict        = errors.New("scheduler: destination file already exists")
	ErrInsufficientSpace   = errors.New("scheduler: insufficient disk space")
)

func mapRepoErr(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, ports.ErrNotFound):
		return fmt.Errorf("%w: %w", ErrNotFound, err)
	case errors.Is(err, ports.ErrDuplicateTask):
		return fmt.Errorf("%w: %w", ErrDuplicateTask, err)
	case errors.Is(err, ports.ErrCategoryExists):
		return fmt.Errorf("%w: %w", ErrCategoryExists, err)
	case errors.Is(err, ports.ErrInsufficientSpace):
		return fmt.Errorf("%w: %w", ErrInsufficientSpace, err)
	default:
		return err
	}
}

func mapFSMErr(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, fsm.ErrNotInterruptible):
		return fmt.Errorf("%w: %w", ErrNotInterruptible, err)
	case errors.Is(err, fsm.ErrIllegalTransition),
		errors.Is(err, fsm.ErrAlreadyPaused),
		errors.Is(err, fsm.ErrTerminalState),
		errors.Is(err, fsm.ErrInvalidState):
		return fmt.Errorf("%w: %w", ErrIllegalState, err)
	default:
		return err
	}
}

func isPathDomainErr(err error) bool {
	return errors.Is(err, pathalg.ErrEmptyPath) ||
		errors.Is(err, pathalg.ErrInvalidFlavor) ||
		errors.Is(err, pathalg.ErrInvalidUTF8) ||
		errors.Is(err, pathalg.ErrContainsNUL) ||
		errors.Is(err, pathalg.ErrPathTraversal) ||
		errors.Is(err, pathalg.ErrInvalidComponent) ||
		errors.Is(err, pathalg.ErrComponentTooLong) ||
		errors.Is(err, pathalg.ErrReservedName) ||
		errors.Is(err, pathalg.ErrNotAbsolute) ||
		errors.Is(err, pathalg.ErrInvalidDir) ||
		errors.Is(err, pathalg.ErrInvalidSuffix) ||
		errors.Is(err, ports.ErrPathEscape) ||
		errors.Is(err, ports.ErrFlavorMismatch)
}

func mapPathErr(err error) error {
	if err == nil || errors.Is(err, ErrInvalidPath) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrInvalidPath, err)
}

func isOptionDomainErr(err error) bool {
	return errors.Is(err, option.ErrInvalidOption) ||
		errors.Is(err, option.ErrInvalidByteRate) ||
		errors.Is(err, option.ErrInvalidByteSize) ||
		errors.Is(err, option.ErrInvalidChecksum) ||
		errors.Is(err, option.ErrInvalidFileSelection) ||
		errors.Is(err, option.ErrInvalidSeedTime) ||
		errors.Is(err, option.ErrInvalidProxyOverride)
}

func mapOptionErr(err error) error {
	if err == nil || errors.Is(err, ErrInvalidOption) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrInvalidOption, err)
}

func mapTaskErr(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, ErrInvalidURI),
		errors.Is(err, ErrUnsupportedProtocol),
		errors.Is(err, ErrInvalidPath),
		errors.Is(err, ErrInvalidOption):
		return err
	case errors.Is(err, task.ErrInvalidURI):
		return fmt.Errorf("%w: %w", ErrInvalidURI, err)
	case errors.Is(err, task.ErrUnsupportedProtocol):
		return fmt.Errorf("%w: %w", ErrUnsupportedProtocol, err)
	case isPathDomainErr(err):
		return mapPathErr(err)
	case isOptionDomainErr(err):
		return mapOptionErr(err)
	case errors.Is(err, task.ErrInvalidTaskID),
		errors.Is(err, task.ErrInvalidTask),
		errors.Is(err, task.ErrInvalidTaskState),
		errors.Is(err, task.ErrInvalidFinalizingPhase),
		errors.Is(err, task.ErrInvalidProtocol),
		errors.Is(err, task.ErrInvalidErrorKind),
		errors.Is(err, task.ErrInvalidInfoHash),
		errors.Is(err, task.ErrInvalidTorrent),
		errors.Is(err, task.ErrInvalidMetalink),
		errors.Is(err, task.ErrInvalidCategoryName),
		errors.Is(err, task.ErrInvalidTagName),
		errors.Is(err, task.ErrTooManyTags):
		return fmt.Errorf("%w: %w", ErrInvalidOption, err)
	default:
		return err
	}
}

func errorKindFromErr(err error) task.ErrorKind {
	switch {
	case err == nil:
		return task.ErrorUnknown
	case errors.Is(err, ErrChecksumMismatch), errors.Is(err, ports.ErrChecksumMismatch):
		return task.ErrorChecksumMismatch
	case errors.Is(err, ErrInsufficientSpace), errors.Is(err, ports.ErrInsufficientSpace):
		return task.ErrorInsufficientSpace
	case errors.Is(err, ErrFileConflict), errors.Is(err, ports.ErrAlreadyExists):
		return task.ErrorFileConflict
	case errors.Is(err, ErrNotFound), errors.Is(err, ports.ErrNotFound):
		return task.ErrorNotFound
	case errors.Is(err, ports.ErrLinkExpired):
		return task.ErrorAuthFailed
	case errors.Is(err, ports.ErrSourceChanged):
		return task.ErrorSourceChanged
	case errors.Is(err, ports.ErrUnsupportedRange):
		return task.ErrorProtocol
	case errors.Is(err, ports.ErrFatalRemote):
		return task.ErrorRemoteFatal
	case errors.Is(err, ports.ErrTransientRemote), errors.Is(err, ports.ErrFetcherClosed):
		return task.ErrorNetwork
	case errors.Is(err, context.Canceled):
		return task.ErrorCanceled
	case errors.Is(err, context.DeadlineExceeded):
		return task.ErrorTimeout
	case errors.Is(err, ErrInvalidOption),
		errors.Is(err, ErrInvalidURI),
		errors.Is(err, ErrUnsupportedProtocol),
		errors.Is(err, ErrInvalidConfig),
		errors.Is(err, ErrInvalidPath),
		errors.Is(err, ports.ErrInvalidArgument),
		errors.Is(err, ports.ErrFlavorMismatch):
		return task.ErrorInvalidInput
	case errors.Is(err, ports.ErrPathEscape),
		errors.Is(err, ports.ErrReadOnly),
		errors.Is(err, fs.ErrPermission),
		errors.Is(err, ports.ErrSinkClosed),
		errors.Is(err, ports.ErrHandleExpired),
		errors.Is(err, ports.ErrCrossVolume):
		return task.ErrorDiskIO
	default:
		return task.ErrorUnknown
	}
}
