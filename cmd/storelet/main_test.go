package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/IbiliAze/storelet/client"
	"github.com/IbiliAze/storelet/internal/app"
	"github.com/IbiliAze/storelet/internal/config"
	"github.com/IbiliAze/storelet/internal/testkit"
)

func TestMain(m *testing.M) {
	if os.Getenv("STORELET_LIVE_CONFIG") != "" {
		os.Exit(m.Run()) // Google's SDK keeps connections open that nothing can close
	}
	// Go's server stays for half a second with a caller whose request it did not
	// read to the end.
	goleak.VerifyTestMain(m, goleak.IgnoreAnyFunction("net/http.(*conn).closeWriteAndWait"))
}

type buffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *buffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *buffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

// home is a folder with a config in it that keeps two backends on disk.
type home struct {
	t      *testing.T
	dir    string
	config string
	key    string
	env    []string
}

func newHome(t *testing.T, extra string) *home {
	t.Helper()
	h := &home{t: t, dir: t.TempDir()}
	key, hash := app.NewAPIKey()
	h.key = key
	h.config = filepath.Join(h.dir, "storelet.yaml")
	h.env = []string{"STORELET_SIGNING_KEYS=" + strings.Repeat("k", 40)}
	h.write(fmt.Sprintf(`
listen: 127.0.0.1:0
public_url: http://storelet.test
backends:
  one: { kind: local, root: %[1]s/one }
  two: { kind: local, root: %[1]s/two }
buckets:
  files: { backend: one, max_bytes: 1MiB, allowed_types: ['*/*'] }
clients:
  - name: web
    key_hashes: ['%[2]s']
    allow: [{ bucket: files, actions: [read, write, delete, list] }]
%[3]s`, h.dir, hash, extra))
	return h
}

func (h *home) write(config string) {
	h.t.Helper()
	if err := os.WriteFile(h.config, []byte(config), 0o600); err != nil {
		h.t.Fatal(err)
	}
}

func (h *home) run(args ...string) (code int, out, errOut string) {
	return try(h.t, h.env, "", append(args, "--config", h.config)...)
}

// try runs one command to its end. One that serves when it should have refused
// to is stopped after a while.
func try(t *testing.T, env []string, stdin string, args ...string) (code int, out, errOut string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var o, e buffer
	code = run(ctx, args, env, strings.NewReader(stdin), &o, &e)
	return code, o.String(), e.String()
}

type server struct {
	url         string
	stop        context.CancelFunc
	done        chan int
	out, errOut *buffer
	client      *client.Client
	http        *http.Client
}

func (h *home) serve(args ...string) *server {
	h.t.Helper()
	ctx, stop := context.WithCancel(context.Background())
	s := &server{stop: stop, done: make(chan int, 1), out: &buffer{}, errOut: &buffer{}}
	go func() {
		s.done <- run(ctx, append([]string{"serve", "--config", h.config}, args...), h.env, strings.NewReader(""), s.out, s.errOut)
	}()
	h.t.Cleanup(func() { stop(); s.wait(h.t) })
	addr := ""
	eventually(h.t, "it listens", func() bool {
		if m := regexp.MustCompile(`"addr":"([^"]+)"`).FindStringSubmatch(s.errOut.String()); m != nil {
			addr = m[1]
		}
		return addr != ""
	}, s.errOut)
	s.url = "http://" + addr
	transport := &http.Transport{}
	h.t.Cleanup(transport.CloseIdleConnections)
	s.http = &http.Client{Transport: transport}
	c, err := client.New(s.url, h.key, client.WithHTTPClient(s.http))
	if err != nil {
		h.t.Fatal(err)
	}
	s.client = c
	return s
}

func (s *server) wait(t *testing.T) int {
	t.Helper()
	select {
	case code := <-s.done:
		s.done <- code
		return code
	case <-time.After(10 * time.Second):
		t.Fatalf("it never stopped:\n%s", s.errOut)
		return -1
	}
}

func eventually(t *testing.T, what string, ok func() bool, log fmt.Stringer) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("never happened: %s\n%s", what, log)
		}
	}
}

func TestServeStoresAndStops(t *testing.T) {
	h := newHome(t, "")
	s := h.serve()
	if _, err := s.client.Put(t.Context(), "files", "a.png", bytes.NewReader(testkit.PNG), client.PutOptions{}); err != nil {
		t.Fatal(err)
	}
	s.stop()
	if code := s.wait(t); code != 0 || !strings.Contains(s.errOut.String(), `"msg":"stopping"`) || strings.Contains(s.errOut.String(), "swept") {
		t.Errorf("exit code %d:\n%s", code, s.errOut)
	}
	type entry struct{ Msg, Client, Action, Bucket, Target, Decision, Outcome string }
	var audit entry
	for line := range strings.Lines(s.out.String()) {
		var e entry
		if err := json.Unmarshal([]byte(line), &e); err != nil || e.Msg != "audit" {
			t.Fatalf("standard output is the audit log and nothing else: %v\n%s", err, line)
		}
		if e.Client != "" {
			audit = e
		}
	}
	if audit.Client != "web" || audit.Action != "write" || audit.Target != "a.png" || audit.Outcome != "ok" {
		t.Errorf("audit = %+v", audit)
	}

	// The file outlives the process.
	s = h.serve()
	f, err := s.client.Get(t.Context(), "files", "a.png")
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(f)
	_ = f.Close()
	if !bytes.Equal(data, testkit.PNG) {
		t.Errorf("%d bytes came back", len(data))
	}
}

// slow sends its bytes only when told to.
type slow struct {
	first, rest io.Reader
	started     chan struct{}
	goOn        chan struct{}
	once        sync.Once
}

func (s *slow) Read(p []byte) (int, error) {
	if n, err := s.first.Read(p); err == nil {
		return n, nil
	}
	s.once.Do(func() { close(s.started); <-s.goOn })
	return s.rest.Read(p)
}

// arriving waits until the server has some of an upload on its disk. Before
// that, stopping would only turn the connection away.
func (h *home) arriving(s *server) {
	h.t.Helper()
	eventually(h.t, "the upload is arriving", func() bool {
		files, _ := os.ReadDir(filepath.Join(h.dir, "one", "tmp"))
		return len(files) > 0
	}, s.errOut)
}

func TestStoppingLetsAnUploadFinish(t *testing.T) {
	h := newHome(t, "shutdown_delay: 1s")
	s := h.serve()
	body := &slow{first: bytes.NewReader(testkit.PNG[:4000]), rest: bytes.NewReader(testkit.PNG[4000:]), started: make(chan struct{}), goOn: make(chan struct{})}
	stored := make(chan error, 1)
	go func() {
		_, err := s.client.Put(context.Background(), "files", "slow.png", body, client.PutOptions{Size: int64(len(testkit.PNG))})
		stored <- err
	}()
	<-body.started
	h.arriving(s)
	s.stop()
	eventually(t, "readyz says it is stopping, while it still answers", func() bool {
		res, err := s.http.Get(s.url + "/readyz")
		if err != nil {
			t.Fatalf("it stopped answering before the delay was over: %v", err)
		}
		_ = res.Body.Close()
		return res.StatusCode == http.StatusServiceUnavailable
	}, s.errOut)
	eventually(t, "the delay is over, and it takes no more requests", func() bool {
		res, err := s.http.Get(s.url + "/readyz")
		if err == nil {
			_ = res.Body.Close()
		}
		return err != nil
	}, s.errOut)
	close(body.goOn)
	if err := <-stored; err != nil {
		t.Errorf("the upload under way was cut off: %v", err)
	}
	if code := s.wait(t); code != 0 {
		t.Errorf("exit code %d", code)
	}
}

func TestStoppingDoesNotWaitForEver(t *testing.T) {
	h := newHome(t, "shutdown_timeout: 200ms")
	s := h.serve()
	conn, err := net.Dial("tcp", strings.TrimPrefix(s.url, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_, _ = fmt.Fprintf(conn, "PUT /v1/buckets/files/objects/never.png HTTP/1.1\r\nHost: a.test\r\nAuthorization: Bearer %s\r\nContent-Length: %d\r\n\r\n%s",
		h.key, len(testkit.PNG), testkit.PNG[:4000])
	h.arriving(s)
	s.stop()
	if code := s.wait(t); code != 0 || !strings.Contains(s.errOut.String(), "some transfers were cut off") {
		t.Errorf("exit code %d:\n%s", code, s.errOut)
	}
	// Whoever was sending is told at once, and not that it worked.
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if answer, err := io.ReadAll(conn); errors.Is(err, os.ErrDeadlineExceeded) || strings.Contains(string(answer), " 200 ") {
		t.Errorf("%v, %q", err, answer)
	}
}

// pending finds the uploads that nobody has completed, by the file that
// describes each. One that is being deleted meanwhile is no longer there.
func (h *home) pending(root string) map[string]map[string]any {
	h.t.Helper()
	found := map[string]map[string]any{}
	_ = filepath.WalkDir(filepath.Join(h.dir, root, "objects"), func(p string, _ fs.DirEntry, _ error) error {
		if filepath.Base(p) != "meta.json" {
			return nil
		}
		var m map[string]any
		if raw, err := os.ReadFile(p); err == nil && json.Unmarshal(raw, &m) == nil && strings.HasPrefix(m["path"].(string), "_pending/") {
			found[p] = m
		}
		return nil
	})
	return found
}

// age makes the pending uploads look as old as it is told, one each.
func (h *home) age(root string, old ...time.Duration) {
	h.t.Helper()
	found := h.pending(root)
	if len(found) != len(old) {
		h.t.Fatalf("%d pending uploads, want %d", len(found), len(old))
	}
	for p, m := range found {
		m["modified_at"], old = time.Now().Add(-old[0]), old[1:]
		raw, _ := json.Marshal(m)
		if err := errors.Join(os.WriteFile(p+".new", raw, 0o600), os.Rename(p+".new", p)); err != nil {
			h.t.Fatal(err)
		}
	}
}

// abandon sends a signed upload and never completes it.
func (h *home) abandon(s *server) {
	h.t.Helper()
	up, err := s.client.StartUpload(h.t.Context(), "files", "a.png", client.UploadOptions{ContentType: "image/png", Size: int64(len(testkit.PNG))})
	if err != nil {
		h.t.Fatal(err)
	}
	up.Request.URL = strings.Replace(up.Request.URL, "http://storelet.test", s.url, 1)
	if err := s.client.Send(h.t.Context(), up.Request, bytes.NewReader(testkit.PNG), int64(len(testkit.PNG))); err != nil {
		h.t.Fatal(err)
	}
}

func TestAbandonedUploadsAreSwept(t *testing.T) {
	h := newHome(t, "sweep_every: 50ms")
	s := h.serve()
	h.abandon(s)
	h.abandon(s)
	h.age("one", 48*time.Hour, time.Hour)
	eventually(t, "the old one is deleted, and it is logged", func() bool {
		return strings.Contains(s.errOut.String(), `"msg":"swept abandoned uploads","deleted":1`)
	}, s.errOut)
	left := slices.Collect(maps.Values(h.pending("one")))
	if len(left) != 1 {
		t.Fatalf("%d are left, want the young one", len(left))
	}
	if at, err := time.Parse(time.RFC3339, left[0]["modified_at"].(string)); err != nil || time.Since(at) > 2*time.Hour {
		t.Errorf("the one that is left is from %v, %v", left[0]["modified_at"], err)
	}
}

func TestSweepingByHand(t *testing.T) {
	h := newHome(t, "") // where sweep_after is a day
	s := h.serve()
	h.abandon(s)
	h.abandon(s)
	s.stop()
	s.wait(t)
	h.age("one", 48*time.Hour, 2*time.Hour)
	for _, step := range []struct {
		args []string
		want string
	}{
		{[]string{"sweep"}, "1 deleted\n"},
		{[]string{"sweep", "--older-than", "3h"}, "0 deleted\n"},
		{[]string{"sweep", "--older-than", "1h"}, "1 deleted\n"},
	} {
		if code, out, errOut := h.run(step.args...); code != 0 || out != step.want {
			t.Errorf("%v: %d %q %q, want %q", step.args, code, out, errOut, step.want)
		}
	}
}

func TestASweepThatFailsIsLoggedAndTriedAgain(t *testing.T) {
	h := newHome(t, "sweep_every: 20ms")
	s := h.serve()
	// A file in the place of the folder: the disk then refuses everybody, root too.
	objects := filepath.Join(h.dir, "one", "objects")
	if err := errors.Join(os.Rename(objects, objects+".aside"), os.WriteFile(objects, nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	eventually(t, "it is logged twice", func() bool { return strings.Count(s.errOut.String(), `"msg":"sweep failed"`) >= 2 }, s.errOut)
	s.stop()
	if code := s.wait(t); code != 0 {
		t.Errorf("exit code %d", code)
	}
}

// Nobody waits for a sweep, so nobody would notice one that never ends, or that
// there are no more after it.
func TestASweepThatHangsIsGivenUp(t *testing.T) {
	shorten(t, &sweptWithin, 100*time.Millisecond)
	hung := make(chan struct{})
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "<ListBucketResult>")
		_ = http.NewResponseController(w).Flush()
		<-hung
	}))
	defer provider.Close()
	defer close(hung)
	h := newHome(t, "sweep_every: 20ms")
	config, err := os.ReadFile(h.config)
	if err != nil {
		t.Fatal(err)
	}
	h.write(strings.Replace(string(config), "{ kind: local, root: "+h.dir+"/two }", "{ kind: s3, bucket: b, access_key_id: id, endpoint: '"+provider.URL+"' }", 1))
	h.env = append(h.env, "STORELET_BACKENDS__TWO__SECRET_ACCESS_KEY=secret")
	s := h.serve()
	eventually(t, "it is given up twice", func() bool {
		return strings.Count(s.errOut.String(), `"msg":"sweep failed","deleted":0,"error":"backend \"two\"`) >= 2
	}, s.errOut)
	s.stop()
	if code := s.wait(t); code != 0 {
		t.Errorf("exit code %d", code)
	}
}

// Success means that everything is there, so a damaged file is a failure.
func TestMovingABucketWithDamagedFiles(t *testing.T) {
	h := newHome(t, "")
	s := h.serve()
	for i := range 3 {
		if _, err := s.client.Put(t.Context(), "files", fmt.Sprintf("u/%d.png", i), bytes.NewReader(testkit.PNG), client.PutOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	s.stop()
	s.wait(t)
	stored, err := filepath.Glob(filepath.Join(h.dir, "one", "objects", "*", "*", "*.data"))
	if err != nil || len(stored) != 3 {
		t.Fatalf("stored files: %v, %v", stored, err)
	}
	rotted := bytes.Clone(testkit.PNG)
	rotted[len(rotted)/2] ^= 1
	if err := errors.Join(os.Truncate(stored[0], 100), os.WriteFile(stored[1], rotted, 0o600)); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := h.run("copy", "files", "--to", "two")
	if code != 1 || !strings.Contains(out, "1 copied") || strings.Count(errOut, "unreadable  u/") != 2 || !strings.Contains(errOut, "not complete") {
		t.Errorf("copy: %d %q %q", code, out, errOut)
	}
}

func TestMovingABucket(t *testing.T) {
	h := newHome(t, "")
	s := h.serve()
	for i := range 3 {
		if _, err := s.client.Put(t.Context(), "files", fmt.Sprintf("u/%d.png", i), bytes.NewReader(testkit.PNG), client.PutOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	s.stop()
	s.wait(t)
	for _, want := range []string{"3 copied", "3 already there"} {
		if code, out, errOut := h.run("copy", "files", "--to", "two"); code != 0 || !strings.Contains(out, want) {
			t.Fatalf("copy: %d %q %q, want %q", code, out, errOut, want)
		}
	}
	raw, err := os.ReadFile(h.config)
	if err != nil {
		t.Fatal(err)
	}
	h.write(strings.Replace(string(raw), "backend: one", "backend: two", 1))
	if err := os.RemoveAll(filepath.Join(h.dir, "one")); err != nil {
		t.Fatal(err)
	}
	s = h.serve()
	if o, err := s.client.Stat(t.Context(), "files", "u/2.png"); err != nil || o.ContentType != "image/png" {
		t.Errorf("after the move: %+v, %v", o, err)
	}
	if code, _, errOut := h.run("copy", "files", "--to", "nowhere"); code != 1 || !strings.Contains(errOut, "nowhere") {
		t.Errorf("copy to nowhere: %d %q", code, errOut)
	}
}

func TestConfigCheck(t *testing.T) {
	h := newHome(t, "")
	code, out, errOut := h.run("config", "check")
	if code != 0 || !strings.HasPrefix(out, "The config is good.\n\nbucket files on one (local): private, stream, up to 1048576 bytes\nclient web: 1 key(s), 1 rule(s)\n") {
		t.Errorf("%d %q %q", code, out, errOut)
	}
	// Files in the place of folders: the disk then refuses everybody, root too.
	for i := range 256 {
		if err := os.WriteFile(filepath.Join(h.dir, "two", "objects", fmt.Sprintf("%02x", i)), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if code, out, errOut := h.run("config", "check", "--connect"); code != 1 || !strings.Contains(errOut, "two: put:") || strings.Contains(errOut, "one: put") ||
		!strings.HasSuffix(out, "\nbackend one: ok\n") {
		t.Errorf("--connect with one that refuses: %d %q %q", code, out, errOut)
	}
	if code, out, errOut := newHome(t, "").run("config", "check", "--connect"); code != 0 || !strings.Contains(out, "\nbackend one: ok\nbackend two: ok\n") {
		t.Errorf("--connect: %d %q %q", code, out, errOut)
	}
}

// examples is every example, by its name, with the secrets that it asks for.
func examples(t *testing.T) map[string]*home {
	t.Helper()
	files, err := filepath.Glob("../../examples/*.yaml")
	if err != nil {
		t.Fatal(err)
	}
	homes := map[string]*home{}
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		h := &home{t: t, dir: t.TempDir()}
		h.config = filepath.Join(h.dir, "storelet.yaml")
		h.write(strings.Replace(string(raw), "root: .storelet", "root: "+h.dir, 1))
		for _, name := range regexp.MustCompile(`STORELET_[A-Z_]+`).FindAllString(string(raw), -1) {
			value := strings.Repeat("k", 40) // which is also valid base64
			if strings.HasSuffix(name, "__CREDENTIALS") {
				value = testkit.GoogleKey(t)
			}
			h.env = append(h.env, name+"="+value)
		}
		homes[filepath.Base(file)] = h
	}
	return homes
}

// Every example is a config that works, given its secrets, and together they
// show every kind of backend. None of these backends is called.
func TestExamples(t *testing.T) {
	seen := map[string]bool{}
	for name, h := range examples(t) {
		code, out, errOut := h.run("config", "check")
		if code != 0 {
			t.Errorf("%s: %d %q", name, code, errOut)
		}
		for _, m := range regexp.MustCompile(`on \S+ \((\S+)\)`).FindAllStringSubmatch(out, -1) {
			seen[m[1]] = true
		}
	}
	for kind := range kinds {
		if !seen[kind] {
			t.Errorf("no example shows a backend of kind %s", kind)
		}
	}
}

// A secret with a slip in it is still most of a secret, and what a program says
// when it does not start ends up in somebody's logs.
func TestAWrongSecretIsNotRepeated(t *testing.T) {
	const slip = "a-secret-cut-shor" // with no comma: some settings are lists
	refused := 0
	for name, h := range examples(t) {
		right := h.env
		for i, set := range right {
			variable, _, _ := strings.Cut(set, "=")
			h.env = slices.Clone(right)
			h.env[i] = variable + "=" + slip
			code, out, errOut := h.run("config", "check")
			if strings.Contains(out+errOut, slip) {
				t.Errorf("%s: the value of %s is in what it says: %q", name, variable, out+errOut)
			}
			refused += code
		}
	}
	if refused == 0 {
		t.Error("none of them was refused, so this shows nothing")
	}
}

func TestMistakesStopTheBoot(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = busy.Close() }()
	for name, tc := range map[string]struct {
		from, to string
		env      string
		args     []string
		says     string
	}{
		"an unknown kind":            {"kind: local, root: %s/two", "kind: floppy", "", nil, `backends.two: there is no kind "floppy"; there is`},
		"a backend's own mistake":    {"root: %s/two", "rooot: x", "", nil, `"rooot"`},
		"a backend that cannot open": {"root: %s/two", "root: ''", "", nil, "backends.two: root is required"},
		"a rule for no bucket":       {"allow: [{ bucket: files", "allow: [{ bucket: flies", "", nil, "flies"},
		"a bad key hash":             {"key_hashes: ['sha256:", "key_hashes: ['md5:", "", nil, "key hash"},
		"a short signing key":        {"", "", "STORELET_SIGNING_KEYS=short", nil, "signing key 1"},
		"redirecting to a disk":      {"files: { backend: one,", "files: { delivery: redirect, backend: one,", "", nil, "cannot redirect"},
		"two buckets on one folder":  {"buckets:\n", "buckets:\n  more: { backend: one, path: files/more, max_bytes: 1, allowed_types: ['*/*'] }\n", "", nil, "overlap"},
		"two backends in one folder": {"/two }\nbuckets:\n", "/one }\nbuckets:\n  files2: { backend: two, path: files, max_bytes: 1, allowed_types: ['*/*'] }\n", "", nil, "overlap"},
		"the address is taken":       {"", "", "", []string{"--listen", busy.Addr().String()}, "address already in use"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHome(t, "")
			raw, _ := os.ReadFile(h.config)
			from := strings.Replace(tc.from, "%s", h.dir, 1)
			if !strings.Contains(string(raw), from) {
				t.Fatalf("%q is not in the config", from)
			}
			h.write(strings.Replace(string(raw), from, tc.to, 1))
			if tc.env != "" {
				h.env = []string{tc.env}
			}
			code, _, errOut := h.run(append([]string{"serve"}, tc.args...)...)
			if code != 1 || !strings.Contains(errOut, tc.says) {
				t.Errorf("%d %q, want it to say %q", code, errOut, tc.says)
			}
		})
	}
	h := newHome(t, "")
	raw, _ := os.ReadFile(h.config)
	h.write(strings.Replace(string(raw), "kind: local", "kind: floppy", 1))
	h.env = append(h.env, "STORELET_CONFIG=/not/used")
	for _, says := range []string{"storelet: backends.one: there is no kind", "storelet: config:"} {
		for _, args := range [][]string{{"serve"}, {"sweep"}, {"copy", "files", "--to", "two"}, {"config", "check"}} {
			if code, _, errOut := h.run(args...); code != 1 || !strings.HasPrefix(errOut, says) {
				t.Errorf("%v: %d %q, want it to begin with %q", args, code, errOut, says)
			}
		}
		_ = os.Remove(h.config) // and then with no config at all
	}
}

// With several backends, a line that does not say which one it is about leaves
// whoever reads it to guess.
func TestEveryMistakeSaysWhichBackendItIsAbout(t *testing.T) {
	h := newHome(t, "")
	raw, _ := os.ReadFile(h.config)
	h.write(strings.Replace(string(raw), "backends:\n", "backends:\n  cdn: { kind: cloudinary, api_key: k }\n  far: { kind: azure, prefix: ../x }\n", 1))
	h.env = []string{"STORELET_SIGNING_KEYS=short"}
	code, _, errOut := h.run("config", "check")
	const want = `storelet: signing key 1 has 5 characters; use at least 32
backends.cdn: cloud_name is required
backends.cdn: api_secret is required
backends.far: account is required
backends.far: container is required
backends.far: prefix: invalid folder: "../x"
`
	if code != 1 || errOut != want {
		t.Errorf("%d, and it says:\n%swant:\n%s", code, errOut, want)
	}
}

func TestConfigCheckLooksAtKeysToo(t *testing.T) {
	h := newHome(t, "")
	raw, _ := os.ReadFile(h.config)
	h.write(strings.Replace(string(raw), "sha256:", "md5:", 1))
	if code, _, errOut := h.run("config", "check"); code != 1 || !strings.Contains(errOut, "key hash") {
		t.Errorf("%d %q", code, errOut)
	}
}

// Telemetry is off unless the environment names a collector, and then it covers
// the requests and the backends, and ties the log to the traces.
func TestTelemetry(t *testing.T) {
	var sent buffer
	collector := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { _, _ = io.Copy(&sent, r.Body) }))
	defer collector.Close()
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", collector.URL)

	h := newHome(t, "")
	s := h.serve()
	if _, err := s.client.Put(t.Context(), "files", "a-private-name.png", bytes.NewReader(testkit.PNG), client.PutOptions{}); err != nil {
		t.Fatal(err)
	}
	s.stop()
	if code := s.wait(t); code != 0 {
		t.Fatalf("exit code %d:\n%s", code, s.errOut)
	}
	for _, want := range []string{"PUT /v1/buckets/{bucket}/objects/{key...}", "put one", "http.server.request.duration", "storelet.backend.duration"} {
		if !strings.Contains(sent.String(), want) {
			t.Errorf("the collector was not told of %q", want)
		}
	}
	for _, secret := range []string{"a-private-name", h.key} {
		if strings.Contains(sent.String(), secret) {
			t.Errorf("the collector was told %q", secret)
		}
	}
	if !regexp.MustCompile(`"msg":"request".*"trace_id":"[0-9a-f]{32}"`).MatchString(s.errOut.String()) {
		t.Errorf("the log does not name the trace:\n%s", s.errOut)
	}

	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "localhost:4318")
	if code, _, errOut := h.run("serve"); code != 1 || !strings.Contains(errOut, "OTEL_EXPORTER_OTLP_ENDPOINT") {
		t.Errorf("a bad address: %d %q", code, errOut)
	}
}

// A collector that is down must not keep storelet from stopping, or fail it.
func TestACollectorThatIsDown(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:1")
	t.Setenv("OTEL_EXPORTER_OTLP_TIMEOUT", "100") // the SDK goes on trying for this long after it is told to stop
	shorten(t, &lastWords, 50*time.Millisecond)
	h := newHome(t, "")
	s := h.serve()
	if _, err := s.client.Stat(t.Context(), "files", "a.png"); err == nil {
		t.Fatal("there is no such file")
	}
	s.stop()
	if code := s.wait(t); code != 0 || !strings.Contains(s.errOut.String(), "telemetry was not sent") {
		t.Errorf("exit code %d:\n%s", code, s.errOut)
	}
}

// Nor must one that takes what it is sent and never answers. The SDK's own limits
// are out of the way here, so that only storelet's can end it.
func TestACollectorThatHangs(t *testing.T) {
	stopped := make(chan struct{})
	collector := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-stopped }))
	defer collector.Close()
	defer close(stopped)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", collector.URL)
	t.Setenv("OTEL_EXPORTER_OTLP_TIMEOUT", "3600000")
	t.Setenv("OTEL_BSP_EXPORT_TIMEOUT", "3600000")
	shorten(t, &lastWords, 50*time.Millisecond)
	h := newHome(t, "")
	s := h.serve()
	if _, err := s.client.Stat(t.Context(), "files", "a.png"); err == nil {
		t.Fatal("there is no such file")
	}
	s.stop()
	if code := s.wait(t); code != 0 || !strings.Contains(s.errOut.String(), "telemetry was not sent") {
		t.Errorf("exit code %d:\n%s", code, s.errOut)
	}
}

func TestTheLogIsAsTheConfigSays(t *testing.T) {
	for format, want := range map[string]string{"text": `level=WARN msg="look out"`, "json": `"level":"WARN","msg":"look out"`} {
		var out buffer
		log := (&operator{stderr: &out}).logger(config.Config{LogLevel: "warn", LogFormat: format})
		log.Info("all is well")
		log.Warn("look out")
		if got := out.String(); strings.Contains(got, "all is well") || !strings.Contains(got, want) {
			t.Errorf("%s: %q", format, got)
		}
	}
}

func TestSitesInTheConfigMaySendUploads(t *testing.T) {
	s := newHome(t, "cors_origins: ['https://app.example.com']").serve()
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodOptions, s.url+"/v1/transfers/x", nil)
	req.Header.Set("Origin", "https://app.example.com")
	req.Header.Set("Access-Control-Request-Method", http.MethodPut)
	res, err := s.http.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if got := res.Header.Get("Access-Control-Allow-Origin"); got != "https://app.example.com" {
		t.Errorf("Access-Control-Allow-Origin = %q", got)
	}
}

// shorten makes storelet wait less for the length of a test.
func shorten(t *testing.T, wait *time.Duration, to time.Duration) {
	t.Helper()
	was := *wait
	*wait = to
	t.Cleanup(func() { *wait = was })
}

// Connections cost the caller nothing and storelet memory, so nobody may keep
// one without using it.
func TestAConnectionIsNotHeldForNothing(t *testing.T) {
	shorten(t, &headersWithin, 200*time.Millisecond)
	shorten(t, &idleAfter, 200*time.Millisecond)
	s := newHome(t, "stall_timeout: 400ms").serve()
	for name, tc := range map[string]struct{ said, want string }{
		"headers without an end": {"GET /healthz HTTP/1.1\r\nHost: a.test\r\nX-Slow: ", ""},
		"no second request":      {"GET /healthz HTTP/1.1\r\nHost: a.test\r\n\r\n", "HTTP/1.1 200 OK"},
		"no body":                {"GET /healthz HTTP/1.1\r\nHost: a.test\r\nContent-Length: 5\r\n\r\n", "HTTP/1.1 200 OK"},
	} {
		conn, err := net.Dial("tcp", strings.TrimPrefix(s.url, "http://"))
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(conn, tc.said)
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		answer, err := io.ReadAll(conn) // until storelet hangs up
		_ = conn.Close()
		if err != nil || !strings.HasPrefix(string(answer), tc.want) {
			t.Errorf("%s: %v, %q", name, err, answer)
		}
	}
}

func TestHeadersHaveALimit(t *testing.T) {
	s := newHome(t, "").serve()
	for size, want := range map[int]int{32 << 10: http.StatusOK, 128 << 10: http.StatusRequestHeaderFieldsTooLarge} {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, s.url+"/healthz", nil)
		req.Header.Set("X-Long", strings.Repeat("x", size))
		res, err := s.http.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.StatusCode != want {
			t.Errorf("%d bytes of headers: %d, want %d", size, res.StatusCode, want)
		}
	}
}

// The address, the key and the file come from the environment and standard
// input that the program was given, and what is no result goes to standard error.
func TestFilesFromTheCommandLine(t *testing.T) {
	h := newHome(t, "")
	s := h.serve()
	env := []string{"STORELET_API_KEY_OLD=wrong", "STORELET_URL=" + s.url, "STORELET_API_KEY=" + h.key}
	if code, out, errOut := try(t, env, "hello", "put", "-", "files/a.txt"); code != 0 || !strings.Contains(out, "files/a.txt") || errOut != "" {
		t.Fatalf("put: %d %q %q", code, out, errOut)
	}
	if code, out, errOut := try(t, env, "", "get", "files/a.txt", "-"); code != 0 || out != "hello" || errOut != "" {
		t.Errorf("get: %d %q %q", code, out, errOut)
	}
	if code, out, errOut := try(t, env, "", "link", "files/a.txt"); code != 0 || !strings.HasPrefix(out, "http://storelet.test/v1/transfers/") || strings.Contains(out, "works until") || !strings.HasPrefix(errOut, "works until") {
		t.Errorf("link: %d %q %q", code, out, errOut)
	}
}

// The client's errors begin with "storelet:" too, for programs that use it.
func TestAnErrorSaysWhoItIsFromOnce(t *testing.T) {
	h := newHome(t, "")
	s := h.serve()
	for name, tc := range map[string]struct {
		env  []string
		want string
	}{
		"the server's": {[]string{"STORELET_URL=" + s.url, "STORELET_API_KEY=" + h.key}, "storelet: 404: "},
		"the client's": {[]string{"STORELET_URL=http://127.0.0.1:1", "STORELET_API_KEY=" + h.key}, "storelet: HEAD 127.0.0.1:1: "},
		"the CLI's":    {nil, "storelet: "},
	} {
		code, out, errOut := try(t, tc.env, "", "stat", "files/nothing.txt")
		if code != 1 || out != "" || !strings.HasPrefix(errOut, tc.want) || strings.Count(errOut, "storelet: ") != 1 {
			t.Errorf("%s: %d %q %q, want it to begin with %q", name, code, out, errOut, tc.want)
		}
	}
}

func TestVersionNeedsNoConfig(t *testing.T) {
	var out buffer
	if code := run(t.Context(), []string{"version"}, nil, strings.NewReader(""), &out, io.Discard); code != 0 || out.String() != "storelet dev (none, unknown)\n" {
		t.Errorf("%d %q", code, out.String())
	}
}
