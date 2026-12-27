package secret

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"testing"

	"github.com/wentf9/kakera/core/conc"
)

func TestBoxZeroValueAndNoneFailClosed(t *testing.T) {
	for _, tc := range []struct {
		name string
		box  Box
	}{
		{name: "zero"},
		{name: "none", box: None()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.box.IsValid() || tc.box.Len() != 0 {
				t.Fatalf("%s Box state invalid: valid=%v len=%d", tc.name, tc.box.IsValid(), tc.box.Len())
			}
			if tc.box.Equal(tc.box) || tc.box.Equal(None()) || None().Equal(tc.box) {
				t.Fatalf("%s Box must never compare equal (fail-closed)", tc.name)
			}
			if tc.box.EqualString("") || tc.box.EqualString("x") {
				t.Fatalf("%s Box EqualString must fail closed", tc.name)
			}
			if plain, ok := tc.box.Reveal(); ok || plain != "" {
				t.Fatalf("%s Reveal() = (%q, %v), want (\"\", false)", tc.name, plain, ok)
			}
			if tc.box.String() != "[REDACTED]" || tc.box.GoString() != "[REDACTED]" {
				t.Fatal("value receiver String/GoString must always return [REDACTED]")
			}
		})
	}
}

func TestBoxNewAndReveal(t *testing.T) {
	const want = "rpc-secret-token"
	box := New(want)
	assertValidRedactedBox(t, box, len(want))
	if !box.EqualString(want) || box.EqualString("rpc-secret-tokeX") {
		t.Fatal("EqualString returned unexpected result for New Box")
	}
	plain, ok := box.Reveal()
	if !ok || plain != want {
		t.Fatalf("Reveal() = (%q, %v), want (%q, true)", plain, ok, want)
	}
	copied := box
	copiedPlain, copiedOK := copied.Reveal()
	if !copiedOK || copiedPlain != want {
		t.Fatalf("copied Reveal() = (%q, %v), want (%q, true)", copiedPlain, copiedOK, want)
	}
}

func TestBoxConcurrentReads(t *testing.T) {
	const want = "concurrent-secret-value"
	box := New(want)
	other := New(want)
	wrong := New("different-secret-value")

	err := conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		for range 8 {
			if err := n.Go(func(_ context.Context) error {
				return checkBoxReadLoop(box, other, wrong, want)
			}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("concurrent Box operations failed: %v", err)
	}
}

func checkBoxReadLoop(box, other, wrong Box, want string) error {
	for range 200 {
		plain, ok := box.Reveal()
		if !ok || plain != want {
			return errors.New("concurrent Reveal mismatch")
		}
		if !box.Equal(other) || box.Equal(wrong) {
			return errors.New("concurrent Equal mismatch")
		}
		if !box.EqualString(want) || box.EqualString("wrong") {
			return errors.New("concurrent EqualString mismatch")
		}
	}
	return nil
}

func assertValidRedactedBox(t *testing.T, box Box, wantLen int) {
	t.Helper()
	if !box.IsValid() || box.Len() != wantLen ||
		box.String() != "[REDACTED]" || box.GoString() != "[REDACTED]" ||
		(&box).String() != "[REDACTED]" || (&box).GoString() != "[REDACTED]" {
		t.Fatalf("valid Box state or redaction invalid: valid=%v len=%d", box.IsValid(), box.Len())
	}
}

func TestBoxConstantTimeEqual(t *testing.T) {
	box := New("same-secret")
	assertBoxEqualToString(t, box, "same-secret", true)
	assertBoxEqualToString(t, box, "same-secreX", false)
	assertBoxEqualToString(t, box, "short", false)
}

func assertBoxEqualToString(t *testing.T, box Box, candidate string, wantEqual bool) {
	t.Helper()
	if box.EqualString(candidate) != wantEqual {
		t.Fatalf("Box.EqualString mismatch: want=%v", wantEqual)
	}
	other := New(candidate)
	if box.Equal(other) != wantEqual || other.Equal(box) != wantEqual {
		t.Fatalf("Box.Equal mismatch: want=%v", wantEqual)
	}
}

func TestBoxEmptySecretDistinguishedFromNone(t *testing.T) {
	emptyBox := New("")
	noneBox := None()
	if !emptyBox.IsValid() || emptyBox.Len() != 0 || emptyBox.Equal(noneBox) || noneBox.Equal(emptyBox) {
		t.Fatalf("valid empty Box state invalid: valid=%v len=%d", emptyBox.IsValid(), emptyBox.Len())
	}
	if plain, ok := emptyBox.Reveal(); !ok || plain != "" {
		t.Fatalf("emptyBox.Reveal() = (%q, %v), want (\"\", true)", plain, ok)
	}
	assertBoxEqualToString(t, emptyBox, "", true)
}

func TestBoxSerializationFailClosed(t *testing.T) {
	box := New("do-not-serialize")
	assertMarshalFailClosed(t, &box)

	zero := None()
	assertMarshalFailClosed(t, &zero)
}

func assertMarshalFailClosed(t *testing.T, box *Box) {
	t.Helper()
	if out, err := box.MarshalText(); out != nil || !errors.Is(err, ErrSecretMarshalForbidden) {
		t.Fatalf("MarshalText() = (%q, %v), want (nil, ErrSecretMarshalForbidden)", out, err)
	}
	if out, err := box.MarshalJSON(); out != nil || !errors.Is(err, ErrSecretMarshalForbidden) {
		t.Fatalf("MarshalJSON() = (%q, %v), want (nil, ErrSecretMarshalForbidden)", out, err)
	}
	if err := box.UnmarshalText([]byte("x")); !errors.Is(err, ErrSecretMarshalForbidden) {
		t.Fatalf("UnmarshalText() = %v, want ErrSecretMarshalForbidden", err)
	}
	if err := box.UnmarshalJSON([]byte(`"x"`)); !errors.Is(err, ErrSecretMarshalForbidden) {
		t.Fatalf("UnmarshalJSON() = %v, want ErrSecretMarshalForbidden", err)
	}
	if _, err := json.Marshal(box); !errors.Is(err, ErrSecretMarshalForbidden) {
		t.Fatalf("encoding/json.Marshal(*Box) = %v, want ErrSecretMarshalForbidden", err)
	}
	if _, err := json.Marshal(*box); !errors.Is(err, ErrSecretMarshalForbidden) {
		t.Fatalf("encoding/json.Marshal(Box) = %v, want ErrSecretMarshalForbidden", err)
	}
	if _, err := jsonv2.Marshal(box); !isJSONv2ForbiddenError(err) {
		t.Fatalf("jsonv2.Marshal(*Box) = %v, want *SemanticError wrapping ErrSecretMarshalForbidden", err)
	}
	if _, err := jsonv2.Marshal(*box); !isJSONv2ForbiddenError(err) {
		t.Fatalf("jsonv2.Marshal(Box) = %v, want *SemanticError wrapping ErrSecretMarshalForbidden", err)
	}
	var writeBuf bytes.Buffer
	if err := jsonv2.MarshalWrite(&writeBuf, box); !isJSONv2ForbiddenError(err) || writeBuf.Len() != 0 {
		t.Fatalf("jsonv2.MarshalWrite(*Box) = (len=%d, err=%v), want 0 bytes and forbidden error", writeBuf.Len(), err)
	}
	var encBuf bytes.Buffer
	enc := jsontext.NewEncoder(&encBuf)
	if err := jsonv2.MarshalEncode(enc, box); !isJSONv2ForbiddenError(err) {
		t.Fatalf("jsonv2.MarshalEncode(*Box) = %v, want forbidden error", err)
	}
}

func isJSONv2ForbiddenError(err error) bool {
	_, isSemantic := errors.AsType[*jsonv2.SemanticError](err)
	return isSemantic && errors.Is(err, ErrSecretMarshalForbidden)
}
