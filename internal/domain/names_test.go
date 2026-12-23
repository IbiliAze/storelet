package domain_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/IbiliAze/storelet/internal/domain"
)

func TestParseBucketName(t *testing.T) {
	valid := []string{"a", "receipts", "user-avatars", "b2", strings.Repeat("a", 63)}
	for _, s := range valid {
		t.Run("valid "+s, func(t *testing.T) {
			got, err := domain.ParseBucketName(s)
			if err != nil {
				t.Fatalf("ParseBucketName(%q): %v", s, err)
			}
			if got.String() != s || got.IsZero() {
				t.Errorf("got %q, zero=%v", got, got.IsZero())
			}
		})
	}

	invalid := []string{"", "Receipts", "-a", "a-", "a/b", "a_b", "a.b", strings.Repeat("a", 64)}
	for _, s := range invalid {
		t.Run("invalid "+s, func(t *testing.T) {
			got, err := domain.ParseBucketName(s)
			if !errors.Is(err, domain.ErrInvalidBucket) {
				t.Fatalf("ParseBucketName(%q) err = %v, want ErrInvalidBucket", s, err)
			}
			if !got.IsZero() {
				t.Errorf("an invalid name came back as %q", got)
			}
		})
	}
}

func TestParseKey(t *testing.T) {
	valid := []string{
		"photo.png", "u42/me.png", "a/b/c/d/e", "A-Z_0.9", "9", "u/IMG_0001.HEIC",
		strings.Repeat("a", domain.MaxKeyBytes),
	}
	for _, s := range valid {
		t.Run("valid", func(t *testing.T) {
			got, err := domain.ParseKey(s)
			if err != nil {
				t.Fatalf("ParseKey(%q): %v", s, err)
			}
			if got.String() != s || got.IsZero() {
				t.Errorf("got %q, want it unchanged", got)
			}
		})
	}

	invalid := map[string]string{
		"empty":                   "",
		"leading slash":           "/a",
		"trailing slash":          "a/",
		"empty segment":           "a//b",
		"parent segment":          "a/../b",
		"current segment":         "./a",
		"hidden file":             "a/.env",
		"the holding area":        "_pending/x",
		"leading dash":            "-rf",
		"space":                   "my photo.png",
		"backslash":               `a\b`,
		"percent":                 "a%2Fb",
		"newline":                 "a\nb",
		"null byte":               "a\x00b",
		"unicode":                 "café.png",
		"one byte over the limit": strings.Repeat("a", domain.MaxKeyBytes+1),
	}
	for name, s := range invalid {
		t.Run("invalid "+name, func(t *testing.T) {
			if _, err := domain.ParseKey(s); !errors.Is(err, domain.ErrInvalidKey) {
				t.Errorf("ParseKey(%q) err = %v, want ErrInvalidKey", s, err)
			}
		})
	}
}

// What was refused goes into an answer and a log. It can be a megabyte, or
// lines made to look like storelet's own.
func TestAnErrorRepeatsOnlyTheStartOfWhatWasRefused(t *testing.T) {
	huge, leadsOut := strings.Repeat("a\nb", 1<<18), strings.Repeat("folder/", 70)+".."
	errs := map[string]error{}
	_, errs["an etag"] = domain.NewETag(huge)
	_, errs["a type"] = domain.ParseMediaType(huge)
	_, errs["an allowed type"] = domain.NewUploadRules(1, []string{huge})
	_, errs["a bucket"] = domain.ParseBucketName(huge)
	_, errs["a key"] = domain.ParseKey(huge)
	_, errs["a prefix"] = domain.ParsePrefix(huge)
	_, errs["a folder"] = domain.ParseFolder(huge)
	_, errs["a folder that leads out"] = domain.ParseFolder(leadsOut)
	for name, err := range errs {
		given := huge
		if name == "a folder that leads out" {
			given = leadsOut
		}
		start := fmt.Sprintf(" %q… (%d bytes)", given[:64], len(given)) // quoted, so it is one line in a log
		if said := fmt.Sprint(err); err == nil || len(said) > 300 || !strings.HasSuffix(said, start) {
			t.Errorf("%s: the error has %d bytes: %.300s", name, len(said), said)
		}
	}
	if _, err := domain.ParseKey("a b.png"); err == nil || err.Error() != `invalid key: "a b.png"` {
		t.Errorf("something short: %v; want all of it", err)
	}
}

func TestParsePrefix(t *testing.T) {
	for _, s := range []string{"", "u", "u/", "u42/me", "u42/2026/", strings.Repeat("a", domain.MaxKeyBytes)} {
		p, err := domain.ParsePrefix(s)
		if err != nil || p.String() != s {
			t.Errorf("ParsePrefix(%q) = %q, %v", s, p, err)
		}
	}
	for _, s := range []string{"/", "/u", "u//", "../", "_pending/", "a b/", "u/_x", strings.Repeat("a", domain.MaxKeyBytes+1)} {
		if _, err := domain.ParsePrefix(s); !errors.Is(err, domain.ErrInvalidPrefix) {
			t.Errorf("ParsePrefix(%q) err = %v, want ErrInvalidPrefix", s, err)
		}
	}
}

func TestPrefixMatching(t *testing.T) {
	u, _ := domain.ParsePrefix("u42/")
	all, _ := domain.ParsePrefix("")
	inside, _ := domain.ParseKey("u42/me.png")
	outside, _ := domain.ParseKey("u421/me.png")

	if !u.Matches(inside) || u.Matches(outside) {
		t.Error("u42/ must match u42/me.png and not u421/me.png")
	}
	if !all.Matches(outside) {
		t.Error("the empty prefix must match every key")
	}

	narrower, _ := domain.ParsePrefix("u42/2026/")
	if !u.Covers(narrower) || narrower.Covers(u) || !all.Covers(u) || u.Covers(all) {
		t.Error("a prefix covers itself and what is beneath it, never what is above it")
	}
}

func TestPrefixWholeFolder(t *testing.T) {
	for s, want := range map[string]bool{"": true, "u/": true, "u": false, "u/4": false} {
		p, err := domain.ParsePrefix(s)
		if err != nil {
			t.Fatal(err)
		}
		if got := p.IsFolder(); got != want {
			t.Errorf("IsFolder(%q) = %v, want %v", s, got, want)
		}
	}
}

func FuzzParseKey(f *testing.F) {
	for _, s := range []string{"photo.png", "a/../b", "_pending/x", "/", "a//b", "a\x00"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		k, err := domain.ParseKey(s)
		if err != nil {
			return
		}
		// Whatever is accepted is unchanged and cannot climb, hide or reach the holding area.
		if k.String() != s {
			t.Fatalf("ParseKey(%q) changed it to %q", s, k)
		}
		for seg := range strings.SplitSeq(s, "/") {
			if seg == "" || seg[0] == '.' || seg[0] == '_' || seg[0] == '-' {
				t.Fatalf("ParseKey accepted %q, whose segment %q is not allowed", s, seg)
			}
		}
	})
}
