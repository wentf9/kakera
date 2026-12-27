// Package compat provides shared auth, IP ban tracking, and engine helpers for *arr compatibility layers.
package compat

import "errors"

var ErrInvalidConfig = errors.New("compat: invalid config")
