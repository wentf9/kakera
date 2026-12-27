package httpserver

import (
	jsonv2 "encoding/json/v2"
	"errors"
	"net/http"

	"github.com/wentf9/kakera/core/domain/redact"
)

const (
	codeBadRequest         = "bad_request"
	codeNotFound           = "not_found"
	codeServiceUnavailable = "service_unavailable"
)

var (
	// ErrInvalidConfig indicates invalid server configuration or runtime update parameters.
	ErrInvalidConfig = errors.New("httpserver: invalid config")
	// ErrServerInvalid indicates an operation on a nil or zero-value Server.
	ErrServerInvalid = errors.New("httpserver: server not initialized")
	// ErrServerAlreadyStarted indicates Start was called on an already-started Server.
	ErrServerAlreadyStarted = errors.New("httpserver: server already started")
	// ErrServerNotStarted indicates listener reload was requested before Start completed.
	ErrServerNotStarted = errors.New("httpserver: server not started")
	// ErrServerClosed indicates an operation on a closed or shutting-down Server.
	ErrServerClosed = errors.New("httpserver: server closed")
)

//kakera:dto
type jsonErrorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func writeJSONError(w http.ResponseWriter, status int, code, message string) {
	raw, err := jsonv2.Marshal(jsonErrorBody{
		Code:    code,
		Message: redact.Text(message),
	})
	if err != nil {
		raw = []byte(`{"code":"internal_error","message":"marshal response failed"}`)
		status = http.StatusInternalServerError
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

func handleHealthz(w http.ResponseWriter, r *http.Request, corsOrigin string) {
	if r == nil {
		writeJSONError(w, http.StatusBadRequest, codeBadRequest, "invalid request")
		return
	}
	applyCORSOrigin(w, corsOrigin)
	switch r.Method {
	case http.MethodGet:
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	case http.MethodOptions:
		if corsOrigin != "" {
			w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		w.Header().Set("Allow", "GET, OPTIONS")
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}
