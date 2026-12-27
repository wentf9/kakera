package secret

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"log/slog"
	"testing"
)

func TestAllowedJSONAndReveal(t *testing.T) {
	box := New("top-secret")
	_ = box.String()
	_ = box.GoString()
	_, _ = json.Marshal(box)
	_, _ = json.Marshal(&box)
	_, _ = jsonv2.Marshal(box)
	_, _ = jsonv2.Marshal(&box)
	var buf bytes.Buffer
	_ = jsonv2.MarshalWrite(&buf, &box)
	_ = jsonv2.MarshalWrite(&buf, box)
	enc := jsontext.NewEncoder(&buf)
	_ = jsonv2.MarshalEncode(enc, &box)
	_ = jsonv2.MarshalEncode(enc, box)

	plain, ok := box.Reveal()
	_, _ = plain, ok
}

func checkBadLogAndCopyInSecretTest(box Box) {
	slog.Info("bad-val", "box", box)  // want "secretguard: passing secret\\.Box to logging sink is forbidden"
	slog.Info("bad-ptr", "box", &box) // want "secretguard: passing secret\\.Box to logging sink is forbidden"
	copied := box
	_ = copied
}
