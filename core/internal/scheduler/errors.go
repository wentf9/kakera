package scheduler

import (
	"errors"
	"fmt"

	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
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

const (
	errCodeUnknown           = fsm.ErrorCodeUnknown
	errCodeResourceNotFound  = 3
	errCodeInsufficientSpace = 9
	errCodeFileConflict      = 13
	errCodeRenameFailed      = 14
	errCodeFileIO            = 16
	errCodeChecksumMismatch  = 32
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

func mapPathErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrInvalidPath) {
		return err
	}
	if errors.Is(err, pathalg.ErrEmptyPath) ||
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
		errors.Is(err, ports.ErrFlavorMismatch) {
		return fmt.Errorf("%w: %w", ErrInvalidPath, err)
	}
	return fmt.Errorf("%w: %w", ErrInvalidPath, err)
}

func mapOptionErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrInvalidOption) {
		return err
	}
	if errors.Is(err, option.ErrInvalidOption) ||
		errors.Is(err, option.ErrOptionScope) ||
		errors.Is(err, option.ErrForbiddenPassthroughKey) ||
		errors.Is(err, option.ErrInvalidByteRate) ||
		errors.Is(err, option.ErrInvalidByteSize) ||
		errors.Is(err, option.ErrInvalidChecksum) ||
		errors.Is(err, option.ErrInvalidFileSelection) {
		return fmt.Errorf("%w: %w", ErrInvalidOption, err)
	}
	return fmt.Errorf("%w: %w", ErrInvalidOption, err)
}

func errorCodeFromErr(err error) int {
	switch {
	case err == nil:
		return 0
	case errors.Is(err, ErrChecksumMismatch), errors.Is(err, ports.ErrChecksumMismatch):
		return errCodeChecksumMismatch
	case errors.Is(err, ErrInsufficientSpace), errors.Is(err, ports.ErrInsufficientSpace):
		return errCodeInsufficientSpace
	case errors.Is(err, ErrFileConflict), errors.Is(err, ports.ErrAlreadyExists):
		return errCodeFileConflict
	case errors.Is(err, ports.ErrFatalRemote):
		return errCodeResourceNotFound
	case errors.Is(err, ports.ErrNotFound):
		return errCodeFileIO
	default:
		return errCodeUnknown
	}
}
