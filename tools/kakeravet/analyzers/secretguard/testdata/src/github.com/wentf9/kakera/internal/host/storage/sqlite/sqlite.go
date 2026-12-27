package sqlite

import "github.com/wentf9/kakera/core/domain/secret"

type BadRow struct {
	Secret secret.Box // want "secretguard: secret\\.Box is forbidden in event, persistence, error, or serialized struct fields"
}

func Save(v any) { _ = v }
