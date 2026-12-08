package secrets

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
)

const (
	version1 = 1
	version2 = 2
)

type key struct {
	aead      cipher.AEAD
	eventRoot []byte
}

type Box struct {
	active uint32
	keys   map[uint32]key
}

func New(instanceKey []byte) (*Box, error) {
	return NewKeyring(0, map[uint32][]byte{0: instanceKey})
}

// NewKeyring reads legacy envelopes with key 0 and writes with active.
// Positive IDs are embedded in the envelope and authenticated.
func NewKeyring(active uint32, material map[uint32][]byte) (*Box, error) {
	if len(material) == 0 || len(material) > 32 {
		return nil, errors.New("secrets: expected 1 to 32 encryption keys")
	}
	b := &Box{active: active, keys: make(map[uint32]key, len(material))}
	for id, raw := range material {
		if id > math.MaxInt32 || len(raw) != 32 {
			return nil, errors.New("secrets: invalid encryption key ID or length")
		}
		purpose := "wrongendpoint/secrets/v1"
		if id != 0 {
			purpose = "wrongendpoint/secrets/v2"
		}
		derived, err := hkdf.Key(sha256.New, raw, nil, purpose, 32)
		if err != nil {
			return nil, err
		}
		block, err := aes.NewCipher(derived)
		if err != nil {
			return nil, err
		}
		aead, err := cipher.NewGCM(block)
		if err != nil {
			return nil, err
		}
		root, err := DeriveKey(raw, "event-keys/v1", 32)
		if err != nil {
			return nil, err
		}
		b.keys[id] = key{aead: aead, eventRoot: root}
	}
	if !b.HasKey(active) {
		return nil, errors.New("secrets: active key missing from keyring")
	}
	return b, nil
}

func (b *Box) ActiveKey() uint32 { return b.active }

func (b *Box) HasKey(id uint32) bool {
	_, ok := b.keys[id]
	return ok
}

func KeyID(ciphertext []byte) (uint32, error) {
	if len(ciphertext) < 29 {
		return 0, errors.New("secrets: invalid ciphertext envelope")
	}
	switch {
	case ciphertext[0] == version1:
		return 0, nil
	case ciphertext[0] == version2 && len(ciphertext) >= 33:
		id := binary.BigEndian.Uint32(ciphertext[1:5])
		if id != 0 && id <= math.MaxInt32 {
			return id, nil
		}
	}
	return 0, errors.New("secrets: invalid ciphertext envelope")
}

func (b *Box) Seal(plaintext []byte, context string) ([]byte, error) {
	aead := b.keys[b.active].aead
	header := []byte{version1}
	aad := []byte(context)
	if b.active != 0 {
		header = binary.BigEndian.AppendUint32([]byte{version2}, b.active)
		aad = append(append([]byte(nil), header...), aad...)
	}
	offset := len(header)
	out := make([]byte, offset+aead.NonceSize(), offset+aead.NonceSize()+len(plaintext)+aead.Overhead())
	copy(out, header)
	if _, err := rand.Read(out[offset:]); err != nil {
		return nil, err
	}
	return aead.Seal(out, out[offset:], plaintext, aad), nil
}

func (b *Box) Open(ciphertext []byte, context string) ([]byte, error) {
	id, err := KeyID(ciphertext)
	if err != nil {
		return nil, err
	}
	k, ok := b.keys[id]
	if !ok {
		return nil, fmt.Errorf("secrets: encryption key %d is unavailable", id)
	}
	offset := 1
	aad := []byte(context)
	if id != 0 {
		offset = 5
		aad = append(append([]byte(nil), ciphertext[:offset]...), aad...)
	}
	end := offset + k.aead.NonceSize()
	plain, err := k.aead.Open(nil, ciphertext[offset:end], ciphertext[end:], aad)
	if err != nil {
		return nil, errors.New("secrets: decryption failed (wrong key or tampered data)")
	}
	return plain, nil
}

func (b *Box) Rewrap(ciphertext []byte, context string) ([]byte, error) {
	plain, err := b.Open(ciphertext, context)
	if err != nil {
		return nil, err
	}
	defer clear(plain)
	return b.Seal(plain, context)
}

func (b *Box) EventWorkspace(ws string) (*Box, error) {
	keys := make(map[uint32][]byte, len(b.keys))
	for id, k := range b.keys {
		raw, err := DeriveKey(k.eventRoot, "workspace/"+ws, 32)
		if err != nil {
			return nil, err
		}
		keys[id] = raw
	}
	return NewKeyring(b.active, keys)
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
