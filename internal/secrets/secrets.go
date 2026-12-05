package secrets

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
)

const version1 = 1

type Box struct {
	aead      cipher.AEAD
	eventRoot []byte
}

func New(instanceKey []byte) (*Box, error) {
	if len(instanceKey) != 32 {
		return nil, errors.New("secrets: instance key must be 32 bytes")
	}
	key, err := hkdf.Key(sha256.New, instanceKey, nil, "wrongendpoint/secrets/v1", 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	eventRoot, err := DeriveKey(instanceKey, "event-keys/v1", 32)
	if err != nil {
		return nil, err
	}
	return &Box{aead: aead, eventRoot: eventRoot}, nil
}

func (b *Box) Seal(plaintext []byte, context string) ([]byte, error) {
	nonce := make([]byte, b.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	out := make([]byte, 0, 1+len(nonce)+len(plaintext)+b.aead.Overhead())
	out = append(out, version1)
	out = append(out, nonce...)
	return b.aead.Seal(out, nonce, plaintext, []byte(context)), nil
}

func (b *Box) Open(ciphertext []byte, context string) ([]byte, error) {
	ns := b.aead.NonceSize()
	if len(ciphertext) < 1+ns+b.aead.Overhead() {
		return nil, errors.New("secrets: ciphertext too short")
	}
	if ciphertext[0] != version1 {
		return nil, fmt.Errorf("secrets: unsupported ciphertext version %d", ciphertext[0])
	}
	plain, err := b.aead.Open(nil, ciphertext[1:1+ns], ciphertext[1+ns:], []byte(context))
	if err != nil {
		return nil, errors.New("secrets: decryption failed (wrong key or tampered data)")
	}
	return plain, nil
}

func (b *Box) EventWorkspace(ws string) (*Box, error) {
	key, err := DeriveKey(b.eventRoot, "workspace/"+ws, 32)
	if err != nil {
		return nil, err
	}
	return New(key)
}

func DeriveKey(instanceKey []byte, purpose string, n int) ([]byte, error) {
	return hkdf.Key(sha256.New, instanceKey, nil, "wrongendpoint/"+purpose, n)
}

func Hint(secret string) string {
	if len(secret) <= 8 {
		return "…"
	}
	return "…" + secret[len(secret)-4:]
}
