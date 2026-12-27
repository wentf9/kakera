package algebraic

import (
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"fmt"
)

func RejectJSONNull(dec *jsontext.Decoder, baseErr error) (bool, error) {
	if dec == nil {
		return true, ErrNilReceiver
	}
	if dec.PeekKind() != 'n' {
		return false, nil
	}
	if _, err := dec.ReadToken(); err != nil {
		return true, err
	}
	if baseErr == nil {
		return true, ErrJSONNullForbidden
	}
	return true, fmt.Errorf("%w: %w", baseErr, ErrJSONNullForbidden)
}

func UnmarshalJSONNoNull[T, W any](
	dst *T,
	dec *jsontext.Decoder,
	nilErr, baseErr error,
	build func(W) (T, error),
	opts ...jsonv2.Options,
) error {
	if dst == nil || dec == nil {
		if nilErr != nil {
			return nilErr
		}
		return ErrNilReceiver
	}
	var zero T
	*dst = zero
	if build == nil {
		return ErrNilCallback
	}
	if isNull, err := RejectJSONNull(dec, baseErr); isNull {
		return err
	}
	var wire W
	if err := jsonv2.UnmarshalDecode(dec, &wire, opts...); err != nil {
		return err
	}
	parsed, err := build(wire)
	if err != nil {
		return err
	}
	*dst = parsed
	return nil
}
