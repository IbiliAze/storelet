package httpapi_test

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/IbiliAze/storelet/internal/adapters/driving/httpapi"
	"github.com/IbiliAze/storelet/internal/app"
	"github.com/IbiliAze/storelet/internal/domain"
	"github.com/IbiliAze/storelet/internal/ports"
	"github.com/IbiliAze/storelet/internal/testkit"
)

type object struct {
	Bucket, Key string
	Size        int64
	ContentType string `json:"content_type"`
	ETag        string
	ModifiedAt  time.Time `json:"modified_at"`
}

func TestAFileGoesInAndComesOut(t *testing.T) {
	s := newSite(t)
	r := s.put("/v1/buckets/receipts/objects/u/42/May.pdf", testkit.PDF, "Content-Type: application/pdf")
	o := decode[object](t, r)
	if o.Bucket != "receipts" || o.Key != "u/42/May.pdf" || o.Size != int64(len(testkit.PDF)) || o.ContentType != "application/pdf" || !o.ModifiedAt.Equal(s.clock.Now()) {
		t.Errorf("object = %+v", o)
	}
	if r.Header.Get("ETag") != `"`+o.ETag+`"` {
		t.Errorf("ETag header %s, body %s", r.Header.Get("ETag"), o.ETag)
	}

	for _, method := range []string{http.MethodGet, http.MethodHead} {
		got := s.do(s.web, method, "/v1/buckets/receipts/objects/u/42/May.pdf", nil)
		got.want(t, http.StatusOK)
		if want := testkit.PDF; method == http.MethodGet && !bytes.Equal(got.body, want) || method == http.MethodHead && len(got.body) != 0 {
			t.Errorf("%s: %d bytes", method, len(got.body))
		}
		for name, want := range map[string]string{
			"Content-Type": "application/pdf", "Content-Length": fmt.Sprint(len(testkit.PDF)), "ETag": `"` + o.ETag + `"`,
			"Last-Modified": s.clock.Now().UTC().Format(http.TimeFormat), "Cache-Control": "private, no-cache", "Accept-Ranges": "bytes",
			"X-Content-Type-Options": "nosniff", "Content-Disposition": "",
		} {
			if got.Header.Get(name) != want {
				t.Errorf("%s: %s = %q, want %q", method, name, got.Header.Get(name), want)
			}
		}
	}

	for range 2 {
		s.do(s.web, http.MethodDelete, "/v1/buckets/receipts/objects/u/42/May.pdf", nil).want(t, http.StatusNoContent)
	}
	s.do(s.web, http.MethodGet, "/v1/buckets/receipts/objects/u/42/May.pdf", nil).wantProblem(t, http.StatusNotFound, "not_found")
	if r := s.do(s.web, http.MethodHead, "/v1/buckets/receipts/objects/u/42/May.pdf", nil); r.StatusCode != http.StatusNotFound || len(r.body) != 0 {
		t.Errorf("HEAD of nothing: %d %s", r.StatusCode, r.body)
	}
}

func TestPartsOfAFile(t *testing.T) {
	s := newSite(t)
	const path = "/v1/buckets/avatars/objects/a.png"
	etag := s.put(path, testkit.PNG).Header.Get("ETag")
	size := len(testkit.PNG)

	r := s.do("", http.MethodGet, path, nil, "Range: bytes=8-15")
	r.want(t, http.StatusPartialContent)
	if !bytes.Equal(r.body, testkit.PNG[8:16]) || r.Header.Get("Content-Range") != fmt.Sprintf("bytes 8-15/%d", size) || r.Header.Get("Content-Length") != "8" {
		t.Errorf("%v %q", r.Header, r.body)
	}
	s.do("", http.MethodGet, path, nil, "Range: bytes=8-15", `If-Range: "older"`).want(t, http.StatusOK)
	s.do("", http.MethodGet, path, nil, "Range: pages=1").want(t, http.StatusOK)

	r = s.do("", http.MethodGet, path, nil, "Range: bytes=999999-")
	r.wantProblem(t, http.StatusRequestedRangeNotSatisfiable, "range_not_satisfiable")
	if r.Header.Get("Content-Range") != fmt.Sprintf("bytes */%d", size) {
		t.Errorf("Content-Range = %q", r.Header.Get("Content-Range"))
	}

	r = s.do("", http.MethodGet, path, nil, "If-None-Match: "+etag)
	r.want(t, http.StatusNotModified)
	if r.Header.Get("ETag") != etag || r.Header.Get("Cache-Control") != "public, max-age=300" || len(r.body) != 0 {
		t.Errorf("304 with %v", r.Header)
	}
}

func TestOnlyIfNew(t *testing.T) {
	s := newSite(t)
	const path = "/v1/buckets/avatars/objects/a.png"
	s.put(path, testkit.PNG, "If-None-Match: *")
	s.do(s.web, http.MethodPut, path, bytes.NewReader(testkit.PNG), "If-None-Match: *").wantProblem(t, http.StatusPreconditionFailed, "already_exists")
	// A condition storelet does not support must not be passed over in silence.
	s.do(s.web, http.MethodPut, path, bytes.NewReader(testkit.PNG), `If-None-Match: "abc"`).
		wantProblem(t, http.StatusBadRequest, "invalid_request").says(t, "the only condition a PUT takes is If-None-Match: *")
	// To ignore a condition would be to overwrite or delete what the caller
	// wanted left alone.
	for _, condition := range []string{`If-Match: "abc"`, "If-Match: ", "If-Unmodified-Since: Fri, 02 Jan 2026 03:04:05 GMT"} {
		name, _, _ := strings.Cut(condition, ":")
		s.do(s.web, http.MethodPut, path, bytes.NewReader(testkit.PNG), condition).
			wantProblem(t, http.StatusBadRequest, "invalid_request").says(t, "a PUT cannot depend on "+name)
		s.do(s.web, http.MethodDelete, path, nil, condition).
			wantProblem(t, http.StatusBadRequest, "invalid_request").says(t, "a DELETE cannot depend on "+name)
	}
	s.do(s.web, http.MethodDelete, path, nil, "If-None-Match: *").
		wantProblem(t, http.StatusBadRequest, "invalid_request").says(t, "a DELETE cannot depend on If-None-Match")
	s.do("", http.MethodGet, path, nil).want(t, http.StatusOK)
}

func TestAFileOfUnknownLength(t *testing.T) {
	s := newSite(t)
	r := s.do(s.web, http.MethodPut, "/v1/buckets/avatars/objects/a.png", io.MultiReader(bytes.NewReader(testkit.PNG)))
	r.want(t, http.StatusOK)
	r = s.do(s.web, http.MethodPut, "/v1/buckets/avatars/objects/b.png", io.MultiReader(bytes.NewReader(testkit.PNG), bytes.NewReader(make([]byte, maxBytes))))
	r.wantProblem(t, http.StatusRequestEntityTooLarge, "too_large").says(t, fmt.Sprintf("the limit is %d bytes", maxBytes))
	s.do(s.web, http.MethodPut, "/v1/buckets/avatars/objects/c.png", http.NoBody).wantProblem(t, http.StatusBadRequest, "empty_file")
}

// Browsers learn new tricks, so a type that nobody has thought about is shown
// where script cannot run. The ones that need no such care go without, since a
// browser's PDF viewer will not open under it.
func TestOnlyHarmlessTypesGoWithoutASandbox(t *testing.T) {
	s := newSite(t)
	for name, tc := range map[string]struct {
		data []byte
		as   string
		held bool
	}{
		"a picture":           {testkit.PNG, "image/png", false},
		"a document":          {testkit.PDF, "application/pdf", false},
		"text":                {[]byte("just some words"), "text/plain", false},
		"text of a new kind":  {[]byte("just some words"), "text/x-news", true},
		"bytes of some other": {testkit.Program, "application/octet-stream", true},
	} {
		s.put("/v1/buckets/receipts/objects/u/x", tc.data, "Content-Type: "+tc.as)
		h := s.do(s.web, http.MethodGet, "/v1/buckets/receipts/objects/u/x", nil).Header
		policy := ""
		if tc.held {
			policy = "default-src 'none'; sandbox"
		}
		if h.Get("Content-Security-Policy") != policy || h.Get("Content-Disposition") != "" || h.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s: %v", name, h)
		}
	}
}

// A file that something else stored compressed goes out as it is, and says so.
func TestAFileThatWasStoredCompressed(t *testing.T) {
	s := newSite(t)
	packed := []byte("not really gzip, and nobody here should look")
	in := ports.PutInput{Path: domain.RawPath("receipts/u/page.txt"), Body: bytes.NewReader(packed), Size: int64(len(packed)), MediaType: testkit.MediaType("text/plain"), Encoding: "gzip"}
	if _, err := s.backend.Put(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	for method, ranges := range map[string]string{http.MethodGet: "", http.MethodHead: "", "GET part": "bytes=4-9"} {
		method, _, _ = strings.Cut(method, " ")
		r := s.do(s.web, method, "/v1/buckets/receipts/objects/u/page.txt", nil, "Range: "+ranges, "Accept-Encoding: identity")
		want := packed
		if ranges != "" {
			want = packed[4:10]
		}
		if r.Header.Get("Content-Encoding") != "gzip" || r.ContentLength != int64(len(want)) || method == http.MethodGet && !bytes.Equal(r.body, want) {
			t.Errorf("%s %s: %v %q", method, ranges, r.Header, r.body)
		}
	}
	s.put("/v1/buckets/receipts/objects/u/page.txt", []byte("just some words"))
	if h := s.do(s.web, http.MethodGet, "/v1/buckets/receipts/objects/u/page.txt", nil).Header; h.Values("Content-Encoding") != nil {
		t.Errorf("one that is not compressed: %v", h)
	}
}

func TestARiskyFileIsOnlyEverADownload(t *testing.T) {
	s := newSite(t)
	page := []byte("<script>alert(1)</script>")
	for bucket, key := range map[string]string{"receipts": s.web, "media": ""} { // media redirects everything else
		path := "/v1/buckets/" + bucket + "/objects/u/page.html"
		s.put(path, page, "Content-Type: text/html")
		r := s.do(key, http.MethodGet, path, nil)
		r.want(t, http.StatusOK)
		if r.Header.Get("Content-Disposition") != "attachment" || r.Header.Get("X-Content-Type-Options") != "nosniff" ||
			r.Header.Get("Content-Security-Policy") != "default-src 'none'; sandbox" {
			t.Errorf("%s: %v", bucket, r.Header)
		}
	}
	s.do(s.web, http.MethodPut, "/v1/buckets/avatars/objects/a.png", bytes.NewReader(testkit.Program), "Content-Type: image/png").
		wantProblem(t, http.StatusUnsupportedMediaType, "type_mismatch")
}

func TestARedirectBucket(t *testing.T) {
	s := newSite(t)
	s.put("/v1/buckets/media/objects/a.png", testkit.PNG)
	r := s.do("", http.MethodGet, "/v1/buckets/media/objects/a.png", nil)
	r.want(t, http.StatusFound)
	if !strings.HasPrefix(r.Header.Get("Location"), "https://memory.invalid/media/a.png?expires=") || r.Header.Get("Cache-Control") != "no-store" || len(r.body) != 0 {
		t.Errorf("%v %q", r.Header, r.body)
	}
	s.do("", http.MethodHead, "/v1/buckets/media/objects/a.png", nil).want(t, http.StatusOK)
}

func TestListing(t *testing.T) {
	s := newSite(t)
	for i := range 5 {
		s.put(fmt.Sprintf("/v1/buckets/receipts/objects/u/%d.pdf", i), testkit.PDF)
	}
	type page struct {
		Objects []object
		Next    string `json:"next_cursor"`
	}
	var keys []string
	for cursor := ""; ; {
		p := decode[page](t, s.do(s.web, http.MethodGet, "/v1/buckets/receipts/objects?prefix=u/&limit=2&cursor="+cursor, nil))
		for _, o := range p.Objects {
			keys = append(keys, o.Key)
		}
		if cursor = p.Next; cursor == "" {
			break
		}
	}
	if want := []string{"u/0.pdf", "u/1.pdf", "u/2.pdf", "u/3.pdf", "u/4.pdf"}; !slices.Equal(keys, want) {
		t.Errorf("keys = %v", keys)
	}
	if r := s.do(s.web, http.MethodGet, "/v1/buckets/receipts/objects?prefix=none/", nil); strings.TrimSpace(string(r.body)) != `{"objects":[]}` {
		t.Errorf("an empty list: %s", r.body)
	}
	for query, code := range map[string]string{
		"limit=0": "invalid_limit", "limit=x": "invalid_limit", "limit=1001": "invalid_limit", "limit=-1": "invalid_limit",
		"prefix=../": "invalid_prefix", "cursor=zz": "invalid_cursor",
	} {
		p := s.do(s.web, http.MethodGet, "/v1/buckets/receipts/objects?"+query, nil).wantProblem(t, http.StatusBadRequest, code)
		if code == "invalid_limit" {
			p.says(t, "use 1 to 1000")
		}
	}
}

type started struct {
	Request struct {
		Method, URL string
		Headers     map[string]string
	}
	Ticket    string
	ExpiresAt time.Time `json:"expires_at"`
}

func TestASignedUpload(t *testing.T) {
	s := newSite(t)
	r := s.post(s.web, "/v1/buckets/avatars/uploads", map[string]any{"key": "u/a.png", "content_type": "image/png", "size": len(testkit.PNG), "expires_in": 60})
	r.want(t, http.StatusCreated)
	up := decode[started](t, r)
	if up.ExpiresAt != s.clock.Now().Add(time.Minute).UTC() || up.Request.Method != http.MethodPut || up.Request.Headers["Content-Type"] != "image/png" {
		t.Errorf("started = %+v", up)
	}
	complete := func(key string) reply {
		return s.post(key, "/v1/uploads/complete", map[string]any{"ticket": up.Ticket})
	}
	complete(s.web).wantProblem(t, http.StatusConflict, "upload_missing")
	s.backend.Upload(domain.SignedRequest{URL: up.Request.URL, Headers: up.Request.Headers}, testkit.PNG)
	complete(s.viewer).wantProblem(t, http.StatusBadRequest, "invalid_ticket")
	complete("").wantProblem(t, http.StatusUnauthorized, "unauthenticated")
	first, second := complete(s.web), complete(s.web)
	first.want(t, http.StatusOK)
	if !bytes.Equal(first.body, second.body) || first.Header.Get("ETag") == "" {
		t.Errorf("completing twice:\n%s%s", first.body, second.body)
	}
	if got := s.do("", http.MethodGet, "/v1/buckets/avatars/objects/u/a.png", nil); !bytes.Equal(got.body, testkit.PNG) {
		t.Error("the file is not there")
	}
}

func TestASignedUploadOnlyIfNew(t *testing.T) {
	s := newSite(t)
	s.put("/v1/buckets/avatars/objects/a.png", testkit.PNG)
	r := s.post(s.web, "/v1/buckets/avatars/uploads", map[string]any{"key": "a.png", "content_type": "image/png", "size": len(testkit.PNG), "only_if_new": true})
	r.want(t, http.StatusCreated)
	up := decode[started](t, r)
	s.backend.Upload(domain.SignedRequest{URL: up.Request.URL, Headers: up.Request.Headers}, testkit.PNG)
	s.post(s.web, "/v1/uploads/complete", map[string]any{"ticket": up.Ticket}).wantProblem(t, http.StatusPreconditionFailed, "already_exists")
}

func TestASignedUploadComingBackToStorelet(t *testing.T) {
	s := newSite(t)
	grant := domain.UploadGrant{Backend: "main", Path: domain.RawPath("_pending/storelet-x"), MediaType: testkit.MediaType("image/png"), Size: int64(len(testkit.PNG)), ExpiresAt: s.clock.Now().Add(time.Minute)}
	path := "/v1/transfers/" + testkit.Sealer{}.Seal(domain.PurposeTransfer, grant.Encode())
	s.do("", http.MethodPut, path, bytes.NewReader(testkit.PNG), "Content-Type: image/gif").wantProblem(t, http.StatusUnsupportedMediaType, "type_mismatch")
	s.do("", http.MethodPut, path, bytes.NewReader(testkit.PNG[:9]), "Content-Type: image/png").wantProblem(t, http.StatusBadRequest, "size_mismatch")
	s.do("", http.MethodPut, path, bytes.NewReader(testkit.PNG), "Content-Type: image/png").want(t, http.StatusNoContent)
	if got := s.backend.Paths(); !slices.Equal(got, []string{"_pending/storelet-x"}) {
		t.Errorf("stored %v", got)
	}
	s.do("", http.MethodPut, "/v1/transfers/zz", bytes.NewReader(testkit.PNG)).wantProblem(t, http.StatusNotFound, "invalid_link")
}

func TestLinks(t *testing.T) {
	s := newSite(t)
	s.put("/v1/buckets/receipts/objects/u/1.pdf", testkit.PDF)
	r := s.post(s.viewer, "/v1/buckets/receipts/links", map[string]any{"key": "u/1.pdf"})
	r.want(t, http.StatusCreated)
	link := decode[struct {
		URL       string
		ExpiresAt time.Time `json:"expires_at"`
	}](t, r)
	if link.ExpiresAt != s.clock.Now().Add(app.DefaultLinkTTL).UTC() {
		t.Errorf("expires at %v", link.ExpiresAt)
	}
	path, ok := strings.CutPrefix(link.URL, s.url)
	if !ok {
		t.Fatalf("the link is not on storelet: %s", link.URL)
	}
	if got := s.do("", http.MethodGet, path, nil); !bytes.Equal(got.body, testkit.PDF) {
		t.Errorf("following it: %d", got.StatusCode)
	}
	if got := s.do("", http.MethodHead, path, nil); got.StatusCode != http.StatusOK || got.Header.Get("Content-Length") != fmt.Sprint(len(testkit.PDF)) {
		t.Errorf("looking at it: %d %v", got.StatusCode, got.Header)
	}
	if calls := s.backend.Calls(); calls[len(calls)-1] != "Stat" {
		t.Errorf("looking at it opened the file: %v", calls)
	}
	s.do("", http.MethodGet, path, nil, "Range: bytes=0-3").want(t, http.StatusPartialContent)
	s.do("", http.MethodGet, path, nil, "Range: bytes=0-3", `If-Range: "older"`).want(t, http.StatusOK)
	// A bad key is not the link's business.
	s.do("stl_wrong", http.MethodGet, path, nil).want(t, http.StatusOK)
	s.clock.Advance(app.DefaultLinkTTL)
	s.do("", http.MethodGet, path, nil).wantProblem(t, http.StatusGone, "link_expired")

	s.post(s.web, "/v1/buckets/receipts/links", map[string]any{"key": "u/1.pdf", "expires_in": 604_800}).want(t, http.StatusCreated)
	s.post(s.web, "/v1/buckets/receipts/links", map[string]any{"key": "u/2.pdf"}).wantProblem(t, http.StatusNotFound, "not_found")

	s.put("/v1/buckets/avatars/objects/a.png", testkit.PNG)
	r = s.post(s.web, "/v1/buckets/avatars/links", map[string]any{"key": "a.png"})
	if want := fmt.Sprintf(`{"url":"%s/v1/buckets/avatars/objects/a.png"}`, s.url); strings.TrimSpace(string(r.body)) != want {
		t.Errorf("a public file's link: %s", r.body)
	}
}

func TestSigningIn(t *testing.T) {
	s := newSite(t)
	const path = "/v1/buckets/receipts/objects/u/1.pdf"
	s.put(path, testkit.PDF)
	for name, header := range map[string]string{
		"nothing": "", "another scheme": "Basic abc", "no key": "Bearer ", "a wrong key": "Bearer stl_wrong",
		"two keys": "Bearer " + s.web + " " + s.web, "the hash": "Bearer sha256:abc",
	} {
		r := s.do("", http.MethodGet, path, nil, "Authorization: "+header)
		r.wantProblem(t, http.StatusUnauthorized, "unauthenticated")
		if !strings.HasPrefix(r.Header.Get("WWW-Authenticate"), "Bearer") {
			t.Errorf("%s: WWW-Authenticate = %q", name, r.Header.Get("WWW-Authenticate"))
		}
	}
	s.do("", http.MethodGet, path, nil, "Authorization: bearer "+s.viewer).want(t, http.StatusOK)
	// Somebody with a wrong key hears so, even where no key is needed.
	s.put("/v1/buckets/avatars/objects/a.png", testkit.PNG)
	s.do("stl_wrong", http.MethodGet, "/v1/buckets/avatars/objects/a.png", nil).wantProblem(t, http.StatusUnauthorized, "unauthenticated")

	s.do(s.viewer, http.MethodDelete, path, nil).wantProblem(t, http.StatusForbidden, "forbidden")
	hidden := s.do(s.viewer, http.MethodGet, "/v1/buckets/other/objects/a", nil, "X-Request-Id: same")
	missing := s.do(s.viewer, http.MethodGet, "/v1/buckets/nothing/objects/a", nil, "X-Request-Id: same")
	hidden.wantProblem(t, http.StatusNotFound, "bucket_not_found")
	if !bytes.Equal(hidden.body, missing.body) {
		t.Errorf("a bucket you may not see answers differently:\n%s%s", hidden.body, missing.body)
	}
}

func TestPathTricks(t *testing.T) {
	s := newSite(t)
	s.put("/v1/buckets/receipts/objects/u/1.pdf", testkit.PDF)
	for _, key := range []string{
		"u//1.pdf", "u/../u/1.pdf", "u/%2e%2e/u/1.pdf", "./u/1.pdf", "u/1.pdf/", "", "%5cu", "_pending/x", "u/%00", "a%20b", "u/.hidden",
	} {
		s.do(s.web, http.MethodGet, "/v1/buckets/receipts/objects/"+key, nil).wantProblem(t, http.StatusBadRequest, "invalid_key")
	}
	s.do(s.web, http.MethodGet, "/v1/buckets/receipts/objects/u%2F1.pdf", nil).want(t, http.StatusOK) // the same key, spelt longer
}

func TestWhatIsNotThere(t *testing.T) {
	s := newSite(t)
	s.do("", http.MethodGet, "/", nil).wantProblem(t, http.StatusNotFound, "no_such_route")
	s.do(s.web, http.MethodGet, "/v2/buckets", nil).wantProblem(t, http.StatusNotFound, "no_such_route")
	r := s.do(s.web, http.MethodPatch, "/v1/buckets/avatars/objects/a", nil)
	r.wantProblem(t, http.StatusMethodNotAllowed, "method_not_allowed")
	if allow := r.Header.Get("Allow"); allow != "DELETE, GET, HEAD, PUT" {
		t.Errorf("Allow = %q", allow)
	}
}

func TestJSONBodies(t *testing.T) {
	s := newSite(t)
	const wrong = "the body must be one JSON object as the contract describes: "
	for name, c := range map[string]struct{ body, says string }{
		"nothing": {"", wrong}, "not json": {"key=a", wrong}, "a list": {"[]", wrong}, "a wrong type": {`{"key":5}`, wrong},
		"a misspelt field": {`{"key":"a","expiresin":5}`, `"expiresin"`},
		"two at once":      {`{"key":"a"}{"key":"b"}`, "there is more after the JSON object"},
		"too long":         {`{"key":"` + strings.Repeat("a", 70_000) + `"}`, "too large"},
	} {
		r := s.do(s.web, http.MethodPost, "/v1/buckets/avatars/links", strings.NewReader(c.body), "Content-Type: application/json")
		p := r.wantProblem(t, http.StatusBadRequest, "invalid_request").says(t, c.says)
		if len(p.Detail) > 300 {
			t.Errorf("%s: a detail of %d characters", name, len(p.Detail))
		}
	}
	// A link may last longer than an upload, and each is told its own limit.
	for _, c := range []struct {
		seconds      int64
		link, upload string
	}{
		{0, "in seconds, from 1", "in seconds, from 1"}, {-5, "in seconds, from 1", "in seconds, from 1"},
		{604_801, "up to 168h0m0s", "up to 1h0m0s"}, {1 << 62, "up to 168h0m0s", "up to 1h0m0s"},
	} {
		s.post(s.web, "/v1/buckets/avatars/links", map[string]any{"key": "a", "expires_in": c.seconds}).
			wantProblem(t, http.StatusBadRequest, "invalid_expiry").says(t, c.link)
		s.post(s.web, "/v1/buckets/avatars/uploads", map[string]any{"key": "a", "content_type": "image/png", "size": 5, "expires_in": c.seconds}).
			wantProblem(t, http.StatusBadRequest, "invalid_expiry").says(t, c.upload)
	}
	s.post(s.web, "/v1/buckets/avatars/uploads", map[string]any{"key": "a", "content_type": "image/png", "size": 5, "expires_in": 3601}).
		wantProblem(t, http.StatusBadRequest, "invalid_expiry").says(t, "up to 1h0m0s")
	s.do(s.web, http.MethodPost, "/v1/buckets/avatars/uploads", strings.NewReader("x")).wantProblem(t, http.StatusBadRequest, "invalid_request")
	s.do(s.web, http.MethodPost, "/v1/uploads/complete", strings.NewReader("x")).wantProblem(t, http.StatusBadRequest, "invalid_request")
}

// A code is for programs. The detail is what the person who wrote one has to go
// by, so it names what was wrong, and what would have been right.
func TestWhatARefusalSays(t *testing.T) {
	s := newSite(t)
	put := func(object string, body []byte, headers ...string) reply {
		return s.do(s.web, http.MethodPut, "/v1/buckets/"+object, bytes.NewReader(body), headers...)
	}
	start := func(mediaType string, size int) reply {
		return s.post(s.web, "/v1/buckets/avatars/uploads", map[string]any{"key": "a.png", "content_type": mediaType, "size": size})
	}
	// complete sends something else than was announced.
	complete := func(sent []byte) reply {
		up := decode[started](t, start("image/png", len(testkit.PNG)))
		s.backend.Upload(domain.SignedRequest{URL: up.Request.URL, Headers: up.Request.Headers}, sent)
		return s.post(s.web, "/v1/uploads/complete", map[string]any{"ticket": up.Ticket})
	}
	transfer := func(body []byte, mediaType string) reply {
		grant := domain.UploadGrant{Backend: "main", Path: domain.RawPath("_pending/storelet-x"), MediaType: testkit.MediaType("image/png"), Size: int64(len(testkit.PNG)), ExpiresAt: s.clock.Now().Add(time.Minute)}
		return s.do("", http.MethodPut, "/v1/transfers/"+testkit.Sealer{}.Seal(domain.PurposeTransfer, grant.Encode()), bytes.NewReader(body), "Content-Type: "+mediaType)
	}
	size, limit := len(testkit.PNG), fmt.Sprintf("the file is too large: the limit is %d bytes", maxBytes)
	for _, c := range []struct {
		r            reply
		code, detail string
	}{
		{put("avatars/objects/a.gif", testkit.PNG, "Content-Type: image/gif"), "type_mismatch", "the file is not the type it was declared as: declared image/gif, found image/png"},
		{put("avatars/objects/a.pdf", testkit.PDF), "type_not_allowed", "this type of file is not allowed in this bucket: application/pdf"},
		{put("avatars/objects/a.png", append(slices.Clone(testkit.PNG), make([]byte, maxBytes)...)), "too_large", limit},
		{put("avatars/objects/a.png", testkit.PNG, "Content-Type: png"), "invalid_media_type", `invalid media type: "png"`},
		{put("avatars/objects/a%20b.png", testkit.PNG), "invalid_key", `invalid key: "a b.png"`},
		{s.do(s.web, http.MethodGet, "/v1/buckets/avatars/objects?prefix=a%20b/", nil), "invalid_prefix", `invalid prefix: "a b/"`},
		{start("image/png", 0), "empty_file", "the file is empty: say how many bytes it has"},
		{start("image/png", maxBytes+1), "too_large", limit},
		{start("application/pdf", size), "type_not_allowed", "this type of file is not allowed in this bucket: application/pdf"},
		{complete(testkit.PNG[:size-1]), "size_mismatch", fmt.Sprintf("the file is not the size it was declared as: got %d bytes, not %d", size-1, size)},
		{transfer(testkit.PNG[:9], "image/png"), "size_mismatch", fmt.Sprintf("the file is not the size it was declared as: got 9 bytes, not %d", size)},
		{transfer(testkit.PNG, "image/gif"), "type_mismatch", "the file is not the type it was declared as: send Content-Type: image/png"},
	} {
		if p := decode[problem](t, c.r); p.Code != c.code || p.Detail != c.detail {
			t.Errorf("got  %s: %s\nwant %s: %s", p.Code, p.Detail, c.code, c.detail)
		}
	}
}

// The contract lists every code with its status, and nothing else.
func TestEveryCodeIsInTheContract(t *testing.T) {
	doc, err := contract()
	if err != nil {
		t.Fatal(err)
	}
	documented := map[string]int{}
	for _, row := range regexp.MustCompile(`\| (\d{3}) \| (.*) \|`).FindAllStringSubmatch(*doc.Components.Responses["Problem"].Value.Description, -1) {
		for _, code := range regexp.MustCompile("`([a-z_]+)`").FindAllStringSubmatch(row[2], -1) {
			var status int
			_, _ = fmt.Sscan(row[1], &status)
			documented[code[1]] = status
		}
	}
	statuses := httpapi.Statuses()
	delete(statuses, "canceled") // nobody is there to read that one
	if !maps.Equal(documented, statuses) {
		t.Errorf("the contract says\n%v\nand the code\n%v", documented, statuses)
	}
	for _, code := range app.Codes() {
		if _, ok := httpapi.Statuses()[code]; !ok {
			t.Errorf("%s has no HTTP status", code)
		}
	}
}

func TestRoutesAndTheContractAreTheSame(t *testing.T) {
	doc, err := contract()
	if err != nil {
		t.Fatal(err)
	}
	var documented []string
	for path, item := range doc.Paths.Map() {
		for method := range item.Operations() {
			if method != http.MethodHead { // GET answers it
				documented = append(documented, method+" "+strings.Replace(path, "{key}", "{key...}", 1))
			}
		}
	}
	slices.Sort(documented)
	if routes := httpapi.Routes(); !slices.Equal(routes, documented) {
		t.Errorf("routes %v\ncontract %v", routes, documented)
	}
}

func TestFailuresOfABackend(t *testing.T) {
	s := newSite(t)
	var failure error
	s.backend.Before = func(string, domain.Path) error { return failure }
	const path = "/v1/buckets/receipts/objects/u/1.pdf"
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{fmt.Errorf("%w: AccessDenied for arn:aws:secret", ports.ErrUnavailable), 503, "backend_unavailable"},
		{errors.New("a surprise with a secret in it"), 500, "internal"},
	} {
		failure = tc.err
		p := s.do(s.web, http.MethodGet, path, nil).wantProblem(t, tc.status, tc.code)
		if strings.Contains(p.Detail, "secret") {
			t.Errorf("the caller is shown %q", p.Detail)
		}
		if !strings.Contains(s.log.String(), tc.err.Error()) {
			t.Errorf("the log does not say why: %s", s.log)
		}
	}
}

func TestAPanicIsOneBadAnswer(t *testing.T) {
	s := newSite(t)
	s.backend.Before = func(string, domain.Path) error { panic("oh no, a secret") }
	p := s.do(s.web, http.MethodGet, "/v1/buckets/receipts/objects/a", nil).wantProblem(t, http.StatusInternalServerError, "internal")
	if strings.Contains(p.Detail, "secret") {
		t.Errorf("detail = %q", p.Detail)
	}
	if !strings.Contains(s.log.String(), "oh no, a secret") || !strings.Contains(s.log.String(), "httpapi_test.go") {
		t.Errorf("the log has no trace: %s", s.log)
	}
	s.backend.Before = nil
	s.do("", http.MethodGet, "/healthz", nil).want(t, http.StatusOK)
}

func TestRequestIDs(t *testing.T) {
	s := newSite(t)
	if r := s.do("", http.MethodGet, "/", nil, "X-Request-Id: from-the-proxy.1"); r.Header.Get("X-Request-Id") != "from-the-proxy.1" {
		t.Errorf("got %q", r.Header.Get("X-Request-Id"))
	}
	for _, bad := range []string{"has spaces", strings.Repeat("x", 65), `"}`} {
		if r := s.do("", http.MethodGet, "/", nil, "X-Request-Id: "+bad); r.Header.Get("X-Request-Id") == bad || r.Header.Get("X-Request-Id") == "" {
			t.Errorf("%q was kept or lost: %q", bad, r.Header.Get("X-Request-Id"))
		}
	}
}

func TestTheLogHoldsNoSecrets(t *testing.T) {
	s := newSite(t)
	s.put("/v1/buckets/receipts/objects/u/1.pdf", testkit.PDF)
	link := decode[struct{ URL string }](t, s.post(s.web, "/v1/buckets/receipts/links", map[string]any{"key": "u/1.pdf"}))
	path := strings.TrimPrefix(link.URL, s.url)
	s.do("", http.MethodGet, path+"?also=here", nil).want(t, http.StatusOK)
	s.do(s.web, http.MethodHead, "/v1/buckets/receipts/objects/u/1.pdf", nil).want(t, http.StatusOK)
	s.do("", http.MethodGet, "/v1/openapi.yaml", nil).want(t, http.StatusOK)
	s.do(s.web, http.MethodGet, "/v1/buckets/receipts/objects?cursor=sealed", nil)
	// Links with a slip in them still hold what the right one needs.
	token := strings.TrimPrefix(path, "/v1/transfers/")
	s.do("", http.MethodGet, "/v1/transfer/"+token, nil).wantProblem(t, http.StatusNotFound, "no_such_route")
	s.do("", http.MethodGet, "/v1//transfers/"+token, nil).wantProblem(t, http.StatusBadRequest, "invalid_key")
	s.do("", http.MethodPost, path, nil).wantProblem(t, http.StatusMethodNotAllowed, "method_not_allowed")
	log := s.log.String()
	for name, secret := range map[string]string{"an API key": s.web, "a link's token": token, "a query": "sealed"} {
		if strings.Contains(log, secret) {
			t.Errorf("the log holds %s:\n%s", name, log)
		}
	}
	const objects = `/v1/buckets/{bucket}/objects/{key...}","path":"/v1/buckets/receipts/objects/u/1.pdf","status":200,"bytes":`
	for _, want := range []string{
		fmt.Sprintf(`"method":"GET","route":"GET /v1/transfers/{token}","path":"…","status":200,"bytes":%d,`, len(testkit.PDF)),
		`"method":"PUT","route":"PUT ` + objects, `"method":"HEAD","route":"GET ` + objects + `0,`,
		`"route":"GET /v1/openapi.yaml","path":"/v1/openapi.yaml","status":200`, `"method":"GET","route":"","path":"…","status":404`,
	} {
		if !strings.Contains(log, want) {
			t.Errorf("the log lacks %s:\n%s", want, log)
		}
	}
}

func TestCORS(t *testing.T) {
	s := newSite(t)
	s.put("/v1/buckets/avatars/objects/a.png", testkit.PNG)
	const ours, other = "Origin: https://app.example.com", "Origin: https://evil.example.com"
	const preflight = "Access-Control-Request-Method: PUT"

	r := s.do("", http.MethodOptions, "/v1/transfers/abc", nil, ours, preflight)
	r.want(t, http.StatusNoContent)
	if r.Header.Get("Access-Control-Allow-Origin") != "https://app.example.com" || !strings.Contains(r.Header.Get("Access-Control-Allow-Methods"), "PUT") ||
		!strings.Contains(r.Header.Get("Access-Control-Allow-Headers"), "Content-Type") || r.Header.Get("Vary") != "Origin" || r.Header.Get("Access-Control-Max-Age") != "600" {
		t.Errorf("preflight: %v", r.Header)
	}
	if strings.Contains(r.Header.Get("Access-Control-Allow-Headers"), "Authorization") || r.Header.Get("Access-Control-Allow-Credentials") != "" {
		t.Error("a page must not be able to use an API key")
	}
	r = s.do("", http.MethodGet, "/v1/buckets/avatars/objects/a.png", nil, ours)
	if r.Header.Get("Access-Control-Allow-Origin") != "https://app.example.com" || !strings.Contains(r.Header.Get("Access-Control-Expose-Headers"), "ETag") {
		t.Errorf("a public file: %v", r.Header)
	}
	// Only the two together make a preflight.
	s.do("", http.MethodOptions, "/v1/transfers/abc", nil, ours).wantProblem(t, http.StatusMethodNotAllowed, "method_not_allowed")
	s.do("", http.MethodGet, "/v1/buckets/avatars/objects/a.png", nil, ours, preflight).want(t, http.StatusOK)
	for name, r := range map[string]reply{
		"another site":              s.do("", http.MethodGet, "/v1/buckets/avatars/objects/a.png", nil, other),
		"another site's preflight":  s.do("", http.MethodOptions, "/v1/transfers/abc", nil, other, preflight),
		"a route not for browsers":  s.do("", http.MethodOptions, "/v1/uploads/complete", nil, ours, preflight),
		"nor is this one":           s.do("", http.MethodOptions, "/v1/buckets/avatars/uploads", nil, ours, preflight),
		"options, not a preflight":  s.do("", http.MethodOptions, "/v1/uploads/complete", nil, ours),
		"no origin, no permissions": s.do("", http.MethodGet, "/v1/buckets/avatars/objects/a.png", nil),
	} {
		if got := r.Header.Get("Access-Control-Allow-Origin"); got != "" {
			t.Errorf("%s: allowed %q", name, got)
		}
	}
	// A browser keeps what an <img> fetched, which says no Origin, and would hand
	// it to a script that says one.
	if r := s.do("", http.MethodGet, "/v1/buckets/avatars/objects/a.png", nil); r.Header.Get("Vary") != "Origin" {
		t.Errorf("without an Origin: Vary = %q", r.Header.Get("Vary"))
	}
	nowhere := newSite(t, func(d *httpapi.Deps) { d.CORSOrigins = nil })
	if r := nowhere.do("", http.MethodOptions, "/v1/transfers/abc", nil, ours, preflight); r.Header.Get("Vary") != "" || r.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Errorf("with nothing configured: %v", r.Header)
	}
	anywhere := newSite(t, func(d *httpapi.Deps) { d.CORSOrigins = []string{"*"} })
	if r := anywhere.do("", http.MethodOptions, "/v1/transfers/abc", nil, other, preflight); r.Header.Get("Access-Control-Allow-Origin") != "*" {
		t.Errorf("with * configured: %v", r.Header)
	}
	anywhere.put("/v1/buckets/avatars/objects/a.png", testkit.PNG)
	if r := anywhere.do("", http.MethodGet, "/v1/buckets/avatars/objects/a.png", nil); r.Header.Get("Access-Control-Allow-Origin") != "*" {
		t.Errorf("with * configured, and kept for anybody to use: %v", r.Header)
	}
}

func TestHealth(t *testing.T) {
	s := newSite(t)
	s.do("", http.MethodGet, "/healthz", nil).want(t, http.StatusOK)
	s.do("", http.MethodGet, "/readyz", nil).want(t, http.StatusOK)
	s.api.Drain()
	s.do("", http.MethodGet, "/readyz", nil).want(t, http.StatusServiceUnavailable)
	s.do("", http.MethodGet, "/healthz", nil).want(t, http.StatusOK)
	r := s.do("", http.MethodGet, "/v1/openapi.yaml", nil)
	if r.Header.Get("Content-Type") != "application/yaml" || !strings.HasPrefix(string(r.body), "openapi: 3") {
		t.Errorf("%v %.40s", r.Header, r.body)
	}
}

// say opens a connection and sends something by hand.
func (s *site) say(what string) net.Conn {
	s.t.Helper()
	conn, err := s.dial(s.t.Context(), "tcp", strings.TrimPrefix(s.url, "http://"))
	if err != nil {
		s.t.Fatal(err)
	}
	s.t.Cleanup(func() { _ = conn.Close() })
	if _, err = io.WriteString(conn, what); err != nil {
		s.t.Fatal(err)
	}
	return conn
}

// begin sends the first part of an upload, and no more.
func (s *site) begin() net.Conn {
	s.t.Helper()
	return s.say(fmt.Sprintf("PUT /v1/buckets/avatars/objects/slow.png HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer %s\r\nContent-Length: %d\r\n\r\n%s",
		s.web, len(testkit.PNG), testkit.PNG[:4000]))
}

func short(d *httpapi.Deps) { d.StallTimeout = 300 * time.Millisecond }

func TestAStalledUploadIsCutOff(t *testing.T) {
	s := newSite(t, short)
	conn := s.begin()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	res, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("no answer to a caller that stopped sending: %v", err)
	}
	said, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	// Behind a proxy, the address in the connection's own words is an inner one.
	if res.StatusCode != http.StatusBadRequest || !strings.Contains(string(said), "before its end: i/o timeout") || strings.Contains(string(said), "127.0.0.1") {
		t.Errorf("status %d: %s", res.StatusCode, said)
	}
	if got := s.backend.Paths(); len(got) != 0 {
		t.Errorf("stored %v", got)
	}
}

// unhurried takes its time over each piece of what it reads.
type unhurried struct {
	io.Reader
	pause time.Duration
}

func (u unhurried) Read(p []byte) (int, error) {
	time.Sleep(u.pause)
	return u.Reader.Read(p[:min(len(p), 500)])
}

// A caller may be slow for as long as it likes, and may not stand still.
func TestHowLongACallerMayTake(t *testing.T) {
	for pause, fine := range map[time.Duration]bool{stall - time.Second: true, stall + time.Second: false} {
		t.Run(fmt.Sprintf("sending with pauses of %s", pause), func(t *testing.T) {
			inBubble(t, func(t *testing.T, s *site) {
				r := s.do(s.web, http.MethodPut, "/v1/buckets/avatars/objects/a.png", unhurried{bytes.NewReader(testkit.PNG), pause})
				if stored := len(s.backend.Paths()) == 1; (r.StatusCode == http.StatusOK) != fine || stored != fine {
					t.Errorf("status %d, stored %v: %s", r.StatusCode, stored, r.body)
				}
			})
		})
		t.Run(fmt.Sprintf("reading with pauses of %s", pause), func(t *testing.T) {
			inBubble(t, func(t *testing.T, s *site) {
				const size, piece = 1 << 20, 64 << 10
				s.backend.Set("avatars/big.png", make([]byte, size), "image/png")
				client := &http.Client{Transport: &http.Transport{DialContext: s.dial, DisableKeepAlives: true}}
				res, err := client.Get(s.url + "/v1/buckets/avatars/objects/big.png")
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = res.Body.Close() }()
				var got int64
				for err == nil {
					time.Sleep(pause)
					var n int64
					n, err = io.CopyN(io.Discard, res.Body, piece)
					got += n
				}
				if (got == size && errors.Is(err, io.EOF)) != fine {
					t.Errorf("%d bytes of %d, %v", got, size, err)
				}
			})
		})
	}
}

// A caller may not stand still, but a provider may take its time. If that ended
// the connection, it would end it for whoever comes next: a proxy sends
// everybody's requests over a few.
func TestAProviderThatTakesLongerThanACallerMay(t *testing.T) {
	inBubble(t, func(t *testing.T, s *site) {
		s.backend.Stored = func() { time.Sleep(time.Hour) }
		small := testkit.PNG[:2000] // read to its end before the backend has any of it
		for i := range 3 {
			s.do(s.web, http.MethodPut, fmt.Sprintf("/v1/buckets/avatars/objects/%d.png", i), bytes.NewReader(small)).want(t, http.StatusOK)
		}
		if n := strings.Count(s.log.String(), `"took_ms":3600000}`); n != 3 {
			t.Errorf("the log has %d requests that took an hour, not 3: %s", n, s.log)
		}
	})
}

// An answer can be headers alone. Whoever does not read those stands still too.
func TestHowLongAnAnswerWaitsToBeRead(t *testing.T) {
	for pause, fine := range map[time.Duration]bool{stall - time.Second: true, stall + time.Second: false} {
		t.Run(pause.String(), func(t *testing.T) {
			inBubble(t, func(t *testing.T, s *site) {
				conn := s.say("DELETE /v1/buckets/avatars/objects/a.png HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer " + s.web + "\r\n\r\n")
				time.Sleep(pause)
				if status, err := answered(bufio.NewReader(conn)); (err == nil) != fine || fine && status != http.StatusNoContent {
					t.Errorf("status %d, %v", status, err)
				}
			})
		})
	}
}

// Many requests can be answered before they are in. What is left of one has half
// the time that a caller may stand still, and the next one can follow it.
func TestHowLongTheRestOfARequestMayTake(t *testing.T) {
	for late, fine := range map[time.Duration]bool{stall/2 - time.Second: true, stall/2 + time.Second: false} {
		t.Run(late.String(), func(t *testing.T) {
			inBubble(t, func(t *testing.T, s *site) {
				start := time.Now()
				conn := s.say("GET /healthz HTTP/1.1\r\nHost: x\r\nContent-Length: 5\r\n\r\n")
				go func() {
					time.Sleep(late)
					_, _ = io.WriteString(conn, "helloGET /healthz HTTP/1.1\r\nHost: x\r\n\r\n")
				}()
				answers := bufio.NewReader(conn)
				if status, err := answered(answers); status != http.StatusOK || time.Since(start) != min(late, stall/2) {
					t.Errorf("status %d, %v, after %s", status, err, time.Since(start))
				}
				if status, err := answered(answers); (err == nil) != fine || fine && status != http.StatusOK {
					t.Errorf("the next: status %d, %v", status, err)
				}
			})
		})
	}
}

func answered(r *bufio.Reader) (status int, err error) {
	res, err := http.ReadResponse(r, nil)
	if err != nil {
		return 0, err
	}
	_, err = io.Copy(io.Discard, res.Body)
	return res.StatusCode, errors.Join(err, res.Body.Close())
}

// overdue is an answer that notes a read deadline set after the request ended.
type overdue struct {
	*httptest.ResponseRecorder
	ended, late bool
}

func (o *overdue) SetWriteDeadline(time.Time) error { return nil }

func (o *overdue) SetReadDeadline(time.Time) error {
	o.late = o.late || o.ended
	return nil
}

func (o *overdue) Read([]byte) (int, error) { // as the end of the request's body
	o.ended = true
	return 0, io.EOF
}

func TestNoDeadlineForWhatHasEnded(t *testing.T) {
	s := newSite(t)
	w := &overdue{ResponseRecorder: httptest.NewRecorder()}
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPut, "/v1/buckets/avatars/objects/a.png", io.MultiReader(bytes.NewReader(testkit.PNG[:2000]), w))
	req.Header.Set("Authorization", "Bearer "+s.web)
	s.api.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !w.ended || w.late {
		t.Errorf("status %d, ended %v, a deadline after that %v", w.Code, w.ended, w.late)
	}
}

// Go's server takes in the whole of a request before it sends the answer, and
// would wait for a body that never comes for as long as the connection stands.
func TestAnAnswerDoesNotWaitForABodyThatNeverComes(t *testing.T) {
	s := newSite(t, short)
	for _, tc := range []struct{ said, want string }{
		{"GET /healthz HTTP/1.1\r\nHost: x\r\nContent-Length: 5\r\n\r\n", "HTTP/1.1 200 OK"},
		{"GET /healthz HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n", "HTTP/1.1 200 OK"},
		{"PUT /v1/buckets/avatars/objects/a.png HTTP/1.1\r\nHost: x\r\nContent-Length: 5\r\n\r\n", "HTTP/1.1 401 Unauthorized"},
		{"PUT /v1/buckets/avatars/objects/a.png HTTP/1.1\r\nHost: x\r\nContent-Length: 5\r\nExpect: 100-continue\r\n\r\n", "HTTP/1.1 401 Unauthorized"},
		{"GET /nothing HTTP/1.1\r\nHost: x\r\nContent-Length: 5\r\nConnection: close\r\n\r\nabc", "HTTP/1.1 404 Not Found"},
	} {
		conn := s.say(tc.said)
		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		answer, err := io.ReadAll(conn) // until storelet hangs up
		_ = conn.Close()
		if err != nil || !strings.HasPrefix(string(answer), tc.want) {
			t.Errorf("%q: %v, %q", tc.said, err, answer)
		}
	}
}

func TestACallerThatHangsUpLeavesNothing(t *testing.T) {
	s := newSite(t)
	conn := s.begin()
	_ = conn.Close()
	s.eventually("the request is logged", func() bool { return strings.Contains(s.log.String(), "slow.png") })
	if got := s.backend.Paths(); len(got) != 0 {
		t.Errorf("stored %v", got)
	}
}

// Whoever watches the log for errors must not be woken by somebody closing a tab.
func TestACallerThatLeavesIsNotAnError(t *testing.T) {
	s := newSite(t)
	s.backend.Before = func(string, domain.Path) error { return context.Canceled }
	s.do(s.web, http.MethodGet, "/v1/buckets/receipts/objects/a.pdf", nil)
	s.backend.Before = nil
	if log := s.log.String(); strings.Contains(log, `"level":"ERROR"`) || !strings.Contains(log, `"code":"canceled"`) {
		t.Errorf("log = %s", log)
	}
}

func TestRoute(t *testing.T) {
	s := newSite(t)
	for address, want := range map[string]string{
		"GET /v1/transfers/secret":                   "GET /v1/transfers/{token}",
		"HEAD /v1/buckets/avatars/objects/a/b/c.png": "GET /v1/buckets/{bucket}/objects/{key...}",
		"GET /nothing/here":                          "",
	} {
		method, path, _ := strings.Cut(address, " ")
		if got := s.api.Route(httptest.NewRequest(method, path, nil)); got != want {
			t.Errorf("%s: %q, want %q", address, got, want)
		}
	}
}

func (s *site) eventually(what string, ok func() bool) {
	s.t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			s.t.Fatalf("never happened: %s\n%s", what, s.log)
		}
	}
}

func TestADownloadNobodyReadsIsCutOff(t *testing.T) {
	s := newSite(t, short)
	s.backend.Set("avatars/big.png", make([]byte, 64<<20), "image/png") // more than any socket buffers
	s.say("GET /v1/buckets/avatars/objects/big.png HTTP/1.1\r\nHost: x\r\n\r\n")
	s.eventually("the server gives up", func() bool { return strings.Contains(s.log.String(), "big.png") })
}

type failing struct{ io.Reader }

func (failing) Close() error { return nil }

func TestADownloadThatFailsPartWayDoesNotLookWhole(t *testing.T) {
	s := newSite(t)
	s.put("/v1/buckets/avatars/objects/a.png", testkit.PNG)
	s.backend.WrapBody = func(r io.ReadCloser) io.ReadCloser {
		return failing{io.MultiReader(io.LimitReader(r, 100), errReader{errors.New("the provider hung up")})}
	}
	plain := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	res, err := plain.Get(s.url + "/v1/buckets/avatars/objects/a.png")
	if err == nil {
		var got []byte
		got, err = io.ReadAll(res.Body)
		_ = res.Body.Close()
		if err == nil {
			t.Errorf("%d bytes of %d, and no sign that any are missing", len(got), len(testkit.PNG))
		}
	}
	s.eventually("the log says why", func() bool { return strings.Contains(s.log.String(), "the provider hung up") })
	if log := s.log.String(); strings.Contains(log, "panic") {
		t.Errorf("breaking off on purpose is written down as a panic: %s", log)
	}

	// Go's own server would notice that bytes are missing, by the length in the
	// headers. Whatever else stands between it and the API has to be told.
	defer func() {
		if err, _ := recover().(error); !errors.Is(err, http.ErrAbortHandler) {
			t.Errorf("it ends with %v, want http.ErrAbortHandler", err)
		}
	}()
	s.api.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/buckets/avatars/objects/a.png", nil))
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }
