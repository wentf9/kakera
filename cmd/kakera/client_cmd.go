package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"strings"
	"syscall"

	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/entry/cli"
	"github.com/wentf9/kakera/internal/entry/tui"
	"github.com/wentf9/kakera/internal/host/sys"
	"github.com/wentf9/kakera/internal/termstyle"
)

type fileStatWriter interface {
	Stat() (fs.FileInfo, error)
}

func detectTerminalWriter(w io.Writer) (bool, error) {
	sw, ok := w.(fileStatWriter)
	if !ok {
		return false, nil
	}
	fi, err := sw.Stat()
	if err != nil {
		return false, err
	}
	return fi.Mode()&fs.ModeCharDevice != 0, nil
}

func envLookupFunc(env ports.EnvPort) func(string) (string, bool) {
	if env == nil {
		return nil
	}
	return env.LookupEnv
}

func runClientSubcommand(
	ctx context.Context,
	parsed cli.ParsedCommand,
	env ports.EnvPort,
	stdout, stderr io.Writer,
) int {
	if ctx == nil {
		ctx = context.Background()
	}
	if parsed.Kind == cli.CommandOpenListBridge {
		router, gracefulCtx, _, err := newProcessSignalRouter(ctx)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "kakera: %s\n", redact.Error(err))
			return exitCodeError
		}
		defer func() { _ = router.Close() }()
		ctx = gracefulCtx
	}
	isTTY, statErr := detectTerminalWriter(stdout)
	if statErr != nil {
		isTTY = false
	}
	sfs := osfs.NewScopedFS()
	clk := sys.NewRealClock()
	err := cli.RunClientCommandWithOptions(ctx, parsed, cli.ClientExecOptions{
		Stdout:    stdout,
		Stderr:    stderr,
		IsTTY:     isTTY,
		LookupEnv: envLookupFunc(env),
		ReadFile: func(path string, maxBytes int64) ([]byte, error) {
			return readScopedFileBounded(sfs, path, maxBytes)
		},
		MatchCookies: func(path string, uris []string) (string, error) {
			return matchCookiesForCLI(sfs, clk, path, uris)
		},
		OpenDirFS: openReadOnlyDirFS,
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "kakera: %s\n", redact.Error(err))
		if errors.Is(err, cli.ErrInvalidArgs) || errors.Is(err, cli.ErrInvalidFlag) {
			return exitCodeUsage
		}
		return exitCodeError
	}
	return exitCodeOK
}

var (
	_ fs.StatFS     = (*normalizedReadOnlyFS)(nil)
	_ fs.ReadDirFS  = (*normalizedReadOnlyFS)(nil)
	_ fs.ReadLinkFS = (*normalizedReadOnlyFS)(nil)
)

func openReadOnlyDirFS(dir string) (fs.FS, io.Closer, error) {
	localDir, err := pathalg.ParseLocalDirFor(dir, osfs.HostLocalPathFlavor())
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %w", fs.ErrInvalid, err)
	}
	if err := osfs.NewScopedFS().WithRoot(localDir, func(ports.RootHandle) error { return nil }); err != nil {
		return nil, nil, normalizeReadOnlyFSErr(err)
	}
	rofs, closer, err := osfs.OpenReadOnlyFS(localDir)
	if err != nil {
		return nil, nil, normalizeReadOnlyFSErr(err)
	}
	return normalizedReadOnlyFS{base: rofs}, closer, nil
}

type normalizedReadOnlyFS struct {
	base fs.FS
}

func (f normalizedReadOnlyFS) Open(name string) (fs.File, error) {
	file, err := f.base.Open(name)
	if err != nil {
		return nil, normalizeReadOnlyFSErr(err)
	}
	return file, nil
}

func (f normalizedReadOnlyFS) Stat(name string) (fs.FileInfo, error) {
	fi, err := fs.Stat(f.base, name)
	if err != nil {
		return nil, normalizeReadOnlyFSErr(err)
	}
	return fi, nil
}

func (f normalizedReadOnlyFS) ReadDir(name string) ([]fs.DirEntry, error) {
	entries, err := fs.ReadDir(f.base, name)
	if err != nil {
		return nil, normalizeReadOnlyFSErr(err)
	}
	return entries, nil
}

func (f normalizedReadOnlyFS) Lstat(name string) (fs.FileInfo, error) {
	rl, ok := f.base.(fs.ReadLinkFS)
	if !ok {
		return nil, fmt.Errorf("%w: read-only filesystem does not support no-follow lstat", fs.ErrInvalid)
	}
	fi, err := rl.Lstat(name)
	if err != nil {
		return nil, normalizeReadOnlyFSErr(err)
	}
	return fi, nil
}

func (f normalizedReadOnlyFS) ReadLink(name string) (string, error) {
	rl, ok := f.base.(fs.ReadLinkFS)
	if !ok {
		return "", fmt.Errorf("%w: read-only filesystem does not support readlink", fs.ErrInvalid)
	}
	target, err := rl.ReadLink(name)
	if err != nil {
		return "", normalizeReadOnlyFSErr(err)
	}
	return target, nil
}

func normalizeReadOnlyFSErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if errors.Is(err, ports.ErrNotFound) {
		return fmt.Errorf("%w: %w", fs.ErrNotExist, err)
	}
	if errors.Is(err, fs.ErrInvalid) {
		return err
	}
	if errors.Is(err, ports.ErrInvalidArgument) ||
		errors.Is(err, ports.ErrPathEscape) ||
		errors.Is(err, ports.ErrFlavorMismatch) ||
		errors.Is(err, syscall.ENOTDIR) ||
		errors.Is(err, syscall.ELOOP) ||
		isRootEscapeErr(err) {
		return fmt.Errorf("%w: %w", fs.ErrInvalid, err)
	}
	return err
}

func isRootEscapeErr(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "path escapes from parent") || strings.Contains(msg, "escapes from parent")
}

func readScopedFileBounded(sfs *osfs.ScopedFS, rawPath string, maxBytes int64) ([]byte, error) {
	if sfs == nil || !sfs.IsValid() {
		return nil, fmt.Errorf("%w: scoped filesystem is not initialized", ports.ErrInvalidArgument)
	}
	if maxBytes <= 0 || maxBytes == math.MaxInt64 {
		return nil, fmt.Errorf("%w: maxBytes must be positive and below MaxInt64", ports.ErrInvalidArgument)
	}
	dir, dest, err := osfs.SplitLocalFile(rawPath)
	if err != nil {
		return nil, err
	}
	var data []byte
	if err := sfs.WithRoot(dir, func(root ports.RootHandle) error {
		rc, openErr := root.OpenRead(dest)
		if openErr != nil {
			return openErr
		}
		buf, readErr := io.ReadAll(io.LimitReader(rc, maxBytes+1))
		closeErr := rc.Close()
		if readErr != nil {
			return readErr
		}
		if closeErr != nil {
			return closeErr
		}
		if int64(len(buf)) > maxBytes {
			return fmt.Errorf("%w: file exceeds %d bytes", cli.ErrFileTooLarge, maxBytes)
		}
		data = buf
		return nil
	}); err != nil {
		return nil, err
	}
	return data, nil
}

func runTUI(
	ctx context.Context,
	flags *cli.TUIFlags,
	env ports.EnvPort,
	stdin io.Reader,
	stdout, stderr io.Writer,
) int {
	if flags == nil {
		_, _ = fmt.Fprintln(stderr, "kakera: tui flags are required")
		return exitCodeUsage
	}
	lookupEnv := envLookupFunc(env)
	apiURL, err := flags.Client.ResolveAPIURL(lookupEnv)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "kakera: %s\n", redact.Error(err))
		return exitCodeUsage
	}
	token, err := flags.Client.ResolveToken(lookupEnv)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "kakera: %s\n", redact.Error(err))
		return exitCodeUsage
	}

	colorMode := flags.Client.Color
	if !colorMode.IsValid() {
		colorMode = termstyle.ColorModeAuto
	}
	isTTY, statErr := detectTerminalWriter(stdout)
	if statErr != nil {
		isTTY = false
	}
	colorEnabled := termstyle.ResolveColorEnabled(colorMode, isTTY, lookupEnv)

	router, gracefulCtx, _, err := newProcessSignalRouter(ctx)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "kakera: %s\n", redact.Error(err))
		return exitCodeError
	}
	defer func() { _ = router.Close() }()

	intCh, releaseInt := router.AcquireInterruptChannel()
	defer releaseInt()

	runErr := tui.Run(gracefulCtx, tui.Config{
		APIURL:          apiURL,
		Token:           token,
		RefreshInterval: flags.ResolveRefresh(),
		ColorEnabled:    colorEnabled,
		Input:           stdin,
		Output:          stdout,
		InterruptCh:     intCh,
	})
	if runErr != nil {
		msg := redact.Error(runErr)
		if token != "" {
			msg = strings.ReplaceAll(msg, token, redact.Placeholder)
		}
		_, _ = fmt.Fprintf(stderr, "kakera: %s\n", msg)
		return exitCodeError
	}
	return exitCodeOK
}
