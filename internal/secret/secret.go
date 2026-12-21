// Package secret encrypts stored secrets with AES-256-GCM.
package secret

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

// ErrNoKey is returned when BACKUP_SECRET_KEY is not set.
var ErrNoKey = errors.New("BACKUP_SECRET_KEY is not set: secrets cannot be saved or read")

// Box seals and opens secrets. The zero value and nil have no key and refuse
// both operations.
type Box struct{ aead cipher.AEAD }

// New parses a 32-byte key given as base64 or hex. An empty key yields a Box
// that returns ErrNoKey.
func New(key string) (*Box, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return &Box{}, nil
	}
	raw, err := decodeKey(key)
	if err != nil {
		return &Box{}, err
	}
	block, err := aes.NewCipher(raw)
	if err != nil {
		return &Box{}, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return &Box{}, err
	}
	return &Box{aead: aead}, nil
}

func decodeKey(key string) ([]byte, error) {
	if len(key) == 64 {
		if raw, err := hex.DecodeString(key); err == nil {
			return raw, nil
		}
	}
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if raw, err := enc.DecodeString(key); err == nil && len(raw) == 32 {
			return raw, nil
		}
	}
	return nil, fmt.Errorf("BACKUP_SECRET_KEY must be 32 bytes, encoded as base64 or hex")
}

// Ready reports whether a key is configured.
func (b *Box) Ready() bool { return b != nil && b.aead != nil }

// Seal encrypts plaintext with a random nonce, prefixed to the result.
func (b *Box) Seal(plaintext []byte) ([]byte, error) {
	if !b.Ready() {
		return nil, ErrNoKey
	}
	nonce := make([]byte, b.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return b.aead.Seal(nonce, nonce, plaintext, nil), nil
}

// Open decrypts a value produced by Seal.
func (b *Box) Open(sealed []byte) ([]byte, error) {
	if !b.Ready() {
		return nil, ErrNoKey
	}
	n := b.aead.NonceSize()
	if len(sealed) < n {
		return nil, errors.New("encrypted secret is corrupt")
	}
	out, err := b.aead.Open(nil, sealed[:n], sealed[n:], nil)
	if err != nil {
		return nil, errors.New("cannot decrypt secret: BACKUP_SECRET_KEY differs from the one used to save it")
	}
	return out, nil
}
