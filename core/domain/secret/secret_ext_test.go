package secret_test

import (
	"errors"
	"testing"

	"github.com/wentf9/kakera/core/domain/secret"
)

func TestExternalNonWhitelistBoxContract(t *testing.T) {
	box1 := secret.New("tck-secret-value")
	if !box1.IsValid() || box1.Len() != len("tck-secret-value") {
		t.Fatalf("Box state invalid: valid=%v len=%d", box1.IsValid(), box1.Len())
	}
	if box1.String() != "[REDACTED]" || box1.GoString() != "[REDACTED]" {
		t.Fatalf("Box string redaction invalid: %q / %q", box1.String(), box1.GoString())
	}
	if _, mErr := box1.MarshalText(); !errors.Is(mErr, secret.ErrSecretMarshalForbidden) {
		t.Fatalf("external MarshalText = %v, want ErrSecretMarshalForbidden", mErr)
	}
	if _, mErr := box1.MarshalJSON(); !errors.Is(mErr, secret.ErrSecretMarshalForbidden) {
		t.Fatalf("external MarshalJSON = %v, want ErrSecretMarshalForbidden", mErr)
	}
	if err := box1.UnmarshalText([]byte("x")); !errors.Is(err, secret.ErrSecretMarshalForbidden) {
		t.Fatalf("external UnmarshalText = %v, want ErrSecretMarshalForbidden", err)
	}
	if err := box1.UnmarshalJSON([]byte(`"x"`)); !errors.Is(err, secret.ErrSecretMarshalForbidden) {
		t.Fatalf("external UnmarshalJSON = %v, want ErrSecretMarshalForbidden", err)
	}
	assertExternalEqualPairs(t, box1)

	if !box1.EqualString("tck-secret-value") || box1.EqualString("wrong") {
		t.Fatal("external secret.New EqualString failed")
	}

	var zeroBox secret.Box
	noneBox := secret.None()
	if zeroBox.IsValid() || zeroBox.Equal(zeroBox) || zeroBox.Equal(noneBox) || noneBox.EqualString("") {
		t.Fatal("external zero/None Box must fail closed")
	}
}

func assertExternalEqualPairs(t *testing.T, box1 secret.Box) {
	t.Helper()
	box2 := secret.New("tck-secret-value")
	if !box1.Equal(box2) {
		t.Fatal("constant-time Equal for identical secrets must return true")
	}
	box3 := secret.New("tck-secret-other")
	if box1.Equal(box3) {
		t.Fatal("constant-time Equal for distinct secrets must return false")
	}
}
