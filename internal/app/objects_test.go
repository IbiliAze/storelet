package app_test

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/IbiliAze/storelet/internal/app"
	"github.com/IbiliAze/storelet/internal/domain"
	"github.com/IbiliAze/storelet/internal/ports"
	"github.com/IbiliAze/storelet/internal/testkit"
)

func reader(data []byte) io.Reader { return bytes.NewReader(data) }

func TestPutStoresTheFileInTheBucketsFolder(t *testing.T) {
	w := newWorld(t)
	o, err := w.put(as("web"), "receipts", "u/1.pdf", testkit.PDF, "application/pdf")
	if err != nil {
		t.Fatal(err)
	}
	if o.Bucket.String() != "receipts" || o.Key.String() != "u/1.pdf" || o.Size != int64(len(testkit.PDF)) ||
		o.MediaType.String() != "application/pdf" || o.ETag.IsZero() {
		t.Errorf("object = %+v", o)
	}
	if got := w.main.Paths(); !slices.Equal(got, []string{"Old Receipts/u/1.pdf"}) {
		t.Errorf("stored at %v", got)
	}

	res, err := w.svc.Get(as("web"), app.GetInput{Bucket: "receipts", Key: "u/1.pdf"})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(readAll(t, res.Body), testkit.PDF) {
		t.Error("the bytes came back changed")
	}
}

func TestPutRefusals(t *testing.T) {
	big := append(slices.Clone(testkit.PNG), make([]byte, 10_000)...)
	for name, tc := range map[string]struct {
		key, declared string
		data          []byte
		size          int64
		want          error
	}{
		"a bad key":                         {"../x", "", testkit.PNG, -1, domain.ErrInvalidKey},
		"a bad type":                        {"a.png", "png", testkit.PNG, -1, domain.ErrInvalidMediaType},
		"an empty file":                     {"a.png", "", nil, 0, app.ErrEmptyFile},
		"a program called a picture":        {"a.png", "image/png", testkit.Program, -1, domain.ErrTypeMismatch},
		"a true type that is not allowed":   {"a.pdf", "", testkit.PDF, -1, domain.ErrTypeNotAllowed},
		"a declared size over the limit":    {"a.png", "", testkit.PNG, 10_001, domain.ErrTooLarge},
		"an undeclared size over the limit": {"a.png", "", big, -1, domain.ErrTooLarge},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			_, err := w.svc.Put(as("web"), app.PutInput{Bucket: "avatars", Key: tc.key, Body: reader(tc.data), Size: tc.size, Declared: tc.declared})
			wantErr(t, err, tc.want)
			if left := w.main.Paths(); len(left) != 0 {
				t.Errorf("left behind: %v", left)
			}
		})
	}
}

func TestPutNeverReadsPastTheLimit(t *testing.T) {
	w := newWorld(t)
	src := &countingReader{r: io.MultiReader(reader(testkit.PNG), endless{})}
	_, err := w.svc.Put(as("web"), app.PutInput{Bucket: "avatars", Key: "a.png", Body: src, Size: -1})
	wantErr(t, err, domain.ErrTooLarge)
	if src.n > 10_000+64*1024 {
		t.Errorf("read %d bytes of an endless file", src.n)
	}
}

func TestPutExactlyAtTheLimit(t *testing.T) {
	w := newWorld(t)
	data := append(slices.Clone(testkit.PNG), make([]byte, 10_000-len(testkit.PNG))...)
	if _, err := w.svc.Put(as("web"), app.PutInput{Bucket: "avatars", Key: "a.png", Body: reader(data), Size: -1}); err != nil {
		t.Fatal(err)
	}
}

func TestPutReportsABodyThatStops(t *testing.T) {
	w := newWorld(t)
	for name, body := range map[string]io.Reader{
		"in the first bytes": io.MultiReader(reader(testkit.PNG[:100]), broken{}),
		"later on":           io.MultiReader(reader(testkit.PNG), broken{}),
	} {
		_, err := w.svc.Put(as("web"), app.PutInput{Bucket: "avatars", Key: "a.png", Body: body, Size: -1})
		if !errors.Is(err, app.ErrIncompleteBody) {
			t.Errorf("%s: err = %v, want ErrIncompleteBody", name, err)
		}
	}
}

func TestPutReportsABodyOfAnotherSizeThanItSaid(t *testing.T) {
	w := newWorld(t)
	for _, tc := range []struct{ said, sent int }{{5000, 0}, {5000, 100}, {5000, 4000}, {100, 4000}, {0, 4000}} {
		_, err := w.svc.Put(as("web"), app.PutInput{Bucket: "avatars", Key: "a.png", Body: reader(testkit.PNG[:tc.sent]), Size: int64(tc.said)})
		wantErr(t, err, app.ErrIncompleteBody)
	}
	if left := w.main.Paths(); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
}

func TestPutOnlyIfNew(t *testing.T) {
	w := newWorld(t)
	in := func() app.PutInput {
		return app.PutInput{Bucket: "avatars", Key: "a.png", Body: reader(testkit.PNG), Size: -1, OnlyIfNew: true}
	}
	if _, err := w.svc.Put(as("web"), in()); err != nil {
		t.Fatal(err)
	}
	_, err := w.svc.Put(as("web"), in())
	wantErr(t, err, ports.ErrAlreadyExists)
}

func TestPutPassesABackendFailureOn(t *testing.T) {
	w := newWorld(t)
	w.main.Before = func(string, domain.Path) error { return ports.ErrUnavailable }
	_, err := w.put(as("web"), "avatars", "a.png", testkit.PNG, "")
	wantErr(t, err, ports.ErrUnavailable)
}

func TestGetARange(t *testing.T) {
	w := newWorld(t)
	w.mustPut("avatars", "a.png", testkit.PNG)
	res, err := w.svc.Get(nobody, app.GetInput{Bucket: "avatars", Key: "a.png", Range: "bytes=2-5"})
	if err != nil {
		t.Fatal(err)
	}
	if got := readAll(t, res.Body); !bytes.Equal(got, testkit.PNG[2:6]) {
		t.Errorf("got %q", got)
	}
	if res.Range == nil || *res.Range != (domain.Range{Offset: 2, Length: 4}) || res.Object.Size != int64(len(testkit.PNG)) {
		t.Errorf("range = %+v, size = %d", res.Range, res.Object.Size)
	}

	_, err = w.svc.Get(nobody, app.GetInput{Bucket: "avatars", Key: "a.png", Range: "bytes=999999-"})
	wantErr(t, err, domain.ErrRangeNotSatisfiable)

	res, err = w.svc.Get(nobody, app.GetInput{Bucket: "avatars", Key: "a.png", Range: "lines=1-2"})
	if err != nil || res.Range != nil || len(readAll(t, res.Body)) != len(testkit.PNG) {
		t.Errorf("an unreadable range must send the whole file: %+v, %v", res.Range, err)
	}
}

func TestAResumedDownloadOfAnotherVersionStartsOver(t *testing.T) {
	w := newWorld(t)
	o := w.mustPut("avatars", "a.png", testkit.PNG)
	for ifRange, partial := range map[string]bool{o.ETag.Quoted(): true, `"older"`: false} {
		res, err := w.svc.Get(nobody, app.GetInput{Bucket: "avatars", Key: "a.png", Range: "bytes=5-", IfRange: ifRange})
		if err != nil {
			t.Fatal(err)
		}
		if (res.Range != nil) != partial {
			t.Errorf("If-Range %s: range = %v, want partial=%v", ifRange, res.Range, partial)
		}
		_ = res.Body.Close()
	}
}

func TestGetWhatTheCallerAlreadyHas(t *testing.T) {
	w := newWorld(t)
	o := w.mustPut("avatars", "a.png", testkit.PNG)
	res, err := w.svc.Get(nobody, app.GetInput{Bucket: "avatars", Key: "a.png", IfNoneMatch: o.ETag.Quoted()})
	if err != nil || !res.NotModified || res.Body != nil {
		t.Errorf("res = %+v, err = %v; want not modified and no body", res, err)
	}
	res, err = w.svc.Get(nobody, app.GetInput{Bucket: "avatars", Key: "a.png", IfNoneMatch: `"older"`})
	if err != nil || res.NotModified {
		t.Fatalf("a different version must be sent: %+v, %v", res, err)
	}
	_ = res.Body.Close()
}

func TestGetNoticesAChangeBetweenLookingAndOpening(t *testing.T) {
	w := newWorld(t)
	w.mustPut("avatars", "a.png", testkit.PNG)
	w.main.Before = func(method string, _ domain.Path) error {
		if method == "Get" {
			w.main.Set("avatars/a.png", testkit.JPEG, "image/jpeg")
		}
		return nil
	}
	_, err := w.svc.Get(nobody, app.GetInput{Bucket: "avatars", Key: "a.png", Range: "bytes=0-1"})
	wantErr(t, err, ports.ErrChanged)

	// Without a range there is nothing to get wrong: the new version is sent.
	w.mustPut("avatars", "a.png", testkit.PNG)
	res, err := w.svc.Get(nobody, app.GetInput{Bucket: "avatars", Key: "a.png", IfNoneMatch: `"older"`})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(readAll(t, res.Body), testkit.JPEG) || res.Object.MediaType.String() != "image/jpeg" {
		t.Errorf("object = %+v; want the new version, described as itself", res.Object)
	}
}

func TestGetFailures(t *testing.T) {
	w := newWorld(t)
	_, err := w.svc.Get(nobody, app.GetInput{Bucket: "avatars", Key: "a/../b"})
	wantErr(t, err, domain.ErrInvalidKey)
	_, err = w.svc.Get(nobody, app.GetInput{Bucket: "avatars", Key: "a.png"})
	wantErr(t, err, ports.ErrNotFound)
	_, err = w.svc.Get(nobody, app.GetInput{Bucket: "avatars", Key: "a.png", Range: "bytes=0-1"})
	wantErr(t, err, ports.ErrNotFound)

	w.mustPut("avatars", "a.png", testkit.PNG)
	w.main.Before = func(method string, _ domain.Path) error {
		if method == "Get" {
			return ports.ErrUnavailable
		}
		return nil
	}
	_, err = w.svc.Get(nobody, app.GetInput{Bucket: "avatars", Key: "a.png", Range: "bytes=0-1"})
	wantErr(t, err, ports.ErrUnavailable)
}

func TestARedirectBucketSendsCallersToTheProvider(t *testing.T) {
	w := newWorld(t)
	w.mustPut("media", "a.png", testkit.PNG)
	res, err := w.svc.Get(nobody, app.GetInput{Bucket: "media", Key: "a.png", Range: "bytes=0-1"})
	if err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprintf("https://memory.invalid/a.png?expires=%d", w.clock.Now().Add(app.RedirectTTL).Unix()); res.RedirectURL != want || res.Body != nil {
		t.Errorf("res = %+v, want one that leads to %s", res, want)
	}

	_, err = w.svc.Get(nobody, app.GetInput{Bucket: "media", Key: "missing.png"})
	wantErr(t, err, ports.ErrNotFound)

	w.cdn.Before = func(method string, _ domain.Path) error {
		if method == "SignDownload" {
			return ports.ErrUnavailable
		}
		return nil
	}
	_, err = w.svc.Get(nobody, app.GetInput{Bucket: "media", Key: "a.png"})
	wantErr(t, err, ports.ErrUnavailable)
}

func TestARiskyFileIsNeverRedirected(t *testing.T) {
	w := newWorld(t)
	if _, err := w.put(as("web"), "media", "page.html", []byte("<p>hello"), "text/html"); err != nil {
		t.Fatal(err)
	}
	res, err := w.svc.Get(nobody, app.GetInput{Bucket: "media", Key: "page.html"})
	if err != nil {
		t.Fatal(err)
	}
	if res.RedirectURL != "" || string(readAll(t, res.Body)) != "<p>hello" {
		t.Errorf("a page that could run script was sent to the provider: %+v", res)
	}
}

func TestStatAndDelete(t *testing.T) {
	w := newWorld(t)
	put := w.mustPut("avatars", "a.png", testkit.PNG)
	res, err := w.svc.Stat(nobody, "avatars", "a.png")
	got := res.Object
	if err != nil || got != put {
		t.Errorf("Stat = %+v, %v; want %+v", got, err, put)
	}
	for range 2 { // the second finds nothing, which is what was asked for
		if err := w.svc.Delete(as("web"), "avatars", "a.png"); err != nil {
			t.Fatal(err)
		}
	}
	if len(w.main.Paths()) != 0 {
		t.Error("still there")
	}
	wantErr(t, w.svc.Delete(as("web"), "avatars", "/"), domain.ErrInvalidKey)
	_, err = w.svc.Stat(as("web"), "avatars", "/")
	wantErr(t, err, domain.ErrInvalidKey)
}

// A provider has a longest name for a file, and the bucket's folder takes part
// of it. Whether a key fits is known before anybody sends a file for it, and is
// the caller's to mend: not the provider being unavailable.
func TestAKeyThatIsTooLongForItsProvider(t *testing.T) {
	w := newWorld(t)
	w.main.MaxPath = 100
	fits := strings.Repeat("k", 100-len("avatars/"))
	w.mustPut("avatars", fits, testkit.PNG)
	up, err := w.svc.StartUpload(as("web"), app.StartUploadInput{Bucket: "avatars", Key: fits, MediaType: "image/png", Size: int64(len(testkit.PNG))})
	if err != nil {
		t.Fatal(err)
	}

	w.main.MaxPath-- // as when the bucket moves to a provider that takes less
	before := len(w.main.Calls())
	for name, do := range map[string]func() error{
		"Put":    func() error { _, err := w.put(as("web"), "avatars", fits, testkit.PNG, ""); return err },
		"Get":    func() error { _, err := w.svc.Get(nobody, app.GetInput{Bucket: "avatars", Key: fits}); return err },
		"Stat":   func() error { _, err := w.svc.Stat(nobody, "avatars", fits); return err },
		"Delete": func() error { return w.svc.Delete(as("web"), "avatars", fits) },
		"StartUpload": func() error {
			_, err := w.svc.StartUpload(as("web"), app.StartUploadInput{Bucket: "avatars", Key: fits, MediaType: "image/png", Size: 9})
			return err
		},
		"CompleteUpload": func() error { _, err := w.svc.CompleteUpload(as("web"), up.Ticket); return err },
		"CreateLink": func() error {
			_, err := w.svc.CreateLink(as("web"), app.CreateLinkInput{Bucket: "avatars", Key: fits})
			return err
		},
	} {
		if err := do(); !errors.Is(err, domain.ErrInvalidKey) || !strings.Contains(err.Error(), " 91 bytes") {
			t.Errorf("%s: err = %v, want one that says how long a key can be", name, err)
		}
	}
	if len(w.main.Calls()) != before {
		t.Errorf("the backend was asked all the same: %v", w.main.Calls()[before:])
	}

	// Nothing can be listed under a name that nothing can have.
	page, err := w.svc.List(as("web"), app.ListInput{Bucket: "avatars", Prefix: fits})
	if err != nil || len(page.Objects) != 0 || page.Next != "" || len(w.main.Calls()) != before {
		t.Errorf("List = %+v, %v", page, err)
	}
	if page, err := w.svc.List(as("web"), app.ListInput{Bucket: "avatars", Prefix: fits[1:]}); err != nil || len(page.Objects) != 1 {
		t.Errorf("a prefix that just fits: %+v, %v", page, err)
	}
}

// Something else than storelet may have stored a file compressed. It is handed
// on as it is, with the word for how to read it.
func TestAFileThatWasStoredCompressed(t *testing.T) {
	w := newWorld(t)
	page := []byte("\x1f\x8b and so on")
	if _, err := w.main.Put(nobody, ports.PutInput{Path: domain.RawPath("avatars/a.txt"), Body: reader(page), Size: int64(len(page)), MediaType: testkit.MediaType("text/plain"), Encoding: "gzip"}); err != nil {
		t.Fatal(err)
	}
	stat, err := w.svc.Stat(nobody, "avatars", "a.txt")
	if err != nil || stat.Object.Encoding != "gzip" {
		t.Errorf("Stat = %+v, %v", stat, err)
	}
	get, err := w.svc.Get(nobody, app.GetInput{Bucket: "avatars", Key: "a.txt"})
	if err != nil || get.Object.Encoding != "gzip" || !bytes.Equal(readAll(t, get.Body), page) {
		t.Errorf("Get = %+v, %v", get, err)
	}
	// Half the providers do not say so in a listing.
	if list, err := w.svc.List(as("web"), app.ListInput{Bucket: "avatars"}); err != nil || len(list.Objects) != 1 || list.Objects[0].Encoding != "" {
		t.Errorf("List = %+v, %v", list, err)
	}
}

func TestEveryAnswerSaysHowLongToKeepIt(t *testing.T) {
	w := newWorld(t)
	o := w.mustPut("avatars", "a.png", testkit.PNG)
	stat, err := w.svc.Stat(nobody, "avatars", "a.png")
	if err != nil {
		t.Fatal(err)
	}
	have, err := w.svc.Get(nobody, app.GetInput{Bucket: "avatars", Key: "a.png", IfNoneMatch: o.ETag.Quoted()})
	if err != nil {
		t.Fatal(err)
	}
	get, err := w.svc.Get(nobody, app.GetInput{Bucket: "avatars", Key: "a.png"})
	if err != nil {
		t.Fatal(err)
	}
	_ = get.Body.Close()
	for name, res := range map[string]app.GetResult{"Stat": stat, "Get, already has it": have, "Get": get} {
		if res.CacheControl != "public, max-age=60" || res.Object != o {
			t.Errorf("%s = %+v", name, res)
		}
	}
	if stat.Body != nil {
		t.Error("Stat opened the file")
	}
}

func TestListPagesThroughABucket(t *testing.T) {
	w := newWorld(t)
	stored := map[string]domain.Object{}
	for _, k := range []string{"u/1.png", "u/2.png", "u/3.png"} {
		stored[k] = w.mustPut("receipts", k, testkit.PNG)
	}
	// Things that are there but are not this listing's business.
	w.main.Set("Old Receipts/u/not a key.png", testkit.PNG, "image/png")
	w.main.Set("Old Receipts2/u/9.png", testkit.PNG, "image/png")
	w.mustPut("avatars", "u/8.png", testkit.PNG)
	w.main.Before = func(method string, prefix domain.Path) error {
		if method == "List" && prefix.String() != "Old Receipts/u/" {
			t.Errorf("the backend is asked for %q", prefix)
		}
		return nil
	}

	var keys []string
	cursor := ""
	for pages := 0; ; pages++ {
		if pages > 4 {
			t.Fatal("the listing never ends")
		}
		page, err := w.svc.List(as("web"), app.ListInput{Bucket: "receipts", Prefix: "u/", Limit: 2, Cursor: cursor})
		if err != nil {
			t.Fatal(err)
		}
		for _, o := range page.Objects {
			keys = append(keys, o.Key.String())
			want := stored[o.Key.String()]
			want.MediaType = domain.MediaType{} // not every backend lists one
			if o != want {
				t.Errorf("listed as %+v, want %+v", o, want)
			}
		}
		if cursor = page.Next; cursor == "" {
			break
		}
		if strings.Contains(cursor, "Old Receipts") {
			t.Error("the cursor shows where the backend keeps the files")
		}
	}
	if !slices.Equal(keys, []string{"u/1.png", "u/2.png", "u/3.png"}) {
		t.Errorf("keys = %v", keys)
	}
}

func TestListTheRootOfABackend(t *testing.T) {
	w := newWorld(t)
	w.cdn.Set("a.png", testkit.PNG, "image/png")
	w.cdn.Set("_pending/storelet-x", testkit.PNG, "image/png")
	svc, err := app.New(withRule(t, w, app.RuleSpec{Client: "web", Bucket: "media", Actions: []string{"list"}}))
	if err != nil {
		t.Fatal(err)
	}
	page, err := svc.List(as("web"), app.ListInput{Bucket: "media", Limit: app.MaxListLimit})
	if err != nil || len(page.Objects) != 1 || page.Objects[0].Key.String() != "a.png" {
		t.Errorf("page = %+v, %v; want a.png alone, without the holding area", page, err)
	}
}

func TestListRefusals(t *testing.T) {
	w := newWorld(t)
	for range 3 {
		w.mustPut("avatars", "a.png", testkit.PNG)
		w.mustPut("avatars", "b.png", testkit.PNG)
	}
	for name, tc := range map[string]struct {
		in   app.ListInput
		want error
	}{
		"a bad prefix":          {app.ListInput{Bucket: "avatars", Prefix: "../"}, domain.ErrInvalidPrefix},
		"a cursor from afar":    {app.ListInput{Bucket: "avatars", Cursor: "junk"}, ports.ErrInvalidCursor},
		"a negative limit":      {app.ListInput{Bucket: "avatars", Limit: -1}, app.ErrInvalidLimit},
		"a limit over the most": {app.ListInput{Bucket: "avatars", Limit: app.MaxListLimit + 1}, app.ErrInvalidLimit},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := w.svc.List(as("web"), tc.in)
			wantErr(t, err, tc.want)
		})
	}

	page, err := w.svc.List(as("web"), app.ListInput{Bucket: "avatars", Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	_, err = w.svc.List(as("web"), app.ListInput{Bucket: "avatars", Prefix: "b", Limit: 1, Cursor: page.Next})
	wantErr(t, err, ports.ErrInvalidCursor) // a cursor belongs to the listing that gave it out

	w.main.Before = func(string, domain.Path) error { return ports.ErrUnavailable }
	_, err = w.svc.List(as("web"), app.ListInput{Bucket: "avatars"})
	wantErr(t, err, ports.ErrUnavailable)
}

type countingReader struct {
	r io.Reader
	n int
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += n
	return n, err
}

type endless struct{}

func (endless) Read(p []byte) (int, error) { return len(p), nil }

type broken struct{}

func (broken) Read([]byte) (int, error) { return 0, errors.New("connection reset") }

func withRule(t *testing.T, w *world, extra app.RuleSpec) app.Deps {
	t.Helper()
	d := deps(t, w.clock, w.main, w.cdn, w.audit)
	policy, err := app.NewPolicy(append(slices.Clone(specs), extra), d.Buckets)
	if err != nil {
		t.Fatal(err)
	}
	d.Policy = policy
	return d
}
