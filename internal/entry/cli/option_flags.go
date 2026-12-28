package cli

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
)

type optByteRateFlag struct {
	dst *algebraic.Option[option.ByteRate]
}

func (f *optByteRateFlag) String() string {
	if f == nil || f.dst == nil {
		return ""
	}
	if v, ok := f.dst.Get(); ok {
		return v.String()
	}
	return ""
}

func (f *optByteRateFlag) Set(raw string) error {
	rate, err := option.ParseByteRate(strings.TrimSpace(raw))
	if err != nil {
		return err
	}
	*f.dst = algebraic.Some(rate)
	return nil
}

type optFileSelectionFlag struct {
	dst *algebraic.Option[option.FileSelection]
}

func (f *optFileSelectionFlag) String() string {
	if f == nil || f.dst == nil {
		return ""
	}
	if v, ok := f.dst.Get(); ok {
		return v.String()
	}
	return ""
}

func (f *optFileSelectionFlag) Set(raw string) error {
	if strings.ContainsAny(raw, "\x00\r\n") {
		return errors.New("must not contain control characters")
	}
	sel, err := option.ParseFileSelection(strings.TrimSpace(raw))
	if err != nil {
		return err
	}
	*f.dst = algebraic.Some(sel)
	return nil
}

type optNonNegFloatFlag struct {
	dst *algebraic.Option[float64]
}

func (f *optNonNegFloatFlag) String() string {
	if f == nil || f.dst == nil {
		return ""
	}
	if v, ok := f.dst.Get(); ok {
		return strconv.FormatFloat(v, 'f', -1, 64)
	}
	return ""
}

func (f *optNonNegFloatFlag) Set(raw string) error {
	if strings.ContainsAny(raw, "\x00\r\n") {
		return errors.New("must not contain control characters")
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil {
		return fmt.Errorf("expected finite non-negative number: %w", err)
	}
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || math.Signbit(v) {
		return errors.New("must be a finite non-negative number")
	}
	*f.dst = algebraic.Some(v)
	return nil
}

type optNonNegDurationFlag struct {
	dst *algebraic.Option[algebraic.Duration]
}

func (f *optNonNegDurationFlag) String() string {
	if f == nil || f.dst == nil {
		return ""
	}
	if v, ok := f.dst.Get(); ok {
		return v.String()
	}
	return ""
}

func (f *optNonNegDurationFlag) Set(raw string) error {
	if strings.ContainsAny(raw, "\x00\r\n") {
		return errors.New("must not contain control characters")
	}
	d, err := algebraic.ParseDuration(strings.TrimSpace(raw))
	if err != nil {
		return err
	}
	if d.IsNegative() {
		return fmt.Errorf("duration %s must be non-negative", d.Std())
	}
	*f.dst = algebraic.Some(d)
	return nil
}

type optSeedTimeFlag struct {
	dst *algebraic.Option[option.SeedTime]
}

func (f *optSeedTimeFlag) String() string {
	if f == nil || f.dst == nil {
		return ""
	}
	if v, ok := f.dst.Get(); ok {
		return v.String()
	}
	return ""
}

func (f *optSeedTimeFlag) Set(raw string) error {
	if strings.ContainsAny(raw, "\x00\r\n") {
		return errors.New("must not contain control characters")
	}
	st, err := option.ParseSeedTime(strings.TrimSpace(raw))
	if err != nil {
		return err
	}
	*f.dst = algebraic.Some(st)
	return nil
}

type optProxyOverrideFlag struct {
	dst         *algebraic.Option[option.ProxyOverride]
	deferredErr *error
}

func (f *optProxyOverrideFlag) String() string {
	return ""
}

func (f *optProxyOverrideFlag) Set(raw string) error {
	po, err := option.ParseProxyOverride(raw)
	if err != nil {
		*f.dst = algebraic.None[option.ProxyOverride]()
		if f.deferredErr != nil && *f.deferredErr == nil {
			*f.deferredErr = fmt.Errorf("%w: --proxy-override: %s", ErrInvalidFlag, redactFlagError(err.Error()))
		}
		return nil
	}
	if f.deferredErr != nil && *f.deferredErr != nil {
		*f.dst = algebraic.None[option.ProxyOverride]()
		return nil
	}
	*f.dst = algebraic.Some(po)
	return nil
}

type optOptionByteSizeFlag struct {
	dst *algebraic.Option[option.ByteSize]
}

func (f *optOptionByteSizeFlag) String() string {
	if f == nil || f.dst == nil {
		return ""
	}
	if v, ok := f.dst.Get(); ok {
		return v.String()
	}
	return ""
}

func (f *optOptionByteSizeFlag) Set(raw string) error {
	if strings.ContainsAny(raw, "\x00\r\n") {
		return errors.New("must not contain control characters")
	}
	sz, err := option.ParseByteSize(strings.TrimSpace(raw))
	if err != nil {
		return err
	}
	*f.dst = algebraic.Some(sz)
	return nil
}

type optChecksumFlag struct {
	dst *algebraic.Option[option.Checksum]
}

func (f *optChecksumFlag) String() string {
	if f == nil || f.dst == nil {
		return ""
	}
	if v, ok := f.dst.Get(); ok {
		return v.String()
	}
	return ""
}

func (f *optChecksumFlag) Set(raw string) error {
	if strings.ContainsAny(raw, "\x00\r\n") {
		return errors.New("must not contain control characters")
	}
	cs, err := option.ParseChecksum(strings.TrimSpace(raw))
	if err != nil {
		return err
	}
	*f.dst = algebraic.Some(cs)
	return nil
}
