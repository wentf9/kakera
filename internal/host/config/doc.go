package config

import (
	"errors"
	"fmt"
)

var (
	ErrInvalidConfig  = errors.New("config: invalid configuration")
	ErrConfigTooLarge = errors.New("config: configuration exceeds size limit")
	ErrReadOnlyField  = fmt.Errorf("%w: field is read-only", ErrInvalidConfig)
)
