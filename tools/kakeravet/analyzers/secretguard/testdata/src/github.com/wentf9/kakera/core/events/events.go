package events

import "github.com/wentf9/kakera/core/domain/secret"

type BadEvent struct {
	Box secret.Box // want "secretguard: secret\\.Box is forbidden in event, persistence, error, or serialized struct fields"
}

func Emit(v any) { _ = v }
