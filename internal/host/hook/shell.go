package hook

import (
	"bytes"
	"context"
	"log/slog"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/ports"
)

const maxShellOutputBytes = 4096

func (d *Dispatcher) runShellHook(ctx context.Context, scriptPath string, shellTimeout time.Duration, ev ports.HookEvent) {
	runCtx, cancel := context.WithTimeout(ctx, shellTimeout)
	defer cancel()

	selectedCount, firstFilePath := resolveShellHookFiles(ev)
	fileCount := strconv.Itoa(selectedCount)

	cmd := exec.CommandContext(runCtx, scriptPath, ev.TaskID.String(), fileCount, firstFilePath)
	cmd.Env = d.buildShellEnv(ev, fileCount, firstFilePath)
	cmd.WaitDelay = defaultShellWaitDelay

	outBuf := &limitedBuffer{limit: maxShellOutputBytes}
	cmd.Stdout = outBuf
	cmd.Stderr = outBuf

	if err := cmd.Run(); err != nil {
		attrs := []any{
			slog.String("hook", ev.Hook.String()),
			slog.String("task_id", ev.TaskID.String()),
			slog.String("script", redact.Text(scriptPath)),
			slog.String("err", redact.Text(err.Error())),
		}
		if output := strings.TrimSpace(outBuf.String()); output != "" {
			attrs = append(attrs, slog.String("output", redact.Text(output)))
		}
		d.logger.Warn("hook: shell script execution failed", attrs...)
	}
}

func (d *Dispatcher) buildShellEnv(ev ports.HookEvent, fileCount, firstFilePath string) []string {
	// Non-nil slice required: os/exec inherits parent env (including secrets) when Cmd.Env is nil.
	env := make([]string, 0, 18)
	if d.env != nil {
		for _, entry := range d.env.Environ() {
			key, val, ok := strings.Cut(entry, "=")
			if !ok || !isAllowedBaseEnvVar(key) {
				continue
			}
			env = append(env, key+"="+sanitizeEnvValue(val))
		}
	}
	catVal := ""
	if cat, ok := ev.Category.Get(); ok {
		catVal = sanitizeEnvValue(redact.Text(cat.String()))
	}
	tagsVal := ""
	if len(ev.Tags) > 0 {
		rawTags := make([]string, len(ev.Tags))
		for i, tg := range ev.Tags {
			rawTags[i] = tg.String()
		}
		tagsVal = sanitizeEnvValue(redact.Text(strings.Join(rawTags, ",")))
	}
	env = append(env,
		"KAKERA_HOOK="+ev.Hook.String(),
		"KAKERA_TASK_ID="+ev.TaskID.String(),
		"KAKERA_TASK_NAME="+sanitizeEnvValue(redact.Text(ev.Name)),
		"KAKERA_CATEGORY="+catVal,
		"KAKERA_TAGS="+tagsVal,
		"KAKERA_TARGET_DIR="+sanitizeEnvValue(redact.Text(ev.TargetDir.Raw())),
		"KAKERA_FILE_COUNT="+fileCount,
		"KAKERA_FIRST_FILE="+sanitizeEnvValue(redact.Text(firstFilePath)),
		"KAKERA_ERROR_KIND="+ev.ErrorKind.String(),
		"KAKERA_ERROR_MESSAGE="+sanitizeEnvValue(ev.ErrorMessage),
	)
	return env
}

func isAllowedBaseEnvVar(key string) bool {
	switch strings.ToUpper(strings.TrimSpace(key)) {
	case "PATH", "HOME", "USER", "LOGNAME", "TMPDIR", "TEMP", "TMP",
		"LANG", "LC_ALL", "LC_CTYPE", "TZ",
		"SYSTEMROOT", "COMSPEC", "WINDIR", "PATHEXT", "USERPROFILE":
		return true
	default:
		return false
	}
}

func sanitizeEnvValue(val string) string {
	return strings.ReplaceAll(val, "\x00", "")
}

func resolveShellHookFiles(ev ports.HookEvent) (fileCount int, firstFilePath string) {
	if len(ev.Files) == 0 {
		return 0, ""
	}
	for _, f := range ev.Files {
		if !f.Selected {
			continue
		}
		if fileCount == 0 {
			firstFilePath = joinEventFilePath(ev.TargetDir, f.RelPath)
		}
		fileCount++
	}
	if fileCount == 0 {
		return len(ev.Files), joinEventFilePath(ev.TargetDir, ev.Files[0].RelPath)
	}
	return fileCount, firstFilePath
}

func joinEventFilePath(dir pathalg.LocalDir, rel pathalg.LocalRootedDest) string {
	if !dir.IsValid() || !rel.IsValid() {
		return ""
	}
	base := dir.Raw()
	switch dir.Flavor() {
	case pathalg.LocalPathFlavorPOSIX:
		if base == "/" {
			return "/" + rel.SlashPath()
		}
		return base + "/" + rel.SlashPath()
	case pathalg.LocalPathFlavorWindows:
		winRel := strings.Join(rel.Segments(), `\`)
		if strings.HasSuffix(base, `\`) {
			return base + winRel
		}
		return base + `\` + winRel
	default:
		return ""
	}
}

type limitedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	origLen := len(p)
	remaining := b.limit - b.buf.Len()
	if remaining <= 0 {
		return origLen, nil
	}
	if len(p) > remaining {
		p = p[:remaining]
	}
	_, _ = b.buf.Write(p)
	return origLen, nil
}

func (b *limitedBuffer) String() string {
	return b.buf.String()
}
