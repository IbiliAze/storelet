package app_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/IbiliAze/storelet/internal/app"
	"github.com/IbiliAze/storelet/internal/domain"
	"github.com/IbiliAze/storelet/internal/ports"
	"github.com/IbiliAze/storelet/internal/testkit"
)

// plainBackend is a backend with no links of its own to redirect to.
type plainBackend struct{ ports.Backend }

func TestNewRefusesABrokenWiring(t *testing.T) {
	w := newWorld(t)
	for name, tc := range map[string]struct {
		change func(*app.Deps)
		want   string
	}{
		"a bucket on a backend that is not there": {func(d *app.Deps) { delete(d.Backends, "cdn") }, `"cdn"`},
		"a redirect that cannot be": {func(d *app.Deps) {
			d.Backends["cdn"] = app.Backend{Backend: plainBackend{w.cdn}, Location: "memory:cdn"}
		}, "redirect"},
		"nobody knows where a backend is": {func(d *app.Deps) { d.Backends["cdn"] = app.Backend{Backend: w.cdn} }, `"cdn"`},
		"the same bucket twice":           {func(d *app.Deps) { d.Buckets = append(d.Buckets, d.Buckets[0]) }, "twice"},
		"no room for the holding area":    {func(d *app.Deps) { d.Backends["cdn"] = short(w.clock, 63) }, `"cdn"`},
		"no room at all":                  {func(d *app.Deps) { d.Backends["cdn"] = short(w.clock, -5) }, "leaves 0 bytes"},
		"no room for a key": {func(d *app.Deps) {
			d.Backends["cdn"] = short(w.clock, 64)
			d.Buckets[2].Folder = strings.Repeat("f", 63)
		}, `"media"`},
	} {
		t.Run(name, func(t *testing.T) {
			d := deps(t, w.clock, w.main, w.cdn, w.audit)
			tc.change(&d)
			_, err := app.New(d)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want one that mentions %s", err, tc.want)
			}
		})
	}
}

func TestNewSaysAllThatIsWrong(t *testing.T) {
	w := newWorld(t)
	d := deps(t, w.clock, w.main, w.cdn, w.audit)
	d.Backends = map[string]app.Backend{"nowhere": {Backend: short(w.clock, 63).Backend}, "short": short(w.clock, 64), "disk": {Backend: plainBackend{short(w.clock, 64).Backend}, Location: "local:x"}}
	bucket := func(name, backend, folder string) app.Bucket {
		return app.Bucket{Name: testkit.Bucket(name), BackendName: backend, Folder: folder, Redirect: backend == "disk"}
	}
	d.Buckets = []app.Bucket{
		bucket("a", "disk", strings.Repeat("f", 63)), bucket("b", "gone", "b"), bucket("c", "short", strings.Repeat("f", 63)),
		bucket("d", "short", "d"), bucket("d", "short", "e"), bucket("e", "short", "d/e"), bucket("f", "short", "f"),
	}
	const want = `backend "nowhere" does not say where it is
backend "nowhere": its prefix is too long: it leaves 63 bytes for the path of a file, and there must be 64
bucket "a": backend "disk" cannot redirect; use delivery: stream
bucket "a": its path is too long: it leaves no room for a key
bucket "b": there is no backend "gone"
bucket "c": its path is too long: it leaves no room for a key
bucket "d" is defined twice
buckets "d" and "e" overlap: both would hold the files in memory:short/d/e`
	if svc, err := app.New(d); err == nil || err.Error() != want || svc != nil {
		t.Errorf("err = %v\nwant  %s", err, want)
	}
}

// short is a backend that takes no longer paths than this.
func short(clock ports.Clock, most int) app.Backend {
	m := testkit.NewMemory(clock)
	m.MaxPath = most
	return app.Backend{Backend: m, Location: "memory:short"}
}

func TestNewTakesTheLeastRoomThatWillDo(t *testing.T) {
	w := newWorld(t)
	d := deps(t, w.clock, w.main, w.cdn, w.audit)
	d.Backends["cdn"] = short(w.clock, 64)
	d.Buckets[2].Folder = strings.Repeat("f", 62)
	if _, err := app.New(d); err != nil {
		t.Error(err)
	}
}

// Two buckets that hold the same files would each be a way round the other's
// rules, however the config spells the place.
func TestNoTwoBucketsHoldTheSameFiles(t *testing.T) {
	type at struct{ location, folder string }
	for name, tc := range map[string]struct {
		buckets []at
		clash   bool
	}{
		"apart":                     {[]at{{"s3:x", "media/a"}, {"s3:x", "media/b"}}, false},
		"names that start the same": {[]at{{"s3:x", "media/a"}, {"s3:x", "media/ab"}}, false},
		"the same place":            {[]at{{"s3:x", "media/a"}, {"s3:x", "media/a"}}, true},
		"one inside another":        {[]at{{"s3:x", "media"}, {"s3:x", "media/b"}}, true},
		"the other way round":       {[]at{{"s3:x", "media/a"}, {"s3:x", "media"}}, true},
		"all of a backend":          {[]at{{"s3:x", ""}, {"s3:x", "b"}}, true},
		"all of two backends":       {[]at{{"s3:x", ""}, {"s3:x", ""}}, true},
		"a backend inside another":  {[]at{{"s3:x", "media/b"}, {"s3:x/media", "b"}}, true},
		"something sorted between":  {[]at{{"s3:x", "m"}, {"s3:x", "m-"}, {"s3:x", "m/b"}}, true},
	} {
		w := newWorld(t)
		d := deps(t, w.clock, w.main, w.cdn, w.audit)
		d.Buckets, d.Backends = nil, map[string]app.Backend{}
		for i, b := range tc.buckets {
			letter := string(rune('a' + i))
			d.Backends[letter] = app.Backend{Backend: w.main, Location: b.location}
			d.Buckets = append(d.Buckets, app.Bucket{Name: testkit.Bucket(letter), Folder: b.folder, BackendName: letter})
		}
		if _, err := app.New(d); (err != nil) != tc.clash || tc.clash && !strings.Contains(err.Error(), "overlap: both would hold the files in s3:x") {
			t.Errorf("%s: err = %v, want a refusal: %v", name, err, tc.clash)
		}
	}
}

// Only a bucket that redirects asks this of its backend.
func TestABackendNeedNotRedirect(t *testing.T) {
	w := newWorld(t)
	if _, err := app.New(deps(t, w.clock, plainBackend{w.main}, w.cdn, w.audit)); err != nil {
		t.Error(err)
	}
}

func TestClientInContext(t *testing.T) {
	if _, ok := app.ClientFrom(nobody); ok {
		t.Error("an empty context has a client")
	}
	if c, ok := app.ClientFrom(as("web")); !ok || c != "web" {
		t.Errorf("client = %q, %v", c, ok)
	}
}

func TestKeyring(t *testing.T) {
	key, hash := app.NewAPIKey()
	other, _ := app.NewAPIKey()
	if !strings.HasPrefix(key, "stl_") || len(key) < 50 || key == other {
		t.Errorf("key = %q", key)
	}
	shouted := "sha256:" + strings.ToUpper(strings.TrimPrefix(hash, "sha256:"))
	if _, err := app.NewKeyring(map[string][]string{"web": {hash}, "old": {shouted}}); err == nil || !strings.Contains(err.Error(), "listed twice") {
		t.Errorf("two clients with one key: err = %v", err)
	}
	ring, err := app.NewKeyring(map[string][]string{"web": {hash}})
	if err != nil {
		t.Fatal(err)
	}
	if c, ok := ring.Client(key); !ok || c != "web" {
		t.Errorf("Client = %q, %v", c, ok)
	}
	for _, bad := range []string{"", other, key + "x", hash} {
		if _, ok := ring.Client(bad); ok {
			t.Errorf("%q opened the door", bad)
		}
	}
	for name, hashes := range map[string][]string{
		"none": nil, "not a hash": {"secret"}, "short": {"sha256:abcd"}, "not hex": {"sha256:" + strings.Repeat("z", 64)},
		"some other hash": {strings.TrimPrefix(hash, "sha256:")},
	} {
		if _, err := app.NewKeyring(map[string][]string{"web": hashes}); err == nil {
			t.Errorf("%s: no error", name)
		}
	}

	// All that is wrong is said in one go, and in the same order every time.
	ring, err = app.NewKeyring(map[string][]string{"d": {hash}, "c": nil, "b": {"secret", hash, "md5:0"}, "a": {hash}})
	const want = "client \"b\": a key hash looks like sha256:<64 hex digits>; make one with `storelet keys new`\n" +
		"client \"b\" has a key hash that is listed twice\n" +
		"client \"b\": a key hash looks like sha256:<64 hex digits>; make one with `storelet keys new`\n" +
		"client \"c\" has no key_hashes\n" +
		"client \"d\" has a key hash that is listed twice"
	if err == nil || err.Error() != want {
		t.Errorf("err = %v\nwant  %s", err, want)
	}
	if _, ok := ring.Client(key); ok {
		t.Error("a keyring that was refused opens the door")
	}
}

func TestEveryErrorHasACode(t *testing.T) {
	for err, want := range map[error]string{
		app.ErrUnauthenticated: "unauthenticated", app.ErrBucketNotFound: "bucket_not_found", app.ErrForbidden: "forbidden",
		app.ErrEmptyFile: "empty_file", app.ErrIncompleteBody: "incomplete_body", app.ErrSizeMismatch: "size_mismatch",
		app.ErrInvalidTicket: "invalid_ticket", app.ErrTicketExpired: "ticket_expired", app.ErrUploadMissing: "upload_missing",
		app.ErrInvalidLink: "invalid_link", app.ErrLinkExpired: "link_expired", app.ErrInvalidExpiry: "invalid_expiry",
		app.ErrInvalidLimit: "invalid_limit", ports.ErrNotFound: "not_found", ports.ErrAlreadyExists: "already_exists",
		ports.ErrChanged: "changed", ports.ErrUnavailable: "backend_unavailable", ports.ErrInvalidCursor: "invalid_cursor",
		domain.ErrInvalidKey: "invalid_key", domain.ErrInvalidPrefix: "invalid_prefix", domain.ErrInvalidMediaType: "invalid_media_type",
		domain.ErrTooLarge: "too_large", domain.ErrTypeMismatch: "type_mismatch", domain.ErrTypeNotAllowed: "type_not_allowed",
		domain.ErrRangeNotSatisfiable: "range_not_satisfiable", context.Canceled: "canceled", context.DeadlineExceeded: "timeout",
		errors.New("anything else"): "internal",
	} {
		if got := app.Code(fmt.Errorf("wrapped: %w", err)); got != want {
			t.Errorf("Code(%v) = %q, want %q", err, got, want)
		}
	}
	if app.Code(nil) != "ok" {
		t.Error("no error is ok")
	}
}

func TestCodesAreAllDifferent(t *testing.T) {
	seen := map[string]bool{}
	for _, c := range app.Codes() {
		if seen[c] || c == "ok" {
			t.Errorf("%s is listed twice, or is no failure", c)
		}
		seen[c] = true
	}
	if !seen["internal"] || !seen["not_found"] {
		t.Errorf("codes = %v", app.Codes())
	}
}
