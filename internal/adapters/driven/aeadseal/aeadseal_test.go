package aeadseal_test

import (
	"bytes"
	"errors"
	"regexp"
	"strings"
	"testing"

	"github.com/IbiliAze/storelet/internal/adapters/driven/aeadseal"
	"github.com/IbiliAze/storelet/internal/ports"
)

const (
	oldKey = "an-old-signing-key-of-enough-length"
	newKey = "the-new-signing-key-of-enough-length"
)

func sealer(t *testing.T, keys ...string) *aeadseal.Sealer {
	t.Helper()
	s, err := aeadseal.New(keys)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestRoundTrip(t *testing.T) {
	s := sealer(t, newKey)
	for _, plain := range [][]byte{{}, []byte("x"), bytes.Repeat([]byte("long "), 1000)} {
		token := s.Seal("ticket", plain)
		if !regexp.MustCompile(`^[A-Za-z0-9_-]+$`).MatchString(token) {
			t.Errorf("a token goes in a URL and must need no escaping: %q", token)
		}
		got, err := s.Open("ticket", token)
		if err != nil || !bytes.Equal(got, plain) {
			t.Errorf("Open = %q, %v", got, err)
		}
	}
}

func TestTokensShowNothing(t *testing.T) {
	s := sealer(t, newKey)
	secret := []byte("receipts/u/123/passport.pdf")
	a, b := s.Seal("ticket", secret), s.Seal("ticket", secret)
	if a == b {
		t.Error("two tokens for one thing look alike")
	}
	if strings.Contains(a, "passport") {
		t.Error("the contents can be read")
	}
}

func TestOpenRefuses(t *testing.T) {
	s := sealer(t, newKey)
	token := s.Seal("ticket", []byte("contents!")) // of a length that leaves spare bits in the last character
	refused := map[string]string{
		"empty": "", "not base64": "***", "too short": token[:20], "cut": token[:len(token)-1],
		"padded": token + "A", "another purpose": s.Seal("link", []byte("contents!")),
		"another key":  sealer(t, oldKey).Seal("ticket", []byte("contents!")),
		"a line break": token[:9] + "\n" + token[9:],
	}
	for i := range token {
		swap := byte('A')
		if token[i] == 'A' {
			swap = 'B'
		}
		refused["changed at "+token[:i]] = token[:i] + string(swap) + token[i+1:]
	}
	for _, last := range "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_" {
		if other := token[:len(token)-1] + string(last); other != token {
			refused["ending in "+string(last)] = other
		}
	}
	for name, bad := range refused {
		if plain, err := s.Open("ticket", bad); !errors.Is(err, ports.ErrInvalidToken) || plain != nil {
			t.Errorf("%s: Open = %q, %v", name, plain, err)
		}
	}
}

// A key's id is only there to pick the key. These two share one, so what keeps
// their tokens apart is the secret itself.
func TestTheSecretIsWhatCounts(t *testing.T) {
	one, other := sealer(t, "a-signing-key-that-has-a-twin-097981"), sealer(t, "a-signing-key-that-has-a-twin-164609")
	id := func(token string) string { return token[:6] } // the version and most of the id
	token := one.Seal("ticket", []byte("contents"))
	if id(token) != id(other.Seal("ticket", nil)) {
		t.Fatal("the ids are not the same any more: find another pair")
	}
	if plain, err := other.Open("ticket", token); !errors.Is(err, ports.ErrInvalidToken) {
		t.Errorf("opened with another key: %q, %v", plain, err)
	}
}

func TestChangingTheKey(t *testing.T) {
	before := sealer(t, oldKey).Seal("link", []byte("saved long ago"))
	during := sealer(t, newKey, oldKey)
	if _, err := during.Open("link", before); err != nil {
		t.Errorf("an old token while both keys are listed: %v", err)
	}
	if _, err := sealer(t, newKey).Open("link", during.Seal("link", nil)); err != nil {
		t.Errorf("the first key is not the one that seals: %v", err)
	}
	if _, err := sealer(t, newKey).Open("link", before); err == nil {
		t.Error("an old token still opens after its key is gone")
	}
}

func TestNewRefusesBadKeys(t *testing.T) {
	sealer(t, strings.Repeat("k", aeadseal.MinKeyLength))
	for name, keys := range map[string][]string{
		"none": nil, "short": {strings.Repeat("k", aeadseal.MinKeyLength-1)}, "one short": {newKey, "short"}, "the same twice": {newKey, newKey},
	} {
		_, err := aeadseal.New(keys)
		if err == nil {
			t.Errorf("%s: no error", name)
		} else if strings.Contains(err.Error(), newKey) {
			t.Errorf("%s: the error prints the key", name)
		}
	}
}

func FuzzOpen(f *testing.F) {
	s, err := aeadseal.New([]string{newKey})
	if err != nil {
		f.Fatal(err)
	}
	f.Add(s.Seal("link", []byte("x"))[:30])
	f.Fuzz(func(t *testing.T, token string) {
		if _, err := s.Open("link", token); err == nil {
			t.Errorf("a forged token opened: %q", token)
		}
	})
}
