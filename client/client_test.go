package client_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/IbiliAze/storelet/client"
	"github.com/IbiliAze/storelet/internal/domain"
	"github.com/IbiliAze/storelet/internal/ports"
	"github.com/IbiliAze/storelet/internal/testkit"
	"github.com/IbiliAze/storelet/test/site"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

func connect(t *testing.T) (*client.Client, *testkit.Memory) {
	t.Helper()
	s := site.New(t)
	c, err := client.New(s.URL+"/", s.Key, client.WithHTTPClient(s.HTTP))
	if err != nil {
		t.Fatal(err)
	}
	return c, s.Memory
}

func TestAFilesWholeLife(t *testing.T) {
	c, _ := connect(t)
	put, err := c.Put(t.Context(), "files", "u/a.png", bytes.NewReader(testkit.PNG), client.PutOptions{ContentType: "image/png", OnlyIfNew: true})
	if err != nil {
		t.Fatal(err)
	}
	if put.Bucket != "files" || put.Key != "u/a.png" || put.Size != int64(len(testkit.PNG)) || put.ContentType != "image/png" || put.ETag == "" || put.ModifiedAt.IsZero() {
		t.Errorf("Put = %+v", put)
	}
	stat, err := c.Stat(t.Context(), "files", "u/a.png")
	if err != nil || stat != put {
		t.Errorf("Stat = %+v, %v\nwant   %+v", stat, err, put)
	}
	f, err := c.Get(t.Context(), "files", "u/a.png")
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(f)
	if err := errors.Join(err, f.Close()); err != nil || !bytes.Equal(data, testkit.PNG) || f.Object != put {
		t.Errorf("Get = %d bytes, %+v, %v", len(data), f.Object, err)
	}

	link, err := c.Link(t.Context(), "files", "u/a.png", time.Hour)
	if err != nil || link.ExpiresAt.IsZero() || !strings.Contains(link.URL, "/v1/transfers/") {
		t.Errorf("Link = %+v, %v", link, err)
	}
	if err := c.Delete(t.Context(), "files", "u/a.png"); err != nil {
		t.Fatal(err)
	}
	_, err = c.Get(t.Context(), "files", "u/a.png")
	var e *client.Error
	if !errors.As(err, &e) || e.Code != "not_found" || e.Status != http.StatusNotFound || e.RequestID == "" || !strings.Contains(e.Error(), "not_found") {
		t.Errorf("err = %#v", err)
	}
	// HEAD has no body to explain itself with.
	if _, err = c.Stat(t.Context(), "files", "u/a.png"); !errors.As(err, &e) || e.Status != http.StatusNotFound || e.RequestID == "" {
		t.Errorf("err = %#v", err)
	}
}

// What something else stored as gzip is read as what was packed, because that is
// how Go reads it.
func TestAFileThatWasStoredCompressed(t *testing.T) {
	c, backend := connect(t)
	var packed bytes.Buffer
	w := gzip.NewWriter(&packed)
	_, _ = io.WriteString(w, "just some words")
	_ = w.Close()
	size := int64(packed.Len())
	if _, err := backend.Put(t.Context(), ports.PutInput{Path: domain.RawPath("files/page.txt"), Body: &packed, Size: size, MediaType: testkit.MediaType("text/plain"), Encoding: "gzip"}); err != nil {
		t.Fatal(err)
	}
	f, err := c.Get(t.Context(), "files", "page.txt")
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(f)
	if err := errors.Join(err, f.Close()); err != nil || string(data) != "just some words" || f.Size != -1 {
		t.Errorf("read %q of a file of %d bytes, %v", data, f.Size, err)
	}
	if o, err := c.Stat(t.Context(), "files", "page.txt"); err != nil || o.Size != size {
		t.Errorf("Stat = %+v, %v; want %d bytes", o, err, size)
	}
}

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// What goes over the wire. A server may forgive what is missing here, and the
// next one not.
func TestWhatIsSent(t *testing.T) {
	var sent string
	var got *answer
	c, err := client.New("https://storelet.example.com/", "stl_x", client.WithHTTPClient(&http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
		body := []byte{}
		if r.Body != nil {
			body, _ = io.ReadAll(r.Body)
			_ = r.Body.Close()
		}
		sent = fmt.Sprintf("%s %s length=%d type=%s if-none-match=%s key=%s %s",
			r.Method, r.URL, r.ContentLength, r.Header.Get("Content-Type"), r.Header.Get("If-None-Match"), r.Header.Get("Authorization"), body)
		got = &answer{Reader: strings.NewReader("{}")}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: got, Request: r}, nil
	})}))
	if err != nil {
		t.Fatal(err)
	}
	stream := func() io.Reader { return io.MultiReader(strings.NewReader("data")) } // of a length nobody can see
	for name, tc := range map[string]struct {
		call func()
		want string
	}{
		"Put": {
			func() { _, _ = c.Put(t.Context(), "a/b", "u/k", stream(), client.PutOptions{}) },
			"PUT https://storelet.example.com/v1/buckets/a%2Fb/objects/u/k length=0 type= if-none-match= key=Bearer stl_x data",
		},
		"Put, with everything": {
			func() {
				_, _ = c.Put(t.Context(), "a/b", "k", stream(), client.PutOptions{ContentType: "text/csv", Size: 4, OnlyIfNew: true})
			},
			"PUT https://storelet.example.com/v1/buckets/a%2Fb/objects/k length=4 type=text/csv if-none-match=* key=Bearer stl_x data",
		},
		"Stat": {
			func() { _, _ = c.Stat(t.Context(), "a/b", "k") },
			"HEAD https://storelet.example.com/v1/buckets/a%2Fb/objects/k length=0 type= if-none-match= key=Bearer stl_x ",
		},
		"Delete": {
			func() { _ = c.Delete(t.Context(), "a/b", "k") },
			"DELETE https://storelet.example.com/v1/buckets/a%2Fb/objects/k length=0 type= if-none-match= key=Bearer stl_x ",
		},
		"List": {
			func() {
				for _, err := range c.List(t.Context(), "a/b", client.ListOptions{Prefix: "u/"}) {
					t.Error(err)
				}
			},
			"GET https://storelet.example.com/v1/buckets/a%2Fb/objects?prefix=u%2F length=0 type= if-none-match= key=Bearer stl_x ",
		},
		"List, by the page": {
			func() {
				for _, err := range c.List(t.Context(), "a/b", client.ListOptions{PageSize: 7}) {
					t.Error(err)
				}
			},
			"GET https://storelet.example.com/v1/buckets/a%2Fb/objects?limit=7&prefix= length=0 type= if-none-match= key=Bearer stl_x ",
		},
		"Link": {
			func() { _, _ = c.Link(t.Context(), "a/b", "k", time.Minute) },
			`POST https://storelet.example.com/v1/buckets/a%2Fb/links length=27 type=application/json if-none-match= key=Bearer stl_x {"key":"k","expires_in":60}`,
		},
		"StartUpload": {
			func() {
				_, _ = c.StartUpload(t.Context(), "a/b", "k", client.UploadOptions{ContentType: "text/csv", Size: 4, OnlyIfNew: true})
			},
			`POST https://storelet.example.com/v1/buckets/a%2Fb/uploads length=65 type=application/json if-none-match= key=Bearer stl_x {"key":"k","content_type":"text/csv","size":4,"only_if_new":true}`,
		},
		"Send": {
			func() {
				_ = c.Send(t.Context(), client.SignedRequest{Method: "PUT", URL: "https://provider.example.com/x", Headers: map[string]string{"Content-Type": "text/csv"}}, stream(), 4)
			},
			"PUT https://provider.example.com/x length=4 type=text/csv if-none-match= key= data",
		},
	} {
		if tc.call(); sent != tc.want {
			t.Errorf("%s sent\n%s\nwant\n%s", name, sent, tc.want)
		}
		if !got.closed {
			t.Errorf("%s leaves the answer open", name)
		}
	}
}

// A provider, or a proxy on the way, refuses in its own words.
func TestRefusalsThatAreNotStorelets(t *testing.T) {
	for name, tc := range map[string]struct{ says, detail string }{
		"another kind of JSON": {`{"error":{"message":"File size too large"}}`, `{"error":{"message":"File size too large"}}`},
		"a long page":          {strings.Repeat("a page. ", 10_000), strings.TrimSpace(strings.Repeat("a page. ", 512))},
		"nothing":              {"", "Bad Gateway"},
	} {
		body := &answer{Reader: strings.NewReader(tc.says)}
		c, err := client.New("https://storelet.example.com", "stl_x", client.WithHTTPClient(&http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusBadGateway, Header: http.Header{}, Body: body, Request: r}, nil
		})}))
		if err != nil {
			t.Fatal(err)
		}
		_, err = c.Get(t.Context(), "b", "k")
		var e *client.Error
		if !errors.As(err, &e) || e.Status != http.StatusBadGateway || e.Title != "Bad Gateway" || e.Code != "" || e.Detail != tc.detail {
			t.Errorf("%s: %#v", name, err)
		}
		if !body.closed {
			t.Errorf("%s: the answer was left open", name)
		}
	}
}

type answer struct {
	io.Reader
	closed bool
}

func (a *answer) Close() error {
	a.closed = true
	return nil
}

func TestPutKeepsTheSizeItCanSee(t *testing.T) {
	c, memory := connect(t)
	for name, body := range map[string]io.Reader{
		"known": bytes.NewReader(testkit.PNG), "told": io.LimitReader(bytes.NewReader(testkit.PNG), 1<<20), "not known": io.LimitReader(bytes.NewReader(testkit.PNG), 1<<20),
	} {
		opts := client.PutOptions{}
		if name == "told" {
			opts.Size = int64(len(testkit.PNG))
		}
		if o, err := c.Put(t.Context(), "files", "a.png", body, opts); err != nil || o.Size != int64(len(testkit.PNG)) {
			t.Errorf("%s: %+v, %v", name, o, err)
		}
	}
	if n := len(memory.Paths()); n != 1 {
		t.Errorf("%d files", n)
	}
}

func TestList(t *testing.T) {
	c, memory := connect(t)
	for _, k := range []string{"u/1", "u/2", "u/3", "v/1"} {
		if _, err := c.Put(t.Context(), "files", k, strings.NewReader("x"), client.PutOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	var keys []string
	for o, err := range c.List(t.Context(), "files", client.ListOptions{Prefix: "u/", PageSize: 2}) {
		if err != nil {
			t.Fatal(err)
		}
		if o.Bucket != "files" || o.Size != 1 {
			t.Errorf("listed as %+v", o)
		}
		keys = append(keys, o.Key)
	}
	if strings.Join(keys, " ") != "u/1 u/2 u/3" {
		t.Errorf("keys = %v", keys)
	}
	before := len(memory.Calls())
	for _, err := range c.List(t.Context(), "files", client.ListOptions{PageSize: 2}) {
		if err != nil {
			t.Fatal(err)
		}
		break
	}
	if asked := len(memory.Calls()) - before; asked != 1 {
		t.Errorf("a listing that was left on its first page asked for %d", asked)
	}
	var failures []error
	for _, err := range c.List(t.Context(), "nothing", client.ListOptions{}) {
		failures = append(failures, err)
	}
	var e *client.Error
	if len(failures) != 1 || !errors.As(failures[0], &e) || e.Code != "bucket_not_found" {
		t.Errorf("no such bucket: %v", failures)
	}
}

func TestASignedUpload(t *testing.T) {
	c, memory := connect(t)
	up, err := c.StartUpload(t.Context(), "files", "u/a.png", client.UploadOptions{ContentType: "image/png", Size: int64(len(testkit.PNG)), ExpiresIn: time.Minute, OnlyIfNew: true})
	if err != nil || up.Ticket == "" || up.ExpiresAt.IsZero() {
		t.Fatalf("StartUpload = %+v, %v", up, err)
	}
	if err := c.Send(t.Context(), up.Request, bytes.NewReader(testkit.PNG), int64(len(testkit.PNG))); err != nil {
		t.Fatal(err)
	}
	o, err := c.CompleteUpload(t.Context(), up.Ticket)
	if err != nil || o.Key != "u/a.png" {
		t.Errorf("CompleteUpload = %+v, %v", o, err)
	}
	if got := memory.Paths(); len(got) != 1 || got[0] != "files/u/a.png" {
		t.Errorf("stored %v", got)
	}

	if o, err = c.Upload(t.Context(), "files", "b.png", bytes.NewReader(testkit.PNG), client.UploadOptions{ContentType: "image/png", Size: int64(len(testkit.PNG))}); err != nil || o.Key != "b.png" {
		t.Errorf("Upload = %+v, %v", o, err)
	}
	var e *client.Error
	if _, err = c.Upload(t.Context(), "files", "b.png", bytes.NewReader(testkit.Program), client.UploadOptions{ContentType: "image/png", Size: int64(len(testkit.Program))}); !errors.As(err, &e) || e.Code != "type_mismatch" {
		t.Errorf("a program called a picture: err = %v", err)
	}
	if _, err = c.Upload(t.Context(), "files", "b.png", bytes.NewReader(nil), client.UploadOptions{ContentType: "image/png"}); !errors.As(err, &e) || e.Code != "empty_file" {
		t.Errorf("an empty file: err = %v", err)
	}
	if err = c.Send(t.Context(), up.Request, bytes.NewReader(testkit.PNG[:5]), 5); err == nil {
		t.Error("the wrong size: no error")
	}
	if _, err = c.Upload(t.Context(), "files", "c.png", bytes.NewReader(testkit.PNG[:5]), client.UploadOptions{ContentType: "image/png", Size: 5000}); err == nil {
		t.Error("a file that was never sent in full: no error")
	}
}

// Some providers take a form. The file must come last in it.
func TestSendingAForm(t *testing.T) {
	var got []string
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("the provider was sent the API key")
		}
		if r.ContentLength <= 0 {
			t.Error("no Content-Length, which providers insist on")
		}
		form, err := r.MultipartReader()
		if err != nil {
			t.Error(err)
			return
		}
		for {
			part, err := form.NextPart()
			if err != nil {
				break
			}
			data, err := io.ReadAll(part) // which fails for the last one if the form has no end
			if err != nil {
				t.Errorf("%s: %v", part.FormName(), err)
			}
			got = append(got, part.FormName()+"="+string(data))
		}
		if r.URL.Path == "/refuse" {
			http.Error(w, "<Error>EntityTooLarge</Error>", http.StatusBadRequest)
		}
	}))
	defer provider.Close()
	c, err := client.New("https://storelet.example.com", "stl_x", client.WithHTTPClient(provider.Client()))
	if err != nil {
		t.Fatal(err)
	}
	req := client.SignedRequest{Method: http.MethodPost, URL: provider.URL, Fields: map[string]string{"b": "2", "a": "1"}, FileField: "file"}
	if err := c.Send(t.Context(), req, strings.NewReader("bytes"), 5); err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, " ") != "a=1 b=2 file=bytes" {
		t.Errorf("the form held %v", got)
	}
	req.URL += "/refuse"
	var e *client.Error
	if err := c.Send(t.Context(), req, strings.NewReader("bytes"), 5); !errors.As(err, &e) || e.Status != 400 || !strings.Contains(e.Detail, "EntityTooLarge") {
		t.Errorf("err = %v", err)
	}
}

// reach is a client for the storelet at an address, through one's own
// http.Client.
func reach(t *testing.T, address string, hc *http.Client) *client.Client {
	t.Helper()
	own := &http.Transport{}
	t.Cleanup(own.CloseIdleConnections)
	hc.Transport = own
	c, err := client.New(address, "stl_x", client.WithHTTPClient(hc))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// A redirect goes to somebody else, who must not see the API key. Another port
// of the same machine is somebody else too, and Go does not think so.
func TestTheKeyStaysWithStorelet(t *testing.T) {
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("the provider was sent the API key")
		}
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("ETag", `"theirs"`)
		_, _ = w.Write([]byte("bytes"))
	}))
	defer provider.Close()
	for name, address := range map[string]string{
		"another host": strings.Replace(provider.URL, "127.0.0.1", "localhost", 1),
		"another port": provider.URL,
	} {
		t.Run(name, func(t *testing.T) {
			storelet := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer stl_x" {
					t.Error("storelet was not sent the API key")
				}
				if r.URL.Path == "/v1/buckets/media/objects/moved.png" { // within storelet, the key goes along
					http.Redirect(w, r, "/v1/buckets/media/objects/a.png", http.StatusFound)
					return
				}
				http.Redirect(w, r, address, http.StatusFound)
			}))
			defer storelet.Close()
			f, err := reach(t, storelet.URL, &http.Client{}).Get(t.Context(), "media", "moved.png")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = f.Close() }()
			if data, _ := io.ReadAll(f); string(data) != "bytes" || f.ContentType != "image/png" || f.Size != 5 {
				t.Errorf("got %q %+v", data, f.Object)
			}
		})
	}
}

// The same host without TLS is not storelet's address either.
func TestTheKeyIsNotSentInTheClear(t *testing.T) {
	seen := map[string]string{}
	hc := &http.Client{Transport: transport(func(req *http.Request) (*http.Response, error) {
		seen[req.URL.Scheme] = req.Header.Get("Authorization")
		res := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: http.NoBody, Request: req}
		if req.URL.Scheme == "https" {
			res.StatusCode = http.StatusFound
			res.Header.Set("Location", strings.Replace(req.URL.String(), "https:", "http:", 1))
		}
		return res, nil
	})}
	c, err := client.New("https://media.example.com", "stl_x", client.WithHTTPClient(hc))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Stat(t.Context(), "b", "k"); err != nil {
		t.Fatal(err)
	}
	if seen["https"] != "Bearer stl_x" || seen["http"] != "" {
		t.Errorf("the key went %q", seen)
	}
}

// Go follows a redirected DELETE with a GET, which would download the file and
// report it deleted. A proxy that sends http to https does that to a client
// that was given the wrong address.
func TestARedirectDoesNotTurnOneRequestIntoAnother(t *testing.T) {
	for _, status := range []int{http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		same := status == http.StatusTemporaryRedirect || status == http.StatusPermanentRedirect
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			var asked []string
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				asked = append(asked, r.Method+" "+r.URL.Path)
				if !strings.HasPrefix(r.URL.Path, "/moved") {
					http.Redirect(w, r, "/moved"+r.URL.Path, status)
					return
				}
				_, _ = io.WriteString(w, "{}")
			}))
			defer s.Close()
			c := reach(t, s.URL, &http.Client{})
			_, put := c.Put(t.Context(), "b", "k", strings.NewReader("x"), client.PutOptions{})
			_, link := c.Link(t.Context(), "b", "k", time.Hour)
			for what, err := range map[string]error{"DELETE": c.Delete(t.Context(), "b", "k"), "PUT": put, "POST": link} {
				var refused *client.Error
				if same && err != nil || !same && (!errors.As(err, &refused) || refused.Status != status) {
					t.Errorf("%s: err = %v", what, err)
				}
			}
			for _, a := range asked {
				if strings.HasPrefix(a, http.MethodGet) || !same && strings.Contains(a, "/moved") {
					t.Errorf("it asked for %s", a)
				}
			}
			if _, err := c.Stat(t.Context(), "b", "k"); err != nil {
				t.Errorf("a HEAD stays one, and is followed: %v", err)
			}
		})
	}
}

func TestRedirectsWithoutEnd(t *testing.T) {
	asked := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked++
		http.Redirect(w, r, r.URL.Path, http.StatusFound)
	}))
	defer s.Close()
	if _, err := reach(t, s.URL, &http.Client{}).Get(t.Context(), "b", "k"); err == nil || asked != 10 {
		t.Errorf("asked %d times, and err = %v", asked, err)
	}

	// Somebody who brings a client of their own keeps their own rule as well.
	asked = 0
	enough := errors.New("enough")
	theirs := &http.Client{CheckRedirect: func(_ *http.Request, via []*http.Request) error {
		if len(via) == 3 {
			return enough
		}
		return nil
	}}
	if _, err := reach(t, s.URL, theirs).Get(t.Context(), "b", "k"); !errors.Is(err, enough) || asked != 3 {
		t.Errorf("asked %d times, and err = %v", asked, err)
	}
	asked = 0
	res, err := theirs.Post(s.URL, "", nil) // which follows as it did for whatever else they use it for
	if err == nil {
		_ = res.Body.Close()
	}
	if !errors.Is(err, enough) || asked != 3 {
		t.Errorf("their own client: asked %d times, and err = %v", asked, err)
	}
}

func TestMistakes(t *testing.T) {
	for _, bad := range []string{"", "storelet.example.com", "ftp://x", "http://", "http://[::1"} {
		if _, err := client.New(bad, "stl_x"); err == nil {
			t.Errorf("%q: no error", bad)
		}
	}
	c, err := client.New("http://127.0.0.1:1", "stl_x")
	if err != nil {
		t.Fatal(err)
	}
	secret := client.SignedRequest{Method: "PUT", URL: "http://127.0.0.1:1/x?signature=secret"}
	for name, call := range map[string]func() error{
		"Put": func() error {
			_, err := c.Put(t.Context(), "b", "k", strings.NewReader("x"), client.PutOptions{})
			return err
		},
		"Get":            func() error { _, err := c.Get(t.Context(), "b", "k"); return err },
		"Stat":           func() error { _, err := c.Stat(t.Context(), "b", "k"); return err },
		"Delete":         func() error { return c.Delete(t.Context(), "b", "k") },
		"Link":           func() error { _, err := c.Link(t.Context(), "b", "k", 0); return err },
		"CompleteUpload": func() error { _, err := c.CompleteUpload(t.Context(), "t"); return err },
		"Upload": func() error {
			_, err := c.Upload(t.Context(), "b", "k", strings.NewReader("x"), client.UploadOptions{Size: 1})
			return err
		},
		"Send":       func() error { return c.Send(t.Context(), secret, strings.NewReader("x"), 1) },
		"no context": func() error { var none context.Context; return c.Delete(none, "b", "k") },
		"Send, no method": func() error {
			return c.Send(t.Context(), client.SignedRequest{Method: "no method", URL: "http://x"}, strings.NewReader("x"), 1)
		},
	} {
		if err := call(); err == nil {
			t.Errorf("%s with nobody there: no error", name)
		} else if strings.Contains(err.Error(), "secret") {
			t.Errorf("%s shows the signature: %v", name, err)
		}
	}
	// Keys with characters no key can have are for storelet to refuse, in one piece.
	odd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/buckets/b/objects/a b/c?d" {
			t.Errorf("path = %q", r.URL.Path)
		}
		_, _ = io.WriteString(w, "not json")
	}))
	defer odd.Close()
	c, err = client.New(odd.URL, "stl_x", client.WithHTTPClient(odd.Client()))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Put(t.Context(), "b", "a b/c?d", strings.NewReader("x"), client.PutOptions{}); err == nil {
		t.Error("an answer that is not JSON: no error")
	}
}
