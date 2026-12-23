package domain_test

import (
	"errors"
	"net/url"
	"strings"
	"testing"

	"github.com/IbiliAze/storelet/internal/domain"
)

func TestParseRange(t *testing.T) {
	const size = 1000
	tests := []struct {
		header string
		want   domain.Range
		err    error
	}{
		{"bytes=0-99", domain.Range{Offset: 0, Length: 100}, nil},
		{"bytes=900-", domain.Range{Offset: 900, Length: 100}, nil},
		{"bytes=-50", domain.Range{Offset: 950, Length: 50}, nil},
		{"bytes=-5000", domain.Range{Offset: 0, Length: 1000}, nil},
		{"bytes=990-5000", domain.Range{Offset: 990, Length: 10}, nil},
		{"bytes=999-999", domain.Range{Offset: 999, Length: 1}, nil},
		{"BYTES=0-0", domain.Range{Offset: 0, Length: 1}, nil},
		{"bytes=1000-", domain.Range{}, domain.ErrRangeNotSatisfiable},
		{"bytes=-0", domain.Range{}, domain.ErrRangeNotSatisfiable},
		// RFC 9110: a range that cannot be read, or that asks for several, is ignored.
		{"", domain.Range{}, domain.ErrRangeIgnored},
		{"bytes=", domain.Range{}, domain.ErrRangeIgnored},
		{"bytes=-", domain.Range{}, domain.ErrRangeIgnored},
		{"bytes=5-2", domain.Range{}, domain.ErrRangeIgnored},
		{"bytes=0-1,5-6", domain.Range{}, domain.ErrRangeIgnored},
		{"bytes=a-b", domain.Range{}, domain.ErrRangeIgnored},
		{"bytes=0-b", domain.Range{}, domain.ErrRangeIgnored},
		{"bytes=+1-2", domain.Range{}, domain.ErrRangeIgnored},
		{"bytes=-b", domain.Range{}, domain.ErrRangeIgnored},
		{"bytes=7", domain.Range{}, domain.ErrRangeIgnored},
		{"items=0-1", domain.Range{}, domain.ErrRangeIgnored},
		{"bytes=99999999999999999999-", domain.Range{}, domain.ErrRangeIgnored},
	}
	for _, tc := range tests {
		t.Run(tc.header, func(t *testing.T) {
			got, err := domain.ParseRange(tc.header, size)
			if !errors.Is(err, tc.err) || got != tc.want {
				t.Errorf("ParseRange(%q) = %+v, %v; want %+v, %v", tc.header, got, err, tc.want, tc.err)
			}
		})
	}
}

func TestParseRangeOfAnEmptyFile(t *testing.T) {
	if _, err := domain.ParseRange("bytes=0-", 0); !errors.Is(err, domain.ErrRangeNotSatisfiable) {
		t.Errorf("err = %v, want ErrRangeNotSatisfiable", err)
	}
	if _, err := domain.ParseRange("bytes=-5", 0); !errors.Is(err, domain.ErrRangeNotSatisfiable) {
		t.Errorf("suffix: err = %v, want ErrRangeNotSatisfiable", err)
	}
}

func TestRangeContentRange(t *testing.T) {
	if got := (domain.Range{Offset: 10, Length: 5}).ContentRange(100); got != "bytes 10-14/100" {
		t.Errorf("ContentRange = %q", got)
	}
}

func FuzzParseRange(f *testing.F) {
	f.Add("bytes=0-99", int64(10))
	f.Add("bytes=-1", int64(0))
	f.Add("bytes=9223372036854775807-", int64(5))
	f.Fuzz(func(t *testing.T, header string, size int64) {
		if size < 0 {
			return
		}
		r, err := domain.ParseRange(header, size)
		if err == nil && (r.Offset < 0 || r.Length <= 0 || r.Offset > size-r.Length) {
			t.Fatalf("ParseRange(%q, %d) = %+v, which is outside the file", header, size, r)
		}
	})
}

func TestETag(t *testing.T) {
	a, err := domain.NewETag(`"abc"`)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := domain.NewETag("abc")
	if a != b || a.String() != "abc" || a.Quoted() != `"abc"` {
		t.Errorf("quotes are not part of the tag: %q %q", a, b)
	}
	weak, _ := domain.NewETag(`W/"abc"`)
	if weak != b {
		t.Errorf("a weak tag names the same version: %q", weak)
	}
	for _, bad := range []string{"", `""`, "a\"b", "a\nb", "a b", "é"} {
		if _, err := domain.NewETag(bad); !errors.Is(err, domain.ErrInvalidETag) {
			t.Errorf("NewETag(%q) err = %v, want ErrInvalidETag", bad, err)
		}
	}
	if !(domain.ETag{}).IsZero() || a.IsZero() {
		t.Error("only the zero ETag is zero")
	}
}

func TestETagMatchesHeader(t *testing.T) {
	tag, _ := domain.NewETag("abc")
	for header, want := range map[string]bool{
		"": false, "*": true, " * ": true, `"abc"`: true, `W/"abc"`: true, `"x", "abc"`: true, `"x"`: false, "junk": false,
	} {
		if got := tag.MatchesHeader(header); got != want {
			t.Errorf("MatchesHeader(%q) = %v, want %v", header, got, want)
		}
	}
}

func TestPaths(t *testing.T) {
	key, _ := domain.ParseKey("u42/me.PNG")
	if got := domain.ObjectPath("Old Avatars", key).String(); got != "Old Avatars/u42/me.PNG" {
		t.Errorf("ObjectPath = %q", got)
	}
	if got := domain.ObjectPath("", key).String(); got != "u42/me.PNG" {
		t.Errorf("ObjectPath at the root = %q", got)
	}
	pending := domain.PendingPath("ID")
	if got := pending.String(); got != "_pending/storelet-ID" {
		t.Errorf("PendingPath = %q", got)
	}
	// A folder called _pending can be older than storelet.
	if !pending.IsPending() || domain.ObjectPath("", key).IsPending() || domain.RawPath("_pending/invoice.pdf").IsPending() {
		t.Error("only what storelet put in the holding area is pending")
	}
}

func TestKeyInPath(t *testing.T) {
	tests := []struct {
		folder, path, want string
		ok                 bool
	}{
		{"avatars", "avatars/u42/me.png", "u42/me.png", true},
		{"", "u42/me.png", "u42/me.png", true},
		{"avatars", "avatars2/me.png", "", false},
		{"avatars", "avatars/my photo.png", "", false},
		{"", "_pending/x", "", false},
		{"", "_pending/storelet-x", "", false},
	}
	for _, tc := range tests {
		got, ok := domain.KeyIn(tc.folder, domain.RawPath(tc.path))
		if ok != tc.ok || got.String() != tc.want {
			t.Errorf("KeyIn(%q, %q) = %q, %v", tc.folder, tc.path, got, ok)
		}
	}
}

func TestParseFolder(t *testing.T) {
	longest := strings.Repeat("a", 512)
	for in, want := range map[string]string{"": "", "avatars": "avatars", "Old Avatars/2024": "Old Avatars/2024", "/a/b/": "a/b", longest: longest} {
		got, err := domain.ParseFolder(in)
		if err != nil || got != want {
			t.Errorf("ParseFolder(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	// A backend's prefix can put its holding area anywhere, so no folder may have
	// that name at any depth.
	for _, in := range []string{"_pending", "_pending/x", "apps/_pending", "apps/_pending/x", "a/../b", "..", ".", "a//b", "a\nb", "a\x00", strings.Repeat("a", 513)} {
		if _, err := domain.ParseFolder(in); !errors.Is(err, domain.ErrInvalidFolder) {
			t.Errorf("ParseFolder(%q) err = %v, want ErrInvalidFolder", in, err)
		}
	}
}

func TestHost(t *testing.T) {
	for address, want := range map[string]string{
		"https://S3.example.com/x": "s3.example.com", "HTTPS://s3.example.com:443": "s3.example.com", "http://s3.example.com:80/": "s3.example.com",
		"https://s3.example.com:80": "s3.example.com:80", "http://s3.example.com:443": "s3.example.com:443", "http://seaweed:8333": "seaweed:8333",
		"https://[2001:db8::1]:443": "[2001:db8::1]", "https://[2001:db8::443]": "[2001:db8::443]", "/x": "",
	} {
		u, err := url.Parse(address)
		if err != nil {
			t.Fatal(err)
		}
		if got := domain.Host(u); got != want {
			t.Errorf("Host(%s) = %q, want %q", address, got, want)
		}
	}
}

func TestRoot(t *testing.T) {
	root, err := domain.ParseRoot("/apps/Old Media/")
	if err != nil {
		t.Fatal(err)
	}
	p := domain.RawPath("b/a.png")
	if got := root.Join(p.String()); got != "apps/Old Media/b/a.png" {
		t.Errorf("Join = %q", got)
	}
	if got := root.Join(""); got != "apps/Old Media/" {
		t.Errorf("Join of nothing, which lists all of it = %q", got)
	}
	if got := root.Strip("apps/Old Media/b/a.png"); got != p {
		t.Errorf("Strip = %q", got)
	}
	if got := root.Location("s3:host/media"); got != "s3:host/media/apps/Old Media" {
		t.Errorf("Location = %q", got)
	}

	whole, err := domain.ParseRoot("")
	if err != nil || whole.Join("b/a.png") != "b/a.png" || whole.Strip("b/a.png") != p || whole.Location("s3:x") != "s3:x" || whole.Room(100) != 100 {
		t.Errorf("with no prefix: %+v, %v", whole, err)
	}
	if got := root.Room(100); got != 100-len("apps/Old Media/") {
		t.Errorf("Room = %d", got)
	}
	for _, bad := range []string{"_pending", "apps/_pending", "a/../b", "a\nb"} {
		if _, err := domain.ParseRoot(bad); err == nil {
			t.Errorf("%q: no error", bad)
		}
	}
}
