package option

import "errors"

var ErrInvalidByteRate = errors.New("option: invalid byte rate")

var ErrInvalidByteSize = errors.New("option: invalid byte size")

var ErrInvalidChecksum = errors.New("option: invalid checksum")

var ErrInvalidFileSelection = errors.New("option: invalid file selection")

var ErrInvalidOption = errors.New("option: invalid option value")

var ErrOptionScope = errors.New("option: option not permitted in this scope")

var ErrForbiddenPassthroughKey = errors.New("option: forbidden legacy passthrough key")

var ErrNilReceiver = errors.New("option: unmarshal receiver must not be nil")
