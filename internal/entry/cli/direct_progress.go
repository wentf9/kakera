package cli

import (
	"fmt"
	"io"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/internal/termstyle"
)

const (
	directProgressBarWidth = 20
	maxDirectDisplayName   = 48
	maxETADays             = 99
	secondsPerMinute       = 60
	secondsPerHour         = 3600
	secondsPerDay          = 86400
	ansiClearLinePrefix    = "\r\x1b[2K"
)

type DirectProgressSnapshot struct {
	ID              string
	Name            string
	Protocol        string
	State           string
	TotalLength     int64
	CompletedLength int64
	VerifiedLength  int64
	UploadedLength  int64
	DownloadSpeed   int64
	UploadSpeed     int64
	Connections     int
	NumSeeders      int
	Elapsed         time.Duration
}

//kakera:opaque
//kakera:failclosed
type DirectProgressRenderer struct {
	valid       bool
	w           io.Writer
	isTTY       bool
	styler      termstyle.Styler
	frame       int
	renderedTTY bool
}

func NewDirectProgressRenderer(w io.Writer, isTTY bool, styler termstyle.Styler) *DirectProgressRenderer {
	if w == nil {
		return &DirectProgressRenderer{}
	}
	return &DirectProgressRenderer{
		valid:  true,
		w:      w,
		isTTY:  isTTY,
		styler: styler,
	}
}

func (r *DirectProgressRenderer) IsValid() bool {
	return r != nil && r.valid && r.w != nil
}

func (r *DirectProgressRenderer) Update(snap DirectProgressSnapshot) error {
	if !r.IsValid() {
		return nil
	}
	line := r.formatLine(snap)
	r.frame++
	if r.isTTY {
		r.renderedTTY = true
		_, err := io.WriteString(r.w, ansiClearLinePrefix+line)
		return err
	}
	_, err := io.WriteString(r.w, line+"\n")
	return err
}

func (r *DirectProgressRenderer) Finish() error {
	if !r.IsValid() || !r.isTTY || !r.renderedTTY {
		return nil
	}
	r.renderedTTY = false
	_, err := io.WriteString(r.w, ansiClearLinePrefix)
	return err
}

func (r *DirectProgressRenderer) formatLine(snap DirectProgressSnapshot) string {
	state := normalizeDirectState(snap.State)
	doneBytes := max(snap.CompletedLength, int64(0))
	if state == "verifying" {
		doneBytes = max(snap.VerifiedLength, int64(0))
		if snap.TotalLength > 0 && doneBytes > snap.TotalLength {
			doneBytes = snap.TotalLength
		}
	}

	badge := r.styler.StateBadge(state)
	progressPart := r.formatProgressPart(snap.TotalLength, doneBytes)
	speedPart := r.formatSpeedPart(snap, state)
	connPart := formatDirectConnPart(snap, state)
	etaPart := formatDirectETAPart(snap, state, doneBytes)
	namePart := formatDirectName(snap.Name, snap.ID)

	parts := []string{badge, progressPart, speedPart, connPart, etaPart}
	if namePart != "" {
		parts = append(parts, namePart)
	}
	return strings.Join(parts, " ")
}

func (r *DirectProgressRenderer) formatProgressPart(totalLength, doneBytes int64) string {
	if totalLength > 0 {
		pct := CalcPercent(doneBytes, totalLength)
		bar := r.styler.ProgressBar(pct, directProgressBarWidth)
		return fmt.Sprintf("%s %5.1f%% %s/%s", bar, pct, FormatBytes(doneBytes), FormatBytes(totalLength))
	}
	spin := directSpinnerFrame(r.frame)
	if r.styler.Enabled() {
		spin = r.styler.Accent(spin)
	}
	return fmt.Sprintf("%s %s", spin, FormatBytes(doneBytes))
}

func (r *DirectProgressRenderer) formatSpeedPart(snap DirectProgressSnapshot, state string) string {
	dl := FormatSpeed(snap.DownloadSpeed)
	if snap.DownloadSpeed > 0 {
		dl = r.styler.Accent(dl)
	} else {
		dl = r.styler.Muted(dl)
	}
	if !shouldShowUploadSpeed(snap, state) {
		return dl
	}
	ul := FormatSpeed(snap.UploadSpeed)
	if snap.UploadSpeed > 0 {
		ul = r.styler.Info(ul)
	} else {
		ul = r.styler.Muted(ul)
	}
	return fmt.Sprintf("DL:%s UL:%s", dl, ul)
}

func shouldShowUploadSpeed(snap DirectProgressSnapshot, state string) bool {
	proto := strings.ToLower(strings.TrimSpace(snap.Protocol))
	return state == "seeding" || proto == "bt" || proto == "bittorrent" || snap.UploadSpeed > 0
}

func formatDirectConnPart(snap DirectProgressSnapshot, state string) string {
	conns := max(snap.Connections, 0)
	seeders := max(snap.NumSeeders, 0)
	proto := strings.ToLower(strings.TrimSpace(snap.Protocol))
	if state == "seeding" || proto == "bt" || proto == "bittorrent" || seeders > 0 {
		return fmt.Sprintf("CN:%d SD:%d", conns, seeders)
	}
	return fmt.Sprintf("CN:%d", conns)
}

func formatDirectETAPart(snap DirectProgressSnapshot, state string, doneBytes int64) string {
	if state == "seeding" {
		return fmt.Sprintf("UP:%s %s", FormatBytes(max(snap.UploadedLength, int64(0))), FormatElapsed(snap.Elapsed))
	}
	if snap.TotalLength > 0 {
		remaining := max(snap.TotalLength-doneBytes, int64(0))
		return "ETA:" + FormatETA(remaining, snap.DownloadSpeed)
	}
	return FormatElapsed(snap.Elapsed)
}

func normalizeDirectState(raw string) string {
	clean := strings.ToLower(strings.TrimSpace(termstyle.StripANSI(raw)))
	if clean == "" {
		return "pending"
	}
	return clean
}

func directSpinnerFrame(index int) string {
	frames := []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}
	if index < 0 {
		index = 0
	}
	return frames[index%len(frames)]
}

func formatDirectName(name, id string) string {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return ShortTaskID(strings.TrimSpace(id))
	}
	cleaned := redact.Text(trimmed)
	if hasDirectURIScheme(cleaned) {
		cleaned = redact.URL(cleaned)
	}
	cleaned = sanitizeSingleLineText(termstyle.StripANSI(cleaned))
	return truncateRunes(cleaned, maxDirectDisplayName)
}

func sanitizeSingleLineText(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if unicode.IsControl(r) {
			b.WriteByte(' ')
			continue
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	if maxRunes <= 3 {
		return string([]rune(s)[:maxRunes])
	}
	runes := []rune(s)
	return string(runes[:maxRunes-3]) + "..."
}

func FormatETA(remainingBytes, speedBps int64) string {
	if remainingBytes <= 0 {
		return "0s"
	}
	if speedBps <= 0 {
		return "--"
	}
	secs := remainingBytes / speedBps
	if remainingBytes%speedBps != 0 {
		secs++
	}
	if secs >= maxETADays*secondsPerDay {
		return ">99d"
	}
	return formatCompactSeconds(secs)
}

func formatCompactSeconds(secs int64) string {
	switch {
	case secs < secondsPerMinute:
		return fmt.Sprintf("%ds", secs)
	case secs < secondsPerHour:
		return fmt.Sprintf("%dm%02ds", secs/secondsPerMinute, secs%secondsPerMinute)
	case secs < secondsPerDay:
		h := secs / secondsPerHour
		m := (secs % secondsPerHour) / secondsPerMinute
		s := secs % secondsPerMinute
		return fmt.Sprintf("%dh%02dm%02ds", h, m, s)
	default:
		d := secs / secondsPerDay
		h := (secs % secondsPerDay) / secondsPerHour
		return fmt.Sprintf("%dd%02dh", d, h)
	}
}

func FormatElapsed(d time.Duration) string {
	if d <= 0 {
		return "0.0s"
	}
	if d < time.Minute {
		return fmt.Sprintf("%.1fs", d.Seconds())
	}
	totalSecs := int64(d / time.Second)
	if d < time.Hour {
		return fmt.Sprintf("%dm%02ds", totalSecs/secondsPerMinute, totalSecs%secondsPerMinute)
	}
	h := totalSecs / secondsPerHour
	m := (totalSecs % secondsPerHour) / secondsPerMinute
	s := totalSecs % secondsPerMinute
	return fmt.Sprintf("%dh%02dm%02ds", h, m, s)
}

func RenderDirectCompleted(w io.Writer, task TaskDTO, elapsed time.Duration, styler termstyle.Styler) error {
	if w == nil {
		return nil
	}
	sizeBytes := task.Progress.TotalLength
	if sizeBytes < 0 {
		sizeBytes = max(task.Progress.CompletedLength, int64(0))
	}
	avgSpeed := calcAverageSpeed(sizeBytes, elapsed)

	safeName := sanitizeSingleLineText(termstyle.StripANSI(displayTaskName(task)))
	var b strings.Builder
	fmt.Fprintf(
		&b,
		"%s %s (%s in %s, avg %s",
		styler.Success("Completed"),
		styler.Bold(safeName),
		FormatBytes(sizeBytes),
		FormatElapsed(elapsed),
		styler.Accent(FormatSpeed(avgSpeed)),
	)
	if task.Progress.UploadedLength > 0 {
		fmt.Fprintf(&b, ", uploaded %s", FormatBytes(task.Progress.UploadedLength))
	}
	b.WriteString(")\n")

	if savedPath := sanitizeSingleLineText(termstyle.StripANSI(directSavedPathSummary(task))); savedPath != "" {
		fmt.Fprintf(&b, "  %s %s\n", styler.Muted("Saved to:"), savedPath)
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func calcAverageSpeed(sizeBytes int64, elapsed time.Duration) int64 {
	if sizeBytes <= 0 || elapsed <= 0 {
		return 0
	}
	secs := elapsed.Seconds()
	if secs <= 0 {
		return 0
	}
	return int64(float64(sizeBytes) / secs)
}

func directSavedPathSummary(task TaskDTO) string {
	if len(task.Files) == 1 && strings.TrimSpace(task.Files[0].Path) != "" {
		return task.Files[0].Path
	}
	if len(task.Files) > 1 {
		if strings.TrimSpace(task.Dir) != "" {
			return fmt.Sprintf("%s (%d files)", task.Dir, len(task.Files))
		}
		return fmt.Sprintf("%d files", len(task.Files))
	}
	return strings.TrimSpace(task.Dir)
}
