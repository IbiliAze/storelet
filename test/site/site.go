// Package site runs storelet's real HTTP API over a backend in memory, for the
// tests of the things that call it.
package site

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/IbiliAze/storelet/internal/adapters/driving/httpapi"
	"github.com/IbiliAze/storelet/internal/app"
	"github.com/IbiliAze/storelet/internal/domain"
	"github.com/IbiliAze/storelet/internal/ports"
	"github.com/IbiliAze/storelet/internal/testkit"
)

// Site is a running storelet with two buckets, "files" and "media". Media
// redirects.
type Site struct {
	URL    string
	Key    string // an API key that may do everything in both
	HTTP   *http.Client
	Memory *testkit.Memory
	Clock  *testkit.Clock
}

// receiving gives the in-memory backend signed uploads that come back to
// storelet, as local disk's do, so that a client has somewhere real to send.
type receiving struct {
	*testkit.Memory
	url string
}

func (r *receiving) SignUpload(ctx context.Context, in ports.SignUploadInput) (domain.SignedRequest, error) {
	if _, err := r.Memory.SignUpload(ctx, in); err != nil {
		return domain.SignedRequest{}, err
	}
	g := domain.UploadGrant{Backend: "main", Path: in.Path, MediaType: in.MediaType, Size: in.Size, ExpiresAt: in.ExpiresAt}
	return domain.SignedRequest{
		Method: http.MethodPut, URL: r.url + "/v1/transfers/" + testkit.Sealer{}.Seal(domain.PurposeTransfer, g.Encode()),
		Headers: map[string]string{"Content-Type": in.MediaType.String()},
	}, nil
}

// New starts one and stops it when the test ends.
func New(t *testing.T) *Site {
	t.Helper()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	server := httptest.NewUnstartedServer(nil)
	transport := &http.Transport{}
	s := &Site{URL: "http://" + server.Listener.Addr().String(), Clock: testkit.NewClock(), HTTP: &http.Client{Transport: transport}}
	s.Memory = testkit.NewMemory(s.Clock)

	rules, err := domain.NewUploadRules(1<<20, []string{"*/*"})
	must(err)
	buckets := []app.Bucket{
		{Name: testkit.Bucket("files"), Folder: "files", BackendName: "main", Rules: rules, CacheControl: "no-cache"},
		{Name: testkit.Bucket("media"), Folder: "media", BackendName: "main", Rules: rules, CacheControl: "no-cache", Redirect: true},
	}
	all := []string{"read", "write", "delete", "list"}
	policy, err := app.NewPolicy([]app.RuleSpec{{Client: "c", Bucket: "files", Actions: all}, {Client: "c", Bucket: "media", Actions: all}}, buckets)
	must(err)
	svc, err := app.New(app.Deps{
		Buckets: buckets, Backends: map[string]app.Backend{"main": {Backend: &receiving{s.Memory, s.URL}, Location: "memory:"}}, Policy: policy,
		Detector: testkit.Detector{}, Sealer: testkit.Sealer{}, Audit: &testkit.Audit{}, Clock: s.Clock, IDs: &testkit.IDs{}, PublicURL: s.URL,
	})
	must(err)
	key, hash := app.NewAPIKey()
	s.Key = key
	ring, err := app.NewKeyring(map[string][]string{"c": {hash}})
	must(err)
	server.Config.Handler = httpapi.New(httpapi.Deps{Service: svc, Keys: ring, IDs: &testkit.IDs{}, Log: slog.New(slog.DiscardHandler), StallTimeout: time.Minute})
	server.Start()
	t.Cleanup(func() { transport.CloseIdleConnections(); server.Close() })
	return s
}
