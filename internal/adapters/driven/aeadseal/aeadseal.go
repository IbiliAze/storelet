// Package aeadseal is the Sealer: AES-256-GCM under a key of its own for every
// token, so what a token holds can be neither read nor changed.
package aeadseal

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"

	"github.com/IbiliAze/storelet/internal/ports"
)

// MinKeyLength is the shortest signing key accepted, in characters.
const MinKeyLength = 32

const (
	version   = 1
	idSize    = 4
	saltSize  = 16
	headSize  = 1 + idSize + saltSize
	keySize   = 32
	nonceSize = 12
)

// A token is version, key id and salt, then the sealed contents, all in
// base64url.
var encoding = base64.RawURLEncoding

type key struct {
	id     [idSize]byte // which key it is, from the key's own hash
	secret []byte
}

// Sealer seals with its first key and opens with any of them, which is how a
// key is changed without breaking the links already out there.
type Sealer struct{ keys []key }

var _ ports.Sealer = (*Sealer)(nil)

// New takes the signing keys, newest first.
func New(secrets []string) (*Sealer, error) {
	if len(secrets) == 0 {
		return nil, errors.New("no signing key")
	}
	s := &Sealer{}
	for i, secret := range secrets {
		if len(secret) < MinKeyLength {
			return nil, fmt.Errorf("signing key %d has %d characters; use at least %d", i+1, len(secret), MinKeyLength)
		}
		sum := sha256.Sum256([]byte("storelet key id\x00" + secret))
		k := key{id: [idSize]byte(sum[:idSize]), secret: []byte(secret)}
		if slices.ContainsFunc(s.keys, func(other key) bool { return other.id == k.id }) {
			return nil, fmt.Errorf("signing key %d is listed twice", i+1)
		}
		s.keys = append(s.keys, k)
	}
	return s, nil
}

// Seal makes a token for one purpose.
func (s *Sealer) Seal(purpose string, plain []byte) string {
	k := s.keys[0]
	head := make([]byte, headSize, headSize+len(plain)+16)
	head[0] = version
	copy(head[1:], k.id[:])
	_, _ = rand.Read(head[1+idSize:]) // never fails: see crypto/rand
	aead, nonce := k.cipher(purpose, head[1+idSize:])
	return encoding.EncodeToString(aead.Seal(head, nonce, plain, head))
}

// Open reads a token sealed for the same purpose.
func (s *Sealer) Open(purpose, token string) ([]byte, error) {
	raw, err := encoding.DecodeString(token)
	if err != nil || len(raw) < headSize || raw[0] != version {
		return nil, ports.ErrInvalidToken
	}
	// Decoding passes over line breaks and spare bits. A token has one spelling.
	if encoding.EncodeToString(raw) != token {
		return nil, ports.ErrInvalidToken
	}
	head, sealed := raw[:headSize], raw[headSize:]
	for _, k := range s.keys {
		if [idSize]byte(head[1:1+idSize]) != k.id {
			continue
		}
		aead, nonce := k.cipher(purpose, head[1+idSize:])
		if plain, err := aead.Open(nil, nonce, sealed, head); err == nil {
			return plain, nil
		}
	}
	return nil, ports.ErrInvalidToken
}

// cipher derives a key and nonce that only this salt and purpose give. Neither
// step can fail with sizes fixed here.
func (k key) cipher(purpose string, salt []byte) (cipher.AEAD, []byte) {
	derived, _ := hkdf.Key(sha256.New, k.secret, salt, "storelet "+purpose, keySize+nonceSize)
	block, _ := aes.NewCipher(derived[:keySize])
	aead, _ := cipher.NewGCM(block)
	return aead, derived[keySize:]
}
