package cli

import (
	"errors"
	"testing"

	"github.com/wentf9/kakera/core/domain/secret"
)

func TestSecretFlagValueSetResetsBeforeChecks(t *testing.T) {
	t.Run("malformed-clears-earlier-valid", func(t *testing.T) {
		var box secret.Box
		var set bool
		fv := &secretFlagValue{box: &box, set: &set}
		if err := fv.Set("first-secret"); err != nil {
			t.Fatalf("Set(first-secret): %v", err)
		}
		if !box.EqualString("first-secret") || !set {
			t.Fatal("expected first-secret to be stored")
		}
		if err := fv.Set("bad\nsecret"); err != nil {
			t.Fatalf("Set(bad) returned flag error instead of deferring: %v", err)
		}
		if box.IsValid() {
			t.Fatal("malformed Set must clear earlier valid secret.Box")
		}
		if !errors.Is(fv.err, ErrInvalidFlag) {
			t.Fatalf("fv.err = %v, want ErrInvalidFlag", fv.err)
		}
	})

	t.Run("valid-after-malformed-preserves-first-error-and-nil-box", func(t *testing.T) {
		var box secret.Box
		var set bool
		fv := &secretFlagValue{box: &box, set: &set}
		_ = fv.Set("bad\n")
		firstErr := fv.err
		if !errors.Is(firstErr, ErrInvalidFlag) || box.IsValid() {
			t.Fatalf("after Set(bad): valid=%v err=%v", box.IsValid(), firstErr)
		}
		_ = fv.Set("good")
		if box.IsValid() {
			t.Fatal("valid Set after malformed Set must leave box invalid")
		}
		if !errors.Is(fv.err, firstErr) {
			t.Fatalf("fv.err = %v, want preserved %v", fv.err, firstErr)
		}
	})

	t.Run("empty-sets-flag-and-clears-box", func(t *testing.T) {
		var box secret.Box
		var set bool
		fv := &secretFlagValue{box: &box, set: &set}
		_ = fv.Set("first-secret")
		if err := fv.Set(""); err != nil {
			t.Fatalf("Set(empty): %v", err)
		}
		if !set || box.IsValid() || fv.err != nil {
			t.Fatalf("after Set(empty): set=%v valid=%v err=%v", set, box.IsValid(), fv.err)
		}
	})
}
