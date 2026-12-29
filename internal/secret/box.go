// Package secret seals the dreaming provider's API key before it is stored.
//
// The plugin keeps only ciphertext and nonce (both base64) in its settings row;
// the AES-256 key comes from the chart-made Secret through $DREAMING_KEY, so a
// copy of the data volume alone does not reveal the provider key.
package secret

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
)

var (
	// ErrNoKey means no sealing key was configured.
	ErrNoKey = errors.New("secret: no sealing key configured")
	// ErrBadKey means the key is not base64 of exactly 32 bytes.
	ErrBadKey = errors.New("secret: sealing key must be base64 of 32 bytes")
	// ErrUnreadable means a sealed value failed to open: wrong key, tampering or bad base64.
	ErrUnreadable = errors.New("secret: sealed value is unreadable")
)

const redacted = "secret.Box{key=redacted}"

// Box seals and opens strings with AES-256-GCM. Its key never prints.
type Box struct {
	key []byte
}

// FromEnv builds a Box from the base64 key in value.
func FromEnv(value string) (*Box, error) {
	if value == "" {
		return nil, ErrNoKey
	}
	key, err := base64.StdEncoding.DecodeString(value)
	if err != nil || len(key) != 32 {
		return nil, ErrBadKey
	}
	return &Box{key: key}, nil
}

func (b *Box) gcm() (cipher.AEAD, error) {
	block, err := aes.NewCipher(b.key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// Seal encrypts plain under a fresh random nonce.
func (b *Box) Seal(plain string) (cipherB64, nonceB64 string, err error) {
	g, err := b.gcm()
	if err != nil {
		return "", "", err
	}
	nonce := make([]byte, g.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", "", err
	}
	ct := g.Seal(nil, nonce, []byte(plain), nil)
	return base64.StdEncoding.EncodeToString(ct), base64.StdEncoding.EncodeToString(nonce), nil
}

// Open decrypts a Seal result. Any failure is ErrUnreadable.
func (b *Box) Open(cipherB64, nonceB64 string) (string, error) {
	ct, err := base64.StdEncoding.DecodeString(cipherB64)
	if err != nil {
		return "", ErrUnreadable
	}
	nonce, err := base64.StdEncoding.DecodeString(nonceB64)
	g, gerr := b.gcm()
	if err != nil || gerr != nil || len(nonce) != g.NonceSize() {
		return "", ErrUnreadable
	}
	plain, err := g.Open(nil, nonce, ct, nil)
	if err != nil {
		return "", ErrUnreadable
	}
	return string(plain), nil
}

// String, GoString, Format and LogValue show no key bytes. Format covers
// values (not just pointers) printed with any verb.
func (b Box) String() string   { return redacted }
func (b Box) GoString() string { return redacted }
func (b Box) Format(f fmt.State, _ rune) {
	_, _ = f.Write([]byte(redacted))
}
func (b Box) LogValue() slog.Value { return slog.StringValue(redacted) }
