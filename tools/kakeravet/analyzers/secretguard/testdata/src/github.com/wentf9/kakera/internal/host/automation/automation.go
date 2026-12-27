package automation

import (
	"encoding/xml"
	"log/slog"

	"github.com/wentf9/kakera/core/domain/secret"
)

type feedCred struct {
	cookie secret.Box
}

func okRevealBox(box secret.Box) (string, bool) {
	return box.Reveal()
}

func okStoreInNonSerializedStruct(box secret.Box) feedCred {
	return feedCred{cookie: box}
}

func badAutomationSinks(box secret.Box) {
	slog.Info("bad", "v", box) // want "secretguard: passing secret\\.Box to logging sink is forbidden"
	_, _ = xml.Marshal(box)    // want "secretguard: passing secret\\.Box to serialization sink is forbidden"
}
