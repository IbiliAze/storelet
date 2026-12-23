package app_test

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/IbiliAze/storelet/internal/app"
	"github.com/IbiliAze/storelet/internal/domain"
	"github.com/IbiliAze/storelet/internal/ports"
	"github.com/IbiliAze/storelet/internal/testkit"
)

// world is a small storelet: two backends, three buckets and three clients.
type world struct {
	t         *testing.T
	svc       *app.Service
	main, cdn *testkit.Memory
	audit     *testkit.Audit
	clock     *testkit.Clock
}

func rules(t testing.TB, maxBytes int64, types ...string) domain.UploadRules {
	t.Helper()
	r, err := domain.NewUploadRules(maxBytes, types)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

var specs = []app.RuleSpec{
	{Client: "web", Bucket: "avatars", Actions: []string{"read", "write", "delete", "list"}},
	{Client: "web", Bucket: "receipts", Prefix: "u/", Actions: []string{"read", "write", "delete", "list"}},
	{Client: "web", Bucket: "media", Actions: []string{"read", "write"}},
	{Client: "viewer", Bucket: "avatars", Actions: []string{"read"}},
}

func deps(t testing.TB, clock *testkit.Clock, main, cdn ports.Backend, audit ports.AuditSink) app.Deps {
	t.Helper()
	buckets := []app.Bucket{
		{Name: testkit.Bucket("avatars"), Folder: "avatars", BackendName: "main", Public: true, CacheControl: "public, max-age=60", Rules: rules(t, 10_000, "image/*", "text/html")},
		{Name: testkit.Bucket("receipts"), Folder: "Old Receipts", BackendName: "main", Rules: rules(t, 10_000, "application/pdf", "image/png")},
		{Name: testkit.Bucket("media"), Folder: "", BackendName: "cdn", Public: true, Redirect: true, Rules: rules(t, 10_000, "*/*")},
	}
	policy, err := app.NewPolicy(specs, buckets)
	if err != nil {
		t.Fatal(err)
	}
	return app.Deps{
		Buckets: buckets, Policy: policy,
		Backends: map[string]app.Backend{"main": {Backend: main, Location: "memory:main"}, "cdn": {Backend: cdn, Location: "memory:cdn"}},
		Detector: testkit.Detector{}, Sealer: testkit.Sealer{}, Audit: audit, Clock: clock, IDs: &testkit.IDs{},
		PublicURL: "https://media.example.com",
	}
}

func newWorld(t *testing.T) *world {
	t.Helper()
	w := &world{t: t, clock: testkit.NewClock(), audit: &testkit.Audit{}}
	w.main, w.cdn = testkit.NewMemory(w.clock), testkit.NewMemory(w.clock)
	svc, err := app.New(deps(t, w.clock, w.main, w.cdn, w.audit))
	if err != nil {
		t.Fatal(err)
	}
	w.svc = svc
	t.Cleanup(func() {
		if n := w.main.Open() + w.cdn.Open(); n != 0 {
			t.Errorf("%d files were opened and never closed", n)
		}
	})
	return w
}

func as(client string) context.Context { return app.WithClient(context.Background(), client) }

var nobody = context.Background()

func (w *world) put(ctx context.Context, bucket, key string, data []byte, declared string) (domain.Object, error) {
	return w.svc.Put(ctx, app.PutInput{Bucket: bucket, Key: key, Body: reader(data), Size: int64(len(data)), Declared: declared})
}

func (w *world) mustPut(bucket, key string, data []byte) domain.Object {
	w.t.Helper()
	o, err := w.put(as("web"), bucket, key, data, "")
	if err != nil {
		w.t.Fatalf("put %s/%s: %v", bucket, key, err)
	}
	return o
}

func (w *world) wantAudit(want ...ports.AuditEntry) {
	w.t.Helper()
	got := w.audit.Take()
	if len(got) != len(want) {
		w.t.Fatalf("audit has %d entries, want %d: %+v", len(got), len(want), got)
	}
	for i := range want {
		want[i].At = w.clock.Now()
		if got[i] != want[i] {
			w.t.Errorf("audit[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func wantErr(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("err = %v, want %v", err, want)
	}
}

func readAll(t *testing.T, r io.ReadCloser) []byte {
	t.Helper()
	data, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	return data
}

const minute = time.Minute
