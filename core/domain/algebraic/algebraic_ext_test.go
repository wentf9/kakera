package algebraic_test

import (
	jsonv2 "encoding/json/v2"
	"errors"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
)

func TestExternalOpaqueDTOContract(t *testing.T) {
	//kakera:dto
	type sampleConfigDTO struct {
		Timeout algebraic.Duration                   `json:"timeout"`
		Retry   algebraic.Option[algebraic.Duration] `json:"retry,omitzero"`
		Mirrors algebraic.NonEmpty[string]           `json:"mirrors"`
		Proxy   algebraic.FirstWins[string]          `json:"proxy,omitzero"`
	}

	cfg := sampleConfigDTO{
		Timeout: algebraic.FromStdDuration(15 * time.Second),
		Retry:   algebraic.Some(algebraic.ZeroDuration()),
		Mirrors: algebraic.NewNonEmpty("mirror-1", "mirror-2"),
		Proxy:   algebraic.UnsetFirstWins[string](),
	}

	raw, err := jsonv2.Marshal(cfg, jsonv2.Deterministic(true))
	if err != nil {
		t.Fatalf("external Marshal DTO failed: %v", err)
	}
	want := `{"timeout":"15s","retry":"0s","mirrors":["mirror-1","mirror-2"]}`
	if string(raw) != want {
		t.Fatalf("external Marshal DTO = %s, want %s", raw, want)
	}

	var decoded sampleConfigDTO
	if err := jsonv2.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("external Unmarshal DTO failed: %v", err)
	}
	if !decoded.Timeout.Equal(cfg.Timeout) ||
		!algebraic.EqualOption(decoded.Retry, cfg.Retry) ||
		!algebraic.EqualNonEmpty(decoded.Mirrors, cfg.Mirrors) ||
		!decoded.Proxy.IsUnset() {
		t.Fatalf("external DTO round-trip mismatch: %+v", decoded)
	}
}

func TestExternalPatchDTOContract(t *testing.T) {
	//kakera:dto
	type samplePatchDTO struct {
		Timeout algebraic.Patch[algebraic.Duration] `json:"timeout,omitzero"`
		Proxy   algebraic.Patch[string]             `json:"proxy,omitzero"`
		Retries algebraic.Patch[int]                `json:"retries,omitzero"`
	}

	patch := samplePatchDTO{
		Timeout: algebraic.SetPatch(algebraic.ZeroDuration()),
		Proxy:   algebraic.ClearPatch[string](),
		Retries: algebraic.Zero[algebraic.Patch[int]](),
	}

	raw, err := jsonv2.Marshal(patch, jsonv2.Deterministic(true))
	if err != nil {
		t.Fatalf("external Marshal Patch DTO failed: %v", err)
	}
	want := `{"timeout":"0s","proxy":null}`
	if string(raw) != want {
		t.Fatalf("external Marshal Patch DTO = %s, want %s", raw, want)
	}

	var decoded samplePatchDTO
	if err := jsonv2.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("external Unmarshal Patch DTO failed: %v", err)
	}
	if !algebraic.EqualPatch(decoded.Timeout, algebraic.SetPatch(algebraic.ZeroDuration())) ||
		!algebraic.EqualPatch(decoded.Proxy, algebraic.ClearPatch[string]()) ||
		!decoded.Retries.IsUnset() {
		t.Fatalf("external Patch DTO round-trip mismatch: %+v", decoded)
	}

	composed := decoded.Proxy.Compose(algebraic.SetPatch("http://127.0.0.1:8080"))
	applied := composed.Apply(algebraic.None[string]())
	if !algebraic.EqualOption(applied, algebraic.Some("http://127.0.0.1:8080")) {
		t.Fatalf("external Patch Compose/Apply mismatch: %+v", applied)
	}

	if _, err := jsonv2.Marshal(algebraic.UnsetPatch[string]()); !errors.Is(err, algebraic.ErrUnsetPatchMarshal) {
		t.Fatalf("external Marshal(UnsetPatch) = %v, want ErrUnsetPatchMarshal", err)
	}
}
