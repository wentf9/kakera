package httpserver

import (
	"crypto/tls"
	"fmt"
	"net"
	"sync"
	"sync/atomic"

	"github.com/wentf9/kakera/core/domain/secret"
)

type dynamicTLSListener struct {
	net.Listener
	tlsCfg    atomic.Pointer[tls.Config]
	closed    atomic.Bool
	closeOnce sync.Once
}

func newDynamicTLSListener(ln net.Listener, cfg *tls.Config) *dynamicTLSListener {
	d := &dynamicTLSListener{Listener: ln}
	d.setTLSConfig(cfg)
	return d
}

func (l *dynamicTLSListener) setTLSConfig(cfg *tls.Config) {
	if cfg != nil {
		l.tlsCfg.Store(cfg.Clone())
		return
	}
	l.tlsCfg.Store(nil)
}

func (l *dynamicTLSListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	if cfg := l.tlsCfg.Load(); cfg != nil {
		return tls.Server(conn, cfg), nil
	}
	return conn, nil
}

// Close is idempotent so http.Server.Shutdown does not fail with net.ErrClosed
// after an earlier listener close during hot-reload Commit.
func (l *dynamicTLSListener) Close() error {
	var err error
	l.closeOnce.Do(func() {
		l.closed.Store(true)
		err = l.Listener.Close()
	})
	return err
}

func (l *dynamicTLSListener) isClosed() bool {
	return l.closed.Load()
}

func parseTLSPEM(certPEM []byte, keyPEM secret.Box) (*tls.Config, error) {
	hasCert := len(certPEM) > 0
	hasKey := keyPEM.IsValid()
	if !hasCert && !hasKey {
		return nil, nil
	}
	if !hasCert || !hasKey {
		return nil, fmt.Errorf("%w: both TLSCertPEM and TLSKeyPEM must be provided", ErrInvalidConfig)
	}
	rawKey, ok := keyPEM.Reveal()
	if !ok {
		return nil, fmt.Errorf("%w: TLSKeyPEM is empty or wiped", ErrInvalidConfig)
	}
	keyBytes := []byte(rawKey)
	cert, err := tls.X509KeyPair(certPEM, keyBytes)
	clear(keyBytes)
	if err != nil {
		return nil, fmt.Errorf("%w: load TLS cert/key PEM: %w", ErrInvalidConfig, err)
	}
	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12,
	}, nil
}

func resolveTLSConfig(tlsCfg *tls.Config, certPEM []byte, keyPEM secret.Box) (*tls.Config, error) {
	hasPEM := len(certPEM) > 0 || keyPEM.IsValid()
	if tlsCfg != nil && hasPEM {
		return nil, fmt.Errorf("%w: TLSConfig and TLSCertPEM/TLSKeyPEM are mutually exclusive", ErrInvalidConfig)
	}
	if tlsCfg != nil {
		cloned := tlsCfg.Clone()
		if cloned.MinVersion == 0 {
			cloned.MinVersion = tls.VersionTLS12
		}
		return cloned, nil
	}
	return parseTLSPEM(certPEM, keyPEM)
}
