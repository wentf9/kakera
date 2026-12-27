// Package qbittorrent implements the qBittorrent WebUI API v2 compatibility adapter for *arr clients.
package qbittorrent

import "errors"

const (
	QBVersion           = "v4.6.7"
	WebAPIVersion       = "2.9.3"
	DefaultPathPrefix   = "/compat/qbittorrent"
	DefaultBuildVersion = "v0.1.0"
	DefaultMaxBodyBytes = int64(36 << 20)
)

var (
	ErrInvalidConfig  = errors.New("qbittorrent: invalid config")
	ErrHandlerInvalid = errors.New("qbittorrent: handler invalid")
	ErrHandlerClosed  = errors.New("qbittorrent: handler closed")
	ErrUnauthorized   = errors.New("qbittorrent: unauthorized")
	ErrForbidden      = errors.New("qbittorrent: forbidden")
	ErrBadRequest     = errors.New("qbittorrent: bad request")
)
