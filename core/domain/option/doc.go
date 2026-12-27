package option

import "errors"

var ErrInvalidByteRate = errors.New("option: invalid byte rate")

var ErrInvalidByteSize = errors.New("option: invalid byte size")

var ErrInvalidChecksum = errors.New("option: invalid checksum")

var ErrInvalidFileSelection = errors.New("option: invalid file selection")

var ErrInvalidSeedTime = errors.New("option: invalid seed time")

var ErrInvalidProxyOverride = errors.New("option: invalid proxy override")

var ErrInvalidOption = errors.New("option: invalid option value")

var ErrNilReceiver = errors.New("option: unmarshal receiver must not be nil")
