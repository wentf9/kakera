package config

import (
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
)

type yamlCustomDur struct {
	Raw time.Duration
}

func (yamlCustomDur) MarshalYAML() (any, error) { return "1s", nil }

type jsonOnlyDur struct {
	Raw time.Duration
}

func (jsonOnlyDur) MarshalJSON() ([]byte, error) { return []byte(`"1s"`), nil }

type GoodConfig struct {
	Timeout algebraic.Duration
	Custom  yamlCustomDur
}

type BadConfig struct {
	Timeout  time.Duration // want "禁止裸用 time.Duration"
	JSONOnly jsonOnlyDur   // want "禁止裸用 time.Duration"
}
