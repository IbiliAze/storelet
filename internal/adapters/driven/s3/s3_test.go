package s3_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"go.uber.org/goleak"

	"github.com/IbiliAze/storelet/internal/adapters/driven/s3"
	"github.com/IbiliAze/storelet/internal/domain"
	"github.com/IbiliAze/storelet/internal/ports"
	"github.com/IbiliAze/storelet/internal/testkit"
	"github.com/IbiliAze/storelet/test/conformance"
	"github.com/IbiliAze/storelet/test/servers"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

func httpClient(t *testing.T) *http.Client {
	t.Helper()
	transport := &http.Transport{}
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Transport: transport}
}

// The suite runs once as plain S3 and once set up the way R2 is.
func TestConformance(t *testing.T) {
	server := servers.NewS3(t)
	hc := httpClient(t)
	t.Cleanup(http.DefaultClient.CloseIdleConnections)

	for name, open := range map[string]func() (*s3.Backend, error){
		"s3": func() (*s3.Backend, error) {
			return s3.New(t.Context(), s3.Config{
				Bucket: server.Bucket, Prefix: "as s3", Endpoint: server.Endpoint, PathStyle: true,
				AccessKeyID: server.AccessKeyID, SecretAccessKey: server.SecretAccessKey,
			}, hc)
		},
		"r2": func() (*s3.Backend, error) {
			return s3.NewR2(s3.R2Config{
				AccountID: "abc", Bucket: server.Bucket, Prefix: "as-r2", Endpoint: server.Endpoint,
				AccessKeyID: server.AccessKeyID, SecretAccessKey: server.SecretAccessKey,
			}, hc)
		},
	} {
		t.Run(name, func(t *testing.T) {
			backend, err := open()
			if err != nil {
				t.Fatal(err)
			}
			prefix := map[string]string{"s3": "as s3/", "r2": "as-r2/"}[name]
			conformance.Run(t, conformance.Subject{
				Backend: backend, Large: 20 << 20, // over the size where one request becomes several
				Provider: conformance.Enforces{Type: true, Size: true, Expiry: true},
				Plant: func(t *testing.T, path string, data []byte, mediaType string) {
					_, err := server.Client.PutObject(t.Context(), &awss3.PutObjectInput{Bucket: &server.Bucket, Key: aws.String(prefix + path), Body: bytes.NewReader(data), ContentType: &mediaType})
					if err != nil {
						t.Fatal(err)
					}
				},
			})
		})
	}
}

// scripted is a server that says what a test tells it to.
type scripted struct {
	t   *testing.T
	url string

	mu   sync.Mutex
	seen []*http.Request
}

func (s *scripted) requests() []*http.Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.seen)
}

func script(t *testing.T, answer func(w http.ResponseWriter, r *http.Request)) *scripted {
	t.Helper()
	s := &scripted{t: t}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		s.mu.Lock()
		s.seen = append(s.seen, r)
		s.mu.Unlock()
		answer(w, r)
	}))
	t.Cleanup(server.Close)
	s.url = server.URL
	return s
}

func (s *scripted) config() s3.Config {
	return s3.Config{Bucket: "media", Prefix: "p", Endpoint: s.url, PathStyle: true, AccessKeyID: "id", SecretAccessKey: "secret", MaxAttempts: 1}
}

func (s *scripted) backend() *s3.Backend { return s.open(s.config(), httpClient(s.t)) }

func (s *scripted) open(c s3.Config, hc *http.Client) *s3.Backend {
	s.t.Helper()
	b, err := s3.New(s.t.Context(), c, hc)
	if err != nil {
		s.t.Fatal(err)
	}
	return b
}

func refusal(status int, code string) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(status)
		if r.Method != http.MethodHead {
			_, _ = io.WriteString(w, "<Error><Code>"+code+"</Code><Message>no</Message></Error>")
		}
	}
}

var (
	path = domain.RawPath("b/a.png")
	png  = testkit.MediaType("image/png")
)

func put(ctx context.Context, b *s3.Backend, onlyIfNew bool) error {
	_, err := b.Put(ctx, ports.PutInput{Path: path, Body: bytes.NewReader(testkit.PNG), Size: int64(len(testkit.PNG)), MediaType: png, OnlyIfNew: onlyIfNew})
	return err
}

func TestTheLongestPath(t *testing.T) {
	if got := script(t, nil).backend().MaxPathBytes(); got != 1022 { // and "p/"
		t.Errorf("%d bytes", got)
	}
}

func gzipped(t *testing.T, text string) []byte {
	t.Helper()
	var packed bytes.Buffer
	w := gzip.NewWriter(&packed)
	_, err := io.WriteString(w, text)
	if err := errors.Join(err, w.Close()); err != nil {
		t.Fatal(err)
	}
	return packed.Bytes()
}

// A file that something else stored compressed comes and goes as it is.
func TestAFileThatIsStoredCompressed(t *testing.T) {
	packed := gzipped(t, "hello")
	s := script(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"77"`)
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Encoding", "gzip")
			_, _ = w.Write(packed)
		}
	})
	b := s.backend()
	got, body, err := b.Get(t.Context(), path, nil)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(body)
	if err := errors.Join(err, body.Close()); err != nil || !bytes.Equal(data, packed) || got.Encoding != "gzip" || got.Size != int64(len(packed)) {
		t.Errorf("Get = %+v and %q, %v", got, data, err)
	}
	for _, encoding := range []string{"gzip", ""} {
		put, err := b.Put(t.Context(), ports.PutInput{Path: path, Body: bytes.NewReader(packed), Size: int64(len(packed)), MediaType: png, Encoding: encoding})
		sent := s.requests()
		if said := sent[len(sent)-1].Header.Get("Content-Encoding"); err != nil || said != encoding || put.Encoding != encoding {
			t.Errorf("Put sent %q for %q, and answered %+v, %v", said, encoding, put, err)
		}
	}
}

// R2 unpacks a file that was stored as gzip for whoever does not say that they
// take gzip, and some proxies pack a plain one for whoever does. Neither is the
// file any more, and neither has a length.
func TestAFileThatIsChangedOnTheWay(t *testing.T) {
	text := strings.Repeat("all work and no play ", 500)
	for encoding, file := range map[string][]byte{"gzip": gzipped(t, text), "": []byte(text)} {
		s := script(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("ETag", `"77"`)
			if (r.Header.Get("Accept-Encoding") == "gzip") != (encoding == "gzip") {
				_ = http.NewResponseController(w).Flush() // the headers go, with no length
				_, _ = io.WriteString(w, "something else")
				return
			}
			if encoding != "" {
				w.Header().Set("Content-Encoding", encoding)
			}
			part, status := file, http.StatusOK
			if r.Header.Get("Range") == "bytes=5-24" {
				part, status = file[5:25], http.StatusPartialContent
				w.Header().Set("Content-Range", "bytes 5-24/"+strconv.Itoa(len(file)))
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(part)))
			w.WriteHeader(status)
			_, _ = w.Write(part)
		})
		b := s.backend()
		is := func(call string, got domain.Blob, err error) {
			t.Helper()
			if err != nil || got.Size != int64(len(file)) || got.Encoding != encoding {
				t.Errorf("%s = %+v, %v; want %d bytes, stored as %q", call, got, err, len(file), encoding)
			}
		}
		stat, err := b.Stat(t.Context(), path)
		is("Stat", stat, err)
		for call, tc := range map[string]struct {
			part *domain.Range
			want []byte
		}{"Get": {nil, file}, "Get of a part": {&domain.Range{Offset: 5, Length: 20}, file[5:25]}} {
			got, body, err := b.Get(t.Context(), path, tc.part)
			is(call, got, err)
			if err != nil {
				continue
			}
			data, err := io.ReadAll(body)
			if err := errors.Join(err, body.Close()); err != nil || !bytes.Equal(data, tc.want) {
				t.Errorf("%s: %d bytes came, and not the %d that are stored: %v", call, len(data), len(tc.want), err)
			}
		}
	}
}

// What is not the file, or not the part that was asked for, is never passed off
// as it.
func TestAnAnswerThatIsNotTheFile(t *testing.T) {
	part := &domain.Range{Offset: 5, Length: 20}
	answer := func(status int, headers ...string) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("ETag", `"77"`)
			for i := 0; i < len(headers); i += 2 {
				w.Header().Set(headers[i], headers[i+1])
			}
			w.WriteHeader(status)
			_ = http.NewResponseController(w).Flush()
			if w.Header().Get("Content-Length") != "0" {
				_, _ = io.WriteString(w, strings.Repeat("x", 20))
			}
		}
	}
	for name, tc := range map[string]struct {
		answer func(http.ResponseWriter, *http.Request)
		part   *domain.Range
		size   int64 // 0 if it is no good
	}{
		"of no known length":             {answer(200), nil, 0},
		"all of it":                      {answer(200, "Content-Length", "20"), nil, 20},
		"all of it instead of a part":    {answer(200, "Content-Length", "20"), part, 0},
		"the part":                       {answer(206, "Content-Length", "20", "Content-Range", "bytes 5-24/100"), part, 100},
		"a part of no known length":      {answer(206, "Content-Range", "bytes 5-24/100"), part, 0},
		"nothing instead of a part":      {answer(200, "Content-Length", "0"), &domain.Range{Length: 20}, 0},
		"another part":                   {answer(206, "Content-Length", "20", "Content-Range", "bytes 0-19/100"), part, 0},
		"less than it says":              {answer(206, "Content-Length", "20", "Content-Range", "bytes 5-34/100"), &domain.Range{Offset: 5, Length: 30}, 0},
		"a part of who knows what":       {answer(206, "Content-Length", "20", "Content-Range", "bytes 5-24/*"), part, 0},
		"all that is left of the part":   {answer(206, "Content-Length", "20", "Content-Range", "bytes 5-24/25"), &domain.Range{Offset: 5, Length: 30}, 25}, // the core sees by the ETag that it changed
		"a part, and more than there is": {answer(206, "Content-Length", "20", "Content-Range", "bytes 5-24/25"), &domain.Range{Offset: 5, Length: 10}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			s := script(t, tc.answer)
			hc := httpClient(t)
			hc.Transport.(*http.Transport).MaxConnsPerHost = 1 // a call would wait for ever if the one before left its answer open
			b := s.open(s.config(), hc)
			limit, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			for range 2 {
				got, body, err := b.Get(limit, path, tc.part)
				if tc.size == 0 && (!errors.Is(err, ports.ErrUnavailable) || body != nil) || tc.size != 0 && (err != nil || got.Size != tc.size) {
					t.Errorf("Get = %+v, %v; want the size %d", got, err, tc.size)
				}
				if body != nil {
					_ = body.Close()
				}
			}
		})
	}
	s := script(t, func(w http.ResponseWriter, _ *http.Request) { w.Header().Set("ETag", `"77"`) })
	if got, err := s.backend().Stat(t.Context(), path); !errors.Is(err, ports.ErrUnavailable) {
		t.Errorf("Stat of no known length = %+v, %v", got, err)
	}
}

func TestWhatTheProviderRefuses(t *testing.T) {
	etag, _ := domain.NewETag("abc")
	calls := map[string]func(*s3.Backend) error{
		"Put":             func(b *s3.Backend) error { return put(t.Context(), b, false) },
		"Put only if new": func(b *s3.Backend) error { return put(t.Context(), b, true) },
		"Get": func(b *s3.Backend) error {
			_, body, err := b.Get(t.Context(), path, nil)
			if err != nil && body != nil {
				t.Error("an error and a body")
			}
			return err
		},
		"Stat":   func(b *s3.Backend) error { _, err := b.Stat(t.Context(), path); return err },
		"Delete": func(b *s3.Backend) error { return b.Delete(t.Context(), path) },
		"List": func(b *s3.Backend) error {
			_, err := b.List(t.Context(), ports.ListInput{Limit: 1, Cursor: "x"})
			return err
		},
		"List from the start": func(b *s3.Backend) error {
			_, err := b.List(t.Context(), ports.ListInput{Limit: 1})
			return err
		},
		"Promote": func(b *s3.Backend) error {
			_, err := b.Promote(t.Context(), ports.PromoteInput{From: path, To: path, ETag: etag, MediaType: png})
			return err
		},
	}
	for _, tc := range []struct {
		call   string
		status int
		code   string
		want   error
	}{
		{"Put", 403, "AccessDenied", ports.ErrUnavailable},
		{"Put", 404, "NoSuchBucket", ports.ErrUnavailable},
		{"Put only if new", 412, "PreconditionFailed", ports.ErrAlreadyExists},
		{"Put only if new", 409, "ConditionalRequestConflict", ports.ErrUnavailable}, // a delete came between, so nothing may be there
		{"Get", 404, "NoSuchKey", ports.ErrNotFound},
		{"Get", 404, "NoSuchBucket", ports.ErrUnavailable},
		{"Get", 503, "SlowDown", ports.ErrUnavailable},
		{"Stat", 404, "", ports.ErrNotFound},
		{"Stat", 403, "", ports.ErrUnavailable},
		{"Delete", 404, "NoSuchKey", nil},
		{"Delete", 403, "AccessDenied", ports.ErrUnavailable},
		{"List", 400, "InvalidArgument", ports.ErrInvalidCursor},
		{"List from the start", 400, "InvalidArgument", ports.ErrUnavailable},
		{"List", 403, "AccessDenied", ports.ErrUnavailable},
		{"Promote", 404, "NoSuchKey", ports.ErrNotFound},
		{"Promote", 412, "PreconditionFailed", ports.ErrChanged},
		{"Promote", 409, "ConditionalRequestConflict", ports.ErrUnavailable},
		{"Promote", 403, "AccessDenied", ports.ErrUnavailable},
	} {
		s := script(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodHead && tc.call == "Put only if new" { // nothing was there a moment ago
				w.WriteHeader(http.StatusNotFound)
				return
			}
			refusal(tc.status, tc.code)(w, r)
		})
		err := calls[tc.call](s.backend())
		if !errors.Is(err, tc.want) || tc.want == nil && err != nil {
			t.Errorf("%s answered %d %s: err = %v, want %v", tc.call, tc.status, tc.code, err, tc.want)
		}
		if errors.Is(tc.want, ports.ErrUnavailable) && !strings.Contains(err.Error(), tc.code) {
			t.Errorf("%s: the log would not say %s: %v", tc.call, tc.code, err)
		}
	}
	s := script(t, refusal(500, "InternalError"))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := put(ctx, s.backend(), false); !errors.Is(err, context.Canceled) {
		t.Errorf("a cancelled Put: %v", err)
	}
}

func TestAnAnswerThatMakesNoSense(t *testing.T) {
	s := script(t, func(w http.ResponseWriter, _ *http.Request) { w.Header().Set("Content-Length", "5") }) // and no ETag
	if _, err := s.backend().Stat(t.Context(), path); !errors.Is(err, ports.ErrUnavailable) {
		t.Errorf("Stat with no ETag: %v", err)
	}
	s = script(t, func(http.ResponseWriter, *http.Request) {})
	if err := put(t.Context(), s.backend(), false); !errors.Is(err, ports.ErrUnavailable) {
		t.Errorf("Put with no ETag: %v", err)
	}
	s = script(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "12345") })
	hc := httpClient(t)
	hc.Transport.(*http.Transport).MaxConnsPerHost = 1 // the second call would wait for ever if the first left its answer open
	limit, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for range 2 {
		if _, body, err := s.open(s.config(), hc).Get(limit, path, nil); !errors.Is(err, ports.ErrUnavailable) || body != nil {
			t.Errorf("Get with no ETag: %v", err)
		}
	}
	s = script(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("ETag", `"abc"`)
		w.Header().Set("Content-Type", "rubbish")
		w.Header().Set("Content-Length", "5")
	})
	if b, err := s.backend().Stat(t.Context(), path); err != nil || b.MediaType.String() != "application/octet-stream" {
		t.Errorf("a type nobody can read: %+v, %v", b, err)
	}
}

// A copy takes what is listed for all that there is.
func TestAListingThatIsNone(t *testing.T) {
	const file = `<Contents><Key>p/b/a.png</Key><Size>5</Size><ETag>"abc"</ETag><LastModified>2026-01-02T03:04:05Z</LastModified></Contents>`
	for name, tc := range map[string]struct {
		answer string
		fine   bool
	}{
		"one file":                        {`<ListBucketResult><IsTruncated>false</IsTruncated>` + file + `</ListBucketResult>`, true},
		"one with no ETag":                {`<ListBucketResult><IsTruncated>false</IsTruncated>` + strings.Replace(file, `<ETag>"abc"</ETag>`, "", 1) + `</ListBucketResult>`, false},
		"more to come, and not how":       {`<ListBucketResult><IsTruncated>true</IsTruncated>` + file + `</ListBucketResult>`, false},
		"a page from the wrong port":      {`<html><body>It works!</body></html>`, false},
		"a good answer that says nothing": {``, false},
	} {
		s := script(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, tc.answer) })
		page, err := s.backend().List(t.Context(), ports.ListInput{Limit: 5})
		if tc.fine && (err != nil || len(page.Blobs) != 1) || !tc.fine && !errors.Is(err, ports.ErrUnavailable) {
			t.Errorf("%s: %+v, %v", name, page, err)
		}
	}
}

func TestHowOftenACallIsTried(t *testing.T) {
	for attempts, want := range map[int]int{1: 1, 2: 2, 0: 3, -1: 3} {
		t.Run(strconv.Itoa(attempts), func(t *testing.T) {
			t.Parallel()
			s := script(t, refusal(http.StatusServiceUnavailable, "SlowDown"))
			c := s.config()
			c.MaxAttempts = attempts
			if _, err := s.open(c, httpClient(t)).Stat(t.Context(), path); !errors.Is(err, ports.ErrUnavailable) {
				t.Errorf("err = %v", err)
			}
			if n := len(s.requests()); n != want {
				t.Errorf("max_attempts: %d made %d attempts, want %d", attempts, n, want)
			}
		})
	}
}

// Other servers than Amazon's do not all know the newer checksums, and some
// refuse a request that has one.
func TestNoChecksumsThatOthersDoNotKnow(t *testing.T) {
	s := script(t, func(w http.ResponseWriter, _ *http.Request) { w.Header().Set("ETag", `"abc"`) })
	b := s.backend()
	if err := put(t.Context(), b, false); err != nil {
		t.Fatal(err)
	}
	_, body, err := b.Get(t.Context(), path, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = body.Close()
	if n := len(s.requests()); n != 2 {
		t.Fatalf("%d requests", n)
	}
	for _, r := range s.requests() {
		for name := range r.Header {
			if strings.Contains(name, "Checksum") || name == "X-Amz-Trailer" {
				t.Errorf("%s sent %s: %s", r.Method, name, r.Header.Get(name))
			}
		}
	}
}

// inParts answers an upload in parts. The parts wait for hold, if there is one.
func inParts(hold <-chan struct{}) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		switch q := r.URL.Query(); {
		case q.Has("uploads"):
			_, _ = io.WriteString(w, `<InitiateMultipartUploadResult><UploadId>u1</UploadId></InitiateMultipartUploadResult>`)
		case r.Method == http.MethodPut:
			if hold != nil {
				<-hold
			}
			w.Header().Set("ETag", `"part"`)
		case r.Method == http.MethodPost:
			_, _ = io.WriteString(w, `<CompleteMultipartUploadResult><ETag>"whole"</ETag></CompleteMultipartUploadResult>`)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}
}

// endless is a body of zeros.
type endless struct{}

func (endless) Read(p []byte) (int, error) { clear(p); return len(p), nil }

// The parts of an upload that was given up are billed, and no listing shows
// them. By then the request is over, so its context must not stop the abort.
func TestAnUploadThatIsCutOffLeavesNoParts(t *testing.T) {
	s := script(t, inParts(nil))
	ctx, leave := context.WithCancel(t.Context())
	defer leave()
	left := errors.New("the caller has left")
	body := io.MultiReader(io.LimitReader(endless{}, 20<<20), readerFunc(func([]byte) (int, error) { leave(); return 0, left }))
	if _, err := s.backend().Put(ctx, ports.PutInput{Path: path, Body: body, Size: 30 << 20, MediaType: png}); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
	requests := s.requests()
	if last := requests[len(requests)-1]; last.Method != http.MethodDelete || last.URL.Query().Get("uploadId") != "u1" {
		t.Errorf("the last request is %s %s, and not an abort", last.Method, last.URL)
	}
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// docs/runbooks/deployment.md says how much memory to give for each upload.
func TestWhatAnUploadHoldsInMemory(t *testing.T) {
	hold := make(chan struct{})
	s := script(t, inParts(hold))
	b := s.backend()
	heap := func() uint64 {
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return m.HeapAlloc
	}
	before := heap()
	done := make(chan error, 1)
	var sent atomic.Int64
	go func() {
		body := io.TeeReader(io.LimitReader(endless{}, 100<<20), writerFunc(func(p []byte) (int, error) { sent.Add(int64(len(p))); return len(p), nil }))
		_, err := b.Put(t.Context(), ports.PutInput{Path: path, Body: body, Size: 100 << 20, MediaType: png})
		done <- err
	}()
	// The provider takes no part to its end, so storelet stops taking more once
	// it holds as much as it ever will.
	const least = 24 << 20
	deadline := time.Now().Add(10 * time.Second)
	for last := int64(-1); (sent.Load() < least || sent.Load() != last) && time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		last = sent.Load()
	}
	if held := int64(heap() - before); held < least || held > 34<<20 {
		t.Errorf("an upload holds %d MiB, want about 32", held>>20)
	}
	close(hold)
	if err := <-done; err != nil {
		t.Error(err)
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// No upload has more than 10,000 parts. A file that is too large for that many
// of the usual size gets larger ones, rather than failing after 78 GiB.
func TestTheLargestFilesGoInLargerParts(t *testing.T) {
	s := script(t, inParts(nil))
	enough := errors.New("enough")
	body := io.MultiReader(io.LimitReader(endless{}, 40<<20), readerFunc(func([]byte) (int, error) { return 0, enough }))
	if _, err := s.backend().Put(t.Context(), ports.PutInput{Path: path, Body: body, Size: 100 << 30, MediaType: png}); !errors.Is(err, enough) {
		t.Fatal(err)
	}
	var part int64
	for _, r := range s.requests() {
		if r.URL.Query().Get("partNumber") == "1" {
			part = r.ContentLength
		}
	}
	if part*10_000 < 100<<30 {
		t.Errorf("parts of %d bytes are too small for 100 GiB", part)
	}
}

// Servers other than Amazon's may not know the header, and then replace what
// is there.
func TestPutOnlyIfNewLooksFirst(t *testing.T) {
	s := script(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("ETag", `"abc"`)
		w.Header().Set("Content-Length", "5")
	})
	if err := put(t.Context(), s.backend(), true); !errors.Is(err, ports.ErrAlreadyExists) {
		t.Errorf("err = %v", err)
	}
	for _, r := range s.requests() {
		if r.Method != http.MethodHead {
			t.Errorf("it sent %s %s", r.Method, r.URL)
		}
	}
	s = script(t, mayNotLook)
	if err := put(t.Context(), s.backend(), true); !errors.Is(err, ports.ErrUnavailable) || len(s.requests()) != 1 {
		t.Errorf("not allowed to look: %v, after %d requests", err, len(s.requests()))
	}

	// Nothing there. The header still has to go along, for whoever gets in
	// between the look and the write.
	for _, onlyIfNew := range []bool{true, false} {
		s = script(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("ETag", `"abc"`)
		})
		if err := put(t.Context(), s.backend(), onlyIfNew); err != nil {
			t.Fatal(err)
		}
		requests := s.requests()
		last := requests[len(requests)-1]
		if got := last.Header.Get("If-None-Match"); last.Method != http.MethodPut || (got == "*") != onlyIfNew {
			t.Errorf("only if new = %t: %s with If-None-Match: %q", onlyIfNew, last.Method, got)
		}
	}
}

// mayNotLook refuses to say what is there, and would store anything.
func mayNotLook(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodHead:
		w.WriteHeader(http.StatusForbidden)
	default:
		w.Header().Set("ETag", `"new"`)
		_, _ = io.WriteString(w, copied)
	}
}

const copied = `<CopyObjectResult><ETag>"new"</ETag><LastModified>2026-01-02T03:04:05Z</LastModified></CopyObjectResult>`

func TestPromoteOnlyIfNew(t *testing.T) {
	etag, _ := domain.NewETag("abc")
	in := ports.PromoteInput{From: domain.RawPath("_pending/storelet-1 +2"), To: path, ETag: etag, MediaType: png, Marker: "id1", OnlyIfNew: true}
	there := false
	answer := func(status int) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodHead:
				w.Header().Set("ETag", `"x"`)
				w.Header().Set("Content-Length", "5")
				if !there {
					w.WriteHeader(http.StatusNotFound)
				}
			case http.MethodPut:
				if status != http.StatusOK {
					there = true // somebody else got in between the look and the copy
					refusal(status, "PreconditionFailed")(w, r)
					return
				}
				_, _ = io.WriteString(w, copied)
			default:
				w.WriteHeader(http.StatusNoContent)
			}
		}
	}

	// Each provider has its own header for a copy that must not replace.
	for name, header := range map[string]string{"s3": "If-None-Match", "r2": "Cf-Copy-Destination-If-None-Match"} {
		s := script(t, answer(http.StatusOK))
		b := s.backend()
		if name == "r2" {
			var err error
			if b, err = s3.NewR2(s3.R2Config{AccountID: "abc", Bucket: "media", Prefix: "p", AccessKeyID: "id", SecretAccessKey: "secret", Endpoint: s.url}, httpClient(t)); err != nil {
				t.Fatal(err)
			}
		}
		there = false
		got, err := b.Promote(t.Context(), in)
		if err != nil || got.ETag.String() != "new" || got.Marker != "id1" {
			t.Fatalf("%s: %+v, %v", name, got, err)
		}
		requests := s.requests()
		copyRequest := requests[1]
		if copyRequest.Header.Get(header) != "*" || !strings.Contains(copyRequest.Header.Get("Authorization"), strings.ToLower(header)) {
			t.Errorf("%s: %s = %q, signed: %s", name, header, copyRequest.Header.Get(header), copyRequest.Header.Get("Authorization"))
		}
		if copyRequest.Header.Get("X-Amz-Copy-Source") != "media/p/_pending/storelet-1%20%2B2" || copyRequest.Header.Get("X-Amz-Copy-Source-If-Match") != `"abc"` {
			t.Errorf("%s: %v", name, copyRequest.Header)
		}
		if last := requests[len(requests)-1]; last.Method != http.MethodDelete || last.URL.Path != "/media/p/_pending/storelet-1 +2" {
			t.Errorf("%s: the pending file was not deleted: %s %s", name, last.Method, last.URL)
		}
	}

	there = false
	if _, err := script(t, answer(http.StatusPreconditionFailed)).backend().Promote(t.Context(), in); !errors.Is(err, ports.ErrAlreadyExists) {
		t.Errorf("a file that appeared meanwhile: %v", err)
	}
	if _, err := script(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		refusal(http.StatusPreconditionFailed, "PreconditionFailed")(w, r)
	}).backend().Promote(t.Context(), in); !errors.Is(err, ports.ErrChanged) {
		t.Errorf("another file than the one that was checked: %v", err)
	}
	s := script(t, mayNotLook)
	if _, err := s.backend().Promote(t.Context(), in); !errors.Is(err, ports.ErrUnavailable) || len(s.requests()) != 1 {
		t.Errorf("not allowed to look: %v, after %d requests", err, len(s.requests()))
	}
	for what, answered := range map[string]string{"no ETag": `<CopyObjectResult></CopyObjectResult>`, "nothing at all": ""} {
		s := script(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = io.WriteString(w, answered)
		})
		if _, err := s.backend().Promote(t.Context(), in); !errors.Is(err, ports.ErrUnavailable) {
			t.Errorf("a copy that answers with %s: %v", what, err)
		}
	}
}

func TestSignedRequests(t *testing.T) {
	b, err := s3.New(t.Context(), s3.Config{
		Bucket: "media", Prefix: "p", Region: "eu-west-1", Endpoint: "http://seaweedfs:8333", PublicEndpoint: "https://files.example.com",
		PathStyle: true, AccessKeyID: "id", SecretAccessKey: "the-secret",
	}, http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	in := ports.SignUploadInput{Path: domain.RawPath("_pending/storelet-x"), MediaType: png, Size: 10, ExpiresAt: time.Now().Add(10 * time.Minute)}
	req, err := b.SignUpload(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(req.URL)
	if err != nil || u.Scheme != "https" || u.Host != "files.example.com" || u.Path != "/media/p/_pending/storelet-x" {
		t.Errorf("url = %s", req.URL)
	}
	q := u.Query()
	if signed := q.Get("X-Amz-SignedHeaders"); signed != "content-length;content-type;host" {
		t.Errorf("signed headers = %q; the size and type must be among them", signed)
	}
	if e := q.Get("X-Amz-Expires"); e != "600" && e != "599" {
		t.Errorf("expires = %s", e)
	}
	// A browser sets Host and Content-Length itself, and may not be told to.
	if req.Method != http.MethodPut || len(req.Headers) != 1 || req.Headers["Content-Type"] != "image/png" || strings.Contains(req.URL, "the-secret") {
		t.Errorf("req = %+v", req)
	}
	in.Size = 5 << 30
	if _, err := b.SignUpload(t.Context(), in); err != nil {
		t.Errorf("as much as one PUT takes: %v", err)
	}
	in.Size = 5<<30 + 1
	if _, err := b.SignUpload(t.Context(), in); !errors.Is(err, domain.ErrTooLarge) || !strings.Contains(err.Error(), "5 GiB at most") {
		t.Errorf("more than one PUT takes: %v", err)
	}
	link, err := b.SignDownload(t.Context(), path, time.Now().Add(5*time.Minute))
	if err != nil || !strings.HasPrefix(link, "https://files.example.com/media/p/b/a.png?") || !strings.Contains(link, "X-Amz-Signature=") {
		t.Errorf("link = %s, %v", link, err)
	}
	// Whoever follows a link sends no headers but their own.
	if u, err := url.Parse(link); err != nil || u.Query().Get("X-Amz-SignedHeaders") != "host" {
		t.Errorf("link = %s, %v; only the host may be signed", link, err)
	}
	for _, signed := range []string{req.URL, link} {
		if strings.Contains(strings.ToLower(signed), "checksum") {
			t.Errorf("%s asks for a checksum that nobody will send", signed)
		}
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := b.SignUpload(cancelled, ports.SignUploadInput{Size: 1}); !errors.Is(err, context.Canceled) {
		t.Errorf("a cancelled SignUpload: %v", err)
	}
	if _, err := b.SignDownload(cancelled, path, time.Now()); !errors.Is(err, context.Canceled) {
		t.Errorf("a cancelled SignDownload: %v", err)
	}
}

func TestLocations(t *testing.T) {
	for _, tc := range []struct{ got, want string }{
		{s3.Config{Bucket: "media"}.Location(), "s3:aws/media"},
		{s3.Config{Bucket: "media", Prefix: "/a b/"}.Location(), "s3:aws/media/a b"},
		{s3.Config{Bucket: "media", Endpoint: "https://S3.EU-west-1.amazonaws.com"}.Location(), "s3:aws/media"},
		{s3.Config{Bucket: "media", Endpoint: "http://Seaweed:8333/"}.Location(), "s3:seaweed:8333/media"},
		// The port that goes without saying is no other place.
		{s3.Config{Bucket: "media", Endpoint: "https://s3.example.com:443"}.Location(), "s3:s3.example.com/media"},
		{s3.Config{Bucket: "media", Endpoint: "HTTP://s3.example.com:80/"}.Location(), "s3:s3.example.com/media"},
		{s3.Config{Bucket: "media", Endpoint: "http://s3.example.com:443"}.Location(), "s3:s3.example.com:443/media"},
		{s3.Config{Bucket: "media", Endpoint: "https://s3.eu-west-1.amazonaws.com:443"}.Location(), "s3:aws/media"},
		{s3.R2Config{AccountID: "abc", Bucket: "media", Prefix: "x"}.Location(), "s3:abc.r2.cloudflarestorage.com/media/x"},
		{s3.R2Config{AccountID: "ABC", Bucket: "media", Jurisdiction: "eu"}.Location(), "s3:abc.eu.r2.cloudflarestorage.com/media"},
		// R2 set up by hand as S3 is still the same place.
		{s3.Config{Bucket: "media", Endpoint: "https://abc.r2.cloudflarestorage.com"}.Location(), "s3:abc.r2.cloudflarestorage.com/media"},
	} {
		if tc.got != tc.want {
			t.Errorf("got %s, want %s", tc.got, tc.want)
		}
	}
}

// signedBy reads who signed a link, and for which region.
func signedBy(t *testing.T, b *s3.Backend) (link *url.URL, keyID, region string) {
	t.Helper()
	signed, err := b.SignDownload(t.Context(), path, time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	link, err = url.Parse(signed)
	if err != nil {
		t.Fatal(err)
	}
	by := strings.Split(link.Query().Get("X-Amz-Credential"), "/") // id/date/region/s3/aws4_request
	if len(by) != 5 {
		t.Fatalf("link = %s", link)
	}
	return link, by[0], by[2]
}

// alone hides the AWS settings of the machine that the tests run on.
func alone(t *testing.T) {
	t.Helper()
	for _, name := range []string{"AWS_REGION", "AWS_DEFAULT_REGION", "AWS_PROFILE", "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "AWS_MAX_ATTEMPTS"} {
		t.Setenv(name, "")
	}
	t.Setenv("AWS_CONFIG_FILE", "/not/there")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", "/not/there")
}

func TestKeysAndRegionMayBeTheMachines(t *testing.T) {
	machine := map[string]string{"AWS_ACCESS_KEY_ID": "machine", "AWS_SECRET_ACCESS_KEY": "secret", "AWS_REGION": "eu-north-1"}
	for name, tc := range map[string]struct {
		config        s3.Config
		env           map[string]string
		keyID, region string
	}{
		"the config has both":        {s3.Config{Bucket: "media", AccessKeyID: "ours", SecretAccessKey: "secret", Region: "eu-west-1"}, machine, "ours", "eu-west-1"},
		"the config has the keys":    {s3.Config{Bucket: "media", AccessKeyID: "ours", SecretAccessKey: "secret"}, machine, "ours", "eu-north-1"},
		"the config has the region":  {s3.Config{Bucket: "media", Region: "eu-west-1"}, machine, "machine", "eu-west-1"},
		"the config has neither":     {s3.Config{Bucket: "media"}, machine, "machine", "eu-north-1"},
		"another server, our keys":   {s3.Config{Bucket: "media", Endpoint: "http://seaweedfs:8333", AccessKeyID: "ours", SecretAccessKey: "secret"}, nil, "ours", "us-east-1"},
		"another server, its keys":   {s3.Config{Bucket: "media", Endpoint: "http://seaweedfs:8333"}, machine, "machine", "eu-north-1"},
		"another server, no region":  {s3.Config{Bucket: "media", Endpoint: "http://seaweedfs:8333"}, map[string]string{"AWS_ACCESS_KEY_ID": "machine", "AWS_SECRET_ACCESS_KEY": "secret"}, "machine", "us-east-1"},
		"AWS settings nobody needs":  {s3.Config{Bucket: "media", Endpoint: "http://seaweedfs:8333", AccessKeyID: "ours", SecretAccessKey: "secret"}, map[string]string{"AWS_MAX_ATTEMPTS": "many"}, "ours", "us-east-1"},
		"nor with all in the config": {s3.Config{Bucket: "media", AccessKeyID: "ours", SecretAccessKey: "secret", Region: "eu-west-1"}, map[string]string{"AWS_MAX_ATTEMPTS": "many"}, "ours", "eu-west-1"},
	} {
		t.Run(name, func(t *testing.T) {
			alone(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			b, err := s3.New(t.Context(), tc.config, httpClient(t))
			if err != nil {
				t.Fatal(err)
			}
			if _, keyID, region := signedBy(t, b); keyID != tc.keyID || region != tc.region {
				t.Errorf("signed by %s for %s, want %s for %s", keyID, region, tc.keyID, tc.region)
			}
		})
	}
}

func TestWhereR2Is(t *testing.T) {
	for jurisdiction, want := range map[string]string{
		"":        "https://abc.r2.cloudflarestorage.com/media/p/b/a.png",
		"eu":      "https://abc.eu.r2.cloudflarestorage.com/media/p/b/a.png",
		"fedramp": "https://abc.fedramp.r2.cloudflarestorage.com/media/p/b/a.png",
		"us":      "https://abc.us.r2.cloudflarestorage.com/media/p/b/a.png",
	} {
		b, err := s3.NewR2(s3.R2Config{AccountID: "abc", Jurisdiction: jurisdiction, Bucket: "media", Prefix: "p", AccessKeyID: "id", SecretAccessKey: "secret"}, httpClient(t))
		if err != nil {
			t.Fatal(err)
		}
		link, keyID, region := signedBy(t, b)
		link.RawQuery = ""
		if link.String() != want || keyID != "id" || region != "auto" {
			t.Errorf("%q: %s, signed by %s for %s; want %s", jurisdiction, link, keyID, region, want)
		}
	}
}

func TestConfigMistakes(t *testing.T) {
	alone(t)
	good := s3.Config{Bucket: "media", Region: "eu-west-1", AccessKeyID: "id", SecretAccessKey: "secret"}
	for says, change := range map[string]func(*s3.Config){
		"bucket":            func(c *s3.Config) { c.Bucket = "" },
		"region":            func(c *s3.Config) { c.Region = "" },
		"secret_access_key": func(c *s3.Config) { c.SecretAccessKey = "" },
		"access_key_id":     func(c *s3.Config) { c.AccessKeyID = "" },
		"prefix":            func(c *s3.Config) { c.Prefix = "../x" },
		"endpoint":          func(c *s3.Config) { c.Endpoint = "seaweedfs:8333" },
		"public_endpoint":   func(c *s3.Config) { c.PublicEndpoint = "files" },
	} {
		c := good
		change(&c)
		if _, err := s3.New(t.Context(), c, http.DefaultClient); err == nil || !strings.Contains(err.Error(), says) {
			t.Errorf("%s: err = %v", says, err)
		}
	}
	for _, address := range []string{"//files.example.com", "ftp://files.example.com", "https:///media", "http://[::1"} {
		c := good
		c.Endpoint = address
		if _, err := s3.New(t.Context(), c, http.DefaultClient); err == nil || !strings.Contains(err.Error(), "endpoint must look like https://") {
			t.Errorf("endpoint %s: err = %v", address, err)
		}
	}
	// With no keys the usual AWS places are tried, such as a machine's role.
	c := good
	c.AccessKeyID, c.SecretAccessKey = "", ""
	if _, err := s3.New(t.Context(), c, http.DefaultClient); err != nil {
		t.Errorf("no keys: %v", err)
	}
	t.Setenv("AWS_MAX_ATTEMPTS", "many")
	c.Region = "" // which may be among them, so nobody is told to set it
	if _, err := s3.New(t.Context(), c, http.DefaultClient); err == nil || !strings.HasPrefix(err.Error(), "the AWS settings on this machine: ") || strings.Contains(err.Error(), "region") {
		t.Errorf("AWS settings nobody can read: %v", err)
	}

	r2 := s3.R2Config{AccountID: "abc", Bucket: "media", AccessKeyID: "id", SecretAccessKey: "secret"}
	if _, err := s3.NewR2(r2, http.DefaultClient); err != nil {
		t.Error(err)
	}
	for says, change := range map[string]func(*s3.R2Config){
		"account_id":        func(c *s3.R2Config) { c.AccountID = "" },
		"bucket":            func(c *s3.R2Config) { c.Bucket = "" },
		"secret_access_key": func(c *s3.R2Config) { c.SecretAccessKey = "" },
		"jurisdiction":      func(c *s3.R2Config) { c.Jurisdiction = "mars" },
		"prefix":            func(c *s3.R2Config) { c.Prefix = "../x" },
	} {
		c := r2
		change(&c)
		if _, err := s3.NewR2(c, http.DefaultClient); err == nil || !strings.Contains(err.Error(), says) {
			t.Errorf("r2 %s: err = %v", says, err)
		}
	}
}

// Whoever writes a config hears of all that is wrong with it in one go.
func TestEveryMistakeIsReportedAtOnce(t *testing.T) {
	alone(t)
	_, half := s3.New(t.Context(), s3.Config{Prefix: "../x", Endpoint: "seaweedfs:8333", PublicEndpoint: "files", AccessKeyID: "id"}, http.DefaultClient)
	_, none := s3.New(t.Context(), s3.Config{Prefix: "../x"}, http.DefaultClient)
	_, r2 := s3.NewR2(s3.R2Config{Prefix: "../x", Jurisdiction: "mars"}, http.DefaultClient)
	for _, c := range []struct {
		err  error
		says []string
	}{
		{half, []string{"bucket is", "endpoint must", "public_endpoint must", "access_key_id and secret_access_key", "prefix: "}},
		{none, []string{"bucket is", "region is", "prefix: "}},
		{r2, []string{"account_id is", "bucket is", "access_key_id is", "secret_access_key is", "jurisdiction", "prefix: "}},
	} {
		if c.err == nil {
			t.Fatal("no error")
		}
		said := strings.Split(c.err.Error(), "\n")
		if len(said) != len(c.says) {
			t.Errorf("%d mistakes, want %d: %q", len(said), len(c.says), said)
		}
		for _, says := range c.says {
			if !slices.ContainsFunc(said, func(line string) bool { return strings.HasPrefix(line, says) }) {
				t.Errorf("nothing about %q in %q", says, said)
			}
		}
	}
}
