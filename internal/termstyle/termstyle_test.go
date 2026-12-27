package termstyle_test

import (
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/wentf9/kakera/internal/termstyle"
)

func envMap(kv map[string]string) func(string) (string, bool) {
	return func(key string) (string, bool) {
		v, ok := kv[key]
		return v, ok
	}
}

func TestColorModeZeroValueFailClosedAndParse(t *testing.T) {
	var zero termstyle.ColorMode
	if zero != termstyle.ColorModeInvalid {
		t.Fatalf("zero ColorMode = %v, want ColorModeInvalid", zero)
	}
	if zero.IsValid() {
		t.Fatal("zero ColorMode must fail closed (IsValid == false)")
	}
	if got := zero.String(); got != "invalid" {
		t.Fatalf("zero ColorMode.String() = %q, want %q", got, "invalid")
	}

	outOfRange := termstyle.ColorMode(99)
	if outOfRange.IsValid() {
		t.Fatal("out-of-range ColorMode must fail closed")
	}
	if got := outOfRange.String(); got != "invalid" {
		t.Fatalf("out-of-range ColorMode.String() = %q, want %q", got, "invalid")
	}

	validCases := []struct {
		raw      string
		want     termstyle.ColorMode
		wantText string
	}{
		{raw: "auto", want: termstyle.ColorModeAuto, wantText: "auto"},
		{raw: "  AUTO  ", want: termstyle.ColorModeAuto, wantText: "auto"},
		{raw: "always", want: termstyle.ColorModeAlways, wantText: "always"},
		{raw: "\tAlways\n", want: termstyle.ColorModeAlways, wantText: "always"},
		{raw: "never", want: termstyle.ColorModeNever, wantText: "never"},
		{raw: "NEVER", want: termstyle.ColorModeNever, wantText: "never"},
	}
	for _, tc := range validCases {
		got, err := termstyle.ParseColorMode(tc.raw)
		if err != nil {
			t.Fatalf("ParseColorMode(%q) unexpected error: %v", tc.raw, err)
		}
		if got != tc.want {
			t.Errorf("ParseColorMode(%q) = %v, want %v", tc.raw, got, tc.want)
		}
		if !got.IsValid() {
			t.Errorf("ParseColorMode(%q).IsValid() = false, want true", tc.raw)
		}
		if got.String() != tc.wantText {
			t.Errorf("ParseColorMode(%q).String() = %q, want %q", tc.raw, got.String(), tc.wantText)
		}
	}

	invalidInputs := []string{"", "   ", "true", "false", "yes", "no", "invalid", "ansi", "auto-detect"}
	for _, raw := range invalidInputs {
		got, err := termstyle.ParseColorMode(raw)
		if !errors.Is(err, termstyle.ErrInvalidColorMode) {
			t.Errorf("ParseColorMode(%q) err = %v, want ErrInvalidColorMode", raw, err)
		}
		if got != termstyle.ColorModeInvalid {
			t.Errorf("ParseColorMode(%q) = %v, want ColorModeInvalid", raw, got)
		}
	}
}

func TestToneZeroValueFailClosedAndParse(t *testing.T) {
	var zero termstyle.Tone
	if zero != termstyle.ToneInvalid || zero.IsValid() || zero.String() != "invalid" {
		t.Fatalf("zero Tone = (%v, valid=%v, str=%q), want invalid", zero, zero.IsValid(), zero.String())
	}
	outOfRange := termstyle.Tone(200)
	if outOfRange.IsValid() || outOfRange.String() != "invalid" {
		t.Fatalf("out-of-range Tone = (valid=%v, str=%q), want invalid", outOfRange.IsValid(), outOfRange.String())
	}

	validCases := []struct {
		raw  string
		want termstyle.Tone
	}{
		{raw: "bold", want: termstyle.ToneBold},
		{raw: " muted ", want: termstyle.ToneMuted},
		{raw: "ACCENT", want: termstyle.ToneAccent},
		{raw: "success", want: termstyle.ToneSuccess},
		{raw: "warn", want: termstyle.ToneWarn},
		{raw: "error", want: termstyle.ToneError},
		{raw: "info", want: termstyle.ToneInfo},
		{raw: "special", want: termstyle.ToneSpecial},
	}
	for _, tc := range validCases {
		got, err := termstyle.ParseTone(tc.raw)
		if err != nil {
			t.Fatalf("ParseTone(%q) unexpected error: %v", tc.raw, err)
		}
		if got != tc.want || !got.IsValid() || got.String() != strings.ToLower(strings.TrimSpace(tc.raw)) {
			t.Errorf("ParseTone(%q) = (%v, valid=%v, str=%q), want %v", tc.raw, got, got.IsValid(), got.String(), tc.want)
		}
	}

	for _, bad := range []string{"", " ", "invalid", "primary", "danger"} {
		got, err := termstyle.ParseTone(bad)
		if !errors.Is(err, termstyle.ErrInvalidTone) || got != termstyle.ToneInvalid {
			t.Errorf("ParseTone(%q) = (%v, %v), want (ToneInvalid, ErrInvalidTone)", bad, got, err)
		}
	}
}

func TestResolveColorEnabledPrecedenceMatrix(t *testing.T) {
	cases := []struct {
		name  string
		mode  termstyle.ColorMode
		isTTY bool
		env   map[string]string
		nilFn bool
		want  bool
	}{
		{
			name:  "invalid_mode_fails_closed_even_on_tty_and_force",
			mode:  termstyle.ColorModeInvalid,
			isTTY: true,
			env:   map[string]string{"CLICOLOR_FORCE": "1"},
			want:  false,
		},
		{
			name:  "unknown_mode_fails_closed",
			mode:  termstyle.ColorMode(42),
			isTTY: true,
			env:   map[string]string{"CLICOLOR_FORCE": "1"},
			want:  false,
		},
		{
			name:  "never_overrides_tty_and_clicolor_force",
			mode:  termstyle.ColorModeNever,
			isTTY: true,
			env:   map[string]string{"CLICOLOR_FORCE": "1", "TERM": "xterm-256color"},
			want:  false,
		},
		{
			name:  "always_overrides_no_color_dumb_clicolor0_and_non_tty",
			mode:  termstyle.ColorModeAlways,
			isTTY: false,
			env:   map[string]string{"NO_COLOR": "1", "TERM": "dumb", "CLICOLOR": "0"},
			want:  true,
		},
		{
			name:  "auto_no_color_1_disables_on_tty",
			mode:  termstyle.ColorModeAuto,
			isTTY: true,
			env:   map[string]string{"NO_COLOR": "1"},
			want:  false,
		},
		{
			name:  "auto_no_color_0_is_non_empty_and_still_disables",
			mode:  termstyle.ColorModeAuto,
			isTTY: true,
			env:   map[string]string{"NO_COLOR": "0"},
			want:  false,
		},
		{
			name:  "auto_no_color_overrides_clicolor_force",
			mode:  termstyle.ColorModeAuto,
			isTTY: true,
			env:   map[string]string{"NO_COLOR": "1", "CLICOLOR_FORCE": "1"},
			want:  false,
		},
		{
			name:  "auto_no_color_empty_string_does_not_disable",
			mode:  termstyle.ColorModeAuto,
			isTTY: true,
			env:   map[string]string{"NO_COLOR": ""},
			want:  true,
		},
		{
			name:  "auto_term_dumb_disables_even_on_tty_and_force",
			mode:  termstyle.ColorModeAuto,
			isTTY: true,
			env:   map[string]string{"TERM": "dumb", "CLICOLOR_FORCE": "1"},
			want:  false,
		},
		{
			name:  "auto_term_dumb_case_insensitive_with_spaces",
			mode:  termstyle.ColorModeAuto,
			isTTY: true,
			env:   map[string]string{"TERM": "  DUMB  "},
			want:  false,
		},
		{
			name:  "auto_clicolor_force_enables_on_non_tty",
			mode:  termstyle.ColorModeAuto,
			isTTY: false,
			env:   map[string]string{"CLICOLOR_FORCE": "1"},
			want:  true,
		},
		{
			name:  "auto_clicolor_force_overrides_clicolor_0",
			mode:  termstyle.ColorModeAuto,
			isTTY: false,
			env:   map[string]string{"CLICOLOR": "0", "CLICOLOR_FORCE": "yes"},
			want:  true,
		},
		{
			name:  "auto_clicolor_force_0_falls_back_to_tty_false",
			mode:  termstyle.ColorModeAuto,
			isTTY: false,
			env:   map[string]string{"CLICOLOR_FORCE": "0"},
			want:  false,
		},
		{
			name:  "auto_clicolor_force_0_falls_back_to_tty_true",
			mode:  termstyle.ColorModeAuto,
			isTTY: true,
			env:   map[string]string{"CLICOLOR_FORCE": "0"},
			want:  true,
		},
		{
			name:  "auto_clicolor_force_whitespace_only_is_inactive",
			mode:  termstyle.ColorModeAuto,
			isTTY: false,
			env:   map[string]string{"CLICOLOR_FORCE": "   "},
			want:  false,
		},
		{
			name:  "auto_clicolor_0_disables_on_tty",
			mode:  termstyle.ColorModeAuto,
			isTTY: true,
			env:   map[string]string{"CLICOLOR": "0"},
			want:  false,
		},
		{
			name:  "auto_clicolor_0_with_spaces_disables_on_tty",
			mode:  termstyle.ColorModeAuto,
			isTTY: true,
			env:   map[string]string{"CLICOLOR": " 0 "},
			want:  false,
		},
		{
			name:  "auto_clicolor_1_does_not_force_on_non_tty",
			mode:  termstyle.ColorModeAuto,
			isTTY: false,
			env:   map[string]string{"CLICOLOR": "1"},
			want:  false,
		},
		{
			name:  "auto_tty_true_clean_env_enables",
			mode:  termstyle.ColorModeAuto,
			isTTY: true,
			env:   map[string]string{"TERM": "xterm-256color"},
			want:  true,
		},
		{
			name:  "auto_tty_false_clean_env_disables",
			mode:  termstyle.ColorModeAuto,
			isTTY: false,
			env:   map[string]string{"TERM": "xterm-256color"},
			want:  false,
		},
		{
			name:  "auto_nil_lookup_env_uses_tty_true",
			mode:  termstyle.ColorModeAuto,
			isTTY: true,
			nilFn: true,
			want:  true,
		},
		{
			name:  "auto_nil_lookup_env_uses_tty_false",
			mode:  termstyle.ColorModeAuto,
			isTTY: false,
			nilFn: true,
			want:  false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var lookup func(string) (string, bool)
			if !tc.nilFn {
				lookup = envMap(tc.env)
			}
			got := termstyle.ResolveColorEnabled(tc.mode, tc.isTTY, lookup)
			if got != tc.want {
				t.Errorf("ResolveColorEnabled(%v, %v, env=%v) = %v, want %v", tc.mode, tc.isTTY, tc.env, got, tc.want)
			}
			policy := termstyle.Policy{Mode: tc.mode, IsTTY: tc.isTTY, LookupEnv: lookup}
			if policy.ResolveEnabled() != tc.want {
				t.Errorf("Policy.ResolveEnabled() = %v, want %v", policy.ResolveEnabled(), tc.want)
			}
			st := termstyle.NewStylerFromPolicy(policy)
			if !st.IsValid() || st.Enabled() != tc.want {
				t.Errorf("NewStylerFromPolicy() = (valid=%v, enabled=%v), want (true, %v)", st.IsValid(), st.Enabled(), tc.want)
			}
			if policy.Styler() != st {
				t.Errorf("Policy.Styler() = %+v, want %+v", policy.Styler(), st)
			}
		})
	}
}

func TestPolicyZeroValueFailClosed(t *testing.T) {
	var p termstyle.Policy
	if p.ResolveEnabled() {
		t.Fatal("zero Policy.ResolveEnabled() must be false")
	}
	if p.Styler().Enabled() {
		t.Fatal("zero Policy.Styler().Enabled() must be false")
	}
}

func TestStylerZeroValueFailClosed(t *testing.T) {
	var zero termstyle.Styler
	if zero.IsValid() {
		t.Fatal("zero Styler.IsValid() must be false")
	}
	if zero.Enabled() {
		t.Fatal("zero Styler.Enabled() must be false")
	}
	if got := zero.Bold("title"); got != "title" {
		t.Errorf("zero.Bold = %q, want %q", got, "title")
	}
	if got := zero.Muted("dim"); got != "dim" {
		t.Errorf("zero.Muted = %q, want %q", got, "dim")
	}
	if got := zero.Accent("hl"); got != "hl" {
		t.Errorf("zero.Accent = %q, want %q", got, "hl")
	}
	if got := zero.Success("ok"); got != "ok" {
		t.Errorf("zero.Success = %q, want %q", got, "ok")
	}
	if got := zero.Warn("careful"); got != "careful" {
		t.Errorf("zero.Warn = %q, want %q", got, "careful")
	}
	if got := zero.Error("boom"); got != "boom" {
		t.Errorf("zero.Error = %q, want %q", got, "boom")
	}
	if got := zero.Info("note"); got != "note" {
		t.Errorf("zero.Info = %q, want %q", got, "note")
	}
	if got := zero.Badge("LIVE", termstyle.ToneSuccess); got != "[LIVE]" {
		t.Errorf("zero.Badge = %q, want %q", got, "[LIVE]")
	}
	if got := zero.StateBadge("active"); got != "[active]" {
		t.Errorf("zero.StateBadge = %q, want %q", got, "[active]")
	}
	if got := zero.ProgressBar(50, 10); got != "█████░░░░░" {
		t.Errorf("zero.ProgressBar = %q, want %q", got, "█████░░░░░")
	}
}

func TestStylerSemanticMethodsColorOnAndOff(t *testing.T) {
	on := termstyle.NewStyler(true)
	off := termstyle.NewStyler(false)
	if !on.IsValid() || !on.Enabled() {
		t.Fatalf("NewStyler(true) = (valid=%v, enabled=%v), want (true, true)", on.IsValid(), on.Enabled())
	}
	if !off.IsValid() || off.Enabled() {
		t.Fatalf("NewStyler(false) = (valid=%v, enabled=%v), want (true, false)", off.IsValid(), off.Enabled())
	}

	checks := []struct {
		name string
		fn   func(termstyle.Styler, string) string
		want string
	}{
		{name: "Bold", fn: termstyle.Styler.Bold, want: "\x1b[1mtext\x1b[0m"},
		{name: "Muted", fn: termstyle.Styler.Muted, want: "\x1b[2mtext\x1b[0m"},
		{name: "Accent", fn: termstyle.Styler.Accent, want: "\x1b[36mtext\x1b[0m"},
		{name: "Success", fn: termstyle.Styler.Success, want: "\x1b[32mtext\x1b[0m"},
		{name: "Warn", fn: termstyle.Styler.Warn, want: "\x1b[33mtext\x1b[0m"},
		{name: "Error", fn: termstyle.Styler.Error, want: "\x1b[31mtext\x1b[0m"},
		{name: "Info", fn: termstyle.Styler.Info, want: "\x1b[34mtext\x1b[0m"},
	}

	for _, tc := range checks {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.fn(on, "text"); got != tc.want {
				t.Errorf("%s enabled = %q, want %q", tc.name, got, tc.want)
			}
			if got := termstyle.StripANSI(tc.fn(on, "text")); got != "text" {
				t.Errorf("StripANSI(%s enabled) = %q, want %q", tc.name, got, "text")
			}
			if got := tc.fn(off, "text"); got != "text" {
				t.Errorf("%s disabled = %q, want %q", tc.name, got, "text")
			}
			if got := tc.fn(on, ""); got != "" {
				t.Errorf("%s enabled empty = %q, want empty", tc.name, got)
			}
			if got := tc.fn(off, ""); got != "" {
				t.Errorf("%s disabled empty = %q, want empty", tc.name, got)
			}
		})
	}

	if got := on.Paint(termstyle.ToneSpecial, "seed"); got != "\x1b[35mseed\x1b[0m" {
		t.Errorf("Paint(ToneSpecial) = %q, want %q", got, "\x1b[35mseed\x1b[0m")
	}
	if got := on.Paint(termstyle.ToneInvalid, "plain"); got != "plain" {
		t.Errorf("Paint(ToneInvalid) = %q, want %q", got, "plain")
	}
	if got := on.Paint(termstyle.Tone(99), "plain"); got != "plain" {
		t.Errorf("Paint(Tone(99)) = %q, want %q", got, "plain")
	}
}

func TestStylerMultilinePainting(t *testing.T) {
	on := termstyle.NewStyler(true)
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "two_lines",
			in:   "line1\nline2",
			want: "\x1b[31mline1\x1b[0m\n\x1b[31mline2\x1b[0m",
		},
		{
			name: "crlf_lines",
			in:   "line1\r\nline2\r\n",
			want: "\x1b[31mline1\x1b[0m\r\n\x1b[31mline2\x1b[0m\r\n",
		},
		{
			name: "blank_middle_line_no_dangling_reset",
			in:   "top\n\nbottom",
			want: "\x1b[31mtop\x1b[0m\n\n\x1b[31mbottom\x1b[0m",
		},
		{
			name: "only_newline",
			in:   "\n",
			want: "\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := on.Error(tc.in)
			if got != tc.want {
				t.Errorf("Error(%q) = %q, want %q", tc.in, got, tc.want)
			}
			if stripped := termstyle.StripANSI(got); stripped != tc.in {
				t.Errorf("StripANSI(Error(%q)) = %q, want %q", tc.in, stripped, tc.in)
			}
		})
	}
}

func TestStylerBadge(t *testing.T) {
	on := termstyle.NewStyler(true)
	off := termstyle.NewStyler(false)

	cases := []struct {
		tone    termstyle.Tone
		wantOn  string
		wantOff string
	}{
		{tone: termstyle.ToneBold, wantOn: "\x1b[1m[tag]\x1b[0m", wantOff: "[tag]"},
		{tone: termstyle.ToneMuted, wantOn: "\x1b[2m[tag]\x1b[0m", wantOff: "[tag]"},
		{tone: termstyle.ToneAccent, wantOn: "\x1b[1;36m[tag]\x1b[0m", wantOff: "[tag]"},
		{tone: termstyle.ToneSuccess, wantOn: "\x1b[1;32m[tag]\x1b[0m", wantOff: "[tag]"},
		{tone: termstyle.ToneWarn, wantOn: "\x1b[1;33m[tag]\x1b[0m", wantOff: "[tag]"},
		{tone: termstyle.ToneError, wantOn: "\x1b[1;31m[tag]\x1b[0m", wantOff: "[tag]"},
		{tone: termstyle.ToneInfo, wantOn: "\x1b[1;34m[tag]\x1b[0m", wantOff: "[tag]"},
		{tone: termstyle.ToneSpecial, wantOn: "\x1b[1;35m[tag]\x1b[0m", wantOff: "[tag]"},
		{tone: termstyle.ToneInvalid, wantOn: "[tag]", wantOff: "[tag]"},
		{tone: termstyle.Tone(99), wantOn: "[tag]", wantOff: "[tag]"},
	}

	for _, tc := range cases {
		if got := on.Badge("tag", tc.tone); got != tc.wantOn {
			t.Errorf("on.Badge(%v) = %q, want %q", tc.tone, got, tc.wantOn)
		}
		if got := off.Badge("tag", tc.tone); got != tc.wantOff {
			t.Errorf("off.Badge(%v) = %q, want %q", tc.tone, got, tc.wantOff)
		}
		if got := on.Badge("", tc.tone); got != "" {
			t.Errorf("on.Badge(\"\", %v) = %q, want empty", tc.tone, got)
		}
		if got := off.Badge("", tc.tone); got != "" {
			t.Errorf("off.Badge(\"\", %v) = %q, want empty", tc.tone, got)
		}
	}
}

func TestStylerStateBadge(t *testing.T) {
	on := termstyle.NewStyler(true)
	off := termstyle.NewStyler(false)

	primary := []struct {
		state   string
		wantOn  string
		wantOff string
	}{
		{state: "active", wantOn: "\x1b[1;36m[active]\x1b[0m", wantOff: "[active]"},
		{state: "waiting", wantOn: "\x1b[1;34m[waiting]\x1b[0m", wantOff: "[waiting]"},
		{state: "paused", wantOn: "\x1b[1;33m[paused]\x1b[0m", wantOff: "[paused]"},
		{state: "seeding", wantOn: "\x1b[1;35m[seeding]\x1b[0m", wantOff: "[seeding]"},
		{state: "complete", wantOn: "\x1b[1;32m[complete]\x1b[0m", wantOff: "[complete]"},
		{state: "error", wantOn: "\x1b[1;31m[error]\x1b[0m", wantOff: "[error]"},
		{state: "removed", wantOn: "\x1b[2m[removed]\x1b[0m", wantOff: "[removed]"},
	}

	seenPrefixes := make(map[string]string, len(primary))
	for _, tc := range primary {
		gotOn := on.StateBadge(tc.state)
		if gotOn != tc.wantOn {
			t.Errorf("on.StateBadge(%q) = %q, want %q", tc.state, gotOn, tc.wantOn)
		}
		gotOff := off.StateBadge(tc.state)
		if gotOff != tc.wantOff {
			t.Errorf("off.StateBadge(%q) = %q, want %q", tc.state, gotOff, tc.wantOff)
		}
		if termstyle.StripANSI(gotOn) != gotOff {
			t.Errorf("StripANSI(on.StateBadge(%q)) = %q, want %q", tc.state, termstyle.StripANSI(gotOn), gotOff)
		}
		prefix, suffix, found := strings.Cut(gotOn, gotOff)
		if !found || suffix != "\x1b[0m" {
			t.Errorf("on.StateBadge(%q) = %q, expected %q wrapped with SGR and reset", tc.state, gotOn, gotOff)
		}
		if prev, dup := seenPrefixes[prefix]; dup {
			t.Errorf("states %q and %q share identical SGR prefix %q", prev, tc.state, prefix)
		}
		seenPrefixes[prefix] = tc.state
	}

	extra := []struct {
		raw     string
		wantOn  string
		wantOff string
	}{
		{raw: "  ACTIVE  ", wantOn: "\x1b[1;36m[active]\x1b[0m", wantOff: "[active]"},
		{raw: "completed", wantOn: "\x1b[1;32m[completed]\x1b[0m", wantOff: "[completed]"},
		{raw: "pending", wantOn: "\x1b[1;34m[pending]\x1b[0m", wantOff: "[pending]"},
		{raw: "resolving", wantOn: "\x1b[1;34m[resolving]\x1b[0m", wantOff: "[resolving]"},
		{raw: "verifying", wantOn: "\x1b[1;34m[verifying]\x1b[0m", wantOff: "[verifying]"},
		{raw: "finalizing", wantOn: "\x1b[1;34m[finalizing]\x1b[0m", wantOff: "[finalizing]"},
		{raw: "custom", wantOn: "\x1b[2m[custom]\x1b[0m", wantOff: "[custom]"},
		{raw: "\x1b[31mactive\x1b[0m", wantOn: "\x1b[1;36m[active]\x1b[0m", wantOff: "[active]"},
		{raw: "", wantOn: "", wantOff: ""},
		{raw: "   ", wantOn: "", wantOff: ""},
		{raw: "\x1b[31m\x1b[0m", wantOn: "", wantOff: ""},
	}
	for _, tc := range extra {
		if got := on.StateBadge(tc.raw); got != tc.wantOn {
			t.Errorf("on.StateBadge(%q) = %q, want %q", tc.raw, got, tc.wantOn)
		}
		if got := off.StateBadge(tc.raw); got != tc.wantOff {
			t.Errorf("off.StateBadge(%q) = %q, want %q", tc.raw, got, tc.wantOff)
		}
	}
}

func TestStylerProgressBarEdgeCases(t *testing.T) {
	on := termstyle.NewStyler(true)
	off := termstyle.NewStyler(false)

	zero := 0.0
	nanVal := zero / zero
	posInf := 1.0 / zero
	negInf := -1.0 / zero

	cases := []struct {
		name    string
		percent float64
		width   int
		wantOff string
		wantOn  string
	}{
		{
			name:    "zero_percent",
			percent: 0,
			width:   10,
			wantOff: "░░░░░░░░░░",
			wantOn:  "\x1b[2m░░░░░░░░░░\x1b[0m",
		},
		{
			name:    "fifty_percent",
			percent: 50,
			width:   10,
			wantOff: "█████░░░░░",
			wantOn:  "\x1b[36m█████\x1b[0m\x1b[2m░░░░░\x1b[0m",
		},
		{
			name:    "hundred_percent",
			percent: 100,
			width:   10,
			wantOff: "██████████",
			wantOn:  "\x1b[36m██████████\x1b[0m",
		},
		{
			name:    "nan_clamps_to_zero",
			percent: nanVal,
			width:   8,
			wantOff: "░░░░░░░░",
			wantOn:  "\x1b[2m░░░░░░░░\x1b[0m",
		},
		{
			name:    "negative_clamps_to_zero",
			percent: -25.5,
			width:   6,
			wantOff: "░░░░░░",
			wantOn:  "\x1b[2m░░░░░░\x1b[0m",
		},
		{
			name:    "neg_inf_clamps_to_zero",
			percent: negInf,
			width:   4,
			wantOff: "░░░░",
			wantOn:  "\x1b[2m░░░░\x1b[0m",
		},
		{
			name:    "over_hundred_clamps_to_full",
			percent: 142.8,
			width:   6,
			wantOff: "██████",
			wantOn:  "\x1b[36m██████\x1b[0m",
		},
		{
			name:    "pos_inf_clamps_to_full",
			percent: posInf,
			width:   4,
			wantOff: "████",
			wantOn:  "\x1b[36m████\x1b[0m",
		},
		{
			name:    "width_one_empty",
			percent: 0,
			width:   1,
			wantOff: "░",
			wantOn:  "\x1b[2m░\x1b[0m",
		},
		{
			name:    "width_one_full",
			percent: 100,
			width:   1,
			wantOff: "█",
			wantOn:  "\x1b[36m█\x1b[0m",
		},
		{
			name:    "width_zero_returns_empty",
			percent: 50,
			width:   0,
			wantOff: "",
			wantOn:  "",
		},
		{
			name:    "width_negative_returns_empty",
			percent: 50,
			width:   -10,
			wantOff: "",
			wantOn:  "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotOff := off.ProgressBar(tc.percent, tc.width)
			if gotOff != tc.wantOff {
				t.Errorf("off.ProgressBar(%v, %d) = %q, want %q", tc.percent, tc.width, gotOff, tc.wantOff)
			}
			gotOn := on.ProgressBar(tc.percent, tc.width)
			if gotOn != tc.wantOn {
				t.Errorf("on.ProgressBar(%v, %d) = %q, want %q", tc.percent, tc.width, gotOn, tc.wantOn)
			}
			stripped := termstyle.StripANSI(gotOn)
			if stripped != gotOff {
				t.Errorf("StripANSI(on.ProgressBar) = %q, want %q", stripped, gotOff)
			}
			wantWidth := max(tc.width, 0)
			if gotWidth := utf8.RuneCountInString(stripped); gotWidth != wantWidth {
				t.Errorf("visible rune width = %d, want %d", gotWidth, wantWidth)
			}
		})
	}

	huge := on.ProgressBar(50, 100000)
	if gotWidth := utf8.RuneCountInString(termstyle.StripANSI(huge)); gotWidth != 4096 {
		t.Errorf("oversized ProgressBar rune width = %d, want 4096", gotWidth)
	}
}

func TestStripANSI(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{name: "empty", in: "", want: ""},
		{name: "plain_ascii", in: "hello world", want: "hello world"},
		{name: "plain_utf8_blocks_and_cjk", in: "下载 █████░░░░░ 50%", want: "下载 █████░░░░░ 50%"},
		{name: "basic_sgr", in: "\x1b[31merror\x1b[0m", want: "error"},
		{name: "compound_sgr", in: "\x1b[1;36m[active]\x1b[0m", want: "[active]"},
		{name: "ansi256_sgr", in: "\x1b[38;5;208morange\x1b[0m", want: "orange"},
		{name: "truecolor_sgr", in: "\x1b[38;2;255;128;0mrgb\x1b[0m", want: "rgb"},
		{name: "colon_subparams_sgr", in: "\x1b[38:2::255:128:0mrgb\x1b[0m", want: "rgb"},
		{name: "cursor_and_erase_csi", in: "\x1b[2K\x1b[1G\x1b[?25hready", want: "ready"},
		{name: "csi_with_intermediate_byte", in: "\x1b[2 qcursor", want: "cursor"},
		{name: "osc8_hyperlink_bel", in: "\x1b]8;;https://example.com\x07click\x1b]8;;\x07", want: "click"},
		{name: "osc_title_st", in: "\x1b]0;Kakera\x1b\\body", want: "body"},
		{name: "dcs_st_sequence", in: "\x1bP1$r\x1b\\after", want: "after"},
		{name: "apc_st_sequence", in: "\x1b_app-payload\x1b\\ok", want: "ok"},
		{name: "two_byte_esc_and_charset", in: "\x1b7\x1b(Bsaved\x1b8", want: "saved"},
		{name: "truncated_intermediate_esc", in: "pre\x1b(", want: "pre"},
		{name: "utf8_wrapped_in_sgr", in: "状态:\x1b[32m完成\x1b[0m", want: "状态:完成"},
		{name: "lone_trailing_esc", in: "tail\x1b", want: "tail"},
		{name: "truncated_csi", in: "cut\x1b[31;1", want: "cut"},
		{name: "truncated_osc", in: "cut\x1b]0;unterminated", want: "cut"},
		{name: "truncated_dcs", in: "cut\x1bPunterminated", want: "cut"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := termstyle.StripANSI(tc.in); got != tc.want {
				t.Errorf("StripANSI(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
