package azure_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blockblob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/container"
	"go.uber.org/goleak"

	"github.com/IbiliAze/storelet/internal/adapters/driven/azure"
	"github.com/IbiliAze/storelet/internal/domain"
	"github.com/IbiliAze/storelet/internal/ports"
	"github.com/IbiliAze/storelet/internal/testkit"
	"github.com/IbiliAze/storelet/test/conformance"
	"github.com/IbiliAze/storelet/test/servers"
)

// Azure is told times in UTC, by machines that may keep another.
func TestMain(m *testing.M) {
	time.Local = time.FixedZone("elsewhere", 3*60*60)
	goleak.VerifyTestMain(m)
}

// The emulator's own account. Its key is in Microsoft's documentation.
const (
	devAccount = "devstoreaccount1"
	devKey     = "Eby8vdM02xNOcqFlqUwJPLlmEtlCDXJ1OUzFT50uSRZ6IFsuFq2UVErCz4I6tq/K1SZFPTOtr/KBHBeksoGMGw=="
)

func httpClient(t *testing.T) *http.Client {
	t.Helper()
	transport := &http.Transport{}
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Transport: transport}
}

func TestConformance(t *testing.T) {
	endpoint := servers.Need(t, "STORELET_TEST_AZURE_ENDPOINT") // such as http://127.0.0.1:10000/devstoreaccount1
	name := "storelet-" + strings.ToLower(rand.Text()[:12])
	hc := httpClient(t)
	t.Cleanup(http.DefaultClient.CloseIdleConnections)
	key, err := container.NewSharedKeyCredential(devAccount, devKey)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := container.NewClientWithSharedKeyCredential(endpoint+"/"+name, key, &container.ClientOptions{ClientOptions: azcore.ClientOptions{Transport: hc}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Create(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	backend, err := azure.New(azure.Config{Account: devAccount, Container: name, Prefix: "a folder", AccountKey: devKey, Endpoint: endpoint}, hc)
	if err != nil {
		t.Fatal(err)
	}
	conformance.Run(t, conformance.Subject{
		Backend: backend, Large: 20 << 20,
		Provider: conformance.Enforces{Expiry: true}, // Azure signs neither the type nor the size
		Plant: func(t *testing.T, path string, data []byte, mediaType string) {
			_, err := raw.NewBlockBlobClient("a folder/"+path).UploadBuffer(t.Context(), data, &blockblob.UploadBufferOptions{HTTPHeaders: &blob.HTTPHeaders{BlobContentType: &mediaType}})
			if err != nil {
				t.Fatal(err)
			}
		},
	})
}

// scripted is a server that says what a test tells it to.
type scripted struct {
	t      *testing.T
	server *httptest.Server

	mu   sync.Mutex
	seen []request
}

type request struct {
	*http.Request
	start []byte // of its body
	size  int64
}

func (s *scripted) requests() []request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.seen)
}

func script(t *testing.T, answer http.HandlerFunc) *scripted {
	t.Helper()
	s := &scripted{t: t}
	s.server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start, _ := io.ReadAll(io.LimitReader(r.Body, 1<<10))
		rest, _ := io.Copy(io.Discard, r.Body)
		s.mu.Lock()
		s.seen = append(s.seen, request{r, start, int64(len(start)) + rest})
		s.mu.Unlock()
		answer(w, r)
	}))
	t.Cleanup(s.server.Close)
	return s
}

func (s *scripted) config() azure.Config {
	return azure.Config{Account: "acc", Container: "media", Prefix: "p", AccountKey: base64.StdEncoding.EncodeToString([]byte("key")), Endpoint: s.server.URL, MaxAttempts: 1}
}

func (s *scripted) backend() *azure.Backend { return s.open(s.config()) }

func (s *scripted) open(c azure.Config) *azure.Backend {
	s.t.Helper()
	b, err := azure.New(c, s.server.Client())
	if err != nil {
		s.t.Fatal(err)
	}
	return b
}

func refusal(status int, code string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("x-ms-error-code", code)
		w.Header().Set("retry-after-ms", "1") // or the SDK takes seconds over each attempt
		w.WriteHeader(status)
	}
}

var (
	path = domain.RawPath("b/a.png")
	png  = testkit.MediaType("image/png")
)

func etag(s string) domain.ETag {
	e, _ := domain.NewETag(s)
	return e
}

func put(ctx context.Context, b *azure.Backend, onlyIfNew bool) error {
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
			return
		}
		w.WriteHeader(http.StatusCreated)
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
		if said := sent[len(sent)-1].Header.Get("X-Ms-Blob-Content-Encoding"); err != nil || said != encoding || put.Encoding != encoding {
			t.Errorf("Put sent %q for %q, and answered %+v, %v", said, encoding, put, err)
		}
	}
}

func TestWhatTheProviderRefuses(t *testing.T) {
	calls := map[string]func(*azure.Backend) error{
		"Put":             func(b *azure.Backend) error { return put(t.Context(), b, false) },
		"Put only if new": func(b *azure.Backend) error { return put(t.Context(), b, true) },
		"Get": func(b *azure.Backend) error {
			_, body, err := b.Get(t.Context(), path, nil)
			if err != nil && body != nil {
				t.Error("an error and a body")
			}
			return err
		},
		"Stat":   func(b *azure.Backend) error { _, err := b.Stat(t.Context(), path); return err },
		"Delete": func(b *azure.Backend) error { return b.Delete(t.Context(), path) },
		"List": func(b *azure.Backend) error {
			_, err := b.List(t.Context(), ports.ListInput{Limit: 1, Cursor: "x"})
			return err
		},
		"List from the start": func(b *azure.Backend) error {
			_, err := b.List(t.Context(), ports.ListInput{Limit: 1})
			return err
		},
		"Promote": func(b *azure.Backend) error {
			_, err := b.Promote(t.Context(), ports.PromoteInput{From: path, To: path, ETag: etag("1"), MediaType: png, OnlyIfNew: true})
			return err
		},
	}
	for _, tc := range []struct {
		call   string
		status int
		code   string
		want   error
	}{
		{"Put", 403, "AuthorizationFailure", ports.ErrUnavailable},
		{"Put", 404, "ContainerNotFound", ports.ErrUnavailable},
		{"Put", 400, "InvalidBlockList", ports.ErrChanged}, // another writer finished first
		{"Put only if new", 409, "BlobAlreadyExists", ports.ErrAlreadyExists},
		{"Put only if new", 412, "ConditionNotMet", ports.ErrAlreadyExists},
		{"Put only if new", 400, "InvalidBlockList", ports.ErrAlreadyExists},
		{"Put only if new", 403, "AuthorizationFailure", ports.ErrUnavailable},
		// Not every 412 is about what storelet asked for.
		{"Put", 412, "LeaseIdMissing", ports.ErrUnavailable},
		{"Put only if new", 412, "LeaseIdMissing", ports.ErrUnavailable},
		{"Promote", 412, "LeaseIdMissing", ports.ErrUnavailable},
		{"Delete", 412, "LeaseIdMissing", ports.ErrUnavailable},
		{"Delete", 409, "SnapshotsPresent", ports.ErrUnavailable},
		{"Get", 404, "BlobNotFound", ports.ErrNotFound},
		{"Get", 404, "ContainerNotFound", ports.ErrUnavailable},
		{"Get", 503, "ServerBusy", ports.ErrUnavailable},
		{"Stat", 404, "BlobNotFound", ports.ErrNotFound},
		{"Stat", 403, "AuthorizationFailure", ports.ErrUnavailable},
		{"Delete", 404, "BlobNotFound", nil},
		{"Delete", 403, "AuthorizationFailure", ports.ErrUnavailable},
		{"List", 400, "OutOfRangeInput", ports.ErrInvalidCursor},
		{"List", 403, "AuthorizationFailure", ports.ErrUnavailable},
		{"List from the start", 400, "OutOfRangeInput", ports.ErrUnavailable},
		{"Promote", 404, "CannotVerifyCopySource", ports.ErrNotFound},
		{"Promote", 409, "BlobAlreadyExists", ports.ErrAlreadyExists},
		{"Promote", 412, "SourceConditionNotMet", ports.ErrChanged},
		{"Promote", 412, "ConditionNotMet", ports.ErrChanged},
		{"Promote", 412, "TargetConditionNotMet", ports.ErrChanged},
		{"Promote", 412, "CannotVerifyCopySource", ports.ErrChanged},
		{"Promote", 403, "CannotVerifyCopySource", ports.ErrUnavailable},
	} {
		s := script(t, refusal(tc.status, tc.code))
		err := calls[tc.call](s.backend())
		if !errors.Is(err, tc.want) || tc.want == nil && err != nil {
			t.Errorf("%s answered %d %s: err = %v, want %v", tc.call, tc.status, tc.code, err, tc.want)
		}
		if errors.Is(tc.want, ports.ErrUnavailable) && !strings.Contains(err.Error(), tc.code) {
			t.Errorf("%s: the log would not say %s: %v", tc.call, tc.code, err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := put(ctx, script(t, refusal(500, "InternalError")).backend(), false); !errors.Is(err, context.Canceled) {
		t.Errorf("a cancelled Put: %v", err)
	}
}

func TestAnAnswerThatMakesNoSense(t *testing.T) {
	s := script(t, func(http.ResponseWriter, *http.Request) {}) // and no ETag
	if _, err := s.backend().Stat(t.Context(), path); !errors.Is(err, ports.ErrUnavailable) {
		t.Errorf("Stat with no ETag: %v", err)
	}
	s = script(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "12345") })
	s.server.Client().Transport.(*http.Transport).MaxConnsPerHost = 1 // the second call would wait for ever if the first left its answer open
	limit, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for range 2 {
		if _, body, err := s.backend().Get(limit, path, nil); !errors.Is(err, ports.ErrUnavailable) || body != nil {
			t.Errorf("Get with no ETag: %v", err)
		}
	}
	s = script(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(map[string]int{http.MethodPut: http.StatusCreated, http.MethodDelete: http.StatusAccepted}[r.Method])
	})
	if err := put(t.Context(), s.backend(), false); !errors.Is(err, ports.ErrUnavailable) {
		t.Errorf("Put with no ETag: %v", err)
	}
	if _, err := s.backend().Promote(t.Context(), ports.PromoteInput{From: path, To: path, ETag: etag("1"), MediaType: png}); !errors.Is(err, ports.ErrUnavailable) {
		t.Errorf("Promote with no ETag: %v", err)
	}
}

// A copy takes what is listed for all that there is.
func TestAListingThatIsNone(t *testing.T) {
	const file = `<Blob><Name>p/b/a.png</Name><Properties><Content-Length>5</Content-Length><Etag>0x1</Etag></Properties></Blob>`
	for name, tc := range map[string]struct {
		answer string
		fine   bool
	}{
		"one file":                        {`<EnumerationResults><Blobs>` + file + `</Blobs></EnumerationResults>`, true},
		"one with no ETag":                {`<EnumerationResults><Blobs>` + strings.Replace(file, `<Etag>0x1</Etag>`, "", 1) + `</Blobs></EnumerationResults>`, false},
		"one that is not described":       {`<EnumerationResults><Blobs><Blob><Name>p/b/a.png</Name></Blob></Blobs></EnumerationResults>`, false},
		"a page from the wrong port":      {`<html><body>It works!</body></html>`, false},
		"a good answer that says nothing": {``, false},
	} {
		s := script(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, tc.answer)
		})
		page, err := s.backend().List(t.Context(), ports.ListInput{Limit: 5})
		if tc.fine && (err != nil || len(page.Blobs) != 1) || !tc.fine && !errors.Is(err, ports.ErrUnavailable) {
			t.Errorf("%s: %+v, %v", name, page, err)
		}
	}
}

func TestPromote(t *testing.T) {
	s := script(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"0x2"`)
		w.Header().Set("Last-Modified", "Fri, 02 Jan 2026 03:04:05 GMT")
		w.WriteHeader(map[string]int{http.MethodPut: http.StatusCreated, http.MethodDelete: http.StatusAccepted}[r.Method])
	})
	in := ports.PromoteInput{From: domain.RawPath("_pending/storelet- 1"), To: path, ETag: etag("0x1"), Size: 5, MediaType: png, Marker: "id1", OnlyIfNew: true}
	got, err := s.backend().Promote(t.Context(), in)
	want := domain.Blob{Path: path, Attrs: domain.Attrs{Size: 5, MediaType: png, ETag: etag("0x2"), ModifiedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), Marker: "id1"}}
	if err != nil || got != want {
		t.Errorf("Promote = %+v, %v\n   want %+v", got, err, want)
	}
	requests := s.requests()
	h := requests[0].Header
	for name, value := range map[string]string{
		"X-Ms-Source-If-Match": `"0x1"`, "If-None-Match": "*", "X-Ms-Blob-Content-Type": "image/png", "X-Ms-Meta-Storelet_marker": "id1",
		// Whoever sent the file could give it headers of their own.
		"X-Ms-Copy-Source-Blob-Properties": "false",
	} {
		if h.Get(name) != value {
			t.Errorf("%s = %q, want %q", name, h.Get(name), value)
		}
	}
	if from := h.Get("X-Ms-Copy-Source"); !strings.Contains(from, "storelet-%201?") || !strings.Contains(from, "sig=") {
		t.Errorf("the source = %s; it needs its own signature", from)
	}
	if last := requests[len(requests)-1]; last.Method != http.MethodDelete || last.URL.Path != "/media/p/_pending/storelet- 1" {
		t.Errorf("the pending file was not deleted: %s %s", last.Method, last.URL)
	}
}

// Whoever may create a file may take a snapshot of it too, and Azure deletes
// nothing that has one unless it is told to. An operator's snapshots of a file
// that is in place are another matter: those were made to be kept.
func TestDeletingAFileWithSnapshots(t *testing.T) {
	for p, want := range map[domain.Path]string{domain.PendingPath("x"): "include", path: ""} {
		s := script(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusAccepted) })
		if err := s.backend().Delete(t.Context(), p); err != nil {
			t.Fatal(err)
		}
		if got := s.requests()[0].Header.Get("X-Ms-Delete-Snapshots"); got != want {
			t.Errorf("%s: snapshots %q, want %q", p, got, want)
		}
	}
}

func TestSignedRequests(t *testing.T) {
	c := azure.Config{Account: "acc", Container: "media", Prefix: "p", AccountKey: base64.StdEncoding.EncodeToString([]byte("the-secret"))}
	b, err := azure.New(c, http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	in := ports.SignUploadInput{Path: domain.RawPath("_pending/storelet-x"), MediaType: png, Size: 10, ExpiresAt: time.Now().Add(10 * time.Minute)}
	req, err := b.SignUpload(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(req.URL)
	if err != nil || u.Scheme != "https" || u.Host != "acc.blob.core.windows.net" || u.Path != "/media/p/_pending/storelet-x" {
		t.Errorf("url = %s", req.URL)
	}
	// c alone: whoever holds it can make this file and never replace it.
	if q := u.Query(); q.Get("sp") != "c" || q.Get("spr") != "https" || q.Get("sig") == "" || q.Get("se") != in.ExpiresAt.UTC().Format("2006-01-02T15:04:05Z") {
		t.Errorf("signed for %v", q)
	}
	if req.Method != http.MethodPut || len(req.Headers) != 2 || req.Headers["Content-Type"] != "image/png" || req.Headers["X-Ms-Blob-Type"] != "BlockBlob" {
		t.Errorf("req = %+v", req)
	}
	link, err := b.SignDownload(t.Context(), path, time.Now().Add(5*time.Minute))
	if err != nil || !strings.Contains(link, "sp=r") {
		t.Errorf("link = %s, %v", link, err)
	}
	in.Size = 5000 << 20
	if _, err := b.SignUpload(t.Context(), in); err != nil {
		t.Errorf("as much as one PUT takes: %v", err)
	}
	in.Size++
	if _, err := b.SignUpload(t.Context(), in); !errors.Is(err, domain.ErrTooLarge) || !strings.Contains(err.Error(), "5000 MiB at most") {
		t.Errorf("more than one PUT takes: %v", err)
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	in.Size = 1
	if _, err := b.SignUpload(cancelled, in); !errors.Is(err, context.Canceled) {
		t.Errorf("a cancelled SignUpload: %v", err)
	}
}

type token struct{}

func (token) GetToken(context.Context, policy.TokenRequestOptions) (azcore.AccessToken, error) {
	return azcore.AccessToken{Token: "t", ExpiresOn: time.Now().Add(time.Hour)}, nil
}

// lend is Azure's answer to somebody who asks for a key to sign with.
func lend(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/xml")
	_, _ = io.WriteString(w, `<UserDelegationKey><SignedOid>o</SignedOid><SignedTid>t</SignedTid><SignedStart>2026-01-01T00:00:00Z</SignedStart><SignedExpiry>2036-01-01T00:00:00Z</SignedExpiry><SignedService>b</SignedService><SignedVersion>2020-02-10</SignedVersion><Value>a2V5</Value></UserDelegationKey>`)
}

// With no account key storelet acts as the machine it runs on, and signs with a
// key Azure lends it for a day.
func TestWithoutAnAccountKey(t *testing.T) {
	var refuse atomic.Bool
	s := script(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer t" {
			t.Errorf("%s %s with %q", r.Method, r.URL, r.Header.Get("Authorization"))
		}
		switch {
		case refuse.Load():
			refusal(http.StatusForbidden, "AuthorizationPermissionMismatch")(w, r)
		case r.Method == http.MethodHead:
			w.Header().Set("ETag", `"0x1"`)
		default:
			lend(w)
		}
	})
	c := s.config()
	c.AccountKey, c.Credential = "", token{}
	b := s.open(c)
	if _, err := b.Stat(t.Context(), path); err != nil {
		t.Errorf("Stat: %v", err)
	}
	for range 3 {
		link, err := b.SignDownload(t.Context(), path, time.Now().Add(5*time.Minute))
		if err != nil || !strings.Contains(link, "skoid=o") {
			t.Fatalf("link = %s, %v", link, err)
		}
	}
	if n := len(s.requests()); n != 2 {
		t.Errorf("%d requests, want one to look and one for a key", n)
	}

	refuse.Store(true)
	b = s.open(c)
	if _, err := b.SignDownload(t.Context(), path, time.Now().Add(5*time.Minute)); !errors.Is(err, ports.ErrUnavailable) {
		t.Errorf("SignDownload with no key to be had: %v", err)
	}
	before := len(s.requests())
	if _, err := b.Promote(t.Context(), ports.PromoteInput{From: path, To: path, ETag: etag("1"), MediaType: png}); !errors.Is(err, ports.ErrUnavailable) {
		t.Errorf("Promote with no key to be had: %v", err)
	}
	if n := len(s.requests()) - before; n != 1 {
		t.Errorf("Promote made %d requests; without a key it can only ask for one", n)
	}
}

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Signing in is a call to somebody else's server too. Azure's SDK would make it
// with a client of its own, without the limits that ours has.
func TestSigningInGoesThroughOurClient(t *testing.T) {
	const signIn = "https://login.microsoftonline.com/example-tenant"
	for name, value := range map[string]string{
		"AZURE_TOKEN_CREDENTIALS": "EnvironmentCredential", "AZURE_TENANT_ID": "example-tenant", "AZURE_CLIENT_ID": "example-client", "AZURE_CLIENT_SECRET": "example-secret",
	} {
		t.Setenv(name, value)
	}
	hc := &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
		res := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Request: r}
		body := ""
		switch {
		case r.URL.Host == "acc.blob.core.windows.net":
			if got := r.Header.Get("Authorization"); got != "Bearer from-azure" {
				t.Errorf("%s %s with %q", r.Method, r.URL, got)
			}
			res.Header.Set("ETag", `"0x1"`)
		case strings.HasSuffix(r.URL.Path, "/token"):
			body = `{"token_type":"Bearer","expires_in":3600,"access_token":"from-azure"}`
		default: // where to go for that
			body = fmt.Sprintf(`{"tenant_discovery_endpoint":%q,"issuer":%q,"authorization_endpoint":%q,"token_endpoint":%q}`,
				signIn+"/v2.0/.well-known/openid-configuration", signIn+"/v2.0", signIn+"/oauth2/v2.0/authorize", signIn+"/oauth2/v2.0/token")
		}
		res.Body = io.NopCloser(strings.NewReader(body))
		return res, nil
	})}
	b, err := azure.New(azure.Config{Account: "acc", Container: "media", MaxAttempts: 1}, hc)
	if err != nil {
		t.Fatal(err)
	}
	limit, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if got, err := b.Stat(limit, path); err != nil || got.ETag != etag("0x1") {
		t.Errorf("Stat = %+v, %v", got, err)
	}
}

// Links are made for many callers at once. Those who come while the key is being
// fetched wait for it, and do not ask for one each.
func TestManySignWithOneLentKey(t *testing.T) {
	s := script(t, func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(50 * time.Millisecond) // for the others to ask too, if they do not wait
		lend(w)
	})
	c := s.config()
	c.AccountKey, c.Credential = "", token{}
	b := s.open(c)
	var all sync.WaitGroup
	for range 8 {
		all.Go(func() {
			if link, err := b.SignDownload(t.Context(), path, time.Now().Add(5*time.Minute)); err != nil || !strings.Contains(link, "skoid=o") {
				t.Errorf("link = %s, %v", link, err)
			}
		})
	}
	all.Wait()
	if n := len(s.requests()); n != 1 {
		t.Errorf("%d keys were asked for, want one", n)
	}
}

// Azure's clock may be a little behind, and a key that begins later than now is
// no use yet.
func TestTheTimesOfALentKey(t *testing.T) {
	s := script(t, func(w http.ResponseWriter, _ *http.Request) { lend(w) })
	c := s.config()
	c.AccountKey, c.Credential = "", token{}
	from := time.Now().Truncate(time.Second)
	if _, err := s.open(c).SignDownload(t.Context(), path, from.Add(5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	to := time.Now()
	var asked struct{ Start, Expiry time.Time }
	if err := xml.Unmarshal(s.requests()[0].start, &asked); err != nil {
		t.Fatal(err)
	}
	between := func(at time.Time, after time.Duration) bool {
		return !at.Before(from.Add(after)) && !at.After(to.Add(after))
	}
	if !between(asked.Start, -5*time.Minute) || !between(asked.Expiry, 24*time.Hour) {
		t.Errorf("at %s a key was asked for from %s to %s", to.UTC(), asked.Start, asked.Expiry)
	}
}

// A lent key has to outlast what is signed with it.
func TestALentKeyIsReplacedInTime(t *testing.T) {
	s := script(t, func(w http.ResponseWriter, _ *http.Request) { lend(w) })
	c := s.config()
	c.AccountKey, c.Credential = "", token{}
	b := s.open(c)
	for _, tc := range []struct {
		lasts time.Duration
		keys  int
	}{{time.Hour, 1}, {23 * time.Hour, 1}, {25 * time.Hour, 2}} {
		if _, err := b.SignDownload(t.Context(), path, time.Now().Add(tc.lasts)); err != nil {
			t.Fatal(err)
		}
		if n := len(s.requests()); n != tc.keys {
			t.Errorf("after a link that lasts %s: %d keys, want %d", tc.lasts, n, tc.keys)
		}
	}
}

func TestHowOftenACallIsTried(t *testing.T) {
	for attempts, want := range map[int]int{1: 1, 2: 2, 5: 5, 0: 3, -1: 3} {
		t.Run(strconv.Itoa(attempts), func(t *testing.T) {
			s := script(t, refusal(http.StatusServiceUnavailable, "ServerBusy"))
			c := s.config()
			c.MaxAttempts = attempts
			if _, err := s.open(c).Stat(t.Context(), path); !errors.Is(err, ports.ErrUnavailable) {
				t.Errorf("err = %v", err)
			}
			if n := len(s.requests()); n != want {
				t.Errorf("max_attempts: %d made %d attempts, want %d", attempts, n, want)
			}
		})
	}
}

// A streamed upload is held in memory a block at a time.
func TestAStreamGoesInBlocks(t *testing.T) {
	s := script(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("ETag", `"0x1"`)
		w.WriteHeader(http.StatusCreated)
	})
	const size = 17 << 20
	in := ports.PutInput{Path: path, Body: io.LimitReader(rand.Reader, size), Size: -1, MediaType: png}
	if got, err := s.backend().Put(t.Context(), in); err != nil || got.Size != size {
		t.Fatalf("Put = %+v, %v", got, err)
	}
	var blocks []int64
	for _, r := range s.requests() {
		if r.URL.Query().Get("comp") == "block" {
			blocks = append(blocks, r.size)
		}
	}
	slices.Sort(blocks)
	if !slices.Equal(blocks, []int64{1 << 20, 8 << 20, 8 << 20}) {
		t.Errorf("the blocks have %v bytes", blocks)
	}
}

func TestLocations(t *testing.T) {
	for _, tc := range []struct {
		c    azure.Config
		want string
	}{
		{azure.Config{Account: "acc", Container: "media"}, "azure:acc.blob.core.windows.net/media"},
		{azure.Config{Account: "acc", Container: "media", Prefix: "/a b/"}, "azure:acc.blob.core.windows.net/media/a b"},
		{azure.Config{Account: "acc", Container: "media", Endpoint: "https://ACC.blob.core.windows.net/"}, "azure:acc.blob.core.windows.net/media"},
		{azure.Config{Account: "dev", Container: "media", Endpoint: "http://localhost:10000/Dev"}, "azure:localhost:10000/dev/media"},
		// The port that goes without saying is no other place, and nor is one more slash.
		{azure.Config{Account: "acc", Container: "media", Endpoint: "https://acc.blob.core.windows.net:443//"}, "azure:acc.blob.core.windows.net/media"},
		{azure.Config{Account: "dev", Container: "media", Endpoint: "http://localhost:80/dev/"}, "azure:localhost/dev/media"},
		{azure.Config{Account: "acc", Container: "media", Endpoint: "://"}, "azure:/media"}, // which New refuses
	} {
		if got := tc.c.Location(); got != tc.want {
			t.Errorf("got %s, want %s", got, tc.want)
		}
	}
}

func TestConfigMistakes(t *testing.T) {
	good := azure.Config{Account: "acc", Container: "media", AccountKey: devKey}
	for _, tc := range []struct {
		says   string
		change func(*azure.Config)
	}{
		{"account is", func(c *azure.Config) { c.Account = "" }},
		{"container", func(c *azure.Config) { c.Container = "" }},
		{"prefix", func(c *azure.Config) { c.Prefix = "../x" }},
		{"account_key", func(c *azure.Config) { c.AccountKey = "not base64!" }},
		{"endpoint", func(c *azure.Config) { c.Endpoint = "localhost:10000" }},
		{"endpoint", func(c *azure.Config) { c.Endpoint = "https://" }},
		{"endpoint", func(c *azure.Config) { c.Endpoint = "ftp://acc.example.com" }},
		{"endpoint", func(c *azure.Config) { c.Endpoint = "https://acc.example.com:port" }},
	} {
		c := good
		tc.change(&c)
		if _, err := azure.New(c, http.DefaultClient); err == nil || !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: err = %v", tc.says, err)
		}
	}
	// All that is wrong is said in one go.
	_, err := azure.New(azure.Config{Prefix: "../x", Endpoint: "localhost:10000", AccountKey: "not base64!"}, http.DefaultClient)
	for _, says := range []string{"account is", "container is", "prefix: ", "endpoint must", "account_key is"} {
		if err == nil || !strings.Contains(err.Error(), says) {
			t.Errorf("nothing about %q in: %v", says, err)
		}
	}
	// A key with a slip in it is still most of a key.
	if strings.Contains(fmt.Sprint(err), "not base64!") {
		t.Errorf("the key is in the error: %v", err)
	}
	good.AccountKey = ""
	if _, err := azure.New(good, http.DefaultClient); err != nil {
		t.Errorf("no key, so the machine's own identity: %v", err)
	}
	t.Setenv("AZURE_TOKEN_CREDENTIALS", "none of Azure's words for it")
	if _, err := azure.New(good, http.DefaultClient); err == nil || !strings.Contains(err.Error(), "account_key") || !strings.Contains(err.Error(), "AZURE_TOKEN_CREDENTIALS") {
		t.Errorf("no key, and a setting of Azure's that makes no sense: %v", err)
	}
}
