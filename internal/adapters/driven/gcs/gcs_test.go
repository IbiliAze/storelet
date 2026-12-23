package gcs_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/storage"
	"go.uber.org/goleak"
	"google.golang.org/api/option"

	"github.com/IbiliAze/storelet/internal/adapters/driven/gcs"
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

// strict adds to the emulator the two rules that it leaves out and Google keeps.
//
// A copy that is only to be made if nothing is at its destination is refused if
// something is.
//
// A copy that is told what the new file is takes nothing else from the old one.
// Google's page on the call does not say so, but its Java library does, about
// the same request: "Target blob information is set exactly to target, no
// information is inherited from the source blob."
// https://docs.cloud.google.com/java/docs/reference/google-cloud-storage/latest/com.google.cloud.storage.Storage.CopyRequest.Builder
type strict struct{ next http.RoundTripper }

func (s strict) RoundTrip(r *http.Request) (*http.Response, error) {
	source, to, copying := strings.Cut(r.URL.EscapedPath(), "/rewriteTo/")
	if !copying {
		return s.next.RoundTrip(r)
	}
	base, _, _ := strings.Cut(source, "/b/")
	destination := r.URL.Scheme + "://" + r.URL.Host + base + "/" + to
	if r.URL.Query().Get("ifGenerationMatch") == "0" {
		there, err := s.ask(r.Context(), http.MethodGet, destination, nil)
		if err != nil {
			return nil, err
		}
		if there.StatusCode == http.StatusOK {
			there.StatusCode = http.StatusPreconditionFailed
			return there, nil
		}
		_ = there.Body.Close()
	}

	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	r = r.Clone(r.Context())
	r.Body = io.NopCloser(bytes.NewReader(body))
	answer, err := s.next.RoundTrip(r)
	if err != nil || answer.StatusCode != http.StatusOK {
		return answer, err
	}
	made, err := io.ReadAll(answer.Body)
	_ = answer.Body.Close()
	if err != nil {
		return nil, err
	}
	answer.Body = io.NopCloser(bytes.NewReader(made))
	var told map[string]any
	var is struct{ Resource map[string]any }
	if err := errors.Join(json.Unmarshal(body, &told), json.Unmarshal(made, &is)); err != nil {
		return nil, err
	}
	inherited := slices.ContainsFunc([]string{"cacheControl", "contentDisposition", "contentEncoding", "contentLanguage"}, func(name string) bool {
		return is.Resource[name] != nil && told[name] == nil
	})
	if len(told) == 0 || !inherited {
		return answer, nil
	}

	// Made again in the one way in which the emulator lets go of them.
	gone, err := s.ask(r.Context(), http.MethodDelete, destination, nil)
	if err != nil {
		return nil, err
	}
	_ = gone.Body.Close()
	_, name, _ := strings.Cut(source, "/o/")
	name, _ = url.PathUnescape(name)
	again, err := s.ask(r.Context(), http.MethodPost, destination+"/compose", map[string]any{"sourceObjects": []any{map[string]string{"name": name}}, "destination": told})
	if err != nil {
		return nil, err
	}
	made, err = io.ReadAll(again.Body)
	_ = again.Body.Close()
	again.Body, again.ContentLength = io.NopCloser(strings.NewReader(`{"done":true,"resource":`+string(made)+`}`)), -1
	return again, err
}

func (s strict) ask(ctx context.Context, method, address string, body any) (*http.Response, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	r, err := http.NewRequestWithContext(ctx, method, address, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	r.Header.Set("Content-Type", "application/json")
	return s.next.RoundTrip(r)
}

func TestConformance(t *testing.T) {
	endpoint := servers.Need(t, "STORELET_TEST_GCS_ENDPOINT")
	bucket := "storelet-" + strings.ToLower(rand.Text()[:12])
	hc := httpClient(t)
	t.Cleanup(http.DefaultClient.CloseIdleConnections)
	raw, err := storage.NewClient(t.Context(), option.WithEndpoint(endpoint+"/storage/v1/"), option.WithHTTPClient(hc), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	if err := raw.Bucket(bucket).Create(t.Context(), "p", nil); err != nil {
		t.Fatal(err)
	}
	backend, err := gcs.New(t.Context(), gcs.Config{Bucket: bucket, Prefix: "a folder", Credentials: testkit.GoogleKey(t), Endpoint: endpoint}, &http.Client{Transport: strict{hc.Transport}})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Run(t, conformance.Subject{
		Backend: backend, Large: 20 << 20,
		// The emulator checks no signature, so it enforces nothing.
		Plant: func(t *testing.T, path string, data []byte, mediaType string) {
			w := raw.Bucket(bucket).Object("a folder/" + path).NewWriter(t.Context())
			w.ContentType = mediaType
			if _, err := w.Write(data); err != nil {
				t.Fatal(err)
			}
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
		},
	})
}

// scripted is a server that says what a test tells it to.
type scripted struct {
	t   *testing.T
	url string

	mu     sync.Mutex
	seen   []*http.Request
	bodies []string
}

// requests are those that have come so far, and what was in them.
func (s *scripted) requests() ([]*http.Request, []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.seen), slices.Clone(s.bodies)
}

func script(t *testing.T, answer http.HandlerFunc) *scripted {
	t.Helper()
	s := &scripted{t: t}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.seen, s.bodies = append(s.seen, r), append(s.bodies, string(body))
		s.mu.Unlock()
		answer(w, r)
	}))
	t.Cleanup(server.Close)
	s.url = server.URL
	return s
}

func (s *scripted) backend() *gcs.Backend { return s.trying(1) }

func (s *scripted) trying(attempts int) *gcs.Backend {
	s.t.Helper()
	b, err := gcs.New(s.t.Context(), gcs.Config{Bucket: "media", Prefix: "p", Credentials: testkit.GoogleKey(s.t), Endpoint: s.url, MaxAttempts: attempts}, httpClient(s.t))
	if err != nil {
		s.t.Fatal(err)
	}
	return b
}

func refusal(status int, message string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": status, "message": message}})
	}
}

const (
	noObject = "No such object: media/p/b/a.png"
	noBucket = "The specified bucket does not exist."
	object   = `{"name":"p/b/a.png","bucket":"media","generation":"77","size":"5","contentType":"image/png","updated":"2026-01-02T03:04:05.678Z"}`
)

var (
	path = domain.RawPath("b/a.png")
	png  = testkit.MediaType("image/png")
)

func etag(s string) domain.ETag {
	e, _ := domain.NewETag(s)
	return e
}

func put(ctx context.Context, b *gcs.Backend, onlyIfNew bool) error {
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
		if r.Method == http.MethodGet {
			w.Header().Set("X-Goog-Generation", "77")
			w.Header().Set("X-Goog-Stored-Content-Encoding", "gzip")
			w.Header().Set("Content-Encoding", "gzip")
			_, _ = w.Write(packed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, strings.Replace(object, `"size"`, `"contentEncoding":"gzip","size"`, 1))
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
	put, err := b.Put(t.Context(), ports.PutInput{Path: path, Body: bytes.NewReader(packed), Size: int64(len(packed)), MediaType: png, Encoding: "gzip"})
	_, bodies := s.requests()
	if sent := bodies[len(bodies)-1]; err != nil || !strings.Contains(sent, `"contentEncoding":"gzip"`) || put.Encoding != "gzip" {
		t.Errorf("Put sent %.300q, and answered %+v, %v", sent, put, err)
	}
}

func TestWhatTheProviderRefuses(t *testing.T) {
	calls := map[string]func(*gcs.Backend) error{
		"Put":             func(b *gcs.Backend) error { return put(t.Context(), b, false) },
		"Put only if new": func(b *gcs.Backend) error { return put(t.Context(), b, true) },
		"Get": func(b *gcs.Backend) error {
			_, body, err := b.Get(t.Context(), path, nil)
			if err != nil && body != nil {
				t.Error("an error and a body")
			}
			return err
		},
		"Stat":   func(b *gcs.Backend) error { _, err := b.Stat(t.Context(), path); return err },
		"Delete": func(b *gcs.Backend) error { return b.Delete(t.Context(), path) },
		"List": func(b *gcs.Backend) error {
			_, err := b.List(t.Context(), ports.ListInput{Limit: 1, Cursor: "x"})
			return err
		},
		"List from the start": func(b *gcs.Backend) error {
			_, err := b.List(t.Context(), ports.ListInput{Limit: 1})
			return err
		},
		"Promote": func(b *gcs.Backend) error {
			_, err := b.Promote(t.Context(), ports.PromoteInput{From: path, To: path, ETag: etag("77"), MediaType: png, OnlyIfNew: true})
			return err
		},
	}
	for _, tc := range []struct {
		call    string
		status  int
		message string
		want    error
	}{
		{"Put", 403, "not today", ports.ErrUnavailable},
		{"Put", 404, noBucket, ports.ErrUnavailable},
		{"Put only if new", 412, "not today", ports.ErrAlreadyExists},
		{"Get", 404, noObject, ports.ErrNotFound},
		{"Get", 404, noBucket, ports.ErrUnavailable},
		{"Get", 404, "<Error><Code>NoSuchBucket</Code></Error>", ports.ErrUnavailable},
		{"Get", 503, "not today", ports.ErrUnavailable},
		{"Stat", 404, noObject, ports.ErrNotFound},
		{"Stat", 404, noBucket, ports.ErrUnavailable},
		{"Stat", 403, "not today", ports.ErrUnavailable},
		{"Delete", 404, noObject, nil},
		{"Delete", 403, "not today", ports.ErrUnavailable},
		{"List", 400, "Invalid page token", ports.ErrInvalidCursor},
		{"List", 403, "not today", ports.ErrUnavailable},
		{"List from the start", 400, "not today", ports.ErrUnavailable},
		{"Promote", 404, noObject, ports.ErrNotFound},
		{"Promote", 412, "not today", ports.ErrAlreadyExists},
		{"Promote", 403, "not today", ports.ErrUnavailable},
	} {
		s := script(t, refusal(tc.status, tc.message))
		err := calls[tc.call](s.backend())
		if !errors.Is(err, tc.want) || tc.want == nil && err != nil {
			t.Errorf("%s answered %d %s: err = %v, want %v", tc.call, tc.status, tc.message, err, tc.want)
		}
		if errors.Is(tc.want, ports.ErrUnavailable) && !strings.Contains(err.Error(), tc.message) {
			t.Errorf("%s: the log would not say %s: %v", tc.call, tc.message, err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := put(ctx, script(t, refusal(500, "no")).backend(), false); !errors.Is(err, context.Canceled) {
		t.Errorf("a cancelled Put: %v", err)
	}
}

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Google's SDK would make a client of its own, without the limits that ours has
// on a provider that is stuck. One that it is given it does not sign in.
func TestCallsGoThroughOurClientAndAreSignedIn(t *testing.T) {
	google := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"from-google","token_type":"Bearer","expires_in":3600}`)
	}))
	defer google.Close()
	calls := 0
	hc := &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.Host != "storage.googleapis.com" || r.Header.Get("Authorization") != "Bearer from-google" {
			t.Errorf("%s %s with %q", r.Method, r.URL, r.Header.Get("Authorization"))
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(object)), Request: r}, nil
	})}
	key := strings.Replace(testkit.GoogleKey(t), "https://token.invalid", google.URL, 1)
	b, err := gcs.New(t.Context(), gcs.Config{Bucket: "media", Prefix: "p", Credentials: key}, hc)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := b.Stat(t.Context(), path); err != nil || got.ETag != etag("77") || calls != 1 {
		t.Errorf("Stat = %+v, %v, in %d calls", got, err, calls)
	}
}

// What our client does about a redirect goes for Google's too.
func TestOurRuleForRedirects(t *testing.T) {
	s := script(t, func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/elsewhere", http.StatusFound) })
	hc, asked := httpClient(t), 0
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { asked++; return http.ErrUseLastResponse }
	b, err := gcs.New(t.Context(), gcs.Config{Bucket: "media", Credentials: testkit.GoogleKey(t), Endpoint: s.url, MaxAttempts: 1}, hc)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Stat(t.Context(), path); !errors.Is(err, ports.ErrUnavailable) || asked != 1 {
		t.Errorf("err = %v, asked %d times", err, asked)
	}
}

func TestHowOftenACallIsTried(t *testing.T) {
	for attempts, want := range map[int]int{1: 1, 2: 2, 0: 3, -1: 3} {
		t.Run(fmt.Sprint(attempts), func(t *testing.T) {
			t.Parallel()
			s := script(t, refusal(http.StatusServiceUnavailable, "no"))
			if _, err := s.trying(attempts).Stat(t.Context(), path); !errors.Is(err, ports.ErrUnavailable) {
				t.Errorf("err = %v", err)
			}
			if got, _ := s.requests(); len(got) != want {
				t.Errorf("max_attempts: %d made %d attempts, want %d", attempts, len(got), want)
			}
		})
	}
}

// Listing the rights on every file needs a permission that storelet is not to
// be given.
func TestAListingAsksForNoRights(t *testing.T) {
	s := script(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"items":[`+object+`]}`)
	})
	page, err := s.backend().List(t.Context(), ports.ListInput{Prefix: "b/", Limit: 10})
	if err != nil || len(page.Blobs) != 1 || page.Blobs[0].Path != path {
		t.Fatalf("List = %+v, %v", page, err)
	}
	if got, _ := s.requests(); got[0].URL.Query().Get("projection") != "noAcl" {
		t.Errorf("it asked for %s", got[0].URL)
	}
}

// The SDK sets 8 MiB aside for an upload unless it is told that less will do.
func TestASmallFileTakesLittleMemory(t *testing.T) {
	s := script(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, object)
	})
	b := s.backend()
	if err := put(t.Context(), b, false); err != nil { // which also makes what is made once
		t.Fatal(err)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range 5 {
		if err := put(t.Context(), b, false); err != nil {
			t.Fatal(err)
		}
	}
	runtime.ReadMemStats(&after)
	if each := (after.TotalAlloc - before.TotalAlloc) / 5; each > 2<<20 {
		t.Errorf("a file of %d bytes takes %d bytes of memory", len(testkit.PNG), each)
	}
}

// A large one goes in pieces, one of which is in memory at a time.
func TestALargeFileGoesInPieces(t *testing.T) {
	const size = 17 << 20
	var s *scripted
	s = script(t, func(w http.ResponseWriter, r *http.Request) {
		switch at := r.Header.Get("Content-Range"); {
		case at == "":
			w.Header().Set("Location", s.url+"/the-rest")
		case strings.HasSuffix(at, "/*"):
			w.Header().Set("X-Http-Status-Code-Override", "308") // which is how Google says "go on"
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, object)
		}
	})
	for _, said := range []int64{size, -1} {
		in := ports.PutInput{Path: path, Body: io.LimitReader(rand.Reader, size), Size: said, MediaType: png}
		if _, err := s.backend().Put(t.Context(), in); err != nil {
			t.Fatal(err)
		}
	}
	var pieces []int
	reqs, bodies := s.requests()
	for i, r := range reqs {
		if r.Header.Get("Content-Range") != "" {
			pieces = append(pieces, len(bodies[i]))
		}
	}
	if !slices.Equal(pieces, []int{8 << 20, 8 << 20, 1 << 20, 8 << 20, 8 << 20, 1 << 20}) {
		t.Errorf("the pieces have %v bytes", pieces)
	}
}

// Metadata comes back from a read as HTTP headers, whose names have no case.
func TestGetFindsTheMarker(t *testing.T) {
	s := script(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("x-goog-meta-storelet-marker", "id1")
		w.Header().Set("x-goog-generation", "77")
		w.Header().Set("Content-Type", "image/png")
		_, _ = io.WriteString(w, "hello")
	})
	b, body, err := s.backend().Get(t.Context(), path, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = body.Close()
	if b.Marker != "id1" || b.ETag != etag("77") || b.Size != 5 || b.MediaType != png {
		t.Errorf("Get = %+v", b)
	}
}

func TestGetOfAFileThatAppearsMeanwhile(t *testing.T) {
	s := script(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/storage/v1/") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, object)
	})
	if _, body, err := s.backend().Get(t.Context(), path, nil); !errors.Is(err, ports.ErrNotFound) || body != nil {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
}

func TestPromote(t *testing.T) {
	in := ports.PromoteInput{From: domain.RawPath("_pending/storelet-id1"), To: path, ETag: etag("41"), Size: 5, MediaType: png, Marker: "id1", OnlyIfNew: true}
	s := script(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"done":true,"resource":`+strings.Replace(object, "{", `{"metadata":{"storelet-marker":"id1"},`, 1)+`}`)
	})
	got, err := s.backend().Promote(t.Context(), in)
	want := domain.Blob{Path: path, Attrs: domain.Attrs{Size: 5, MediaType: png, ETag: etag("77"), ModifiedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), Marker: "id1"}}
	if err != nil || got != want {
		t.Errorf("Promote = %+v, %v\n   want %+v", got, err, want)
	}
	requests, bodies := s.requests()
	q := requests[0].URL.Query()
	if q.Get("sourceGeneration") != "41" || q.Get("ifGenerationMatch") != "0" {
		t.Errorf("the copy's conditions: %s", requests[0].URL.RawQuery)
	}
	if !strings.Contains(bodies[0], `"contentType":"image/png"`) || !strings.Contains(bodies[0], `"storelet-marker":"id1"`) {
		t.Errorf("the copy's settings: %s", bodies[0])
	}
	if last := requests[len(requests)-1]; last.Method != http.MethodDelete || !strings.HasSuffix(last.URL.Path, "/o/p/_pending/storelet-id1") {
		t.Errorf("the pending file was not deleted: %s %s", last.Method, last.URL)
	}

	// The version that was checked is gone, and another is in its place.
	s = script(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			refusal(http.StatusNotFound, noObject)(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, object)
	})
	if _, err := s.backend().Promote(t.Context(), in); !errors.Is(err, ports.ErrChanged) {
		t.Errorf("a file that was swapped: %v", err)
	}
	in.ETag = etag("not a generation")
	if _, err := s.backend().Promote(t.Context(), in); !errors.Is(err, ports.ErrChanged) {
		t.Errorf("a version this backend never gave out: %v", err)
	}
	if _, err := script(t, refusal(http.StatusNotFound, noObject)).backend().Promote(t.Context(), in); !errors.Is(err, ports.ErrNotFound) {
		t.Errorf("such a version of a file that is not there: %v", err)
	}
}

func TestSignedRequests(t *testing.T) {
	b, err := gcs.New(t.Context(), gcs.Config{Bucket: "media", Prefix: "p", Credentials: testkit.GoogleKey(t)}, httpClient(t))
	if err != nil {
		t.Fatal(err)
	}
	in := ports.SignUploadInput{Path: domain.RawPath("_pending/storelet-x"), MediaType: png, Size: 10, ExpiresAt: time.Now().Add(10 * time.Minute)}
	req, err := b.SignUpload(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(req.URL)
	if err != nil || u.Scheme != "https" || u.Host != "storage.googleapis.com" || u.Path != "/media/p/_pending/storelet-x" {
		t.Errorf("url = %s", req.URL)
	}
	if signed := u.Query().Get("X-Goog-SignedHeaders"); signed != "content-type;host;x-goog-content-length-range" {
		t.Errorf("signed headers = %q; the size and type must be among them", signed)
	}
	if req.Method != http.MethodPut || len(req.Headers) != 2 || req.Headers["Content-Type"] != "image/png" || req.Headers["X-Goog-Content-Length-Range"] != "10,10" {
		t.Errorf("req = %+v", req)
	}
	link, err := b.SignDownload(t.Context(), path, time.Now().Add(5*time.Minute))
	if err != nil || !strings.HasPrefix(link, "https://storage.googleapis.com/media/p/b/a.png?") || !strings.Contains(link, "X-Goog-Signature=") {
		t.Errorf("link = %s, %v", link, err)
	}
	if _, err := b.SignDownload(t.Context(), path, time.Now().Add(30*24*time.Hour)); !errors.Is(err, ports.ErrUnavailable) {
		t.Errorf("longer than Google allows: %v", err)
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := b.SignUpload(cancelled, in); !errors.Is(err, context.Canceled) {
		t.Errorf("a cancelled SignUpload: %v", err)
	}
}

func TestLocations(t *testing.T) {
	if got := (gcs.Config{Bucket: "media"}).Location(); got != "gcs:media" {
		t.Error(got)
	}
	if got := (gcs.Config{Bucket: "media", Prefix: "/a b/"}).Location(); got != "gcs:media/a b" {
		t.Error(got)
	}
}

func TestConfigMistakes(t *testing.T) {
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "/not/there")
	good := gcs.Config{Bucket: "media", Credentials: testkit.GoogleKey(t)}
	for says, change := range map[string]func(*gcs.Config){
		"bucket":                  func(c *gcs.Config) { c.Bucket = "" },
		"prefix":                  func(c *gcs.Config) { c.Prefix = "../x" },
		"credentials":             func(c *gcs.Config) { c.Credentials = "{" },
		"credentials: ":           func(c *gcs.Config) { c.Credentials = `{"type":"nonsense"}` },
		"Google credentials here": func(c *gcs.Config) { c.Credentials = "" },
	} {
		c := good
		change(&c)
		if _, err := gcs.New(t.Context(), c, httpClient(t)); err == nil || !strings.Contains(err.Error(), says) {
			t.Errorf("%s: err = %v", says, err)
		}
	}
	// All that is wrong is said in one go.
	_, err := gcs.New(t.Context(), gcs.Config{Prefix: "../x", Credentials: "{"}, httpClient(t))
	for _, says := range []string{"bucket is", "prefix: ", "credentials is"} {
		if err == nil || !strings.Contains(err.Error(), says) {
			t.Errorf("nothing about %q in: %v", says, err)
		}
	}
}
