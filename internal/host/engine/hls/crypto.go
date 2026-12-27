package hls

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/ports"
)

const aesKeySize = aes.BlockSize

func DeriveIV(key KeyInfo, mediaSequence uint64) [aesKeySize]byte {
	if key.HasExplicitIV {
		return key.IV
	}
	var iv [aesKeySize]byte
	binary.BigEndian.PutUint64(iv[8:], mediaSequence)
	return iv
}

func DecryptAES128CBC(ciphertext, key []byte, iv [aesKeySize]byte) ([]byte, error) {
	if len(key) != aesKeySize {
		return nil, fmt.Errorf("%w: expected %d-byte key, got %d", ErrInvalidKey, aesKeySize, len(key))
	}
	if len(ciphertext) == 0 || len(ciphertext)%aes.BlockSize != 0 {
		return nil, fmt.Errorf("%w: ciphertext length %d is not a positive multiple of %d", ErrDecryptFailed, len(ciphertext), aes.BlockSize)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, wrapRedactedErr(ErrDecryptFailed, "init AES-128 cipher", err)
	}
	plaintext := make([]byte, len(ciphertext))
	cipher.NewCBCDecrypter(block, iv[:]).CryptBlocks(plaintext, ciphertext)
	unpadded, err := unpadPKCS7ConstantTime(plaintext)
	if err != nil {
		clear(plaintext)
		return nil, err
	}
	return unpadded, nil
}

func unpadPKCS7ConstantTime(plaintext []byte) ([]byte, error) {
	n := len(plaintext)
	if n < aes.BlockSize || n%aes.BlockSize != 0 {
		return nil, fmt.Errorf("%w: invalid padded plaintext length %d", ErrDecryptFailed, n)
	}
	padLen := int(plaintext[n-1])
	valid := subtle.ConstantTimeLessOrEq(1, padLen) & subtle.ConstantTimeLessOrEq(padLen, aes.BlockSize)
	for i := range aes.BlockSize {
		inPad := subtle.ConstantTimeLessOrEq(i+1, padLen)
		eq := subtle.ConstantTimeByteEq(plaintext[n-1-i], byte(padLen))
		valid &= (1 - inPad) | eq
	}
	if valid != 1 {
		return nil, fmt.Errorf("%w: invalid PKCS#7 padding", ErrDecryptFailed)
	}
	return plaintext[:n-padLen], nil
}

type keyCacheEntry struct {
	done    chan struct{}
	key     [aesKeySize]byte
	err     error
	cleared bool
}

type keyCache struct {
	mu      sync.Mutex
	entries map[string]*keyCacheEntry
}

func newKeyCache() *keyCache {
	return &keyCache{
		entries: make(map[string]*keyCacheEntry),
	}
}

func (c *keyCache) GetOrFetch(
	ctx context.Context,
	keyURI string,
	fetch func(ctx context.Context, uri string) ([aesKeySize]byte, error),
) ([aesKeySize]byte, error) {
	var zero [aesKeySize]byte
	if keyURI == "" {
		return zero, fmt.Errorf("%w: empty key URI", ErrInvalidKey)
	}

	c.mu.Lock()
	if existing, ok := c.entries[keyURI]; ok {
		c.mu.Unlock()
		return c.waitCachedKey(ctx, existing)
	}
	entry := &keyCacheEntry{done: make(chan struct{})}
	c.entries[keyURI] = entry
	c.mu.Unlock()

	key, err := fetch(ctx, keyURI)
	return c.finishKeyFetch(keyURI, entry, key, err)
}

func (c *keyCache) waitCachedKey(ctx context.Context, entry *keyCacheEntry) ([aesKeySize]byte, error) {
	var zero [aesKeySize]byte
	select {
	case <-entry.done:
		c.mu.Lock()
		defer c.mu.Unlock()
		if entry.cleared {
			if entry.err != nil {
				return zero, entry.err
			}
			return zero, context.Canceled
		}
		return entry.key, entry.err
	case <-ctx.Done():
		return zero, ctx.Err()
	}
}

func (c *keyCache) finishKeyFetch(
	keyURI string,
	entry *keyCacheEntry,
	key [aesKeySize]byte,
	err error,
) ([aesKeySize]byte, error) {
	var zero [aesKeySize]byte
	c.mu.Lock()
	defer c.mu.Unlock()

	if entry.cleared {
		clear(key[:])
		clear(entry.key[:])
		if err == nil {
			err = context.Canceled
		}
		entry.err = err
		close(entry.done)
		return zero, err
	}
	if err != nil {
		clear(key[:])
		entry.err = err
		if cur, ok := c.entries[keyURI]; ok && cur == entry {
			delete(c.entries, keyURI)
		}
		close(entry.done)
		return zero, err
	}
	entry.key = key
	close(entry.done)
	return key, nil
}

func (c *keyCache) Clear() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, e := range c.entries {
		e.cleared = true
		clear(e.key[:])
		delete(c.entries, k)
	}
}

func readExactAES128Key(rc io.ReadCloser, keyURI string) ([aesKeySize]byte, error) {
	var key [aesKeySize]byte
	if rc == nil {
		return key, fmt.Errorf("%w: nil response body for key %s", ErrInvalidKey, redact.URL(keyURI))
	}
	data, readErr := io.ReadAll(io.LimitReader(rc, aesKeySize+1))
	closeErr := rc.Close()
	if readErr != nil {
		clear(data)
		return key, readErr
	}
	if closeErr != nil && !errors.Is(closeErr, io.EOF) {
		clear(data)
		return key, closeErr
	}
	if len(data) != aesKeySize {
		clear(data)
		return key, fmt.Errorf("%w: key %s returned %d bytes, want %d", ErrInvalidKey, redact.URL(keyURI), len(data), aesKeySize)
	}
	copy(key[:], data)
	clear(data)
	return key, nil
}

func fetchAES128KeyOnce(
	ctx context.Context,
	fetcher ports.RangeFetcher,
	keyURI string,
	fetchOpts ports.FetchOptions,
) ([aesKeySize]byte, error) {
	var zero [aesKeySize]byte
	rc, err := fetcher.FetchRange(ctx, keyURI, 0, -1, fetchOpts)
	if err != nil {
		return zero, err
	}
	return readExactAES128Key(rc, keyURI)
}
