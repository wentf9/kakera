package cli_test

import (
	"encoding/json"
	"log/slog"
	"testing"

	"github.com/wentf9/kakera/core/domain/secret"
)

func TestRedactingLoggerWithBoxAllowed(t *testing.T) {
	logger := slog.Default()
	box := secret.New("canary")
	logger.Error("scrub", "ptr", &box, "val", box)
	_, _ = json.Marshal(box)  // want "secretguard: passing secret\\.Box to serialization sink is forbidden"
	_, _ = json.Marshal(&box) // want "secretguard: passing secret\\.Box to serialization sink is forbidden"
}
