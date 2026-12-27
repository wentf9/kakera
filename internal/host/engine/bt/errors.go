package bt

import (
	"errors"
	"fmt"

	"github.com/wentf9/kakera/core/domain/redact"
)

var (
	ErrInvalidConfig  = errors.New("bt: invalid engine config")
	ErrInvalidEngine  = errors.New("bt: uninitialized engine")
	ErrEngineClosed   = errors.New("bt: engine closed")
	ErrInvalidSession = errors.New("bt: uninitialized session")
	ErrInvalidTorrent = errors.New("bt: invalid torrent metainfo")
	ErrInvalidMagnet  = errors.New("bt: invalid magnet URI")
	ErrEmptySelection = errors.New("bt: select-file matches no files in torrent")
	ErrStorageClosed  = errors.New("bt: storage closed")
	ErrIllegalState   = errors.New("bt: illegal session state")
)

type redactedError struct {
	msg   string
	cause error
}

func (e *redactedError) Error() string { return e.msg }
func (e *redactedError) Unwrap() error { return e.cause }

type metadataCallbackError struct {
	err error
}

func (e *metadataCallbackError) Error() string {
	if e == nil || e.err == nil {
		return ""
	}
	return e.err.Error()
}

func (e *metadataCallbackError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.err
}

func wrapRedactedErr(sentinel error, contextMsg string, err error) error {
	if err == nil {
		return fmt.Errorf("%w: %s", sentinel, redact.Text(contextMsg))
	}
	redactedCause := redact.Error(err)
	msg := fmt.Sprintf("%s: %s: %s", sentinel.Error(), redact.Text(contextMsg), redactedCause)
	return &redactedError{
		msg:   msg,
		cause: sentinel,
	}
}
