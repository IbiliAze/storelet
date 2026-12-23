package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers"
	"go.uber.org/goleak"

	"github.com/IbiliAze/storelet/api"
	"github.com/IbiliAze/storelet/internal/adapters/driving/httpapi"
	"github.com/IbiliAze/storelet/internal/app"
	"github.com/IbiliAze/storelet/internal/domain"
	"github.com/IbiliAze/storelet/internal/testkit"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

var contract = sync.OnceValues(func() (*openapi3.T, error) {
	openapi3filter.RegisterBodyDecoder("application/yaml", openapi3filter.FileBodyDecoder)
	doc, err := openapi3.NewLoader().LoadFromData(api.OpenAPI)
	if err != nil {
		return nil, err
	}
	return doc, doc.Validate(context.Background())
})

// checked is an HTTP client that fails the test when a response breaks the
// contract.
type checked struct {
	t    *testing.T
	next http.RoundTripper
}

func (c checked) RoundTrip(req *http.Request) (*http.Response, error) {
	res, err := c.next.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	doc, err := contract()
	if err != nil {
		c.t.Fatal(err)
	}
	path, params := match(doc, req.URL.Path)
	if path == "" {
		if res.StatusCode != http.StatusNotFound && res.StatusCode != http.StatusBadRequest {
			c.t.Errorf("%s %s answered %s but is not in the contract", req.Method, req.URL.Path, res.Status)
		}
		return res, nil
	}
	item := doc.Paths.Value(path)
	op := item.GetOperation(req.Method)
	if op == nil {
		if res.StatusCode != http.StatusMethodNotAllowed && req.Method != http.MethodOptions {
			c.t.Errorf("%s %s answered %s but is not in the contract", req.Method, path, res.Status)
		}
		return res, nil
	}
	c.byHand(op, req, res)
	body, err := io.ReadAll(res.Body)
	_ = res.Body.Close()
	res.Body = io.NopCloser(bytes.NewReader(body))
	if err != nil {
		return res, nil // the test looks at what was cut off
	}
	in := &openapi3filter.ResponseValidationInput{
		RequestValidationInput: &openapi3filter.RequestValidationInput{
			Request: req, PathParams: params,
			Route: &routers.Route{Spec: doc, Path: path, PathItem: item, Method: req.Method, Operation: op},
		},
		Status: res.StatusCode, Header: res.Header,
		Options: &openapi3filter.Options{IncludeResponseStatus: true},
	}
	// A file is any bytes at all: there is nothing in it to check.
	if strings.HasPrefix(res.Header.Get("Content-Type"), "application/") && strings.HasSuffix(res.Header.Get("Content-Type"), "json") {
		in.SetBodyBytes(body)
	} else {
		in.Options.ExcludeResponseBody = true
	}
	if err := openapi3filter.ValidateResponse(req.Context(), in); err != nil {
		c.t.Errorf("%s %s answered %s, which breaks the contract: %v\n%.300q", req.Method, path, res.Status, err, body)
	}
	return res, nil
}

// byHand checks what the library passes over: it looks at no HEAD, 304 or 307,
// and takes any status at all for the "default" problem.
func (c checked) byHand(op *openapi3.Operation, req *http.Request, res *http.Response) {
	declared := op.Responses.Status(res.StatusCode)
	if declared == nil {
		if res.StatusCode < 400 || req.Method != http.MethodHead && res.Header.Get("Content-Type") != "application/problem+json" {
			c.t.Errorf("%s %s answered %s (%s), which is not in the contract", req.Method, req.URL.Path, res.Status, res.Header.Get("Content-Type"))
		}
		return
	}
	// The library checks a JSON body, and is content if the answer is none.
	if got := res.Header.Get("Content-Type"); declared.Value.Content["application/json"] != nil && got != "application/json" {
		c.t.Errorf("%s %s answered %s with %q, not with JSON", req.Method, req.URL.Path, res.Status, got)
	}
	for name, header := range declared.Value.Headers {
		if header.Value.Required && res.Header.Get(name) == "" {
			c.t.Errorf("%s %s answered %s without %s", req.Method, req.URL.Path, res.Status, name)
		}
	}
}

// match finds the path in the contract. A key may hold slashes, which OpenAPI
// has no way to say.
func match(doc *openapi3.T, path string) (string, map[string]string) {
	best, params := "", map[string]string{}
	for _, candidate := range doc.Paths.InMatchingOrder() {
		want, have := strings.Split(candidate, "/"), strings.Split(path, "/")
		if want[len(want)-1] == "{key}" && len(have) > len(want) {
			have = append(have[:len(want)-1:len(want)-1], strings.Join(have[len(want)-1:], "/"))
		}
		if len(want) != len(have) {
			continue
		}
		found := map[string]string{}
		ok := true
		for i := range want {
			if name, isParam := strings.CutPrefix(want[i], "{"); isParam {
				found[strings.TrimSuffix(name, "}")] = have[i]
			} else if want[i] != have[i] {
				ok = false
			}
		}
		if ok && (best == "" || len(found) < len(params)) {
			best, params = candidate, found
		}
	}
	return best, params
}

// site is storelet over HTTP with a backend in memory.
type site struct {
	t       *testing.T
	url     string
	api     *httpapi.API
	backend *testkit.Memory
	clock   *testkit.Clock
	dial    func(ctx context.Context, network, address string) (net.Conn, error)
	client  *http.Client
	web     string // an API key that may do everything
	viewer  string // one that may only read "receipts"
	log     *syncBuffer
}

const (
	maxBytes = 1 << 20
	stall    = 10 * time.Second // how long a caller may stand still
)

func newSite(t *testing.T, change ...func(*httpapi.Deps)) *site {
	t.Helper()
	return newSiteOn(t, httptest.NewUnstartedServer(nil), new(net.Dialer).DialContext, change...)
}

// inBubble tests a site where time passes only while everybody waits. So a test
// can wait for as long as it likes, and to the second.
func inBubble(t *testing.T, test func(t *testing.T, s *site)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		network := testkit.NewNetwork()
		test(t, newSiteOn(t, &httptest.Server{Listener: network, Config: &http.Server{ReadHeaderTimeout: time.Hour}}, network.Dial))
		time.Sleep(time.Hour) // for whoever is still asleep: nobody may be when the bubble ends
	})
}

func newSiteOn(t *testing.T, server *httptest.Server, dial func(context.Context, string, string) (net.Conn, error), change ...func(*httpapi.Deps)) *site {
	t.Helper()
	s := &site{t: t, clock: testkit.NewClock(), log: &syncBuffer{}, dial: dial}
	s.backend = testkit.NewMemory(s.clock)
	s.url = "http://" + server.Listener.Addr().String()

	rules, err := domain.NewUploadRules(maxBytes, []string{"*/*"})
	if err != nil {
		t.Fatal(err)
	}
	pictures, err := domain.NewUploadRules(maxBytes, []string{"image/*"})
	if err != nil {
		t.Fatal(err)
	}
	buckets := []app.Bucket{
		{Name: testkit.Bucket("receipts"), Folder: "receipts", BackendName: "main", Rules: rules, CacheControl: "private, no-cache"},
		{Name: testkit.Bucket("avatars"), Folder: "avatars", BackendName: "main", Rules: pictures, Public: true, CacheControl: "public, max-age=300"},
		{Name: testkit.Bucket("media"), Folder: "media", BackendName: "main", Rules: rules, Public: true, Redirect: true, CacheControl: "public, max-age=300"},
	}
	all := []string{"read", "write", "delete", "list"}
	policy, err := app.NewPolicy([]app.RuleSpec{
		{Client: "web", Bucket: "receipts", Actions: all}, {Client: "web", Bucket: "avatars", Actions: all},
		{Client: "web", Bucket: "media", Actions: all}, {Client: "viewer", Bucket: "receipts", Actions: []string{"read"}},
	}, buckets)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := app.New(app.Deps{
		Buckets: buckets, Backends: map[string]app.Backend{"main": {Backend: s.backend, Location: "memory:"}}, Policy: policy, Detector: testkit.Detector{},
		Sealer: testkit.Sealer{}, Audit: &testkit.Audit{}, Clock: s.clock, IDs: &testkit.IDs{}, PublicURL: s.url,
	})
	if err != nil {
		t.Fatal(err)
	}
	web, webHash := app.NewAPIKey()
	viewer, viewerHash := app.NewAPIKey()
	s.web, s.viewer = web, viewer
	keys, err := app.NewKeyring(map[string][]string{"web": {webHash}, "viewer": {viewerHash}})
	if err != nil {
		t.Fatal(err)
	}

	deps := httpapi.Deps{
		Service: svc, Keys: keys, IDs: &testkit.IDs{}, Log: slog.New(slog.NewJSONHandler(s.log, nil)),
		CORSOrigins: []string{"https://app.example.com"}, StallTimeout: stall,
	}
	for _, c := range change {
		c(&deps)
	}
	s.api = httpapi.New(deps)
	server.Config.Handler = s.api
	server.Config.ErrorLog = slog.NewLogLogger(slog.DiscardHandler, slog.LevelError)
	server.Start()
	transport := &http.Transport{DisableCompression: true, DialContext: dial}
	t.Cleanup(func() {
		transport.CloseIdleConnections()
		server.Close() // which waits for every request to end
		// A file left open is a connection to the provider that is never used again.
		if n := s.backend.Open(); n != 0 {
			t.Errorf("%d files are still open", n)
		}
	})
	s.client = &http.Client{
		Transport:     checked{t: t, next: transport},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return s
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type reply struct {
	*http.Response
	body []byte
}

// do sends a request. Headers are "Name: value".
func (s *site) do(key, method, path string, body io.Reader, headers ...string) reply {
	s.t.Helper()
	req, err := http.NewRequestWithContext(s.t.Context(), method, s.url+path, body)
	if err != nil {
		s.t.Fatal(err)
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	for _, h := range headers {
		name, value, _ := strings.Cut(h, ": ")
		req.Header.Set(name, value)
	}
	res, err := s.client.Do(req)
	if err != nil {
		s.t.Fatalf("%s %s: %v", method, path, err)
	}
	data, err := io.ReadAll(res.Body)
	if err != nil {
		s.t.Fatal(err)
	}
	_ = res.Body.Close()
	return reply{Response: res, body: data}
}

func (s *site) post(key, path string, body any) reply {
	s.t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		s.t.Fatal(err)
	}
	return s.do(key, http.MethodPost, path, bytes.NewReader(raw), "Content-Type: application/json")
}

func (s *site) put(path string, data []byte, headers ...string) reply {
	s.t.Helper()
	r := s.do(s.web, http.MethodPut, path, bytes.NewReader(data), headers...)
	r.want(s.t, http.StatusOK)
	return r
}

func (r reply) want(t *testing.T, status int) {
	t.Helper()
	if r.StatusCode != status {
		t.Fatalf("status %d, want %d: %s", r.StatusCode, status, r.body)
	}
}

type problem struct {
	Title, Code, Detail string
	Status              int
	RequestID           string `json:"request_id"`
}

func (r reply) wantProblem(t *testing.T, status int, code string) problem {
	t.Helper()
	var p problem
	if err := json.Unmarshal(r.body, &p); err != nil {
		t.Fatalf("status %d with a body that is not a problem: %s", r.StatusCode, r.body)
	}
	if r.StatusCode != status || p.Status != status || p.Code != code {
		t.Fatalf("got %d %+v, want %d %s", r.StatusCode, p, status, code)
	}
	if p.Title == "" || p.Detail == "" || p.RequestID != r.Header.Get("X-Request-Id") || r.Header.Get("Cache-Control") != "no-store" {
		t.Errorf("problem = %+v with %v", p, r.Header)
	}
	return p
}

// says is for what a caller has to be told to put a request right.
func (p problem) says(t *testing.T, words string) problem {
	t.Helper()
	if !strings.Contains(p.Detail, words) {
		t.Errorf("the detail is %q, and should say %q", p.Detail, words)
	}
	return p
}

func decode[T any](t *testing.T, r reply) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(r.body, &v); err != nil {
		t.Fatalf("%v: %s", err, r.body)
	}
	return v
}
