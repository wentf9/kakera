package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/internal/termstyle"
)

type MoveTaskLocationRequest struct {
	Dir        string `json:"dir"`
	MoveFiles  bool   `json:"move_files"`
	AutoResume bool   `json:"auto_resume"`
	Resume     bool   `json:"resume"`
}

type RelocateFlags struct {
	Client                          ClientFlags
	ID, Dir                         string
	MoveFiles, NoAutoResume, Resume bool
}

func FormatRelocateUsage(progName string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Usage:\n  %s relocate [flags] <id>\n\nFlags:\n"+
		"  -d, --dir <path>           New task directory path (required)\n"+
		"      --move-files           Move existing files on disk to the new directory\n"+
		"      --no-auto-resume       Do not auto-resume active/seeding tasks after relocating\n"+
		"      --resume               Also resume paused or errored tasks after relocating\n", normalizeProgName(progName))
	appendClientFlagsUsage(&b, "relocate")
	return b.String()
}

func validateLocationDir(raw string) (string, error) {
	if strings.ContainsAny(raw, "\x00\r\n") {
		return "", fmt.Errorf("%w: dir must not contain control characters", ErrInvalidArgs)
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("%w: dir must not be empty", ErrInvalidArgs)
	}
	return trimmed, nil
}

func (c *APIClient) MoveTaskLocation(ctx context.Context, id string, req MoveTaskLocationRequest) (TaskDTO, error) {
	cleanID, err := parseCLIValidTaskID(id)
	if err != nil {
		return TaskDTO{}, err
	}
	dir, err := validateLocationDir(req.Dir)
	if err != nil {
		return TaskDTO{}, err
	}
	req.Dir = dir
	var out TaskDTO
	return out, c.doJSON(ctx, http.MethodPost, "/kakera/api/v1/tasks/"+cleanID+"/location", nil, req, &out)
}

func parseRelocateFlags(args []string) (RelocateFlags, bool, error) {
	var f RelocateFlags
	var deferred clientDeferredErrs
	fs := flag.NewFlagSet("relocate", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	registerClientFlags(fs, &f.Client, &deferred)
	fs.StringVar(&f.Dir, "dir", "", "")
	fs.StringVar(&f.Dir, "d", "", "")
	fs.BoolVar(&f.MoveFiles, "move-files", false, "")
	fs.BoolVar(&f.NoAutoResume, "no-auto-resume", false, "")
	fs.BoolVar(&f.Resume, "resume", false, "")
	posArgs, helpReq, err := parseClientFlagSet(fs, args, &deferred)
	if err != nil {
		return RelocateFlags{}, false, err
	}
	if helpReq {
		return RelocateFlags{}, true, nil
	}
	if f.ID, err = validateSingleTaskIDArg("relocate", posArgs); err != nil {
		return RelocateFlags{}, false, err
	}
	dir, err := validateLocationDir(f.Dir)
	if err != nil {
		return RelocateFlags{}, false, err
	}
	f.Dir = dir
	return f, false, nil
}

func runRelocateCommand(ctx context.Context, client *APIClient, f RelocateFlags, jsonMode bool, out io.Writer, styler termstyle.Styler) error {
	tk, err := client.MoveTaskLocation(ctx, f.ID, MoveTaskLocationRequest{Dir: f.Dir, MoveFiles: f.MoveFiles, AutoResume: !f.NoAutoResume, Resume: f.Resume})
	if err != nil {
		return err
	}
	if jsonMode {
		return RenderJSON(out, tk)
	}
	_, err = fmt.Fprintf(out, "%s %s %s %s\n", styler.Success("Relocated"), styler.Bold(tk.ID), styler.StateBadge(tk.State), redact.Text(tk.Dir))
	return err
}
