package algebraic

import "errors"

var ErrEmptySlice = errors.New("algebraic: NonEmpty requires at least one element")

var ErrInvalidDuration = errors.New("algebraic: invalid duration")

var ErrDurationOverflow = errors.New("algebraic: Duration addition overflow")

var ErrNilReceiver = errors.New("algebraic: unmarshal receiver must not be nil")

var ErrNilCallback = errors.New("algebraic: callback must not be nil")

var ErrJSONNullForbidden = errors.New("algebraic: JSON null is forbidden")

var ErrUnsetPatchMarshal = errors.New("algebraic: cannot marshal unset patch without omitzero")
