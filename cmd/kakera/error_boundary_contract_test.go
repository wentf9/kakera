package main

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/internal/entry/api"
	"github.com/wentf9/kakera/internal/entry/aria2rpc"
	"github.com/wentf9/kakera/internal/entry/qbittorrent"
	"github.com/wentf9/kakera/internal/entry/transmission"
	"go.uber.org/goleak"
)

func scanEngineExportedSentinels(t *testing.T) []string {
	t.Helper()
	errPath := filepath.Join("..", "..", "core", "engine", "errors.go")
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, errPath, nil, 0)
	if err != nil {
		t.Fatalf("ParseFile(%s): %v", errPath, err)
	}
	seen := make(map[string]bool)
	var out []string
	for _, decl := range file.Decls {
		collectExportedErrDecls(decl, seen, &out)
	}
	slices.Sort(out)
	return out
}

func collectExportedErrDecls(decl ast.Decl, seen map[string]bool, out *[]string) {
	gen, ok := decl.(*ast.GenDecl)
	if !ok || gen.Tok != token.VAR {
		return
	}
	for _, spec := range gen.Specs {
		vs, ok := spec.(*ast.ValueSpec)
		if !ok {
			continue
		}
		for _, ident := range vs.Names {
			if strings.HasPrefix(ident.Name, "Err") && ast.IsExported(ident.Name) && !seen[ident.Name] {
				seen[ident.Name] = true
				*out = append(*out, ident.Name)
			}
		}
	}
}

func scanMappedEngineSentinels(t *testing.T, errFilePath string) map[string]bool {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, errFilePath, nil, 0)
	if err != nil {
		t.Fatalf("ParseFile(%s): %v", errFilePath, err)
	}
	mapped := make(map[string]bool)
	ast.Inspect(file, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		pkgIdent, ok := sel.X.(*ast.Ident)
		if ok && pkgIdent.Name == "engine" && strings.HasPrefix(sel.Sel.Name, "Err") {
			mapped[sel.Sel.Name] = true
		}
		return true
	})
	return mapped
}

func exportedEngineSentinelMap() map[string]error {
	return map[string]error{
		"ErrNotFound":            engine.ErrNotFound,
		"ErrDuplicateTask":       engine.ErrDuplicateTask,
		"ErrCategoryExists":      engine.ErrCategoryExists,
		"ErrInvalidURI":          engine.ErrInvalidURI,
		"ErrInvalidPath":         engine.ErrInvalidPath,
		"ErrInvalidOption":       engine.ErrInvalidOption,
		"ErrInvalidTaskID":       engine.ErrInvalidTaskID,
		"ErrInvalidChecksum":     engine.ErrInvalidChecksum,
		"ErrInvalidConfig":       engine.ErrInvalidConfig,
		"ErrIllegalState":        engine.ErrIllegalState,
		"ErrNotInterruptible":    engine.ErrNotInterruptible,
		"ErrInsufficientSpace":   engine.ErrInsufficientSpace,
		"ErrPermissionDenied":    engine.ErrPermissionDenied,
		"ErrChecksumMismatch":    engine.ErrChecksumMismatch,
		"ErrFileConflict":        engine.ErrFileConflict,
		"ErrSourceChanged":       engine.ErrSourceChanged,
		"ErrLinkExpired":         engine.ErrLinkExpired,
		"ErrRemoteFatal":         engine.ErrRemoteFatal,
		"ErrRemoteTransient":     engine.ErrRemoteTransient,
		"ErrUnsupportedProtocol": engine.ErrUnsupportedProtocol,
		"ErrEngineClosed":        engine.ErrEngineClosed,
	}
}

func TestErrorBoundaryContract_ASTExhaustiveEngineSentinels(t *testing.T) {
	defer goleak.VerifyNone(t)

	scanned := scanEngineExportedSentinels(t)
	if len(scanned) < 19 {
		t.Fatalf("core/engine/errors.go exported Err* count = %d, want >= 19", len(scanned))
	}
	rpcErrPath := filepath.Join("..", "..", "internal", "entry", "aria2rpc", "errors.go")
	apiErrPath := filepath.Join("..", "..", "internal", "entry", "api", "errors.go")
	qbErrPath := filepath.Join("..", "..", "internal", "entry", "qbittorrent", "errors.go")
	trErrPath := filepath.Join("..", "..", "internal", "entry", "transmission", "errors.go")
	rpcMapped := scanMappedEngineSentinels(t, rpcErrPath)
	apiMapped := scanMappedEngineSentinels(t, apiErrPath)
	qbMapped := scanMappedEngineSentinels(t, qbErrPath)
	trMapped := scanMappedEngineSentinels(t, trErrPath)
	registry := exportedEngineSentinelMap()

	scannedSet := make(map[string]bool, len(scanned))
	for _, name := range scanned {
		scannedSet[name] = true
		if _, ok := registry[name]; !ok {
			t.Errorf("core/engine exported sentinel %s is missing from exportedEngineSentinelMap; update contract test, aria2rpc, api, qbittorrent, and transmission error maps", name)
		}
		if !rpcMapped[name] {
			t.Errorf("core/engine exported sentinel engine.%s is NOT explicitly mapped in internal/entry/aria2rpc/errors.go", name)
		}
		if !apiMapped[name] {
			t.Errorf("core/engine exported sentinel engine.%s is NOT explicitly mapped in internal/entry/api/errors.go", name)
		}
		if !qbMapped[name] {
			t.Errorf("core/engine exported sentinel engine.%s is NOT explicitly mapped in internal/entry/qbittorrent/errors.go", name)
		}
		if !trMapped[name] {
			t.Errorf("core/engine exported sentinel engine.%s is NOT explicitly mapped in internal/entry/transmission/errors.go", name)
		}
	}

	seenAPICodes := make(map[string]string, len(registry))
	for name, sentinel := range registry {
		if !scannedSet[name] {
			t.Errorf("stale sentinel %s in exportedEngineSentinelMap (no longer declared in core/engine/errors.go)", name)
		}
		if sentinel == nil {
			t.Errorf("exportedEngineSentinelMap[%s] is nil", name)
			continue
		}
		assertSentinelRuntimeMapping(t, name, sentinel)
		assertAPISentinelRuntimeMapping(t, name, sentinel, seenAPICodes)
		assertQBittorrentSentinelRuntimeMapping(t, name, sentinel)
		assertTransmissionSentinelRuntimeMapping(t, name, sentinel)
	}

	assertErrorPrecedenceAndRedaction(t)
	assertAPIErrorPrecedenceAndRedaction(t)
	assertQBittorrentErrorPrecedenceAndRedaction(t)
	assertTransmissionErrorPrecedenceAndRedaction(t)
}

func assertAPISentinelRuntimeMapping(t *testing.T, name string, sentinel error, seenCodes map[string]string) {
	t.Helper()
	status, code, msg := api.MapEngineError(sentinel)
	if status < 400 || status >= 600 || status == 500 || code == "" || code == api.CodeInternalError {
		t.Errorf("api.MapEngineError(engine.%s) degraded to fallback (%d, %q, %q)", name, status, code, msg)
	}
	if prev, dup := seenCodes[code]; dup {
		t.Errorf("api.MapEngineError(engine.%s) shares non-distinct code %q with engine.%s", name, code, prev)
	} else {
		seenCodes[code] = name
	}
	if msg == "" || strings.HasPrefix(strings.ToLower(msg), "internal error") {
		t.Errorf("api.MapEngineError(engine.%s) returned empty or fallback message %q", name, msg)
	}

	wrapped := fmt.Errorf("api call failed: %w", sentinel)
	wrappedStatus, wrappedCode, wrappedMsg := api.MapEngineError(wrapped)
	if wrappedStatus != status || wrappedCode != code {
		t.Errorf("api.MapEngineError(wrapped engine.%s) = (%d, %q), want (%d, %q)",
			name, wrappedStatus, wrappedCode, status, code)
	}
	if wrappedMsg == "" {
		t.Errorf("api.MapEngineError(wrapped engine.%s) returned empty message", name)
	}
}

func assertSentinelRuntimeMapping(t *testing.T, name string, sentinel error) {
	t.Helper()
	code, msg := aria2rpc.MapEngineError(sentinel)
	if code < 2 || code == aria2rpc.CodeAria2Unknown {
		t.Errorf("MapEngineError(engine.%s) degraded to fallback code %d (msg=%q)", name, code, msg)
	}
	if msg == "" || strings.HasPrefix(strings.ToLower(msg), "unknown error") {
		t.Errorf("MapEngineError(engine.%s) returned empty or fallback message %q", name, msg)
	}

	wrapped := fmt.Errorf("rpc call failed: %w", sentinel)
	wrappedCode, wrappedMsg := aria2rpc.MapEngineError(wrapped)
	if wrappedCode != code {
		t.Errorf("MapEngineError(wrapped engine.%s) code = %d, want %d", name, wrappedCode, code)
	}
	if wrappedMsg == "" {
		t.Errorf("MapEngineError(wrapped engine.%s) returned empty message", name)
	}
}

func assertErrorPrecedenceAndRedaction(t *testing.T) {
	t.Helper()

	t.Run("engine-closed-overrides-context-errors", func(t *testing.T) {
		joinedCancel := fmt.Errorf("wrap: %w", errors.Join(context.Canceled, engine.ErrEngineClosed))
		if code, _ := aria2rpc.MapEngineError(joinedCancel); code != aria2rpc.CodeAria2EngineClosed {
			t.Fatalf("MapEngineError(Canceled+ErrEngineClosed) code = %d, want %d (CodeAria2EngineClosed)", code, aria2rpc.CodeAria2EngineClosed)
		}
		joinedDeadline := fmt.Errorf("wrap: %w", errors.Join(context.DeadlineExceeded, engine.ErrEngineClosed))
		if code, _ := aria2rpc.MapEngineError(joinedDeadline); code != aria2rpc.CodeAria2EngineClosed {
			t.Fatalf("MapEngineError(DeadlineExceeded+ErrEngineClosed) code = %d, want %d (CodeAria2EngineClosed)", code, aria2rpc.CodeAria2EngineClosed)
		}
	})

	t.Run("narrow-sentinel-precedence", func(t *testing.T) {
		notInt := errors.Join(engine.ErrIllegalState, engine.ErrNotInterruptible)
		if code, _ := aria2rpc.MapEngineError(notInt); code != aria2rpc.CodeAria2NotInterruptible {
			t.Fatalf("MapEngineError(ErrIllegalState+ErrNotInterruptible) = %d, want %d", code, aria2rpc.CodeAria2NotInterruptible)
		}
		badCS := errors.Join(engine.ErrInvalidOption, engine.ErrInvalidChecksum)
		if _, msg := aria2rpc.MapEngineError(badCS); !strings.HasPrefix(msg, "invalid checksum") {
			t.Fatalf("MapEngineError(ErrInvalidOption+ErrInvalidChecksum) msg = %q, want invalid checksum prefix", msg)
		}
		unauth := fmt.Errorf("bad token:super-secret-value: %w", aria2rpc.ErrUnauthorized)
		code, msg := aria2rpc.MapEngineError(unauth)
		if code != aria2rpc.CodeAria2Unauthorized || msg != "Unauthorized" {
			t.Fatalf("MapEngineError(ErrUnauthorized) = (%d, %q), want (1, Unauthorized)", code, msg)
		}
	})

	t.Run("embedded-credentials-redacted", func(t *testing.T) {
		const (
			urlPass   = "SuperSecretURLPass99"
			passkey   = "TRACKERPASSKEY8877"
			bearerTok = "eyJSecretBearerToken123"
			rpcTok    = "TopSecretRPCToken456"
		)
		leaky := fmt.Errorf(
			"%w: fetch https://alice:%s@dl.example.com/file.bin?passkey=%s Authorization: Bearer %s token:%s",
			engine.ErrRemoteTransient,
			urlPass,
			passkey,
			bearerTok,
			rpcTok,
		)
		code, msg := aria2rpc.MapEngineError(leaky)
		if code != aria2rpc.CodeAria2NetworkProblem {
			t.Fatalf("code = %d, want %d", code, aria2rpc.CodeAria2NetworkProblem)
		}
		for _, secretStr := range []string{urlPass, passkey, bearerTok, rpcTok} {
			if strings.Contains(msg, secretStr) {
				t.Errorf("MapEngineError leaked credential %q in %q", secretStr, msg)
			}
		}
	})
}

func assertAPIErrorPrecedenceAndRedaction(t *testing.T) {
	t.Helper()
	t.Run("api-engine-closed-overrides-context-errors", assertAPIErrorClosedPrecedence)
	t.Run("api-narrow-sentinel-precedence", assertAPIErrorNarrowPrecedence)
	t.Run("api-embedded-credentials-redacted", assertAPIErrorRedaction)
}

func assertAPIErrorClosedPrecedence(t *testing.T) {
	joinedCancel := fmt.Errorf("wrap: %w", errors.Join(context.Canceled, engine.ErrEngineClosed))
	if status, code, _ := api.MapEngineError(joinedCancel); status != 503 || code != api.CodeEngineClosed {
		t.Fatalf("api.MapEngineError(Canceled+ErrEngineClosed) = (%d, %q), want (503, %q)", status, code, api.CodeEngineClosed)
	}
	joinedDeadline := fmt.Errorf("wrap: %w", errors.Join(context.DeadlineExceeded, engine.ErrEngineClosed))
	if status, code, _ := api.MapEngineError(joinedDeadline); status != 503 || code != api.CodeEngineClosed {
		t.Fatalf("api.MapEngineError(DeadlineExceeded+ErrEngineClosed) = (%d, %q), want (503, %q)", status, code, api.CodeEngineClosed)
	}
}

func assertAPIErrorNarrowPrecedence(t *testing.T) {
	notInt := errors.Join(engine.ErrIllegalState, engine.ErrNotInterruptible)
	if status, code, _ := api.MapEngineError(notInt); status != 409 || code != api.CodeNotInterruptible {
		t.Fatalf("api.MapEngineError(ErrIllegalState+ErrNotInterruptible) = (%d, %q), want (409, %q)", status, code, api.CodeNotInterruptible)
	}
	badCS := errors.Join(engine.ErrInvalidOption, engine.ErrInvalidChecksum)
	if status, code, _ := api.MapEngineError(badCS); status != 400 || code != api.CodeInvalidChecksum {
		t.Fatalf("api.MapEngineError(ErrInvalidOption+ErrInvalidChecksum) = (%d, %q), want (400, %q)", status, code, api.CodeInvalidChecksum)
	}
	badID := errors.Join(engine.ErrInvalidOption, engine.ErrInvalidTaskID)
	if status, code, _ := api.MapEngineError(badID); status != 400 || code != api.CodeInvalidTaskID {
		t.Fatalf("api.MapEngineError(ErrInvalidOption+ErrInvalidTaskID) = (%d, %q), want (400, %q)", status, code, api.CodeInvalidTaskID)
	}
	unauth := fmt.Errorf("bad token:super-secret-value: %w", api.ErrUnauthorized)
	status, code, msg := api.MapEngineError(unauth)
	if status != 401 || code != api.CodeUnauthorized || msg != api.CodeUnauthorized {
		t.Fatalf("api.MapEngineError(ErrUnauthorized) = (%d, %q, %q), want (401, %q, %q)",
			status, code, msg, api.CodeUnauthorized, api.CodeUnauthorized)
	}
}

func assertAPIErrorRedaction(t *testing.T) {
	const (
		urlPass   = "SuperSecretURLPass99"
		passkey   = "TRACKERPASSKEY8877"
		bearerTok = "eyJSecretBearerToken123"
		rpcTok    = "TopSecretRPCToken456"
	)
	leaky := fmt.Errorf(
		"%w: fetch https://alice:%s@dl.example.com/file.bin?passkey=%s Authorization: Bearer %s token:%s",
		engine.ErrRemoteTransient,
		urlPass,
		passkey,
		bearerTok,
		rpcTok,
	)
	status, code, msg := api.MapEngineError(leaky)
	if status != 503 || code != api.CodeRemoteTransient {
		t.Fatalf("api.MapEngineError = (%d, %q), want (503, %q)", status, code, api.CodeRemoteTransient)
	}
	for _, secretStr := range []string{urlPass, passkey, bearerTok, rpcTok} {
		if strings.Contains(msg, secretStr) {
			t.Errorf("api.MapEngineError leaked credential %q in %q", secretStr, msg)
		}
	}
}

func assertQBittorrentSentinelRuntimeMapping(t *testing.T, name string, sentinel error) {
	t.Helper()
	status, msg := qbittorrent.MapEngineError(sentinel)
	if status < 400 || status >= 600 || status == 500 {
		t.Errorf("qbittorrent.MapEngineError(engine.%s) degraded to status %d (msg=%q)", name, status, msg)
	}
	if msg == "" || strings.HasPrefix(strings.ToLower(msg), "internal error") {
		t.Errorf("qbittorrent.MapEngineError(engine.%s) returned empty or fallback message %q", name, msg)
	}
	wrapped := fmt.Errorf("qb call failed: %w", sentinel)
	wrappedStatus, wrappedMsg := qbittorrent.MapEngineError(wrapped)
	if wrappedStatus != status {
		t.Errorf("qbittorrent.MapEngineError(wrapped engine.%s) status = %d, want %d", name, wrappedStatus, status)
	}
	if wrappedMsg == "" {
		t.Errorf("qbittorrent.MapEngineError(wrapped engine.%s) returned empty message", name)
	}
}

func assertTransmissionSentinelRuntimeMapping(t *testing.T, name string, sentinel error) {
	t.Helper()
	msg := transmission.MapEngineError(sentinel)
	if msg == "" || strings.HasPrefix(strings.ToLower(msg), "internal error") {
		t.Errorf("transmission.MapEngineError(engine.%s) returned empty or fallback message %q", name, msg)
	}
	label, _, _ := strings.Cut(msg, ":")
	wrapped := fmt.Errorf("tr call failed: %w", sentinel)
	wrappedMsg := transmission.MapEngineError(wrapped)
	if !strings.HasPrefix(wrappedMsg, label) {
		t.Errorf("transmission.MapEngineError(wrapped engine.%s) = %q, want prefix %q", name, wrappedMsg, label)
	}
}

func assertQBittorrentErrorPrecedenceAndRedaction(t *testing.T) {
	t.Helper()
	t.Run("qb-engine-closed-overrides-context-errors", assertQBErrorClosedPrecedence)
	t.Run("qb-narrow-sentinel-precedence", assertQBErrorNarrowPrecedence)
	t.Run("qb-embedded-credentials-redacted", assertQBErrorRedaction)
}

func assertQBErrorClosedPrecedence(t *testing.T) {
	joinedCancel := fmt.Errorf("wrap: %w", errors.Join(context.Canceled, engine.ErrEngineClosed))
	if status, msg := qbittorrent.MapEngineError(joinedCancel); status != 503 || !strings.HasPrefix(msg, "engine closed") {
		t.Fatalf("qbittorrent.MapEngineError(Canceled+ErrEngineClosed) = (%d, %q), want (503, engine closed...)", status, msg)
	}
	joinedDeadline := fmt.Errorf("wrap: %w", errors.Join(context.DeadlineExceeded, engine.ErrEngineClosed))
	if status, msg := qbittorrent.MapEngineError(joinedDeadline); status != 503 || !strings.HasPrefix(msg, "engine closed") {
		t.Fatalf("qbittorrent.MapEngineError(DeadlineExceeded+ErrEngineClosed) = (%d, %q), want (503, engine closed...)", status, msg)
	}
}

func assertQBErrorNarrowPrecedence(t *testing.T) {
	notInt := errors.Join(engine.ErrIllegalState, engine.ErrNotInterruptible)
	if status, msg := qbittorrent.MapEngineError(notInt); status != 409 || !strings.HasPrefix(msg, "operation not interruptible") {
		t.Fatalf("qbittorrent.MapEngineError(ErrIllegalState+ErrNotInterruptible) = (%d, %q)", status, msg)
	}
	badCS := errors.Join(engine.ErrInvalidOption, engine.ErrInvalidChecksum)
	if status, msg := qbittorrent.MapEngineError(badCS); status != 400 || !strings.HasPrefix(msg, "invalid checksum") {
		t.Fatalf("qbittorrent.MapEngineError(ErrInvalidOption+ErrInvalidChecksum) = (%d, %q)", status, msg)
	}
	badID := errors.Join(engine.ErrInvalidOption, engine.ErrInvalidTaskID)
	if status, msg := qbittorrent.MapEngineError(badID); status != 400 || !strings.HasPrefix(msg, "invalid task id") {
		t.Fatalf("qbittorrent.MapEngineError(ErrInvalidOption+ErrInvalidTaskID) = (%d, %q)", status, msg)
	}
	unauth := fmt.Errorf("bad token:super-secret-value: %w", qbittorrent.ErrUnauthorized)
	if status, msg := qbittorrent.MapEngineError(unauth); status != 401 || msg != "unauthorized" {
		t.Fatalf("qbittorrent.MapEngineError(ErrUnauthorized) = (%d, %q), want (401, unauthorized)", status, msg)
	}
	forbid := fmt.Errorf("bad sid:super-secret-value: %w", qbittorrent.ErrForbidden)
	if status, msg := qbittorrent.MapEngineError(forbid); status != 403 || msg != "Forbidden" {
		t.Fatalf("qbittorrent.MapEngineError(ErrForbidden) = (%d, %q), want (403, Forbidden)", status, msg)
	}
}

func assertQBErrorRedaction(t *testing.T) {
	const (
		urlPass   = "SuperSecretURLPass99"
		passkey   = "TRACKERPASSKEY8877"
		bearerTok = "eyJSecretBearerToken123"
		rpcTok    = "TopSecretRPCToken456"
	)
	leaky := fmt.Errorf(
		"%w: fetch https://alice:%s@dl.example.com/file.bin?passkey=%s Authorization: Bearer %s token:%s",
		engine.ErrRemoteTransient, urlPass, passkey, bearerTok, rpcTok,
	)
	status, msg := qbittorrent.MapEngineError(leaky)
	if status != 503 {
		t.Fatalf("qbittorrent.MapEngineError status = %d, want 503", status)
	}
	for _, secretStr := range []string{urlPass, passkey, bearerTok, rpcTok} {
		if strings.Contains(msg, secretStr) {
			t.Errorf("qbittorrent.MapEngineError leaked credential %q in %q", secretStr, msg)
		}
	}
}

func assertTransmissionErrorPrecedenceAndRedaction(t *testing.T) {
	t.Helper()
	t.Run("tr-engine-closed-overrides-context-errors", func(t *testing.T) {
		joinedCancel := fmt.Errorf("wrap: %w", errors.Join(context.Canceled, engine.ErrEngineClosed))
		if msg := transmission.MapEngineError(joinedCancel); !strings.HasPrefix(msg, "engine closed") {
			t.Fatalf("transmission.MapEngineError(Canceled+ErrEngineClosed) = %q, want engine closed prefix", msg)
		}
		joinedDeadline := fmt.Errorf("wrap: %w", errors.Join(context.DeadlineExceeded, engine.ErrEngineClosed))
		if msg := transmission.MapEngineError(joinedDeadline); !strings.HasPrefix(msg, "engine closed") {
			t.Fatalf("transmission.MapEngineError(DeadlineExceeded+ErrEngineClosed) = %q, want engine closed prefix", msg)
		}
	})
	t.Run("tr-narrow-sentinel-precedence", func(t *testing.T) {
		notInt := errors.Join(engine.ErrIllegalState, engine.ErrNotInterruptible)
		if msg := transmission.MapEngineError(notInt); !strings.HasPrefix(msg, "operation not interruptible") {
			t.Fatalf("transmission.MapEngineError(ErrIllegalState+ErrNotInterruptible) = %q", msg)
		}
		badCS := errors.Join(engine.ErrInvalidOption, engine.ErrInvalidChecksum)
		if msg := transmission.MapEngineError(badCS); !strings.HasPrefix(msg, "invalid checksum") {
			t.Fatalf("transmission.MapEngineError(ErrInvalidOption+ErrInvalidChecksum) = %q", msg)
		}
		badID := errors.Join(engine.ErrInvalidOption, engine.ErrInvalidTaskID)
		if msg := transmission.MapEngineError(badID); !strings.HasPrefix(msg, "invalid task id") {
			t.Fatalf("transmission.MapEngineError(ErrInvalidOption+ErrInvalidTaskID) = %q", msg)
		}
		unauth := fmt.Errorf("bad token:super-secret-value: %w", transmission.ErrUnauthorized)
		if msg := transmission.MapEngineError(unauth); msg != "unauthorized" {
			t.Fatalf("transmission.MapEngineError(ErrUnauthorized) = %q, want unauthorized", msg)
		}
	})
	t.Run("tr-embedded-credentials-redacted", func(t *testing.T) {
		const (
			urlPass   = "SuperSecretURLPass99"
			passkey   = "TRACKERPASSKEY8877"
			bearerTok = "eyJSecretBearerToken123"
			rpcTok    = "TopSecretRPCToken456"
		)
		leaky := fmt.Errorf(
			"%w: fetch https://alice:%s@dl.example.com/file.bin?passkey=%s Authorization: Bearer %s token:%s",
			engine.ErrRemoteTransient, urlPass, passkey, bearerTok, rpcTok,
		)
		msg := transmission.MapEngineError(leaky)
		if !strings.HasPrefix(msg, "transient remote error") {
			t.Fatalf("transmission.MapEngineError = %q, want transient remote error prefix", msg)
		}
		for _, secretStr := range []string{urlPass, passkey, bearerTok, rpcTok} {
			if strings.Contains(msg, secretStr) {
				t.Errorf("transmission.MapEngineError leaked credential %q in %q", secretStr, msg)
			}
		}
	})
}
