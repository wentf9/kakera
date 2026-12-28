// Package httpserver implements Kakera's unified HTTP/TLS gateway and route dispatcher.
//
// It manages listener lifecycle and two-phase dynamic TLS certificate rotation,
// isolates system endpoints (/healthz, /kakera/*, /metrics, /debug/pprof/*), routes
// dynamically mounted compatibility plugins by canonical segment prefix without
// wrapping http.ResponseWriter (preserving http.Hijacker for WebSocket upgrades
// and http.Flusher for SSE), and delegates unmatched root requests to WebUI.
package httpserver
