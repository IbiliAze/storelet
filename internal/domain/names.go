package domain

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// The grammar of a key:
//
//	key     = segment *( "/" segment )        at most MaxKeyBytes
//	segment = alnum *( alnum | "_" | "." | "-" )
//
// Because a segment starts with a letter or a digit, no key can climb with
// "..", hide with a leading dot, look like a flag, or reach the holding area
// at "_pending". A key that breaks the grammar is refused, never tidied up.

// MaxKeyBytes is the longest that a key can be anywhere. Where a file is kept,
// its bucket's folder and its backend's prefix take their part of the length.
const MaxKeyBytes = 1024

var (
	ErrInvalidBucket = errors.New("invalid bucket name")
	ErrInvalidKey    = errors.New("invalid key")
	ErrInvalidPrefix = errors.New("invalid prefix")
)

var (
	bucketRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	keyRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*(/[A-Za-z0-9][A-Za-z0-9_.-]*)*$`)
)

// BucketName names one of the buckets in the config. Callers know buckets;
// which provider holds one is nobody's business but the config's.
type BucketName struct{ name string }

// ParseBucketName accepts lowercase letters, digits and inner hyphens, 63 at most.
func ParseBucketName(s string) (BucketName, error) {
	if !bucketRe.MatchString(s) {
		return BucketName{}, fmt.Errorf("%w: %s", ErrInvalidBucket, clip(s))
	}
	return BucketName{name: s}, nil
}

func (b BucketName) String() string { return b.name }

// IsZero reports whether b was never parsed.
func (b BucketName) IsZero() bool { return b.name == "" }

// Key names one file inside a bucket, such as "u42/me.png".
type Key struct{ key string }

// ParseKey validates a key and returns it exactly as given.
func ParseKey(s string) (Key, error) {
	if len(s) > MaxKeyBytes || !keyRe.MatchString(s) {
		return Key{}, fmt.Errorf("%w: %s", ErrInvalidKey, clip(s))
	}
	return Key{key: s}, nil
}

func (k Key) String() string { return k.key }

// IsZero reports whether k was never parsed.
func (k Key) IsZero() bool { return k.key == "" }

// Prefix is the start of some keys: "", "u42/", or a part of a segment, "u4".
type Prefix struct{ prefix string }

// ParsePrefix accepts "" and anything a key could start with.
func ParsePrefix(s string) (Prefix, error) {
	if s == "" {
		return Prefix{}, nil
	}
	if len(s) > MaxKeyBytes || !keyRe.MatchString(strings.TrimSuffix(s, "/")) {
		return Prefix{}, fmt.Errorf("%w: %s", ErrInvalidPrefix, clip(s))
	}
	return Prefix{prefix: s}, nil
}

func (p Prefix) String() string { return p.prefix }

// Matches reports whether k starts with p.
func (p Prefix) Matches(k Key) bool { return strings.HasPrefix(k.key, p.prefix) }

// Covers reports whether every key that starts with q also starts with p.
func (p Prefix) Covers(q Prefix) bool { return strings.HasPrefix(q.prefix, p.prefix) }

// IsFolder reports whether p stops at a segment's end. A rule must, or one
// written for "u4" would also open "u42/".
func (p Prefix) IsFolder() bool { return p.prefix == "" || strings.HasSuffix(p.prefix, "/") }

// clip quotes a refused value for an error, short enough to log.
func clip(s string) string {
	const most = 64
	if len(s) > most {
		return fmt.Sprintf("%q… (%d bytes)", s[:most], len(s))
	}
	return fmt.Sprintf("%q", s)
}
