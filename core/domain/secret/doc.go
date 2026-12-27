package secret

import "errors"

var ErrSecretMarshalForbidden = errors.New("secret: Box serialization is forbidden")
