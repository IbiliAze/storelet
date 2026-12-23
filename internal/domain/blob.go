package domain

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
)

var (
	ErrInvalidETag         = errors.New("invalid etag")
	ErrInvalidFolder       = errors.New("invalid folder")
	ErrRangeIgnored        = errors.New("the range is not one storelet reads")
	ErrRangeNotSatisfiable = errors.New("the range is outside the file")
)

// ETag names one version of a file. It is opaque: equal tags mean the same
// bytes at the same place, and nothing else can be read from one.
type ETag struct{ tag string }

var etagRe = regexp.MustCompile(`^[!#-~]{1,256}$`)

// NewETag accepts a provider's tag with or without its quotes and weak mark.
func NewETag(s string) (ETag, error) {
	tag := strings.TrimPrefix(s, "W/")
	tag = strings.TrimSuffix(strings.TrimPrefix(tag, `"`), `"`)
	if !etagRe.MatchString(tag) {
		return ETag{}, fmt.Errorf("%w: %s", ErrInvalidETag, clip(s))
	}
	return ETag{tag: tag}, nil
}

func (e ETag) String() string { return e.tag }

// Quoted is the tag as an HTTP header carries it.
func (e ETag) Quoted() string { return `"` + e.tag + `"` }

// IsZero reports whether there is no tag.
func (e ETag) IsZero() bool { return e.tag == "" }

// MatchesHeader reports whether an If-None-Match header names this version.
func (e ETag) MatchesHeader(header string) bool {
	if strings.TrimSpace(header) == "*" {
		return true
	}
	for part := range strings.SplitSeq(header, ",") {
		part = strings.TrimPrefix(strings.TrimSpace(part), "W/")
		if part == e.Quoted() {
			return true
		}
	}
	return false
}

// Attrs is what storelet knows about a stored file besides its name.
type Attrs struct {
	Size       int64
	MediaType  MediaType
	ETag       ETag
	ModifiedAt time.Time
	// Marker is what storelet wrote beside the file: the id of the upload that
	// made it, or for a copy a digest of the source's version. It is how a
	// repeated request recognises its own work. Files storelet did not write
	// have none, which is normal.
	Marker string
	// Encoding is the Content-Encoding that a file was stored with, such as
	// gzip, and without which nobody can read it. Storelet gives its own files
	// none, but one that was there before can have it.
	Encoding string
}

// Object is a file as callers see it.
type Object struct {
	Bucket BucketName
	Key    Key
	Attrs
}

// Blob is a file as a backend sees it.
type Blob struct {
	Path Path
	Attrs
}

// Path is where a file sits within one backend: a bucket's folder and a key,
// or a place in the holding area. Callers never see one.
type Path struct{ path string }

const pendingFolder = "_pending"

// PendingPrefix is what every path in the holding area starts with. The folder
// can be older than storelet, and hold files of somebody else's. The name says
// which are storelet's own, and so for the sweep to take.
const PendingPrefix = pendingFolder + "/storelet-"

// RawPath takes a path a backend reported, as it is.
func RawPath(s string) Path { return Path{path: s} }

// ObjectPath is where a bucket keeps a key. The folder comes from ParseFolder.
func ObjectPath(folder string, k Key) Path {
	if folder == "" {
		return Path{path: k.key}
	}
	return Path{path: folder + "/" + k.key}
}

// PendingPath is where a signed upload lands until it is checked. It says
// nothing of the key, so it is as short for a long one.
func PendingPath(uploadID string) Path { return Path{path: PendingPrefix + uploadID} }

func (p Path) String() string { return p.path }

// IsPending reports whether p is in the holding area.
func (p Path) IsPending() bool { return strings.HasPrefix(p.path, PendingPrefix) }

// KeyIn reads the key back out of a path in a bucket's folder. It reports
// false for a file outside the folder or whose name no key could have.
func KeyIn(folder string, p Path) (Key, bool) {
	rest := p.path
	if folder != "" {
		var ok bool
		if rest, ok = strings.CutPrefix(rest, folder+"/"); !ok {
			return Key{}, false
		}
	}
	k, err := ParseKey(rest)
	return k, err == nil
}

// ParseFolder checks a bucket's folder within its backend. It is written by
// the operator and may name a folder older than storelet, so it is freer than
// a key: spaces and other printable characters are fine. No part of it may be
// the holding area's name, which another backend can have there.
func ParseFolder(s string) (string, error) {
	folder := strings.Trim(s, "/")
	if folder == "" {
		return "", nil
	}
	if len(folder) > 512 || strings.ContainsFunc(folder, func(r rune) bool { return !unicode.IsPrint(r) }) {
		return "", fmt.Errorf("%w: %s", ErrInvalidFolder, clip(s))
	}
	for seg := range strings.SplitSeq(folder, "/") {
		if seg == "" || seg == "." || seg == ".." || seg == pendingFolder {
			return "", fmt.Errorf("%w: %s", ErrInvalidFolder, clip(s))
		}
	}
	return folder, nil
}

// Root is the folder of a provider's bucket that a backend keeps to, or all of
// it. Paths are within the root; a provider's own names include it.
type Root struct{ prefix string }

// ParseRoot reads a backend's prefix setting, which follows a folder's rules.
func ParseRoot(s string) (Root, error) {
	folder, err := ParseFolder(s)
	if err != nil || folder == "" {
		return Root{}, err
	}
	return Root{prefix: folder + "/"}, nil
}

// Join is the provider's name for a path, or for the start of one.
func (r Root) Join(path string) string { return r.prefix + path }

// Strip is the path behind a provider's name.
func (r Root) Strip(name string) Path { return RawPath(strings.TrimPrefix(name, r.prefix)) }

// Room is how long a path can be where a provider's names are this long at most.
func (r Root) Room(most int) int { return most - len(r.prefix) }

// Location adds the root to the name of the place it is in.
func (r Root) Location(place string) string { return strings.TrimSuffix(place+"/"+r.prefix, "/") }

// Host names a server so that two configs can be compared by it: in lower case,
// and without the port that its scheme has anyway.
func Host(u *url.URL) string {
	return strings.TrimSuffix(strings.ToLower(u.Host), map[string]string{"http": ":80", "https": ":443"}[u.Scheme])
}

// Range is a run of bytes inside a file.
type Range struct{ Offset, Length int64 }

// ContentRange is the header that goes with a part of a file of this size.
func (r Range) ContentRange(size int64) string {
	return fmt.Sprintf("bytes %d-%d/%d", r.Offset, r.Offset+r.Length-1, size)
}

// ParseRange reads a Range header against a file's size. As RFC 9110 asks, a
// header that cannot be read is ErrRangeIgnored, and the whole file is sent.
// Several ranges at once are ignored too.
func ParseRange(header string, size int64) (Range, error) {
	unit, spec, ok := strings.Cut(header, "=")
	first, last, dash := strings.Cut(spec, "-")
	if !ok || !dash || !strings.EqualFold(unit, "bytes") {
		return Range{}, ErrRangeIgnored
	}

	if first == "" { // the last n bytes
		n, err := digits(last)
		if err != nil {
			return Range{}, err
		}
		if n == 0 || size == 0 {
			return Range{}, ErrRangeNotSatisfiable
		}
		n = min(n, size)
		return Range{Offset: size - n, Length: n}, nil
	}

	from, err := digits(first)
	if err != nil {
		return Range{}, err
	}
	to := size - 1
	if last != "" {
		end, err := digits(last)
		if err != nil {
			return Range{}, err
		}
		if end < from {
			return Range{}, ErrRangeIgnored
		}
		to = min(end, to)
	}
	if from >= size {
		return Range{}, ErrRangeNotSatisfiable
	}
	return Range{Offset: from, Length: to - from + 1}, nil
}

func digits(s string) (int64, error) {
	n, err := strconv.ParseUint(s, 10, 63)
	if err != nil {
		return 0, ErrRangeIgnored
	}
	return int64(n), nil
}
