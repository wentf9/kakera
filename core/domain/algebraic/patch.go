package algebraic

import (
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
)

var (
	_ jsonv2.MarshalerTo     = Patch[int]{}
	_ jsonv2.UnmarshalerFrom = (*Patch[int])(nil)
)

//kakera:failclosed
type patchKind uint8

const (
	patchUnset patchKind = iota
	patchSet
	patchClear
)

//kakera:opaque
//kakera:failclosed
type Patch[T any] struct {
	kind patchKind
	val  T
}

func UnsetPatch[T any]() Patch[T] {
	return Patch[T]{}
}

func SetPatch[T any](v T) Patch[T] {
	return Patch[T]{
		kind: patchSet,
		val:  v,
	}
}

func ClearPatch[T any]() Patch[T] {
	return Patch[T]{
		kind: patchClear,
	}
}

func (p Patch[T]) IsUnset() bool {
	return p.kind == patchUnset
}

func (p Patch[T]) IsZero() bool {
	return p.kind == patchUnset
}

func (p Patch[T]) IsSet() bool {
	return p.kind == patchSet
}

func (p Patch[T]) IsClear() bool {
	return p.kind == patchClear
}

func (p Patch[T]) Get() (T, bool) {
	if p.kind != patchSet {
		var zero T
		return zero, false
	}
	return p.val, true
}

func (p Patch[T]) Apply(cur Option[T]) Option[T] {
	switch p.kind {
	case patchUnset:
		return cur
	case patchSet:
		return Some(p.val)
	case patchClear:
		return None[T]()
	default:
		return cur
	}
}

func (p Patch[T]) Compose(next Patch[T]) Patch[T] {
	switch next.kind {
	case patchUnset:
		return p
	case patchSet:
		return next
	case patchClear:
		return ClearPatch[T]()
	default:
		return p
	}
}

func EqualPatch[T comparable](a, b Patch[T]) bool {
	if a.kind != b.kind {
		return false
	}
	switch a.kind {
	case patchUnset, patchClear:
		return true
	case patchSet:
		return a.val == b.val
	default:
		return false
	}
}

func (p Patch[T]) MarshalJSONTo(enc *jsontext.Encoder) error {
	switch p.kind {
	case patchSet:
		return jsonv2.MarshalEncode(enc, p.val)
	case patchClear:
		return enc.WriteToken(jsontext.Null)
	default:
		return ErrUnsetPatchMarshal
	}
}

func (p *Patch[T]) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	if p == nil {
		return ErrNilReceiver
	}
	if dec == nil {
		*p = UnsetPatch[T]()
		return ErrNilReceiver
	}
	if dec.PeekKind() == 'n' {
		if _, err := dec.ReadToken(); err != nil {
			*p = UnsetPatch[T]()
			return err
		}
		*p = ClearPatch[T]()
		return nil
	}
	var v T
	if err := jsonv2.UnmarshalDecode(dec, &v); err != nil {
		*p = UnsetPatch[T]()
		return err
	}
	*p = SetPatch(v)
	return nil
}
