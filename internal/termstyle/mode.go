package termstyle

import (
	"errors"
	"fmt"
	"strings"
)

var ErrInvalidColorMode = errors.New("termstyle: invalid color mode")

var ErrInvalidTone = errors.New("termstyle: invalid tone")

//kakera:failclosed
type ColorMode uint8

const (
	ColorModeInvalid ColorMode = iota
	ColorModeAuto
	ColorModeAlways
	ColorModeNever
)

func ParseColorMode(raw string) (ColorMode, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "auto":
		return ColorModeAuto, nil
	case "always":
		return ColorModeAlways, nil
	case "never":
		return ColorModeNever, nil
	default:
		return ColorModeInvalid, fmt.Errorf("%w: %q", ErrInvalidColorMode, raw)
	}
}

func (m ColorMode) IsValid() bool {
	switch m {
	case ColorModeAuto, ColorModeAlways, ColorModeNever:
		return true
	case ColorModeInvalid:
		return false
	default:
		return false
	}
}

func (m ColorMode) String() string {
	switch m {
	case ColorModeAuto:
		return "auto"
	case ColorModeAlways:
		return "always"
	case ColorModeNever:
		return "never"
	case ColorModeInvalid:
		return "invalid"
	default:
		return "invalid"
	}
}

//kakera:failclosed
type Tone uint8

const (
	ToneInvalid Tone = iota
	ToneBold
	ToneMuted
	ToneAccent
	ToneSuccess
	ToneWarn
	ToneError
	ToneInfo
	ToneSpecial
)

func ParseTone(raw string) (Tone, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "bold":
		return ToneBold, nil
	case "muted":
		return ToneMuted, nil
	case "accent":
		return ToneAccent, nil
	case "success":
		return ToneSuccess, nil
	case "warn":
		return ToneWarn, nil
	case "error":
		return ToneError, nil
	case "info":
		return ToneInfo, nil
	case "special":
		return ToneSpecial, nil
	default:
		return ToneInvalid, fmt.Errorf("%w: %q", ErrInvalidTone, raw)
	}
}

func (t Tone) IsValid() bool {
	switch t {
	case ToneBold, ToneMuted, ToneAccent, ToneSuccess, ToneWarn, ToneError, ToneInfo, ToneSpecial:
		return true
	case ToneInvalid:
		return false
	default:
		return false
	}
}

func (t Tone) String() string {
	switch t {
	case ToneBold:
		return "bold"
	case ToneMuted:
		return "muted"
	case ToneAccent:
		return "accent"
	case ToneSuccess:
		return "success"
	case ToneWarn:
		return "warn"
	case ToneError:
		return "error"
	case ToneInfo:
		return "info"
	case ToneSpecial:
		return "special"
	case ToneInvalid:
		return "invalid"
	default:
		return "invalid"
	}
}
