package cloudinary_test

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/IbiliAze/storelet/internal/adapters/driven/cloudinary"
	"github.com/IbiliAze/storelet/internal/domain"
	"github.com/IbiliAze/storelet/internal/ports"
	"github.com/IbiliAze/storelet/internal/testkit"
	"github.com/IbiliAze/storelet/test/conformance"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

func httpClient(t *testing.T) *http.Client {
	t.Helper()
	transport := &http.Transport{}
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Transport: transport}
}

func open(t *testing.T, endpoint string, change func(*cloudinary.Config)) *cloudinary.Backend {
	t.Helper()
	c := cloudinary.Config{CloudName: cloud, APIKey: apiKey, APISecret: apiSecret, Prefix: "p", Endpoint: endpoint, MaxAttempts: 1}
	if change != nil {
		change(&c)
	}
	b, err := cloudinary.New(c, httpClient(t))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestConformance(t *testing.T) {
	for name, kind := range map[string]bool{"downloads heed Range": true, "downloads ignore Range, and tags are lost over another file": false} {
		t.Run(name, func(t *testing.T) {
			t.Cleanup(http.DefaultClient.CloseIdleConnections)
			f := newFake(t)
			f.ranges, f.clears = kind, !kind
			conformance.Run(t, conformance.Subject{
				Backend: open(t, f.url, nil), Large: 20 << 20, // over the size where one request becomes several
				Provider: conformance.Enforces{Expiry: true}, // a signature says nothing of size or type
				Plant: func(t *testing.T, path string, data []byte, _ string) {
					if len(data) == 0 {
						t.Skip("Cloudinary takes no empty file")
					}
					f.plant("raw/authenticated", "p/"+path, data, "")
				},
			})
		})
	}
}

// A folder of pictures that were in Cloudinary before storelet was.
func TestImagesThatWereAlreadyThere(t *testing.T) {
	f := newFake(t)
	b := open(t, f.url, func(c *cloudinary.Config) { c.ResourceType, c.Type, c.Prefix = "image", "upload", "Old Avatars" })
	for id, tc := range map[string]struct{ format, want string }{
		"photo": {"jpg", "image/jpeg"}, "drawing": {"svg", "image/svg+xml"}, "paper": {"pdf", "application/pdf"}, "logo": {"png", "image/png"},
		"unknown": {"", "application/octet-stream"},
	} {
		f.plant("image/upload", "Old Avatars/"+id, testkit.PNG, tc.format)
		got, body, err := b.Get(t.Context(), domain.RawPath(id), nil)
		if err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		data, err := io.ReadAll(body)
		if err := errors.Join(err, body.Close()); err != nil || !bytes.Equal(data, testkit.PNG) {
			t.Errorf("%s: %d bytes, %v", id, len(data), err)
		}
		if got.MediaType.String() != tc.want {
			t.Errorf("%s: type %q, want %q", id, got.MediaType, tc.want)
		}
	}
}

func TestSoundsAreNotVideos(t *testing.T) {
	f := newFake(t)
	f.plant("video/authenticated", "p/song", []byte("x"), "mp3")
	f.plant("video/authenticated", "p/film", []byte("x"), "webm")
	b := open(t, f.url, func(c *cloudinary.Config) { c.ResourceType = "video" })
	for id, want := range map[string]string{"song": "audio/mpeg", "film": "video/webm"} {
		if got, err := b.Stat(t.Context(), domain.RawPath(id)); err != nil || got.MediaType.String() != want {
			t.Errorf("%s: %q, %v; want %q", id, got.MediaType, err, want)
		}
	}
}

// scripted is a server that says what a test tells it to.
type scripted struct {
	url string

	mu   sync.Mutex
	seen []request
}

type request struct {
	*http.Request
	body string
}

func (s *scripted) requests() []request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.seen)
}

func script(t *testing.T, answers ...http.HandlerFunc) *scripted {
	t.Helper()
	s := &scripted{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.seen = append(s.seen, request{r, string(body)})
		answer := answers[min(len(s.seen), len(answers))-1]
		s.mu.Unlock()
		answer(w, r)
	}))
	t.Cleanup(server.Close)
	s.url = server.URL
	return s
}

func refusal(status int, message string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { refuse(w, status, "%s", message) }
}

func says(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, body) }
}

func partly(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusPartialContent)
		_, _ = io.WriteString(w, body)
	}
}

const asset = `{"asset_id":"a1","public_id":"p/b/a.png","version":1767323045,"bytes":5,"tags":["storelet-type=image/png","storelet-marker=id1","holiday"]}`

var (
	path = domain.RawPath("b/a.png")
	png  = testkit.MediaType("image/png")
)

func etag(s string) domain.ETag {
	e, _ := domain.NewETag(s)
	return e
}

func put(ctx context.Context, b *cloudinary.Backend, onlyIfNew bool) (domain.Blob, error) {
	return b.Put(ctx, ports.PutInput{Path: path, Body: bytes.NewReader(testkit.PNG), Size: int64(len(testkit.PNG)), MediaType: png, OnlyIfNew: onlyIfNew})
}

func TestWhatTheProviderRefuses(t *testing.T) {
	calls := map[string]func(*cloudinary.Backend) error{
		"Put": func(b *cloudinary.Backend) error { _, err := put(t.Context(), b, false); return err },
		"Get": func(b *cloudinary.Backend) error {
			_, body, err := b.Get(t.Context(), path, nil)
			if err != nil && body != nil {
				t.Error("an error and a body")
			}
			return err
		},
		"Stat":   func(b *cloudinary.Backend) error { _, err := b.Stat(t.Context(), path); return err },
		"Delete": func(b *cloudinary.Backend) error { return b.Delete(t.Context(), path) },
		"List": func(b *cloudinary.Backend) error {
			_, err := b.List(t.Context(), ports.ListInput{Limit: 1, Cursor: "x"})
			return err
		},
		"List from the start": func(b *cloudinary.Backend) error {
			_, err := b.List(t.Context(), ports.ListInput{Limit: 1})
			return err
		},
		"Promote": func(b *cloudinary.Backend) error {
			_, err := b.Promote(t.Context(), ports.PromoteInput{From: path, To: path, ETag: etag("a1-1767323045-5"), MediaType: png})
			return err
		},
	}
	for _, tc := range []struct {
		call    string
		answers []http.HandlerFunc
		want    error
	}{
		{"Put", []http.HandlerFunc{refusal(401, "Invalid Signature")}, ports.ErrUnavailable},
		{"Put", []http.HandlerFunc{refusal(420, "Rate Limit Exceeded")}, ports.ErrUnavailable},
		{"Put", []http.HandlerFunc{says("<html>")}, ports.ErrUnavailable},
		{"Put", []http.HandlerFunc{says("{}")}, ports.ErrUnavailable},
		{"Get", []http.HandlerFunc{refusal(404, "Resource not found - p/b/a.png")}, ports.ErrNotFound},
		{"Get", []http.HandlerFunc{refusal(503, "no")}, ports.ErrUnavailable},
		{"Get", []http.HandlerFunc{says(asset), refusal(404, "Resource not found")}, ports.ErrNotFound},
		{"Get", []http.HandlerFunc{says(asset), refusal(401, "no")}, ports.ErrUnavailable},
		{"Get", []http.HandlerFunc{says(asset), says("not five bytes")}, ports.ErrUnavailable},
		{"Get", []http.HandlerFunc{says(asset), says("")}, ports.ErrUnavailable},
		{"Get", []http.HandlerFunc{says(asset), partly("hello")}, ports.ErrUnavailable}, // a part, when all of it was asked for
		{"Stat", []http.HandlerFunc{refusal(404, "Resource not found - p/b/a.png")}, ports.ErrNotFound},
		{"Stat", []http.HandlerFunc{http.NotFound}, ports.ErrUnavailable}, // not Cloudinary's own answer
		{"Stat", []http.HandlerFunc{refusal(401, "Invalid cloud_name")}, ports.ErrUnavailable},
		{"Stat", []http.HandlerFunc{says(strings.Replace(asset, `"asset_id":"a1",`, "", 1))}, ports.ErrUnavailable}, // nothing to know it by
		{"Delete", []http.HandlerFunc{says(`{"result":"not found"}`)}, nil},
		{"Delete", []http.HandlerFunc{refusal(404, "Resource not found")}, nil},
		{"Delete", []http.HandlerFunc{refusal(401, "no")}, ports.ErrUnavailable},
		{"List", []http.HandlerFunc{refusal(400, "Invalid value for parameter next_cursor")}, ports.ErrInvalidCursor},
		{"List", []http.HandlerFunc{refusal(420, "Rate Limit Exceeded")}, ports.ErrUnavailable},
		{"List from the start", []http.HandlerFunc{refusal(400, "Invalid value for parameter prefix")}, ports.ErrUnavailable},
		{"Promote", []http.HandlerFunc{refusal(404, "Resource not found")}, ports.ErrNotFound},
		{"Promote", []http.HandlerFunc{says(strings.Replace(asset, `"bytes":5`, `"bytes":6`, 1))}, ports.ErrChanged},
		{"Promote", []http.HandlerFunc{says(asset), refusal(400, "to_public_id (p/b/a.png) already exists")}, ports.ErrAlreadyExists},
		{"Promote", []http.HandlerFunc{says(asset), refusal(409, "taken")}, ports.ErrAlreadyExists},
		{"Promote", []http.HandlerFunc{says(asset), refusal(401, "no")}, ports.ErrUnavailable},
	} {
		s := script(t, tc.answers...)
		if err := calls[tc.call](open(t, s.url, nil)); !errors.Is(err, tc.want) || tc.want == nil && err != nil {
			t.Errorf("%s, answer %d: err = %v, want %v", tc.call, len(s.requests()), err, tc.want)
		}
	}
	// The log is where an operator looks for the reason.
	if err := calls["Put"](open(t, script(t, refusal(401, "Invalid Signature")).url, nil)); err == nil || !strings.Contains(err.Error(), "401 Unauthorized: Invalid Signature") {
		t.Errorf("err = %v, want one with what Cloudinary said", err)
	}
}

func TestWhatAnAssetSays(t *testing.T) {
	got, err := open(t, script(t, says(asset)).url, nil).Stat(t.Context(), path)
	want := domain.Blob{Path: path, Attrs: domain.Attrs{Size: 5, MediaType: png, ETag: etag("a1-1767323045-5"), ModifiedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), Marker: "id1"}}
	if err != nil || got != want {
		t.Errorf("Stat = %+v, %v\n want %+v", got, err, want)
	}
	// An ID that no etag could hold must not make two files look like one.
	seen := map[domain.ETag]bool{{}: true}
	for _, id := range []string{`é \"1\"`, `é \"2\"`} {
		got, err := open(t, script(t, says(strings.Replace(asset, "a1", id, 1))).url, nil).Stat(t.Context(), path)
		if err != nil || seen[got.ETag] {
			t.Errorf("asset %s: etag %q, %v", id, got.ETag, err)
		}
		seen[got.ETag] = true
	}
}

// An answer is a few lines, or a page of a listing. It is held in memory, and
// so no more than that is taken in.
func TestAnAnswerThatGoesOnTooLong(t *testing.T) {
	long := strings.Replace(asset, "holiday", strings.Repeat("holiday", 3<<20), 1)
	if _, err := open(t, script(t, says(long)).url, nil).Stat(t.Context(), path); !errors.Is(err, ports.ErrUnavailable) {
		t.Errorf("an answer of %d bytes: err = %v", len(long), err)
	}
}

func TestWhereRequestsGo(t *testing.T) {
	s := script(t, says(asset))
	for _, end := range []string{"", "/"} { // people copy an address with one or without
		b := open(t, s.url+end, func(c *cloudinary.Config) { c.CloudName = "a cloud/1" })
		if _, err := b.Stat(t.Context(), path); err != nil {
			t.Fatal(err)
		}
	}
	for _, r := range s.requests() {
		if !strings.HasPrefix(r.RequestURI, "/v1_1/a%20cloud%2F1/") {
			t.Errorf("asked %s", r.RequestURI)
		}
	}
}

// A type may hold the one character that means something in a signature, and an
// encoding the one that means something in a list of tags.
func TestOddTypesAndEncodings(t *testing.T) {
	b := open(t, newFake(t).url, nil)
	odd := testkit.MediaType("application/a&b+json")
	if _, err := b.Put(t.Context(), ports.PutInput{Path: path, Body: strings.NewReader("{}"), Size: 2, MediaType: odd, Encoding: "gzip, a&b"}); err != nil {
		t.Fatal(err)
	}
	if got, err := b.Stat(t.Context(), path); err != nil || got.MediaType != odd || got.Encoding != "gzip, a&b" {
		t.Errorf("type %q and encoding %q, %v", got.MediaType, got.Encoding, err)
	}
}

func TestHowOftenACallIsTried(t *testing.T) {
	accident := refusal(http.StatusInternalServerError, "oops")
	unreachable := func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }
	for name, tc := range map[string]struct {
		attempts int
		answers  []http.HandlerFunc
		tries    int
		want     error
	}{
		"it goes well":                 {3, []http.HandlerFunc{says(asset)}, 1, nil},
		"an accident":                  {3, []http.HandlerFunc{accident, says(asset)}, 2, nil},
		"a connection that broke":      {3, []http.HandlerFunc{unreachable, says(asset)}, 2, nil},
		"nothing but accidents":        {2, []http.HandlerFunc{accident}, 2, ports.ErrUnavailable},
		"nobody there":                 {2, []http.HandlerFunc{unreachable}, 2, ports.ErrUnavailable},
		"once is what the config says": {1, []http.HandlerFunc{accident}, 1, ports.ErrUnavailable},
		"by default":                   {0, []http.HandlerFunc{accident}, 3, ports.ErrUnavailable},
		"a refusal is final":           {3, []http.HandlerFunc{refusal(499, "no")}, 1, ports.ErrUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := script(t, tc.answers...)
			_, err := put(t.Context(), open(t, s.url, func(c *cloudinary.Config) { c.MaxAttempts = tc.attempts }), false)
			tries := s.requests()
			if !errors.Is(err, tc.want) || tc.want == nil && err != nil || len(tries) != tc.tries {
				t.Errorf("%d tries, and %v; want %d, and %v", len(tries), err, tc.tries, tc.want)
			}
			for i, r := range tries {
				if r.body != tries[0].body || !strings.Contains(r.body, string(testkit.PNG)) || r.ContentLength != int64(len(r.body)) {
					t.Errorf("try %d sent %d bytes and said %d; the first sent %d", i+1, len(r.body), r.ContentLength, len(tries[0].body))
				}
			}
		})
	}
}

func TestOutOfTimeWhileWaitingToTryAgain(t *testing.T) {
	s := script(t, refusal(http.StatusBadGateway, "oops"))
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := put(ctx, open(t, s.url, func(c *cloudinary.Config) { c.MaxAttempts = 9 }), false); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v", err)
	}
}

type failing struct{}

func (failing) Read([]byte) (int, error) { return 0, errors.New("the caller hung up") }

// Cloudinary has to be told which part is the last, so an upload must know it
// when it gets there, and must not send an empty one to say so.
func TestHowAFileIsSent(t *testing.T) {
	const part = 8 << 20
	for name, tc := range map[string]struct {
		body io.Reader
		size int64
		want []string // the Content-Range of each request
	}{
		"small":                       {strings.NewReader("hello"), 5, []string{""}},
		"small, of an unknown size":   {strings.NewReader("hello"), -1, []string{""}},
		"one part exactly":            {bytes.NewReader(make([]byte, part)), part, []string{""}},
		"the same, of unknown size":   {bytes.NewReader(make([]byte, part)), -1, []string{""}},
		"one byte more":               {bytes.NewReader(make([]byte, part+1)), part + 1, []string{"bytes 0-8388607/-1", "bytes 8388608-8388608/8388609"}},
		"two parts exactly":           {bytes.NewReader(make([]byte, 2*part)), -1, []string{"bytes 0-8388607/-1", "bytes 8388608-16777215/16777216"}},
		"one that breaks off at once": {io.MultiReader(strings.NewReader("hello"), failing{}), -1, nil},
	} {
		t.Run(name, func(t *testing.T) {
			s := script(t, says(asset))
			_, err := open(t, s.url, nil).Put(t.Context(), ports.PutInput{Path: path, Body: tc.body, Size: tc.size, MediaType: png})
			if (err == nil) != (tc.want != nil) {
				t.Errorf("err = %v", err)
			}
			var got []string
			ids := map[string]bool{}
			for _, r := range s.requests() {
				got = append(got, r.Header.Get("Content-Range"))
				ids[r.Header.Get("X-Unique-Upload-Id")] = true
			}
			if !slices.Equal(got, tc.want) || len(ids) > 1 || ids[""] != (len(tc.want) == 1) {
				t.Errorf("sent %q as %v, want %q as one upload", got, ids, tc.want)
			}
		})
	}
}

// Many small files at once must not take the memory of as many large ones.
func TestASmallFileTakesLittleMemory(t *testing.T) {
	b := open(t, script(t, says(asset)).url, nil)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range 10 {
		if _, err := put(t.Context(), b, false); err != nil {
			t.Fatal(err)
		}
	}
	runtime.ReadMemStats(&after)
	if used := after.TotalAlloc - before.TotalAlloc; used > 8<<20 {
		t.Errorf("ten files of %d bytes took %d MiB", len(testkit.PNG), used>>20)
	}
}

// A file that is itself compressed must not come back unpacked.
func TestADownloadIsTheBytesThatWereStored(t *testing.T) {
	var packed bytes.Buffer
	z := gzip.NewWriter(&packed)
	_, _ = z.Write([]byte("hello"))
	_ = z.Close()
	about := fmt.Sprintf(`{"asset_id":"a1","public_id":"p/b/a.png","version":1,"bytes":%d}`, packed.Len())
	for name, how := range map[string]func(http.ResponseWriter){
		"with its length":    func(w http.ResponseWriter) { w.Header().Set("Content-Length", strconv.Itoa(packed.Len())) },
		"without its length": func(w http.ResponseWriter) { _ = http.NewResponseController(w).Flush() },
	} {
		s := script(t, says(about), func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Encoding", "gzip")
			how(w)
			_, _ = w.Write(packed.Bytes())
		})
		_, body, err := open(t, s.url, nil).Get(t.Context(), path, nil)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		got, err := io.ReadAll(body)
		if err := errors.Join(err, body.Close()); err != nil || !bytes.Equal(got, packed.Bytes()) {
			t.Errorf("%s: %q, %v", name, got, err)
		}
	}
}

// If Cloudinary heeds it, storelet need not read what comes before.
func TestARangeIsAskedFor(t *testing.T) {
	s := script(t, says(asset), partly("ell"))
	_, body, err := open(t, s.url, nil).Get(t.Context(), path, &domain.Range{Offset: 1, Length: 3})
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(body)
	asked := s.requests()[1].Header.Get("Range")
	if err := errors.Join(err, body.Close()); err != nil || string(got) != "ell" || asked != "bytes=1-3" {
		t.Errorf("%q, %v, asked for with %q", got, err, asked)
	}
}

// closes counts the bodies that were opened and not closed.
type closes struct {
	io.Reader
	open *int
}

func (c closes) Close() error { *c.open--; return nil }

// A body that is not closed keeps its connection for ever.
func TestEveryAnswerIsClosed(t *testing.T) {
	open := 0
	var answers []string
	hc := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		var status int
		var body string
		if _, err := fmt.Sscanf(answers[0], "%d", &status); err != nil {
			t.Fatal(err)
		}
		_, body, _ = strings.Cut(answers[0], " ")
		answers = answers[1:]
		open++
		return &http.Response{StatusCode: status, Status: strconv.Itoa(status), Header: http.Header{}, ContentLength: -1, Body: closes{strings.NewReader(body), &open}, Request: r}, nil
	})}
	b, err := cloudinary.New(cloudinary.Config{CloudName: cloud, APIKey: apiKey, APISecret: apiSecret, MaxAttempts: 2}, hc)
	if err != nil {
		t.Fatal(err)
	}
	for name, said := range map[string][]string{
		"good":                         {"200 " + asset + " and more"},
		"refused":                      {`401 {"error":{"message":"no"}} and more`},
		"not Cloudinary's":             {"200 <html>"},
		"an accident, and then good":   {"500 oops", "200 " + asset},
		"a download that is refused":   {"200 " + asset, "401 no"},
		"a download that is not there": {"200 " + asset, "404 no", "200 " + asset, "404 no"}, // and no more than twice
		"a download with an accident":  {"200 " + asset, "500 oops", "401 no"},
	} {
		answers = said
		if len(said) > 1 && strings.HasPrefix(said[0], "200") {
			if _, _, err := b.Get(t.Context(), path, nil); err == nil {
				t.Errorf("%s: no error", name)
			}
		} else {
			_, _ = b.Stat(t.Context(), path)
		}
		if open != 0 || len(answers) != 0 {
			t.Errorf("%s: %d answers left open, %d not asked for", name, open, len(answers))
		}
		open = 0
	}
}

// What cannot be reached is written to the log, and its address has a key in it.
func TestErrorsHoldNoSignatures(t *testing.T) {
	calls := 0
	hc := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if calls++; calls == 1 {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(asset)), Request: r}, nil
		}
		return nil, errors.New("connection refused")
	})}
	b, err := cloudinary.New(cloudinary.Config{CloudName: cloud, APIKey: apiKey, APISecret: apiSecret, MaxAttempts: 1}, hc)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = b.Get(t.Context(), path, nil)
	if !errors.Is(err, ports.ErrUnavailable) || !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("err = %v", err)
	}
	for _, secret := range []string{"signature", apiKey, apiSecret} {
		if strings.Contains(err.Error(), secret) {
			t.Errorf("the error has %q in it: %v", secret, err)
		}
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestADownloadThatStopsBeforeTheRangeStarts(t *testing.T) {
	f := newFake(t)
	f.ranges = false
	f.plant("raw/authenticated", "p/b/a.png", []byte("hello"), "")
	b := open(t, f.url, nil)
	if _, body, err := b.Get(t.Context(), path, &domain.Range{Offset: 9, Length: 1}); !errors.Is(err, ports.ErrUnavailable) || body != nil {
		t.Errorf("err = %v, want ErrUnavailable and no body", err)
	}
}

// upload signs and sends one file, the way a browser would, and says where it
// is. The form can be used again.
func upload(t *testing.T, b *cloudinary.Backend, data []byte) (domain.Blob, domain.SignedRequest) {
	t.Helper()
	p := domain.PendingPath("the-upload")
	form, err := b.SignUpload(t.Context(), ports.SignUploadInput{Path: p, MediaType: png, Size: int64(len(data)), ExpiresAt: time.Now().Add(10 * time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	send(t, form, data)
	arrived, err := b.Stat(t.Context(), p)
	if err != nil {
		t.Fatal(err)
	}
	return arrived, form
}

func send(t *testing.T, form domain.SignedRequest, data []byte) {
	t.Helper()
	if status := conformance.Send(t, form, data); status != http.StatusOK {
		t.Errorf("sending it: %d", status)
	}
}

// Whoever sent a file can keep using the form while storelet looks at the file
// and moves it. No other file may get to the key by that, not even for a moment.
func TestOnlyTheFileThatWasCheckedIsMoved(t *testing.T) {
	t.Cleanup(http.DefaultClient.CloseIdleConnections)
	const shelf, key = "raw/authenticated", "p/b/a.png"
	good, evil, earlier := []byte("good"), []byte("evil"), []byte("what was there")
	for name, makeRoom := range map[string]func(*testing.T, *fake, domain.SignedRequest, ports.PromoteInput){
		"with the form, sent to destroy": func(t *testing.T, _ *fake, form domain.SignedRequest, _ ports.PromoteInput) {
			form.URL = strings.TrimSuffix(form.URL, "upload") + "destroy"
			send(t, form, nil)
		},
		"by another storelet, which moves the file": func(t *testing.T, f *fake, _ domain.SignedRequest, in ports.PromoteInput) {
			if _, err := open(t, f.url, nil).Promote(t.Context(), in); err != nil && !errors.Is(err, ports.ErrNotFound) {
				t.Errorf("the other storelet: %v", err)
			}
		},
	} {
		for step := int32(1); step <= 4; step++ {
			t.Run(fmt.Sprintf("room is made %s, before request %d", name, step), func(t *testing.T) {
				f := newFake(t)
				f.plant(shelf, key, earlier, "")
				b := open(t, f.url, nil)
				arrived, form := upload(t, b, good)
				in := ports.PromoteInput{From: arrived.Path, To: path, ETag: arrived.ETag, Size: arrived.Size, MediaType: png, Marker: "id1"}
				var requests atomic.Int32
				f.before = func(*http.Request) {
					if bytes.Equal(f.at(shelf, key), evil) {
						t.Error("a file that nobody checked is at the key")
					}
					if requests.Add(1) == step {
						makeRoom(t, f, form, in)
						send(t, form, evil)
					}
				}
				_, err := b.Promote(t.Context(), in)
				switch got := f.at(shelf, key); {
				case err == nil && !bytes.Equal(got, good):
					t.Errorf("all went well, and %q is at the key", got)
				case err != nil && !errors.Is(err, ports.ErrChanged) && !errors.Is(err, ports.ErrNotFound):
					t.Errorf("err = %v", err)
				case !bytes.Equal(got, good) && !bytes.Equal(got, earlier):
					t.Errorf("err = %v, and %q is at the key", err, got)
				}
			})
		}
	}
}

// moving is an upload that has arrived and been checked, and is to go to its key.
func moving(t *testing.T, b *cloudinary.Backend) ports.PromoteInput {
	t.Helper()
	arrived, _ := upload(t, b, []byte("good"))
	return ports.PromoteInput{From: arrived.Path, To: path, ETag: arrived.ETag, Size: arrived.Size, MediaType: png, Marker: "id1"}
}

// The reference does not say that a rename leaves the version alone.
func TestARenameCanMakeANewVersion(t *testing.T) {
	f := newFake(t)
	f.ages = true
	b := open(t, f.url, nil)
	in := moving(t, b)
	moved, err := b.Promote(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := b.Stat(t.Context(), in.To); err != nil || got != moved || got.Marker != "id1" {
		t.Errorf("Stat = %+v, %v; Promote said %+v", got, err, moved)
	}
}

// While it is moved, a file is for a moment in neither place. Another request
// for the same upload must not hear then that nothing was uploaded.
func TestAFileOnItsWayIsNotMissing(t *testing.T) {
	t.Cleanup(http.DefaultClient.CloseIdleConnections)
	f := newFake(t)
	b := open(t, f.url, nil)
	in := moving(t, b)
	asks := map[string]func(context.Context) error{
		"Stat":    func(ctx context.Context) error { _, err := b.Stat(ctx, in.From); return err },
		"Get":     func(ctx context.Context) error { _, _, err := b.Get(ctx, in.From, nil); return err },
		"Promote": func(ctx context.Context) error { _, err := b.Promote(ctx, in); return err },
	}
	var held atomic.Bool
	told := make(chan string, len(asks))
	f.before = func(*http.Request) {
		if f.at("raw/authenticated", "p/"+in.From.String()) != nil || !held.CompareAndSwap(false, true) {
			return
		}
		for name, ask := range asks {
			go func() {
				err := ask(t.Context())
				if !errors.Is(err, ports.ErrNotFound) || f.at("raw/authenticated", "p/b/a.png") == nil {
					name = fmt.Sprintf("%s: %v, and it is not at its key", name, err)
				}
				told <- name
			}()
			ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
			if err := ask(ctx); !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("%s did not wait: %v", name, err)
			}
			cancel()
		}
	}
	if _, err := b.Promote(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	if !held.Load() {
		t.Fatal("it was never on its way")
	}
	for range asks {
		if name := <-told; asks[name] == nil {
			t.Error(name)
		}
	}
}

// The same goes for a request that has begun to read it.
func TestADownloadThatIsOvertaken(t *testing.T) {
	t.Cleanup(http.DefaultClient.CloseIdleConnections)
	f := newFake(t)
	b := open(t, f.url, nil)
	in := moving(t, b)
	var begun, held atomic.Bool
	moved, onItsWay, release := make(chan error, 1), make(chan struct{}), make(chan struct{})
	f.before = func(r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/download") && begun.CompareAndSwap(false, true):
			go func() { _, err := b.Promote(t.Context(), in); moved <- err }()
			<-onItsWay
		case begun.Load() && f.at("raw/authenticated", "p/"+in.From.String()) == nil && held.CompareAndSwap(false, true):
			close(onItsWay)
			<-release
		}
	}
	f.after = func(r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/download") {
			close(release) // it has been told that nothing is there
		}
	}
	if _, _, err := b.Get(t.Context(), in.From, nil); !errors.Is(err, ports.ErrNotFound) || f.at("raw/authenticated", "p/b/a.png") == nil {
		t.Errorf("told %v, before it was at its key", err)
	}
	if err := <-moved; err != nil {
		t.Error(err)
	}
}

// Whatever happens half way, whoever asks again must find the file: where it
// was, or at its key.
func TestAnUploadIsNotLostOnItsWay(t *testing.T) {
	t.Cleanup(http.DefaultClient.CloseIdleConnections)
	for step := int32(1); step <= 3; step++ {
		for name, attempts := range map[string]int{"the caller hangs up": 1, "an answer is lost": 1, "an answer is lost, and it is tried again": 2} {
			t.Run(fmt.Sprintf("%s, at request %d", name, step), func(t *testing.T) {
				f := newFake(t)
				b := open(t, f.url, func(c *cloudinary.Config) { c.MaxAttempts = attempts })
				in := moving(t, b)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var requests atomic.Int32
				f.after = func(*http.Request) {
					switch n := requests.Add(1); {
					case n != step:
					case name == "the caller hangs up":
						cancel()
						time.Sleep(20 * time.Millisecond) // for a client that would let go of the request now
					default:
						panic(http.ErrAbortHandler)
					}
				}
				_, err := b.Promote(ctx, in)
				at, statErr := b.Stat(t.Context(), in.To)
				if errors.Is(statErr, ports.ErrNotFound) && err != nil {
					at, statErr = b.Stat(t.Context(), in.From)
				}
				if statErr != nil || at.Marker != "id1" {
					t.Errorf("Promote: %v. And then: %+v, %v", err, at, statErr)
				}
			})
		}
	}
}

// An answer that is lost says nothing about the file, and a second attempt finds
// nothing left to move. Where the file should be by now is what tells.
func TestALostAnswerDoesNotStopAMove(t *testing.T) {
	t.Cleanup(http.DefaultClient.CloseIdleConnections)
	for _, over := range []bool{false, true} {
		for step := int32(2); step <= 3; step++ {
			for attempts := 1; attempts <= 2; attempts++ {
				t.Run(fmt.Sprintf("over another: %v, at rename %d, tried %d times", over, step-1, attempts), func(t *testing.T) {
					f := newFake(t)
					if over {
						f.plant("raw/authenticated", "p/b/a.png", []byte("what was there"), "")
					}
					b := open(t, f.url, func(c *cloudinary.Config) { c.MaxAttempts = attempts })
					in := moving(t, b)
					var requests atomic.Int32
					f.after = func(*http.Request) {
						if requests.Add(1) == step {
							panic(http.ErrAbortHandler)
						}
					}
					moved, err := b.Promote(t.Context(), in)
					if err != nil {
						t.Fatal(err)
					}
					if at, err := b.Stat(t.Context(), in.To); err != nil || at != moved || at.Marker != "id1" || at.Size != 4 {
						t.Errorf("Promote = %+v, and then Stat = %+v, %v", moved, at, err)
					}
				})
			}
		}
	}
}

// Nobody would know the file by its upload, or serve it as what it is.
func TestAMoveThatCannotGiveBackTheTags(t *testing.T) {
	t.Cleanup(http.DefaultClient.CloseIdleConnections)
	f := newFake(t)
	f.clears = true
	f.plant("raw/authenticated", "p/b/a.png", []byte("what was there"), "")
	b := open(t, f.url, func(c *cloudinary.Config) { c.MaxAttempts = 1 })
	in := moving(t, b)
	var requests atomic.Int32
	f.before = func(*http.Request) {
		if requests.Add(1) == 4 {
			panic(http.ErrAbortHandler)
		}
	}
	if moved, err := b.Promote(t.Context(), in); !errors.Is(err, ports.ErrUnavailable) {
		t.Errorf("Promote = %+v, %v; want ErrUnavailable", moved, err)
	}
}

// A move that fails puts the file back. Whoever waited for it has to look again,
// or would say that it is missing when it is where it was.
func TestAFileThatIsPutBackIsNotMissing(t *testing.T) {
	t.Cleanup(http.DefaultClient.CloseIdleConnections)
	asks := map[string]func(*cloudinary.Backend, domain.Path) error{
		"Stat": func(b *cloudinary.Backend, p domain.Path) error { _, err := b.Stat(t.Context(), p); return err },
		"Get": func(b *cloudinary.Backend, p domain.Path) error {
			_, body, err := b.Get(t.Context(), p, nil)
			if err == nil {
				defer func() { _ = body.Close() }()
				got, err := io.ReadAll(body)
				if err != nil || string(got) != "good" {
					t.Errorf("read %q, %v", got, err)
				}
			}
			return err
		},
	}
	// The question can come once the file has left. Or it is on its way to the
	// provider, by one of these calls, while the file leaves.
	for name, calls := range map[string][]string{"Stat": {"", "/explicit"}, "Get": {"", "/explicit", "/download"}} {
		ask := asks[name]
		for _, begun := range calls {
			t.Run(name+begun, func(t *testing.T) {
				f := newFake(t)
				f.plant("raw/authenticated", "p/b/a.png", []byte("taken"), "")
				b := open(t, f.url, nil)
				in := moving(t, b)
				in.OnlyIfNew = true
				var asked, held, answered atomic.Bool
				told, moved := make(chan error, 1), make(chan error, 1)
				onItsWay, notThere, over := make(chan struct{}), make(chan struct{}), make(chan struct{})
				gone := func() bool { return f.at("raw/authenticated", "p/"+in.From.String()) == nil }
				move := func() { _, err := b.Promote(t.Context(), in); moved <- err; close(over) }
				f.before = func(r *http.Request) {
					switch {
					case begun != "" && strings.HasSuffix(r.URL.Path, begun) && asked.CompareAndSwap(false, true):
						go move()
						<-onItsWay
					case gone() && held.CompareAndSwap(false, true):
						close(onItsWay)
						if begun == "" {
							go func() { told <- ask(b, in.From) }()
						}
						<-notThere
					}
				}
				f.after = func(r *http.Request) {
					if first := cmp.Or(begun, "/explicit"); strings.HasSuffix(r.URL.Path, first) && gone() && answered.CompareAndSwap(false, true) {
						close(notThere)
						<-over // and it hears of it only when all is as it was
					}
				}
				if begun == "" {
					move()
				} else {
					told <- ask(b, in.From)
				}
				if err := <-moved; !errors.Is(err, ports.ErrAlreadyExists) {
					t.Fatalf("the move: %v, want ErrAlreadyExists", err)
				}
				if err := <-told; err != nil {
					t.Errorf("told %v, and the file is back where it was", err)
				}
			})
		}
	}
}

// A link to a file would hold a signature over its name. That is all that
// `destroy` asks for.
func TestItHandsOutNoLinks(t *testing.T) {
	if _, ok := any(open(t, "", nil)).(ports.Redirector); ok {
		t.Error("whoever may read a file could delete it")
	}
}

func TestTheLongestPath(t *testing.T) {
	if got := open(t, "", nil).MaxPathBytes(); got != 253 { // and "p/"
		t.Errorf("%d bytes", got)
	}
}

func TestSignedRequests(t *testing.T) {
	b, err := cloudinary.New(cloudinary.Config{CloudName: cloud, APIKey: apiKey, APISecret: apiSecret, Prefix: "p"}, http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	expires := time.Now().Add(10 * time.Minute)
	in := ports.SignUploadInput{Path: domain.RawPath("_pending/storelet-x"), MediaType: png, Size: 10, ExpiresAt: expires}
	req, err := b.SignUpload(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	if req.Method != http.MethodPost || req.URL != "https://api.cloudinary.com/v1_1/demo/raw/upload" || req.FileField != "file" || len(req.Headers) != 0 {
		t.Errorf("req = %+v", req)
	}
	// overwrite=false: whoever holds this can make the file and never replace it.
	// A signature lasts an hour from its timestamp, so one that is to last ten
	// minutes says that it is fifty minutes old.
	if f := req.Fields; len(f) != 6 || f["public_id"] != "p/_pending/storelet-x" || f["type"] != "authenticated" || f["overwrite"] != "false" ||
		f["timestamp"] != strconv.FormatInt(expires.Add(-time.Hour).Unix(), 10) || f["api_key"] != apiKey || f["signature"] == "" {
		t.Errorf("fields = %v", f)
	}
	in.ExpiresAt = time.Now().Add(3 * time.Hour)
	req, err = b.SignUpload(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	if at, err := strconv.ParseInt(req.Fields["timestamp"], 10, 64); err != nil || at > time.Now().Unix() {
		t.Errorf("timestamp = %s, which is in the future", req.Fields["timestamp"])
	}
	in.Size = 100_000_000
	if _, err := b.SignUpload(t.Context(), in); err != nil {
		t.Errorf("as much as one request takes: %v", err)
	}
	in.Size = 100_000_001
	if _, err := b.SignUpload(t.Context(), in); !errors.Is(err, domain.ErrTooLarge) || !strings.Contains(err.Error(), "100 MB at most") {
		t.Errorf("more than one request takes: %v", err)
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	in.Size = 1
	if _, err := b.SignUpload(cancelled, in); !errors.Is(err, context.Canceled) {
		t.Errorf("a cancelled SignUpload: %v", err)
	}
}

func TestLocations(t *testing.T) {
	for _, tc := range []struct {
		c    cloudinary.Config
		want string
	}{
		{cloudinary.Config{CloudName: "Demo"}, "cloudinary:demo/raw/authenticated"}, // the reference does not say that case matters
		{cloudinary.Config{CloudName: "demo", Prefix: "/a b/", ResourceType: "image", Type: "upload"}, "cloudinary:demo/image/upload/a b"},
	} {
		if got := tc.c.Location(); got != tc.want {
			t.Errorf("got %s, want %s", got, tc.want)
		}
	}
}

func TestConfigMistakes(t *testing.T) {
	good := cloudinary.Config{CloudName: "demo", APIKey: "k", APISecret: "s"}
	for says, change := range map[string]func(*cloudinary.Config){
		"cloud_name":    func(c *cloudinary.Config) { c.CloudName = "" },
		"api_key":       func(c *cloudinary.Config) { c.APIKey = "" },
		"api_secret":    func(c *cloudinary.Config) { c.APISecret = "" },
		"prefix":        func(c *cloudinary.Config) { c.Prefix = "../x" },
		"resource_type": func(c *cloudinary.Config) { c.ResourceType = "auto" },
		`type "public"`: func(c *cloudinary.Config) { c.Type = "public" },
		"endpoint":      func(c *cloudinary.Config) { c.Endpoint = "api.cloudinary.com" },
	} {
		c := good
		change(&c)
		if _, err := cloudinary.New(c, http.DefaultClient); err == nil || !strings.Contains(err.Error(), says) {
			t.Errorf("%s: err = %v", says, err)
		}
	}
	// All that is wrong is said in one go.
	_, err := cloudinary.New(cloudinary.Config{Prefix: "../x", ResourceType: "auto", Type: "public", Endpoint: "api"}, http.DefaultClient)
	for _, says := range []string{"cloud_name is", "api_key is", "api_secret is", "resource_type", `type "public"`, "prefix: ", "endpoint must"} {
		if err == nil || !strings.Contains(err.Error(), says) {
			t.Errorf("nothing about %q in: %v", says, err)
		}
	}
	for address, ok := range map[string]bool{
		"":                              true,
		"https://api-eu.cloudinary.com": true,
		"http://127.0.0.1:8080/":        true,
		"//api.cloudinary.com":          false,
		"ftp://api.cloudinary.com":      false,
		"https:///v1_1":                 false,
		"http://[::1":                   false,
	} {
		c := good
		c.Endpoint = address
		if _, err := cloudinary.New(c, http.DefaultClient); (err == nil) != ok {
			t.Errorf("endpoint %q: err = %v", address, err)
		}
	}
}
