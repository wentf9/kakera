// Package compat provides shared auth, IP ban tracking, global config bridge,
// and engine lookup helpers for Kakera's compatibility protocol plugins
// (aria2rpc, qbittorrent, and transmission).
package compat

import "errors"

var ErrInvalidConfig = errors.New("compat: invalid config")
