// Package security attacks the built program the way somebody on the network
// could: with another client's key, with tokens that were tampered with, with
// addresses and files that are not what they seem.
package security

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/IbiliAze/storelet/internal/app"
	"github.com/IbiliAze/storelet/internal/testkit"
	"github.com/IbiliAze/storelet/test/binary"
)

func TestMain(m *testing.M) { binary.Main(m) }

const (
	signingKey = "a signing key that must not appear anywhere"
	canary     = "the canary: a file that storelet has no business reading"
)

// target is a running storelet with two clients. Alice has "receipts" to
// herself, and both may use "shared", Bob only under bob/.
type target struct {
	t          *testing.T
	at         string
	alice, bob string
	server     *binary.Server
	dir        string
}

func attack(t *testing.T) *target {
	t.Helper()
	return attackOne(t, signingKey)
}

func attackOne(t *testing.T, signingKey string) *target {
	t.Helper()
	alice, aliceHash := app.NewAPIKey()
	bob, bobHash := app.NewAPIKey()
	at := binary.Address(t)
	p := binary.New(t, fmt.Sprintf(`
listen: %[1]s
public_url: http://%[1]s
backends: { disk: { kind: local, root: $DIR/data } }
buckets:
  receipts: { backend: disk, max_bytes: 100KiB, allowed_types: ['*/*'] }
  shared: { backend: disk, max_bytes: 100KiB, allowed_types: ['*/*'] }
  pictures: { backend: disk, visibility: public, max_bytes: 100KiB, allowed_types: ['image/*'] }
clients:
  - name: alice
    key_hashes: ['%[2]s']
    allow:
      - { bucket: receipts, actions: [read, write, delete, list] }
      - { bucket: shared, actions: [read, write, delete, list] }
      - { bucket: pictures, actions: [read, write, delete, list] }
  - name: bob
    key_hashes: ['%[3]s']
    allow:
      - { bucket: shared, prefix: bob/, actions: [read, write, delete, list] }
`, at, aliceHash, bobHash), "STORELET_SIGNING_KEYS="+signingKey)
	if err := os.WriteFile(filepath.Join(p.Dir, "canary.txt"), []byte(canary), 0o600); err != nil {
		t.Fatal(err)
	}
	return &target{t: t, at: at, alice: alice, bob: bob, dir: p.Dir, server: p.Serve(at)}
}

type answer struct {
	*http.Response
	body []byte
}

// do sends one request. key is an API key, or "".
func (s *target) do(key, method, path string, body []byte, headers ...string) answer {
	s.t.Helper()
	req, err := http.NewRequestWithContext(s.t.Context(), method, "http://"+s.at+path, bytes.NewReader(body))
	if err != nil {
		s.t.Fatal(err)
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	for _, h := range headers {
		name, value, _ := strings.Cut(h, ": ")
		if name == "Host" {
			req.Host = value
			continue
		}
		req.Header.Set(name, value)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		s.t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	data, err := io.ReadAll(res.Body)
	if err != nil {
		s.t.Fatal(err)
	}
	return answer{res, data}
}

func (s *target) post(key, path string, in any) answer {
	s.t.Helper()
	body, err := json.Marshal(in)
	if err != nil {
		s.t.Fatal(err)
	}
	return s.do(key, http.MethodPost, path, body, "Content-Type: application/json")
}

// must is do for a request that has to work, or the attack proves nothing.
func (s *target) must(a answer) answer {
	s.t.Helper()
	if a.StatusCode >= 300 {
		s.t.Fatalf("%s %s: %s %s", a.Request.Method, a.Request.URL.Path, a.Status, a.body)
	}
	return a
}

type upload struct {
	Request struct {
		Method, URL string
		Headers     map[string]string
	}
	Ticket string
}

func (s *target) start(key, bucket, name, mediaType string, size int) upload {
	s.t.Helper()
	var up upload
	a := s.must(s.post(key, "/v1/buckets/"+bucket+"/uploads", map[string]any{"key": name, "content_type": mediaType, "size": size}))
	if err := json.Unmarshal(a.body, &up); err != nil {
		s.t.Fatal(err)
	}
	return up
}

// send makes the signed request, for which nobody needs a key.
func (s *target) send(up upload, data []byte) answer {
	s.t.Helper()
	var headers []string
	for name, value := range up.Request.Headers {
		headers = append(headers, name+": "+value)
	}
	return s.do("", up.Request.Method, strings.TrimPrefix(up.Request.URL, "http://"+s.at), data, headers...)
}

func (s *target) complete(key, ticket string) answer {
	s.t.Helper()
	return s.post(key, "/v1/uploads/complete", map[string]any{"ticket": ticket})
}

// link returns the path of a link to a file, without the address.
func (s *target) link(key, bucket, name string) string {
	s.t.Helper()
	var l struct{ URL string }
	if err := json.Unmarshal(s.must(s.post(key, "/v1/buckets/"+bucket+"/links", map[string]any{"key": name})).body, &l); err != nil {
		s.t.Fatal(err)
	}
	path, ours := strings.CutPrefix(l.URL, "http://"+s.at)
	if !ours {
		s.t.Fatalf("the link goes to %s", l.URL)
	}
	return path
}

// stored lists every file on the backend's disk.
func (s *target) stored() []string {
	s.t.Helper()
	list := []string{}
	err := filepath.WalkDir(s.dir, func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			list = append(list, strings.TrimPrefix(path, s.dir))
		}
		return err
	})
	if err != nil {
		s.t.Fatal(err)
	}
	return list
}

func TestNobodyLearnsWhichBucketsExist(t *testing.T) {
	s := attack(t)
	s.must(s.do(s.alice, http.MethodPut, "/v1/buckets/receipts/objects/u/1.pdf", testkit.PDF))
	for who, key := range map[string]string{"bob": s.bob, "nobody": ""} {
		for _, try := range []struct {
			method, path string
			in           any
		}{
			{http.MethodGet, "/v1/buckets/%s/objects", nil},
			{http.MethodGet, "/v1/buckets/%s/objects/u/1.pdf", nil},
			{http.MethodHead, "/v1/buckets/%s/objects/u/1.pdf", nil},
			{http.MethodPut, "/v1/buckets/%s/objects/u/1.pdf", nil},
			{http.MethodDelete, "/v1/buckets/%s/objects/u/1.pdf", nil},
			{http.MethodPost, "/v1/buckets/%s/uploads", map[string]any{"key": "u/1.pdf", "content_type": "application/pdf", "size": 10}},
			{http.MethodPost, "/v1/buckets/%s/links", map[string]any{"key": "u/1.pdf"}},
		} {
			seen := map[string]string{}
			for _, bucket := range []string{"receipts", "nowhere"} {
				path := fmt.Sprintf(try.path, bucket)
				var a answer
				if try.in != nil {
					a = s.post(key, path, try.in)
				} else {
					a = s.do(key, try.method, path, nil, "X-Request-Id: same")
				}
				if a.StatusCode != http.StatusNotFound && a.StatusCode != http.StatusUnauthorized {
					t.Errorf("%s: %s %s: %s", who, try.method, path, a.Status)
				}
				a.Header.Del("Date")
				a.Header.Del("X-Request-Id")
				id := ""
				var p struct {
					ID string `json:"request_id"`
				}
				if json.Unmarshal(a.body, &p) == nil {
					id = p.ID
				}
				seen[bucket] = fmt.Sprintf("%s %v %s", a.Status, a.Header, strings.ReplaceAll(string(a.body), id, ""))
			}
			if seen["receipts"] != seen["nowhere"] {
				t.Errorf("%s can tell them apart with %s %s:\n%s\n%s", who, try.method, try.path, seen["receipts"], seen["nowhere"])
			}
		}
	}
	if got := s.must(s.do(s.alice, http.MethodGet, "/v1/buckets/receipts/objects/u/1.pdf", nil)).body; !bytes.Equal(got, testkit.PDF) {
		t.Error("Alice's file was touched")
	}
}

func TestARuleStopsAtItsPrefix(t *testing.T) {
	s := attack(t)
	s.must(s.do(s.alice, http.MethodPut, "/v1/buckets/shared/objects/alice/1.pdf", testkit.PDF))
	s.must(s.do(s.alice, http.MethodPut, "/v1/buckets/shared/objects/bobby/1.pdf", testkit.PDF)) // starts like bob/, and is not in it
	s.must(s.do(s.bob, http.MethodPut, "/v1/buckets/shared/objects/bob/1.pdf", testkit.PDF))
	for _, key := range []string{"alice/1.pdf", "bobby/1.pdf", "bob"} {
		for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodPut, http.MethodDelete} {
			if a := s.do(s.bob, method, "/v1/buckets/shared/objects/"+key, testkit.PDF); a.StatusCode != http.StatusForbidden {
				t.Errorf("%s %s: %s", method, key, a.Status)
			}
		}
	}
	for _, prefix := range []string{"", "b", "bob", "alice/", "bobby/"} {
		if a := s.do(s.bob, http.MethodGet, "/v1/buckets/shared/objects?prefix="+prefix, nil); a.StatusCode != http.StatusForbidden {
			t.Errorf("listing %q: %s %s", prefix, a.Status, a.body)
		}
	}
	if a := s.must(s.do(s.bob, http.MethodGet, "/v1/buckets/shared/objects?prefix=bob/", nil)); strings.Contains(string(a.body), "alice") {
		t.Errorf("Bob sees %s", a.body)
	}
}

func TestATicketIsNoUseToAnybodyElse(t *testing.T) {
	s := attack(t)
	up := s.start(s.alice, "shared", "bob/from-alice.pdf", "application/pdf", len(testkit.PDF))
	s.must(s.send(up, testkit.PDF))
	for who, key := range map[string]string{"bob": s.bob, "nobody": ""} {
		if a := s.complete(key, up.Ticket); a.StatusCode < 400 || a.StatusCode >= 500 {
			t.Errorf("%s completed Alice's upload: %s", who, a.Status)
		}
	}
	s.must(s.complete(s.alice, up.Ticket))
}

// Every token storelet gives out is tried changed, cut short, made longer and
// used for something else.
func TestForgedTokens(t *testing.T) {
	s := attack(t)
	for i := range 3 {
		s.must(s.do(s.alice, http.MethodPut, fmt.Sprintf("/v1/buckets/receipts/objects/u/%d.pdf", i), testkit.PDF))
	}
	link := strings.TrimPrefix(s.link(s.alice, "receipts", "u/1.pdf"), "/v1/transfers/")
	up := s.start(s.alice, "receipts", "u/new.pdf", "application/pdf", len(testkit.PDF))
	transfer := up.Request.URL[strings.LastIndex(up.Request.URL, "/")+1:]
	var page struct {
		Next string `json:"next_cursor"`
	}
	if err := json.Unmarshal(s.must(s.do(s.alice, http.MethodGet, "/v1/buckets/receipts/objects?limit=1", nil)).body, &page); err != nil || page.Next == "" {
		t.Fatalf("no cursor: %v", err)
	}
	uses := map[string]func(token string) answer{
		"link": func(token string) answer { return s.do("", http.MethodGet, "/v1/transfers/"+token, nil) },
		"transfer": func(token string) answer {
			return s.do("", http.MethodPut, "/v1/transfers/"+token, testkit.PDF, "Content-Type: application/pdf")
		},
		"ticket": func(token string) answer { return s.complete(s.alice, token) },
		"cursor": func(token string) answer {
			return s.do(s.alice, http.MethodGet, "/v1/buckets/receipts/objects?limit=1&cursor="+token, nil)
		},
	}
	tokens := map[string]string{"link": link, "transfer": transfer, "ticket": up.Ticket, "cursor": page.Next}

	refused := func(use, what, token string) {
		t.Helper()
		if a := uses[use](token); a.StatusCode < 400 || a.StatusCode >= 500 {
			t.Errorf("a %s that was %s: %s %s", use, what, a.Status, a.body)
		}
	}
	for use, token := range tokens {
		for i := range token {
			other := byte('A')
			if token[i] == other {
				other = 'B'
			}
			refused(use, fmt.Sprintf("changed at %d", i), token[:i]+string(other)+token[i+1:])
		}
		// The last character can carry bits that a careless decoder drops.
		for _, last := range "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_" {
			if changed := token[:len(token)-1] + string(last); changed != token {
				refused(use, "spelled another way", changed)
			}
		}
		refused(use, "cut short", token[:len(token)-1])
		refused(use, "cut to its head", token[:28])
		refused(use, "made longer", token+"A")
		refused(use, "doubled", token+token)
		for from, another := range tokens {
			if from != use {
				refused(use, "really a "+from, another)
			}
		}
	}
	// A cursor is for one listing, and for whoever asked for it.
	for _, try := range []struct{ key, path string }{
		{s.alice, "/v1/buckets/shared/objects?limit=1&cursor="},
		{s.alice, "/v1/buckets/receipts/objects?limit=1&prefix=u/&cursor="},
		{s.bob, "/v1/buckets/shared/objects?limit=1&prefix=bob/&cursor="},
	} {
		if a := s.do(try.key, http.MethodGet, try.path+page.Next, nil); a.StatusCode != http.StatusBadRequest {
			t.Errorf("a cursor from another listing at %s: %s", try.path, a.Status)
		}
	}
	// None of that wore them out.
	for use, token := range tokens {
		if use != "ticket" {
			s.must(uses[use](token))
		}
	}
	s.must(uses["ticket"](up.Ticket))

	// Another storelet's tokens are no good here.
	stranger := attackOne(t, "the signing key of somebody else's storelet")
	stranger.must(stranger.do(stranger.alice, http.MethodPut, "/v1/buckets/receipts/objects/u/1.pdf", testkit.PDF))
	if a := s.do("", http.MethodGet, stranger.link(stranger.alice, "receipts", "u/1.pdf"), nil); a.StatusCode != http.StatusNotFound {
		t.Errorf("another storelet's link: %s", a.Status)
	}
}

func TestPathTricks(t *testing.T) {
	s := attack(t)
	before := s.stored()
	const objects = "/v1/buckets/receipts/objects/"
	for _, target := range []string{
		objects + "../../../canary.txt", objects + "..%2f..%2f..%2fcanary.txt", objects + "%2e%2e/%2e%2e/canary.txt",
		objects + "%2e%2e%2f%2e%2e%2fcanary.txt", objects + "..%5c..%5ccanary.txt", objects + "u/..%00/canary.txt",
		objects + "%252e%252e%252fcanary.txt", objects + "u/%2e/x", objects + "u//x", objects + "/etc/passwd", objects + "%2fetc%2fpasswd",
		objects + "_pending/x", objects + "%5fpending/x", objects + ".hidden", objects + "u/.meta.json", objects + "a%0d%0aX-Evil:%201",
		objects + "caf%c3%a9.png", objects + "%ff%fe", objects + "a%20b", objects + "u/%e2%80%ae.png", objects + strings.Repeat("a", 1025),
		"/v1/buckets/..%2freceipts/objects/x", "/v1/buckets/%2e%2e/objects/x", "/v1/../canary.txt", "//canary.txt",
		"/v1/transfers/..%2f..%2fcanary.txt", "/v1/transfers/", "http://evil.example/v1/buckets/receipts/objects/../x",
	} {
		for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
			status, answer := s.raw(method + " " + target + " HTTP/1.1\r\nHost: " + s.at + "\r\nAuthorization: Bearer " + s.alice +
				"\r\nContent-Length: 4\r\nConnection: close\r\n\r\nevil")
			if status < 400 || status >= 500 {
				t.Errorf("%s %.80s: %d", method, target, status)
			}
			if strings.Contains(answer, canary) || strings.Contains(answer, "X-Evil: 1\r\n") {
				t.Errorf("%s %.80s: %s", method, target, answer)
			}
		}
	}
	if after := s.stored(); !slices.Equal(before, after) {
		t.Errorf("files on disk before %v and after %v", before, after)
	}
}

// raw sends bytes as they are, because Go's client tidies a request up.
func (s *target) raw(request string) (status int, answer string) {
	s.t.Helper()
	conn, err := net.Dial("tcp", s.at)
	if err != nil {
		s.t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_, _ = io.WriteString(conn, request)
	data, _ := io.ReadAll(bufio.NewReader(conn))
	_, _ = fmt.Sscanf(string(data), "HTTP/1.1 %d", &status)
	return status, string(data)
}

func TestDisguisedFiles(t *testing.T) {
	s := attack(t)
	before := s.stored()
	svg := []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`)
	for name, tc := range map[string]struct {
		data     []byte
		declared string
	}{
		"a Linux program":        {testkit.Program, "image/png"},
		"a Windows program":      {append([]byte("MZ\x90\x00\x03\x00\x00\x00"), make([]byte, 500)...), "image/png"},
		"a shell script":         {[]byte("#!/bin/sh\nrm -rf /\n"), "image/jpeg"},
		"a page":                 {[]byte("<!doctype html><html><script>alert(1)</script></html>"), "image/png"},
		"a page after spaces":    {[]byte("\n\n   <html><script>alert(1)</script></html>"), "image/gif"},
		"a drawing with script":  {svg, "image/png"},
		"a document":             {testkit.PDF, "image/webp"},
		"an archive":             {append([]byte("PK\x03\x04\x14\x00\x00\x00"), make([]byte, 500)...), "image/png"},
		"plain text":             {[]byte("just some words"), "image/png"},
		"a type nobody allowed":  {testkit.PDF, "application/pdf"},
		"a program, undeclared":  {testkit.Program, ""},
		"nonsense for a type":    {testkit.PNG, "image/png; \"; evil"},
		"more than one's worth":  {append(slices.Clone(testkit.PNG), make([]byte, 100<<10)...), "image/png"},
		"a picture that isn't a": {testkit.PNG, "image/jpeg"},
	} {
		a := s.do(s.alice, http.MethodPut, "/v1/buckets/pictures/objects/x.png", tc.data, "Content-Type: "+tc.declared)
		if a.StatusCode < 400 || a.StatusCode >= 500 {
			t.Errorf("%s, sent through storelet: %s %s", name, a.Status, a.body)
		}
		// The signed way, storelet first sees the bytes on completion.
		started := s.post(s.alice, "/v1/buckets/pictures/uploads", map[string]any{"key": "x.png", "content_type": tc.declared, "size": len(tc.data)})
		if started.StatusCode != http.StatusCreated {
			continue // refused before anything was sent, which will do
		}
		var up upload
		_ = json.Unmarshal(started.body, &up)
		s.must(s.send(up, tc.data))
		if a := s.complete(s.alice, up.Ticket); a.StatusCode < 400 || a.StatusCode >= 500 {
			t.Errorf("%s, sent the signed way: %s %s", name, a.Status, a.body)
		}
	}
	if after := s.stored(); !slices.Equal(before, after) {
		t.Errorf("something was kept: %v", after)
	}

	// What may run script is kept if the bucket allows it, and is never shown
	// as a page on storelet's address.
	sheet := []byte(`<x:script xmlns:x="http://www.w3.org/1999/xhtml">alert(1)</x:script>`)
	for name, file := range map[string]struct {
		data []byte
		as   string
	}{
		"page.html":   {[]byte("<!doctype html><script>alert(1)</script>"), "text/html"},
		"drawing.svg": {svg, "image/svg+xml"},
		"sheet.xsl":   {sheet, "text/xsl"}, // XML by a name that is easily forgotten
	} {
		s.must(s.do(s.alice, http.MethodPut, "/v1/buckets/receipts/objects/"+name, file.data, "Content-Type: "+file.as))
		for how, a := range map[string]answer{
			"read": s.do(s.alice, http.MethodGet, "/v1/buckets/receipts/objects/"+name, nil),
			"link": s.do("", http.MethodGet, s.link(s.alice, "receipts", name), nil),
		} {
			h := a.Header
			if h.Get("Content-Disposition") != "attachment" || h.Get("X-Content-Type-Options") != "nosniff" || !strings.Contains(h.Get("Content-Security-Policy"), "sandbox") {
				t.Errorf("%s by %s: %v", name, how, h)
			}
		}
	}
	// A picture with a page hidden after its first bytes stays a picture.
	both := append([]byte("GIF89a/*"), []byte("*/=1;//<html><script>alert(1)</script>")...)
	s.must(s.do(s.alice, http.MethodPut, "/v1/buckets/pictures/objects/both.gif", both))
	if h := s.do("", http.MethodGet, "/v1/buckets/pictures/objects/both.gif", nil).Header; h.Get("Content-Type") != "image/gif" || h.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("a picture that is also a script: %v", h)
	}
}

// A request must not be able to choose where storelet's links lead, or write
// into its answers and its log.
func TestHeadersSteerNothing(t *testing.T) {
	s := attack(t)
	s.must(s.do(s.alice, http.MethodPut, "/v1/buckets/receipts/objects/a.pdf", testkit.PDF))
	for _, headers := range [][]string{
		{"Host: evil.example"},
		{"X-Forwarded-Host: evil.example", "X-Forwarded-Proto: https", "Forwarded: host=evil.example"},
	} {
		a := s.must(s.do(s.alice, http.MethodPost, "/v1/buckets/receipts/links", []byte(`{"key":"a.pdf"}`), append(headers, "Content-Type: application/json")...))
		if strings.Contains(string(a.body), "evil") || !strings.Contains(string(a.body), s.at) {
			t.Errorf("%v: %s", headers, a.body)
		}
	}
	for _, method := range []string{http.MethodTrace, http.MethodPatch, "PROPFIND"} {
		if a := s.do(s.alice, method, "/v1/buckets/receipts/objects/a.pdf", nil, "X-Http-Method-Override: DELETE"); a.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s: %s", method, a.Status)
		}
	}
	ranges := "bytes=" + strings.TrimSuffix(strings.Repeat("0-,", 1000), ",")
	if a := s.do(s.alice, http.MethodGet, "/v1/buckets/receipts/objects/a.pdf", nil, "Range: "+ranges); len(a.body) > len(testkit.PDF) {
		t.Errorf("a thousand ranges: %s, %d bytes", a.Status, len(a.body))
	}
	for name, request := range map[string]string{
		"two lengths":        "PUT /v1/buckets/receipts/objects/b.pdf HTTP/1.1\r\nHost: x\r\nContent-Length: 4\r\nContent-Length: 40\r\nConnection: close\r\n\r\nevil",
		"length and chunks":  "PUT /v1/buckets/receipts/objects/b.pdf HTTP/1.1\r\nHost: x\r\nContent-Length: 4\r\nTransfer-Encoding: chunked, identity\r\nConnection: close\r\n\r\n0\r\n\r\n",
		"a huge header":      "GET /healthz HTTP/1.1\r\nHost: x\r\nX-Big: " + strings.Repeat("x", 100<<10) + "\r\nConnection: close\r\n\r\n",
		"a header in a type": "PUT /v1/buckets/receipts/objects/b.pdf HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer " + s.alice + "\r\nContent-Type: a/b\rX-Evil: 1\r\nContent-Length: 4\r\nConnection: close\r\n\r\nevil",
	} {
		if status, answer := s.raw(request); status < 400 || strings.Contains(answer, "X-Evil: 1\r\n") {
			t.Errorf("%s: %d %.300s", name, status, answer)
		}
	}
}

func TestNothingSecretIsWrittenDown(t *testing.T) {
	s := attack(t)
	s.must(s.do(s.alice, http.MethodPut, "/v1/buckets/receipts/objects/a.pdf", testkit.PDF))
	link := s.link(s.alice, "receipts", "a.pdf")
	s.must(s.do("", http.MethodGet, link, nil))
	up := s.start(s.alice, "receipts", "b.pdf", "application/pdf", len(testkit.PDF))
	s.must(s.send(up, testkit.PDF))
	s.must(s.complete(s.alice, up.Ticket))
	s.do(s.bob, http.MethodGet, "/v1/buckets/receipts/objects/a.pdf", nil)
	s.do("stl_a-wrong-key", http.MethodGet, "/v1/buckets/receipts/objects/a.pdf", nil)
	s.do(s.alice, http.MethodPost, "/v1/uploads/complete", []byte(`{"ticket":"`+up.Ticket[:40]+`"}`), "Content-Type: application/json")
	s.server.Stop()

	secrets := map[string]string{
		"an API key": s.alice, "a wrong API key": "stl_a-wrong-key", "the signing key": signingKey,
		"a link": strings.TrimPrefix(link, "/v1/transfers/"), "a signed upload": up.Request.URL[strings.LastIndex(up.Request.URL, "/")+1:], "a ticket": up.Ticket[:40],
	}
	for _, name := range slices.Sorted(maps.Keys(secrets)) {
		if strings.Contains(s.server.Log(), secrets[name]) {
			t.Errorf("the log holds %s", name)
		}
		if strings.Contains(s.server.Audit(), secrets[name]) {
			t.Errorf("the audit log holds %s", name)
		}
	}
	for _, want := range []string{`"client":"alice","action":"write"`, `"client":"bob","action":"read","bucket":"receipts","target":"a.pdf","decision":"deny"`} {
		if !strings.Contains(s.server.Audit(), want) {
			t.Errorf("the audit log lacks %s:\n%s", want, s.server.Audit())
		}
	}
}
