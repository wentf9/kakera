package http

import (
	"testing"

	"github.com/wentf9/kakera/core/domain/secret"
)

func TestRedactedContainerFormatAllowedInTests(t *testing.T) {
	box := secret.New("pw")
	entry := transportEntry{passBox: box}
	t.Logf("redacted container formatted in test failure: %+v %v", entry, box)
}
