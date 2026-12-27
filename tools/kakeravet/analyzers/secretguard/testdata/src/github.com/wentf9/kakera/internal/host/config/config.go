package config

import "github.com/wentf9/kakera/core/domain/secret"

type ServerConfig struct {
	RPCSecret secret.Box
}

func okRevealBox(box secret.Box) (string, bool) {
	return box.Reveal()
}
