package automation

import "errors"

var (
	ErrInvalidArgument   = errors.New("automation: invalid argument")
	ErrNotFound          = errors.New("automation: not found")
	ErrConflict          = errors.New("automation: conflict")
	ErrIllegalState      = errors.New("automation: illegal state")
	ErrControllerClosed  = errors.New("automation: controller closed")
	ErrControllerStarted = errors.New("automation: controller already started")
	ErrCategoryNotFound  = errors.New("automation: category not found")
	ErrDuplicateTask     = errors.New("automation: duplicate task")
	ErrFileTooLarge      = errors.New("automation: file too large")
	ErrUnsupportedFile   = errors.New("automation: unsupported file")
)
