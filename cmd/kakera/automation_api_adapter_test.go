package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"strings"
	"testing"

	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/entry/api"
	"github.com/wentf9/kakera/internal/host/automation"
)

func TestMapAutomationAPIError_SentinelsPermissionAndRedaction(t *testing.T) {
	verifyNoGoroutineLeaks(t)

	if mapAutomationAPIError(nil) != nil {
		t.Fatalf("mapAutomationAPIError(nil) != nil")
	}

	cases := []struct {
		name       string
		in         error
		wantTarget error
		wantStatus int
		wantCode   string
	}{
		{"canceled", context.Canceled, context.Canceled, http.StatusRequestTimeout, api.CodeRequestCanceled},
		{"deadline", context.DeadlineExceeded, context.DeadlineExceeded, http.StatusGatewayTimeout, api.CodeRequestTimeout},
		{"engine_closed", engine.ErrEngineClosed, engine.ErrEngineClosed, http.StatusServiceUnavailable, api.CodeEngineClosed},
		{"controller_closed", automation.ErrControllerClosed, api.ErrHandlerClosed, http.StatusServiceUnavailable, api.CodeServiceUnavailable},
		{"not_found", automation.ErrNotFound, api.ErrNotFound, http.StatusNotFound, api.CodeNotFound},
		{"conflict", automation.ErrConflict, api.ErrConflict, http.StatusConflict, api.CodeConflict},
		{"invalid_arg", automation.ErrInvalidArgument, api.ErrBadRequest, http.StatusBadRequest, api.CodeBadRequest},
		{"file_too_large", automation.ErrFileTooLarge, api.ErrBadRequest, http.StatusBadRequest, api.CodeBadRequest},
		{"unsupported_file", automation.ErrUnsupportedFile, api.ErrBadRequest, http.StatusBadRequest, api.CodeBadRequest},
		{"engine_permission_denied", engine.ErrPermissionDenied, engine.ErrPermissionDenied, http.StatusForbidden, api.CodePermissionDenied},
		{"ports_read_only", ports.ErrReadOnly, engine.ErrPermissionDenied, http.StatusForbidden, api.CodePermissionDenied},
		{"fs_permission", fs.ErrPermission, engine.ErrPermissionDenied, http.StatusForbidden, api.CodePermissionDenied},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wrapped := fmt.Errorf("watch https://u:SecretPass99@host/dir: %w", tc.in)
			mapped := mapAutomationAPIError(wrapped)
			if !errors.Is(mapped, tc.wantTarget) {
				t.Fatalf("mapAutomationAPIError(%v) = %v, want errors.Is(_, %v)", tc.in, mapped, tc.wantTarget)
			}
			st, code, msg := api.MapEngineError(mapped)
			if st != tc.wantStatus || code != tc.wantCode {
				t.Fatalf("api.MapEngineError(%v) = (%d, %q, %q), want (%d, %q)", mapped, st, code, msg, tc.wantStatus, tc.wantCode)
			}
			if !errors.Is(tc.in, context.Canceled) && !errors.Is(tc.in, context.DeadlineExceeded) && !errors.Is(tc.in, engine.ErrEngineClosed) {
				if strings.Contains(mapped.Error(), "SecretPass99") {
					t.Fatalf("mapAutomationAPIError leaked credential: %q", mapped.Error())
				}
			}
			if strings.Contains(msg, "SecretPass99") {
				t.Fatalf("api.MapEngineError leaked credential: %q", msg)
			}
		})
	}

	fallback := mapAutomationAPIError(errors.New("open https://u:FallbackSecret88@host/feed"))
	st, code, msg := api.MapEngineError(fallback)
	if st != http.StatusInternalServerError || code != api.CodeInternalError {
		t.Fatalf("fallback = (%d, %q), want (500, %q)", st, code, api.CodeInternalError)
	}
	if strings.Contains(fallback.Error(), "FallbackSecret88") || strings.Contains(msg, "FallbackSecret88") {
		t.Fatalf("fallback leaked credential: err=%q msg=%q", fallback.Error(), msg)
	}
}
