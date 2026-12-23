// Package conformance is the definition of a storelet backend. Every adapter
// runs Run against the real provider, or the nearest thing to it that runs on
// one machine, and a backend is finished when it passes.
package conformance

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/IbiliAze/storelet/internal/domain"
	"github.com/IbiliAze/storelet/internal/ports"
)

// Subject is one backend under test.
type Subject struct {
	Backend ports.Backend
	// Plant stores a file as something other than storelet would. It may skip the
	// test for a file that the provider would not take. Leave it nil for a backend
	// whose layout only storelet writes.
	Plant func(t *testing.T, path string, data []byte, mediaType string)
	// Send makes a signed request with a file. Nil makes a real HTTP request.
	Send func(t *testing.T, req domain.SignedRequest, data []byte) (status int)
	// Large is a size that makes the backend send a file in several parts.
	// 0 leaves those tests at a few hundred kilobytes.
	Large int
	// Now is the backend's clock. Nil is the real one.
	Now func() time.Time
	// Provider says what the provider itself refuses, before storelet looks.
	Provider Enforces
}

// Enforces lists what a provider holds a signed upload to. Storelet checks all
// of it again on completion, so a false here is a fact and not a hole.
type Enforces struct{ Type, Size, Expiry bool }

type suite struct {
	Subject
	folder string
}

// Run holds a backend to the port's contract. Everything it writes is under a
// folder of its own, so it can share a real bucket.
func Run(t *testing.T, s Subject) {
	if s.Now == nil {
		s.Now = time.Now
	}
	if s.Send == nil {
		s.Send = Send
	}
	if s.Large == 0 {
		s.Large = 300_000
	}
	c := &suite{Subject: s, folder: "Conformance Run/" + strings.ToLower(rand.Text()[:10])}
	t.Cleanup(func() { c.cleanUp(t) })

	for _, test := range []struct {
		name string
		run  func(*testing.T)
	}{
		{"round trip", c.roundTrip},
		{"attributes agree everywhere", c.attributes},
		{"replace", c.replace},
		{"only if new", c.onlyIfNew},
		{"only one of many wins", c.onlyOneWins},
		{"ranges", c.ranges},
		{"missing files", c.missing},
		{"delete", c.delete},
		{"a failed upload leaves nothing", c.failedUpload},
		{"list", c.list},
		{"files storelet did not write", c.planted},
		{"a file stored compressed", c.compressed},
		{"the longest path", c.longestPath},
		{"a cancelled request", c.cancelled},
		{"signed upload", c.signedUpload},
		{"what a sender adds is dropped", c.senderAdds},
		{"promote over a file", c.promoteOver},
		{"promote only if new", c.promoteOnlyIfNew},
		{"promote what is not there", c.promoteMissing},
		{"promoted by many at once", c.promoteAtOnce},
		{"swapped after the check", c.swapped},
		{"provider refuses another type", c.wrongType},
		{"provider refuses another size", c.wrongSize},
		{"provider refuses a late upload", c.expired},
		{"provider links", c.providerLinks},
	} {
		t.Run(test.name, test.run)
	}
}

func (c *suite) path(name string) domain.Path {
	return domain.RawPath(c.folder + "/" + name)
}

func (c *suite) pending() (domain.Path, string) {
	id := rand.Text()
	return domain.PendingPath(id), id
}

func (c *suite) cleanUp(t *testing.T) {
	ctx := context.Background()
	for {
		page, err := c.Backend.List(ctx, ports.ListInput{Prefix: c.folder, Limit: 1000})
		if err != nil {
			t.Errorf("cleaning up: %v", err)
			return
		}
		for _, b := range page.Blobs {
			if err := c.Backend.Delete(ctx, b.Path); err != nil {
				t.Errorf("cleaning up %s: %v", b.Path, err)
				return
			}
		}
		if page.Next == "" {
			return
		}
	}
}

var (
	octets = mediaType("application/octet-stream")
	// picture is a type that no provider falls back on. One that is forgotten on
	// the way shows.
	picture = mediaType("image/png")
)

func mediaType(s string) domain.MediaType {
	m, err := domain.ParseMediaType(s)
	if err != nil {
		panic(err)
	}
	return m
}

// random is content no provider can compress, recognise or guess.
func random(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

func (c *suite) put(t *testing.T, name string, data []byte) domain.Blob {
	t.Helper()
	b, err := c.Backend.Put(t.Context(), ports.PutInput{Path: c.path(name), Body: bytes.NewReader(data), Size: int64(len(data)), MediaType: octets})
	if err != nil {
		t.Fatalf("Put %s: %v", name, err)
	}
	return b
}

func (c *suite) read(t *testing.T, p domain.Path) []byte {
	t.Helper()
	_, body, err := c.Backend.Get(t.Context(), p, nil)
	if err != nil {
		t.Fatalf("Get %s: %v", p, err)
	}
	data, err := io.ReadAll(body)
	if err := errors.Join(err, body.Close()); err != nil {
		t.Fatalf("reading %s: %v", p, err)
	}
	return data
}

func (c *suite) wantGone(t *testing.T, p domain.Path) {
	t.Helper()
	if _, err := c.Backend.Stat(t.Context(), p); !errors.Is(err, ports.ErrNotFound) {
		t.Errorf("Stat %s: err = %v, want ErrNotFound", p, err)
	}
}

func (c *suite) roundTrip(t *testing.T) {
	for _, tc := range []struct {
		name      string
		size      int
		sizeKnown bool
	}{
		{"one byte", 1, true}, {"small", 5000, true}, {"size not known", 5000, false},
		{"large", c.Large, true}, {"large, size not known", c.Large, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := random(tc.size)
			in := ports.PutInput{Path: c.path("round/" + strings.ReplaceAll(tc.name, " ", "-") + ".bin"), Body: onlyReader{bytes.NewReader(data)}, Size: -1, MediaType: octets}
			if tc.sizeKnown {
				in.Size = int64(tc.size)
			}
			b, err := c.Backend.Put(t.Context(), in)
			if err != nil {
				t.Fatal(err)
			}
			if b.Size != int64(tc.size) || b.Path != in.Path {
				t.Errorf("Put answered %+v", b)
			}
			if !bytes.Equal(c.read(t, in.Path), data) {
				t.Error("the bytes came back changed")
			}
		})
	}
}

func (c *suite) attributes(t *testing.T) {
	data := random(1234)
	p := c.path("attributes/file.png")
	put, err := c.Backend.Put(t.Context(), ports.PutInput{
		Path: p, Body: bytes.NewReader(data), Size: int64(len(data)), MediaType: picture, Marker: "marker-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	stat, err := c.Backend.Stat(t.Context(), p)
	if err != nil {
		t.Fatal(err)
	}
	got, body, err := c.Backend.Get(t.Context(), p, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = body.Close()
	page, err := c.Backend.List(t.Context(), ports.ListInput{Prefix: p.String(), Limit: 10})
	if err != nil || len(page.Blobs) != 1 {
		t.Fatalf("List = %+v, %v", page, err)
	}

	for name, b := range map[string]domain.Blob{"Put": put, "Stat": stat, "Get": got, "List": page.Blobs[0]} {
		if b.Path != p || b.Size != 1234 || b.ETag.IsZero() || b.ETag != put.ETag {
			t.Errorf("%s = %+v; want size 1234 and etag %s", name, b, put.ETag)
		}
		if age := c.Now().Sub(b.ModifiedAt); age < -5*time.Minute || age > 5*time.Minute {
			t.Errorf("%s: modified at %v, which is not now", name, b.ModifiedAt)
		}
		if name != "List" && (b.MediaType != picture || b.Marker != "marker-1" || b.Encoding != "") {
			t.Errorf("%s: type %q, marker %q and encoding %q", name, b.MediaType, b.Marker, b.Encoding)
		}
	}
}

func (c *suite) replace(t *testing.T) {
	first, second := random(900), random(700)
	a := c.put(t, "replace.bin", first)
	b := c.put(t, "replace.bin", second)
	if a.ETag == b.ETag {
		t.Error("two versions have one etag")
	}
	if !bytes.Equal(c.read(t, a.Path), second) {
		t.Error("the second version is not what is stored")
	}
}

func (c *suite) onlyIfNew(t *testing.T) {
	data := random(500)
	in := ports.PutInput{Path: c.path("new.bin"), Body: bytes.NewReader(data), Size: 500, MediaType: octets, OnlyIfNew: true}
	if _, err := c.Backend.Put(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	in.Body = bytes.NewReader(random(500))
	if _, err := c.Backend.Put(t.Context(), in); !errors.Is(err, ports.ErrAlreadyExists) {
		t.Errorf("err = %v, want ErrAlreadyExists", err)
	}
	if !bytes.Equal(c.read(t, in.Path), data) {
		t.Error("the refused file replaced the first one")
	}
}

// A large file is stored by other calls than a small one, with a condition of
// their own.
func (c *suite) onlyOneWins(t *testing.T) {
	t.Run("small", func(t *testing.T) { c.race(t, c.path("race.bin"), 6, 2000) })
	t.Run("large", func(t *testing.T) { c.race(t, c.path("race-large.bin"), 3, c.Large) })
}

func (c *suite) race(t *testing.T, p domain.Path, writers, size int) {
	var wg sync.WaitGroup
	errs := make([]error, writers)
	contents := make([][]byte, writers)
	for i := range writers {
		contents[i] = random(size)
		wg.Go(func() {
			_, errs[i] = c.Backend.Put(t.Context(), ports.PutInput{
				Path: p, Body: bytes.NewReader(contents[i]), Size: int64(size), MediaType: octets, OnlyIfNew: true,
			})
		})
	}
	wg.Wait()
	winner := -1
	for i, err := range errs {
		switch {
		case err == nil && winner >= 0:
			t.Fatal("two writers both think their file is the new one")
		case err == nil:
			winner = i
		case !errors.Is(err, ports.ErrAlreadyExists):
			t.Errorf("writer %d: %v", i, err)
		}
	}
	if winner < 0 {
		t.Fatal("nobody won")
	}
	if !bytes.Equal(c.read(t, p), contents[winner]) {
		t.Error("the file stored is not the winner's")
	}
}

func (c *suite) ranges(t *testing.T) {
	data := random(10_000)
	p := c.put(t, "ranges.bin", data).Path
	for name, r := range map[string]domain.Range{
		"first byte": {Offset: 0, Length: 1}, "middle": {Offset: 4000, Length: 1000},
		"last byte": {Offset: 9999, Length: 1}, "all of it": {Offset: 0, Length: 10_000},
	} {
		t.Run(name, func(t *testing.T) {
			b, body, err := c.Backend.Get(t.Context(), p, &r)
			if err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(body)
			if err := errors.Join(err, body.Close()); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, data[r.Offset:r.Offset+r.Length]) {
				t.Errorf("got %d bytes, and not the right ones", len(got))
			}
			if b.Size != 10_000 {
				t.Errorf("Size = %d, want the whole file's", b.Size)
			}
		})
	}
}

func (c *suite) missing(t *testing.T) {
	p := c.path("nothing/here.bin")
	c.wantGone(t, p)
	if _, body, err := c.Backend.Get(t.Context(), p, nil); !errors.Is(err, ports.ErrNotFound) || body != nil {
		t.Errorf("Get: err = %v, body = %v", err, body)
	}
	if err := c.Backend.Delete(t.Context(), p); err != nil {
		t.Errorf("Delete: %v; a file already gone counts as deleted", err)
	}
	page, err := c.Backend.List(t.Context(), ports.ListInput{Prefix: p.String(), Limit: 10})
	if err != nil || len(page.Blobs) != 0 || page.Next != "" {
		t.Errorf("List = %+v, %v", page, err)
	}
}

func (c *suite) delete(t *testing.T) {
	keep := c.put(t, "delete/keep.bin", random(10))
	gone := c.put(t, "delete/gone.bin", random(10))
	if err := c.Backend.Delete(t.Context(), gone.Path); err != nil {
		t.Fatal(err)
	}
	c.wantGone(t, gone.Path)
	if _, err := c.Backend.Stat(t.Context(), keep.Path); err != nil {
		t.Errorf("its neighbour: %v", err)
	}
	c.put(t, "delete/gone.bin", random(10)) // the name can be used again
}

func (c *suite) failedUpload(t *testing.T) {
	earlier := random(800)
	c.put(t, "failed/replaced.bin", earlier)
	// The second error is the one a server really sees when a caller hangs up.
	// It looks like the end of a file, and must not be taken for it.
	for _, stop := range []error{errors.New("the caller hung up"), io.ErrUnexpectedEOF} {
		for _, after := range []int{0, 2000, c.Large} {
			for _, name := range []string{"failed/fresh.bin", "failed/replaced.bin"} {
				_, err := c.Backend.Put(t.Context(), ports.PutInput{
					Path: c.path(name), Body: io.MultiReader(bytes.NewReader(random(after)), failing{stop}), Size: -1, MediaType: octets,
				})
				if err == nil {
					t.Errorf("%s after %d bytes, then %q: no error", name, after, stop)
				}
			}
		}
	}
	c.wantGone(t, c.path("failed/fresh.bin"))
	if !bytes.Equal(c.read(t, c.path("failed/replaced.bin")), earlier) {
		t.Error("the earlier file was damaged")
	}
	page, err := c.Backend.List(t.Context(), ports.ListInput{Prefix: c.folder + "/failed/", Limit: 10})
	if err != nil || len(page.Blobs) != 1 {
		t.Errorf("List = %+v, %v; want the earlier file alone", page, err)
	}
}

func (c *suite) list(t *testing.T) {
	want := []string{"list/a.bin", "list/b/c.bin", "list/b/d.bin", "list/e.bin", "list/f.bin"}
	for _, name := range append([]string{"list2/no.bin", "lis.bin"}, want...) {
		c.put(t, name, random(3))
	}
	var got []string
	cursor := ""
	for calls := 0; ; calls++ {
		if calls > 20 {
			t.Fatal("the listing never ends")
		}
		page, err := c.Backend.List(t.Context(), ports.ListInput{Prefix: c.folder + "/list/", Cursor: cursor, Limit: 2})
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Blobs) > 2 {
			t.Errorf("a page of %d, over the limit of 2", len(page.Blobs))
		}
		for _, b := range page.Blobs {
			got = append(got, strings.TrimPrefix(b.Path.String(), c.folder+"/"))
		}
		if cursor = page.Next; cursor == "" {
			break
		}
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}

	page, err := c.Backend.List(t.Context(), ports.ListInput{Prefix: c.folder + "/list/b", Limit: 10})
	if err != nil || len(page.Blobs) != 2 {
		t.Errorf(`the prefix "list/b", which is not a whole folder's name, matched %+v, %v; want 2 files`, page.Blobs, err)
	}
}

func (c *suite) planted(t *testing.T) {
	if c.Plant == nil {
		t.Skip("only storelet writes this backend's layout")
	}
	// storelet takes no empty file, but there may be some from before.
	for name, data := range map[string][]byte{"old file.bin": random(400), "empty file.bin": {}} {
		t.Run(name, func(t *testing.T) {
			p := c.path("planted/" + name)
			c.Plant(t, p.String(), data, "application/octet-stream")
			b, err := c.Backend.Stat(t.Context(), p)
			if err != nil {
				t.Fatal(err)
			}
			if b.Marker != "" || b.Size != int64(len(data)) || b.MediaType.IsZero() || b.ETag.IsZero() {
				t.Errorf("Stat = %+v", b)
			}
			if !bytes.Equal(c.read(t, p), data) {
				t.Error("the bytes came back changed")
			}
		})
	}
}

func gzipped(data []byte) []byte {
	var packed bytes.Buffer // which cannot fail
	w := gzip.NewWriter(&packed)
	_, _ = w.Write(data)
	_ = w.Close()
	return packed.Bytes()
}

// A copy brings along files that something else stored compressed. They come
// back as they are, with the word for how to read them. Google, and Go's own
// HTTP client, would unpack them on the way.
func (c *suite) compressed(t *testing.T) {
	data := gzipped(bytes.Repeat([]byte("all work and no play "), 500))
	p := c.path("compressed/page.txt")
	put, err := c.Backend.Put(t.Context(), ports.PutInput{Path: p, Body: bytes.NewReader(data), Size: int64(len(data)), MediaType: mediaType("text/plain"), Encoding: "gzip"})
	if err != nil {
		t.Fatal(err)
	}
	stat, err := c.Backend.Stat(t.Context(), p)
	if err != nil {
		t.Fatal(err)
	}
	for part, r := range map[string]*domain.Range{"all of it": nil, "a part": {Offset: 5, Length: 20}} {
		got, body, err := c.Backend.Get(t.Context(), p, r)
		if err != nil {
			t.Fatal(err)
		}
		read, err := io.ReadAll(body)
		if err := errors.Join(err, body.Close()); err != nil {
			t.Fatal(err)
		}
		want := data
		if r != nil {
			want = data[r.Offset : r.Offset+r.Length]
		}
		if !bytes.Equal(read, want) {
			t.Errorf("%s: %d bytes came back, and not those that were stored, which are %d", part, len(read), len(want))
		}
		for name, b := range map[string]domain.Blob{"Put": put, "Stat": stat, "Get": got} {
			if b.Encoding != "gzip" || b.Size != int64(len(data)) {
				t.Errorf("%s = %+v; want gzip and %d bytes", name, b, len(data))
			}
		}
	}
}

// The core tells callers how long a key can be by what the backend says.
func (c *suite) longestPath(t *testing.T) {
	name := c.folder + "/longest/"
	for most := min(c.Backend.MaxPathBytes(), 1600); len(name) < most; { // the core asks for none of 1600
		if len(name)%100 == 0 && len(name) < most-1 {
			name += "/"
		} else {
			name += "k"
		}
	}
	p, data := domain.RawPath(name), random(100)
	if _, err := c.Backend.Put(t.Context(), ports.PutInput{Path: p, Body: bytes.NewReader(data), Size: 100, MediaType: octets}); err != nil {
		t.Fatalf("a path of %d bytes: %v", len(name), err)
	}
	if !bytes.Equal(c.read(t, p), data) {
		t.Error("the bytes came back changed")
	}
	if page, err := c.Backend.List(t.Context(), ports.ListInput{Prefix: name, Limit: 10}); err != nil || len(page.Blobs) != 1 || page.Blobs[0].Path != p {
		t.Errorf("List = %+v, %v", page, err)
	}
	if err := c.Backend.Delete(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	c.wantGone(t, p)
}

// Whoever has gone is not told that the provider failed, and nothing is changed
// for them any more.
func (c *suite) cancelled(t *testing.T) {
	there := c.put(t, "cancelled/there.bin", random(10))
	arrived, id := c.arrive(t, random(10))
	fresh := c.path("cancelled/new.bin")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for name, call := range map[string]func() error{
		"Put": func() error {
			_, err := c.Backend.Put(ctx, ports.PutInput{Path: fresh, Body: bytes.NewReader(random(10)), Size: 10, MediaType: octets})
			return err
		},
		"Get": func() error {
			_, body, err := c.Backend.Get(ctx, there.Path, nil)
			if err == nil {
				_ = body.Close()
			}
			return err
		},
		"Stat":   func() error { _, err := c.Backend.Stat(ctx, there.Path); return err },
		"List":   func() error { _, err := c.Backend.List(ctx, ports.ListInput{Prefix: c.folder, Limit: 10}); return err },
		"Delete": func() error { return c.Backend.Delete(ctx, there.Path) },
		"Promote": func() error {
			_, err := c.Backend.Promote(ctx, ports.PromoteInput{From: arrived.Path, To: fresh, ETag: arrived.ETag, Size: arrived.Size, MediaType: octets, Marker: id})
			return err
		},
	} {
		if err := call(); !errors.Is(err, context.Canceled) {
			t.Errorf("%s: err = %v, want context.Canceled", name, err)
		}
	}
	c.wantGone(t, fresh)
	for _, p := range []domain.Path{there.Path, arrived.Path} {
		if _, err := c.Backend.Stat(t.Context(), p); err != nil {
			t.Errorf("Stat %s: %v, want it untouched", p, err)
		}
	}
}

// arrive signs an upload, sends it and looks at what landed.
func (c *suite) arrive(t *testing.T, data []byte) (domain.Blob, string) {
	t.Helper()
	p, id := c.pending()
	req, err := c.Backend.SignUpload(t.Context(), ports.SignUploadInput{
		Path: p, MediaType: octets, Size: int64(len(data)), ExpiresAt: c.Now().Add(10 * time.Minute),
	})
	if err != nil {
		t.Fatalf("SignUpload: %v", err)
	}
	t.Cleanup(func() { _ = c.Backend.Delete(context.Background(), p) })
	if status := c.Send(t, req, data); status >= 300 {
		t.Fatalf("the provider answered %d to its own signed request", status)
	}
	b, err := c.Backend.Stat(t.Context(), p)
	if err != nil {
		t.Fatalf("Stat after the upload: %v", err)
	}
	if b.Size != int64(len(data)) {
		t.Fatalf("%d bytes arrived of %d", b.Size, len(data))
	}
	return b, id
}

func (c *suite) signedUpload(t *testing.T) {
	data := random(6000)
	arrived, id := c.arrive(t, data)
	to := c.path("signed.png")
	b, err := c.Backend.Promote(t.Context(), ports.PromoteInput{From: arrived.Path, To: to, ETag: arrived.ETag, Size: arrived.Size, MediaType: picture, Marker: id})
	if err != nil {
		t.Fatal(err)
	}
	stat, err := c.Backend.Stat(t.Context(), to)
	if err != nil {
		t.Fatal(err)
	}
	if apart := b.ModifiedAt.Sub(stat.ModifiedAt).Abs(); apart > 2*time.Second {
		t.Errorf("Promote says it was modified %s away from what Stat says", apart)
	}
	b.ModifiedAt = stat.ModifiedAt
	if b != stat || b.Path != to || b.Size != 6000 || b.MediaType != picture || b.Marker != id {
		t.Errorf("Promote = %+v\n   Stat = %+v", b, stat)
	}
	if !bytes.Equal(c.read(t, to), data) {
		t.Error("the bytes changed on the way")
	}
	c.wantGone(t, arrived.Path)
}

// Whoever sends the file can send headers with it that nobody signed. Providers
// keep some of them, and would give them to all who follow a link to the file.
// Each goes by itself, or one that the provider refuses would hide the others.
func (c *suite) senderAdds(t *testing.T) {
	for name, value := range map[string]string{
		"Cache-Control": "max-age=31536000", "Content-Disposition": `attachment; filename="invoice.exe"`, "Content-Encoding": "gzip", "Content-Language": "tlh",
	} {
		t.Run(name, func(t *testing.T) { c.senderAddsOne(t, name, value) })
	}
}

func (c *suite) senderAddsOne(t *testing.T, name, value string) {
	p, id := c.pending()
	data := gzipped(random(6000)) // which some provider might unpack
	req, err := c.Backend.SignUpload(t.Context(), ports.SignUploadInput{Path: p, MediaType: octets, Size: int64(len(data)), ExpiresAt: c.Now().Add(10 * time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Backend.Delete(context.Background(), p) })
	if req.Headers == nil {
		req.Headers = map[string]string{}
	}
	req.Headers[name] = value
	req.Headers["X-Ms-Blob-"+name] = value // Azure's own name for it
	if status := c.Send(t, req, data); status >= 300 {
		return // which will do as well
	}
	arrived, err := c.Backend.Stat(t.Context(), p)
	if err != nil {
		t.Fatal(err)
	}
	checked := c.read(t, p) // what the core would look at
	if arrived.Size != int64(len(checked)) || len(checked) == len(data) && !bytes.Equal(checked, data) {
		t.Errorf("%d bytes were sent. The backend says %d, and %d others come back", len(data), arrived.Size, len(checked))
	}
	to := c.path("sent-with-" + name + ".bin")
	if _, err := c.Backend.Promote(t.Context(), ports.PromoteInput{From: p, To: to, ETag: arrived.ETag, Size: arrived.Size, MediaType: octets, Marker: id}); err != nil {
		t.Fatal(err)
	}
	if b, err := c.Backend.Stat(t.Context(), to); err != nil || b.Encoding != "" || !bytes.Equal(c.read(t, to), checked) {
		t.Errorf("in place it is %+v, %v", b, err)
	}
	if header, _ := c.follow(t, to); header.Get(name) == value {
		t.Errorf("the provider's link still sends %s: %s", name, value)
	}
}

func (c *suite) promoteOver(t *testing.T) {
	c.put(t, "over.bin", random(50))
	data := random(60)
	arrived, id := c.arrive(t, data)
	b, err := c.Backend.Promote(t.Context(), ports.PromoteInput{From: arrived.Path, To: c.path("over.bin"), ETag: arrived.ETag, Size: arrived.Size, MediaType: picture, Marker: id})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(c.read(t, c.path("over.bin")), data) {
		t.Error("the earlier file is still there")
	}
	// Nor may anything else be left of it.
	stat, err := c.Backend.Stat(t.Context(), c.path("over.bin"))
	if err != nil {
		t.Fatal(err)
	}
	for name, b := range map[string]domain.Blob{"Promote": b, "Stat": stat} {
		if b.Size != 60 || b.MediaType != picture || b.Marker != id || b.ETag != stat.ETag {
			t.Errorf("%s = %+v; want 60 bytes, %s, marker %s and etag %s", name, b, picture, id, stat.ETag)
		}
	}
}

func (c *suite) promoteOnlyIfNew(t *testing.T) {
	earlier := random(50)
	c.put(t, "taken.bin", earlier)
	arrived, id := c.arrive(t, random(60))
	in := ports.PromoteInput{From: arrived.Path, To: c.path("taken.bin"), ETag: arrived.ETag, Size: arrived.Size, MediaType: octets, Marker: id, OnlyIfNew: true}
	if _, err := c.Backend.Promote(t.Context(), in); !errors.Is(err, ports.ErrAlreadyExists) {
		t.Errorf("err = %v, want ErrAlreadyExists", err)
	}
	if !bytes.Equal(c.read(t, c.path("taken.bin")), earlier) {
		t.Error("the earlier file was replaced")
	}
	in.To = c.path("free.bin")
	if _, err := c.Backend.Promote(t.Context(), in); err != nil {
		t.Errorf("to a free name: %v", err)
	}
}

func (c *suite) promoteMissing(t *testing.T) {
	p, id := c.pending()
	etag, _ := domain.NewETag("0123456789abcdef0123456789abcdef")
	_, err := c.Backend.Promote(t.Context(), ports.PromoteInput{From: p, To: c.path("never.bin"), ETag: etag, MediaType: octets, Marker: id})
	if !errors.Is(err, ports.ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
	c.wantGone(t, c.path("never.bin"))
}

// Requests to complete one upload can run side by side. Those that come too
// late must find the file in place the moment they are told so, because that is
// how the core knows that nothing went wrong.
func (c *suite) promoteAtOnce(t *testing.T) {
	for name, onlyIfNew := range map[string]bool{"over anything": false, "only if new": true} {
		t.Run(name, func(t *testing.T) {
			data := random(6000)
			arrived, id := c.arrive(t, data)
			in := ports.PromoteInput{
				From: arrived.Path, To: c.path("at-once/" + id + ".bin"), ETag: arrived.ETag, Size: arrived.Size, MediaType: octets, Marker: id, OnlyIfNew: onlyIfNew,
			}
			var moved atomic.Int32
			var wg sync.WaitGroup
			for range 6 {
				wg.Go(func() {
					_, err := c.Backend.Promote(t.Context(), in)
					switch {
					case err == nil:
						moved.Add(1)
					case errors.Is(err, ports.ErrNotFound), errors.Is(err, ports.ErrChanged), onlyIfNew && errors.Is(err, ports.ErrAlreadyExists):
						if b, statErr := c.Backend.Stat(t.Context(), in.To); statErr != nil || b.Marker != id {
							t.Errorf("told %q, and what is there is %+v, %v", err, b, statErr)
						}
					default:
						t.Error(err)
					}
				})
			}
			wg.Wait()
			if moved.Load() == 0 {
				t.Error("none of them moved it")
			}
			if !bytes.Equal(c.read(t, in.To), data) {
				t.Error("the bytes changed on the way")
			}
			c.wantGone(t, arrived.Path)
		})
	}
}

// The signed request still works after storelet has looked at the file. Either
// the provider refuses a second one, or Promote notices.
func (c *suite) swapped(t *testing.T) {
	for name, onlyIfNew := range map[string]bool{"over anything": false, "only if new": true} {
		t.Run(name, func(t *testing.T) {
			checked, evil := random(6000), random(6000)
			p, id := c.pending()
			req, err := c.Backend.SignUpload(t.Context(), ports.SignUploadInput{
				Path: p, MediaType: octets, Size: 6000, ExpiresAt: c.Now().Add(10 * time.Minute),
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = c.Backend.Delete(context.Background(), p) })
			if status := c.Send(t, req, checked); status >= 300 {
				t.Fatalf("the provider answered %d", status)
			}
			looked, err := c.Backend.Stat(t.Context(), p)
			if err != nil {
				t.Fatal(err)
			}
			second := c.Send(t, req, evil)

			to := c.path("swapped/" + id + ".bin")
			_, err = c.Backend.Promote(t.Context(), ports.PromoteInput{
				From: p, To: to, ETag: looked.ETag, Size: looked.Size, MediaType: octets, Marker: id, OnlyIfNew: onlyIfNew,
			})
			if err == nil {
				if !bytes.Equal(c.read(t, to), checked) {
					t.Fatalf("bytes nobody checked are at the real key (the second upload got %d)", second)
				}
				return
			}
			if !errors.Is(err, ports.ErrChanged) {
				t.Errorf("err = %v, want ErrChanged", err)
			}
			c.wantGone(t, to)
		})
	}
}

func (c *suite) refused(t *testing.T, enforced bool, change func(*domain.SignedRequest), expires time.Duration, wait time.Duration, data []byte) {
	if !enforced {
		t.Skip("the provider does not; storelet does, on completion")
	}
	p, _ := c.pending()
	req, err := c.Backend.SignUpload(t.Context(), ports.SignUploadInput{
		Path: p, MediaType: octets, Size: 1000, ExpiresAt: c.Now().Add(expires),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Backend.Delete(context.Background(), p) })
	if change != nil {
		change(&req)
	}
	time.Sleep(wait)
	if status := c.Send(t, req, data); status < 400 {
		t.Errorf("the provider answered %d", status)
	}
	c.wantGone(t, p)
}

func (c *suite) wrongType(t *testing.T) {
	c.refused(t, c.Provider.Type, func(r *domain.SignedRequest) { r.Headers["Content-Type"] = "text/html" }, 10*time.Minute, 0, random(1000))
}

func (c *suite) wrongSize(t *testing.T) {
	c.refused(t, c.Provider.Size, nil, 10*time.Minute, 0, random(1001))
}

func (c *suite) expired(t *testing.T) {
	c.refused(t, c.Provider.Expiry, nil, time.Second, 2100*time.Millisecond, random(1000))
}

func (c *suite) providerLinks(t *testing.T) {
	if _, ok := c.Backend.(ports.Redirector); !ok {
		t.Skip("this backend has no links of its own")
	}
	data := random(3000)
	p := c.put(t, "Linked File.bin", data).Path
	if header, got := c.follow(t, p); header != nil && !bytes.Equal(got, data) {
		t.Errorf("the link leads to %d other bytes", len(got))
	}
}

// follow fetches a file from the provider's own link. There are no headers if
// the backend has no such links, or is the fake, whose links lead nowhere.
func (c *suite) follow(t *testing.T, p domain.Path) (http.Header, []byte) {
	t.Helper()
	redirector, ok := c.Backend.(ports.Redirector)
	if !ok {
		return nil, nil
	}
	link, err := redirector.SignDownload(t.Context(), p, c.Now().Add(5*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if strings.HasPrefix(link, "https://memory.invalid/") {
		return nil, nil
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, link, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept-Encoding", "identity") // or Go unpacks it, and says nothing
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(res.Body)
	if err := errors.Join(err, res.Body.Close()); err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != http.StatusOK {
		t.Fatalf("the link answered %d: %.200s", res.StatusCode, got)
	}
	return res.Header, got
}

// Send makes a signed request the way a browser or curl would.
func Send(t *testing.T, signed domain.SignedRequest, data []byte) int {
	t.Helper()
	var body io.Reader = bytes.NewReader(data)
	contentType := ""
	if signed.FileField != "" {
		var form bytes.Buffer
		w := multipart.NewWriter(&form)
		for k, v := range signed.Fields {
			_ = w.WriteField(k, v)
		}
		part, _ := w.CreateFormFile(signed.FileField, "file")
		_, _ = part.Write(data)
		_ = w.Close()
		body, contentType = &form, w.FormDataContentType()
	}
	req, err := http.NewRequestWithContext(t.Context(), signed.Method, signed.URL, body)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range signed.Headers {
		req.Header.Set(k, v)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	answer, _ := io.ReadAll(io.LimitReader(res.Body, 2000))
	_ = res.Body.Close()
	if res.StatusCode >= 400 {
		t.Logf("%s %s: %s", signed.Method, res.Status, answer)
	}
	return res.StatusCode
}

type onlyReader struct{ io.Reader }

type failing struct{ err error }

func (f failing) Read([]byte) (int, error) { return 0, f.err }
