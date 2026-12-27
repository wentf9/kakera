package task

import (
	"encoding"
	"fmt"
)

var (
	_ encoding.TextAppender    = FinalizingPhaseNone
	_ encoding.TextMarshaler   = FinalizingPhaseNone
	_ encoding.TextUnmarshaler = (*FinalizingPhase)(nil)
)

type FinalizingPhase string

const (
	FinalizingPhaseNone      FinalizingPhase = ""
	FinalizingPhaseCopying   FinalizingPhase = "copying"
	FinalizingPhaseCommitted FinalizingPhase = "committed"
)

func AllFinalizingPhases() []FinalizingPhase {
	return []FinalizingPhase{FinalizingPhaseNone, FinalizingPhaseCopying, FinalizingPhaseCommitted}
}

func (p FinalizingPhase) IsValid() bool {
	switch p {
	case FinalizingPhaseNone, FinalizingPhaseCopying, FinalizingPhaseCommitted:
		return true
	default:
		return false
	}
}

func (p FinalizingPhase) String() string {
	return string(p)
}

func ParseFinalizingPhase(raw string) (FinalizingPhase, error) {
	p := FinalizingPhase(raw)
	if !p.IsValid() {
		return FinalizingPhaseNone, fmt.Errorf("%w: %q", ErrInvalidFinalizingPhase, raw)
	}
	return p, nil
}

func (p FinalizingPhase) AppendText(b []byte) ([]byte, error) {
	if !p.IsValid() {
		return b, fmt.Errorf("%w: %q", ErrInvalidFinalizingPhase, string(p))
	}
	return append(b, string(p)...), nil
}

func (p FinalizingPhase) MarshalText() ([]byte, error) {
	return p.AppendText(nil)
}

func (p *FinalizingPhase) UnmarshalText(text []byte) error {
	if p == nil {
		return ErrNilReceiver
	}
	parsed, err := ParseFinalizingPhase(string(text))
	*p = parsed
	return err
}
