package app

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
)

const (
	keyPrefix  = "stl_"
	hashPrefix = "sha256:"
)

// NewAPIKey makes a key and the hash that goes in the config. The key holds
// 256 random bits, which is why one round of SHA-256 is enough to store it:
// slow hashes protect secrets that people choose.
func NewAPIKey() (key, hash string) {
	key = keyPrefix + rand.Text() + rand.Text()
	return key, hashKey(key)
}

func hashKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hashPrefix + hex.EncodeToString(sum[:])
}

// Keyring knows which client each API key belongs to, by the keys' hashes.
type Keyring struct{ clients map[string]string }

// NewKeyring takes each client's hashes. A client may have several, which is
// how a key is changed without a gap.
func NewKeyring(hashes map[string][]string) (Keyring, error) {
	ring := Keyring{clients: map[string]string{}}
	var errs []error
	for _, client := range slices.Sorted(maps.Keys(hashes)) {
		if len(hashes[client]) == 0 {
			errs = append(errs, fmt.Errorf("client %q has no key_hashes", client))
		}
		for _, h := range hashes[client] {
			h = strings.ToLower(h)
			raw, err := hex.DecodeString(strings.TrimPrefix(h, hashPrefix))
			if err != nil || len(raw) != sha256.Size || !strings.HasPrefix(h, hashPrefix) {
				errs = append(errs, fmt.Errorf("client %q: a key hash looks like sha256:<64 hex digits>; make one with `storelet keys new`", client))
			} else if _, taken := ring.clients[h]; taken {
				errs = append(errs, fmt.Errorf("client %q has a key hash that is listed twice", client))
			}
			ring.clients[h] = client
		}
	}
	if err := errors.Join(errs...); err != nil {
		return Keyring{}, err
	}
	return ring, nil
}

// Client returns whose key this is. It looks up the key's hash, so how long it
// takes says nothing about how close a guess was.
func (r Keyring) Client(key string) (string, bool) {
	c, ok := r.clients[hashKey(key)]
	return c, ok
}
