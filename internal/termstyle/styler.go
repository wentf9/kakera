package termstyle

import "strings"

const (
	sgrReset = "\x1b[0m"

	sgrBold        = "\x1b[1m"
	sgrMuted       = "\x1b[2m"
	sgrFgRed       = "\x1b[31m"
	sgrFgGreen     = "\x1b[32m"
	sgrFgYellow    = "\x1b[33m"
	sgrFgBlue      = "\x1b[34m"
	sgrFgMagenta   = "\x1b[35m"
	sgrFgCyan      = "\x1b[36m"
	sgrBoldRed     = "\x1b[1;31m"
	sgrBoldGreen   = "\x1b[1;32m"
	sgrBoldYellow  = "\x1b[1;33m"
	sgrBoldBlue    = "\x1b[1;34m"
	sgrBoldMagenta = "\x1b[1;35m"
	sgrBoldCyan    = "\x1b[1;36m"

	progressFilledBlock = "█"
	progressEmptyBlock  = "░"
	maxProgressBarWidth = 4096
)

//kakera:opaque
//kakera:failclosed
type Styler struct {
	valid   bool
	enabled bool
}

func NewStyler(enabled bool) Styler {
	return Styler{
		valid:   true,
		enabled: enabled,
	}
}

func NewStylerFromPolicy(policy Policy) Styler {
	return NewStyler(policy.ResolveEnabled())
}

func (s Styler) IsValid() bool {
	return s.valid
}

func (s Styler) Enabled() bool {
	return s.valid && s.enabled
}

func (s Styler) Paint(tone Tone, text string) string {
	if !s.Enabled() || text == "" {
		return text
	}
	open := toneSGROpen(tone)
	if open == "" {
		return text
	}
	return paintWithSGR(open, text)
}

func (s Styler) Bold(text string) string { return s.Paint(ToneBold, text) }

func (s Styler) Muted(text string) string { return s.Paint(ToneMuted, text) }

func (s Styler) Accent(text string) string { return s.Paint(ToneAccent, text) }

func (s Styler) Success(text string) string { return s.Paint(ToneSuccess, text) }

func (s Styler) Warn(text string) string { return s.Paint(ToneWarn, text) }

func (s Styler) Error(text string) string { return s.Paint(ToneError, text) }

func (s Styler) Info(text string) string { return s.Paint(ToneInfo, text) }

func (s Styler) Badge(label string, tone Tone) string {
	if label == "" {
		return ""
	}
	bracketed := "[" + label + "]"
	if !s.Enabled() {
		return bracketed
	}
	open := badgeSGROpen(tone)
	if open == "" {
		return bracketed
	}
	return paintWithSGR(open, bracketed)
}

func (s Styler) StateBadge(state string) string {
	clean := strings.TrimSpace(StripANSI(state))
	if clean == "" {
		return ""
	}
	normalized := strings.ToLower(clean)
	return s.Badge(normalized, stateTone(normalized))
}

func (s Styler) ProgressBar(percent float64, width int) string {
	if width <= 0 {
		return ""
	}
	if width > maxProgressBarWidth {
		width = maxProgressBarWidth
	}
	clamped := clampPercent(percent)
	filled := min(max(int(clamped*float64(width)/100.0+0.5), 0), width)
	empty := width - filled
	filledPart := strings.Repeat(progressFilledBlock, filled)
	emptyPart := strings.Repeat(progressEmptyBlock, empty)
	if !s.Enabled() {
		return filledPart + emptyPart
	}
	return s.Accent(filledPart) + s.Muted(emptyPart)
}

func StripANSI(s string) string {
	first := strings.IndexByte(s, 0x1b)
	if first < 0 {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	b.WriteString(s[:first])
	for i := first; i < len(s); {
		if s[i] == 0x1b {
			i = skipANSISequence(s, i)
			continue
		}
		next := strings.IndexByte(s[i:], 0x1b)
		if next < 0 {
			b.WriteString(s[i:])
			break
		}
		b.WriteString(s[i : i+next])
		i += next
	}
	return b.String()
}

func clampPercent(percent float64) float64 {
	// IEEE-754 NaN != NaN avoids importing math (banned in termstyle by archbound).
	if percent != percent || percent <= 0 {
		return 0
	}
	if percent >= 100 {
		return 100
	}
	return percent
}

func stateTone(normalized string) Tone {
	switch normalized {
	case "active":
		return ToneAccent
	case "waiting", "pending", "resolving", "verifying", "finalizing":
		return ToneInfo
	case "paused":
		return ToneWarn
	case "seeding":
		return ToneSpecial
	case "complete", "completed":
		return ToneSuccess
	case "error":
		return ToneError
	case "removed":
		return ToneMuted
	default:
		return ToneMuted
	}
}

func toneSGROpen(tone Tone) string {
	switch tone {
	case ToneBold:
		return sgrBold
	case ToneMuted:
		return sgrMuted
	case ToneAccent:
		return sgrFgCyan
	case ToneSuccess:
		return sgrFgGreen
	case ToneWarn:
		return sgrFgYellow
	case ToneError:
		return sgrFgRed
	case ToneInfo:
		return sgrFgBlue
	case ToneSpecial:
		return sgrFgMagenta
	case ToneInvalid:
		return ""
	default:
		return ""
	}
}

func badgeSGROpen(tone Tone) string {
	switch tone {
	case ToneBold:
		return sgrBold
	case ToneMuted:
		return sgrMuted
	case ToneAccent:
		return sgrBoldCyan
	case ToneSuccess:
		return sgrBoldGreen
	case ToneWarn:
		return sgrBoldYellow
	case ToneError:
		return sgrBoldRed
	case ToneInfo:
		return sgrBoldBlue
	case ToneSpecial:
		return sgrBoldMagenta
	case ToneInvalid:
		return ""
	default:
		return ""
	}
}

func paintWithSGR(open, text string) string {
	if !strings.ContainsRune(text, '\n') {
		return open + text + sgrReset
	}
	return paintLines(open, text)
}

func paintLines(open, text string) string {
	var b strings.Builder
	lineCount := strings.Count(text, "\n") + 1
	b.Grow(len(text) + lineCount*(len(open)+len(sgrReset)))
	rest := text
	for {
		line, after, hasNL := strings.Cut(rest, "\n")
		body, hasCR := strings.CutSuffix(line, "\r")
		if body != "" {
			b.WriteString(open)
			b.WriteString(body)
			b.WriteString(sgrReset)
		}
		if hasCR {
			b.WriteByte('\r')
		}
		if !hasNL {
			break
		}
		b.WriteByte('\n')
		rest = after
	}
	return b.String()
}

func skipANSISequence(s string, escIdx int) int {
	next := escIdx + 1
	if next >= len(s) {
		return len(s)
	}
	switch s[next] {
	case '[':
		return skipCSISequence(s, next+1)
	case ']':
		return skipOSCSequence(s, next+1)
	case 'P', 'X', '^', '_':
		return skipSTStringSequence(s, next+1)
	default:
		return skipTwoByteESC(s, next)
	}
}

func skipCSISequence(s string, start int) int {
	i := start
	for i < len(s) && s[i] >= 0x30 && s[i] <= 0x3f {
		i++
	}
	for i < len(s) && s[i] >= 0x20 && s[i] <= 0x2f {
		i++
	}
	if i < len(s) && s[i] >= 0x40 && s[i] <= 0x7e {
		return i + 1
	}
	return len(s)
}

func skipOSCSequence(s string, start int) int {
	for i := start; i < len(s); i++ {
		if s[i] == 0x07 {
			return i + 1
		}
		if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '\\' {
			return i + 2
		}
	}
	return len(s)
}

func skipSTStringSequence(s string, start int) int {
	for i := start; i < len(s); i++ {
		if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '\\' {
			return i + 2
		}
	}
	return len(s)
}

func skipTwoByteESC(s string, start int) int {
	i := start
	for i < len(s) && s[i] >= 0x20 && s[i] <= 0x2f {
		i++
	}
	if i < len(s) && s[i] >= 0x30 && s[i] <= 0x7e {
		return i + 1
	}
	return i
}
