// Package e2e runs the built program from the outside, as a person or a script
// would: its config, its commands, its signals.
package e2e

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/IbiliAze/storelet/internal/testkit"
	"github.com/IbiliAze/storelet/test/binary"
	"github.com/IbiliAze/storelet/test/servers"
)

func TestMain(m *testing.M) { binary.Main(m) }

const signingKeys = "STORELET_SIGNING_KEYS=an end-to-end test's own signing key"

// newKey makes an API key the way an operator does.
func newKey(t *testing.T) (key, hash string) {
	t.Helper()
	var made struct{ Key, Hash string }
	if err := json.Unmarshal([]byte(binary.New(t, "").Run("keys", "new", "--json")), &made); err != nil {
		t.Fatal(err)
	}
	return made.Key, made.Hash
}

func write(t *testing.T, dir, name string, data []byte) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// fetch follows an address the way a browser with no API key would.
func fetch(t *testing.T, address string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, address, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	data, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res, data
}

// The README's first five minutes, on the example config it points to.
func TestTheQuickStart(t *testing.T) {
	example, err := os.ReadFile("../../examples/local.yaml")
	if err != nil {
		t.Fatal(err)
	}
	key, hash := newKey(t)
	at := binary.Address(t)
	config := string(example)
	for from, to := range map[string]string{
		"127.0.0.1:8080": at, "http://localhost:8080": "http://" + at, "root: .storelet/data": "root: $DIR/data",
		"sha256:" + strings.Repeat("0", 64): hash,
	} {
		if !strings.Contains(config, from) {
			t.Fatalf("the example no longer has %q", from)
		}
		config = strings.ReplaceAll(config, from, to)
	}
	p := binary.New(t, config, signingKeys, "STORELET_URL=http://"+at, "STORELET_API_KEY="+key)
	if out := p.Run("config", "check", "--connect"); !strings.Contains(out, "disk: ok") {
		t.Errorf("config check: %s", out)
	}
	server := p.Serve(at)

	may := write(t, p.Dir, "May.pdf", testkit.PDF)
	p.Run("put", may, "receipts/u/42/")
	p.Run("upload", may, "receipts/u/42/again.pdf") // the signed way
	if out := p.Run("ls", "receipts/u/"); !strings.Contains(out, "u/42/May.pdf") || !strings.Contains(out, "u/42/again.pdf") {
		t.Errorf("ls: %s", out)
	}
	if out := p.Run("stat", "receipts/u/42/again.pdf"); !strings.Contains(out, "application/pdf") {
		t.Errorf("stat: %s", out)
	}
	p.Run("get", "receipts/u/42/again.pdf", filepath.Join(p.Dir, "back.pdf"))
	if back, _ := os.ReadFile(filepath.Join(p.Dir, "back.pdf")); !bytes.Equal(back, testkit.PDF) {
		t.Errorf("%d bytes came back, not %d", len(back), len(testkit.PDF))
	}
	if res, data := fetch(t, strings.TrimSpace(p.Run("link", "receipts/u/42/May.pdf"))); res.StatusCode != http.StatusOK || !bytes.Equal(data, testkit.PDF) {
		t.Errorf("the link: %s, %d bytes", res.Status, len(data))
	}
	if res, _ := fetch(t, "http://"+at+"/v1/buckets/receipts/objects/u/42/May.pdf"); res.StatusCode != http.StatusUnauthorized {
		t.Errorf("a private file with no key: %s", res.Status)
	}
	p.Run("put", write(t, p.Dir, "me.png", testkit.PNG), "avatars/")
	if res, data := fetch(t, "http://"+at+"/v1/buckets/avatars/objects/me.png"); res.StatusCode != http.StatusOK || !bytes.Equal(data, testkit.PNG) {
		t.Errorf("a public file with no key: %s, %d bytes", res.Status, len(data))
	}
	p.Run("rm", "receipts/u/42/May.pdf", "receipts/u/42/again.pdf")
	if out := p.Run("ls", "receipts"); strings.TrimSpace(out) != "" {
		t.Errorf("after rm: %s", out)
	}

	// A program that says it is a picture gets in neither way.
	fake := write(t, p.Dir, "photo.png", testkit.Program)
	for _, command := range []string{"put", "upload"} {
		code, _, errOut := p.Try(command, fake, "avatars/", "--type", "image/png")
		if code != 1 || !strings.Contains(errOut, "type_mismatch") {
			t.Errorf("%s of a disguised program: %d %q", command, code, errOut)
		}
	}
	server.Stop() // SIGTERM, and it must exit with 0
	if !strings.Contains(server.Audit(), `"action":"write","bucket":"receipts","target":"u/42/May.pdf","decision":"allow","outcome":"ok"`) {
		t.Errorf("the audit log lacks the upload:\n%s", server.Audit())
	}
}

// The promise the whole program is for: a bucket goes to another provider, and
// what apps have saved goes on working.
func TestABucketMovesAndItsLinksStay(t *testing.T) {
	cloud := servers.NewS3(t)
	big := make([]byte, 20<<20) // more than one part
	_, _ = rand.Read(big)
	page := []byte("<!doctype html><title>x</title><script>alert(1)</script>")

	for _, delivery := range []string{"stream", "redirect"} {
		t.Run(delivery, func(t *testing.T) {
			key, hash := newKey(t)
			at := binary.Address(t)
			config := fmt.Sprintf(`
listen: %[1]s
public_url: http://%[1]s
backends:
  disk: { kind: local, root: $DIR/data }
  cloud:
    kind: s3
    bucket: %[2]s
    prefix: %[5]s
    region: us-east-1
    endpoint: %[3]s
    path_style: true
    access_key_id: %[6]s
buckets:
  media: { backend: disk, max_bytes: 64MiB, allowed_types: ['*/*'] }
clients:
  - name: app
    key_hashes: ['%[4]s']
    allow: [{ bucket: media, actions: [read, write, delete, list] }]
`, at, cloud.Bucket, cloud.Endpoint, hash, delivery, cloud.AccessKeyID)
			p := binary.New(t, config, signingKeys, "STORELET_URL=http://"+at, "STORELET_API_KEY="+key, "STORELET_BACKENDS__CLOUD__SECRET_ACCESS_KEY="+cloud.SecretAccessKey)

			files := map[string][]byte{"film.bin": big, "photo.png": testkit.PNG, "page.html": page}
			links := map[string]string{}
			server := p.Serve(at)
			for name, data := range files {
				p.Run("put", write(t, p.Dir, name, data), "media/a/")
				links[name] = strings.TrimSpace(p.Run("link", "media/a/"+name, "--expires", "1h"))
			}
			if out := p.Run("copy", "media", "--to", "cloud"); !strings.HasPrefix(out, "3 copied") {
				t.Fatalf("copy: %s", out)
			}
			// Something arrives while the first copy runs. The second picks it up.
			late := []byte("%PDF-1.7 a late one")
			files["late.pdf"] = late
			p.Run("put", write(t, p.Dir, "late.pdf", late), "media/a/")
			links["late.pdf"] = strings.TrimSpace(p.Run("link", "media/a/late.pdf", "--expires", "1h"))
			if out := p.Run("copy", "media", "--to", "cloud"); !strings.HasPrefix(out, "1 copied") || !strings.Contains(out, "3 already there") {
				t.Fatalf("the second copy: %s", out)
			}
			server.Stop()

			p.Write(strings.Replace(config, "media: { backend: disk,", "media: { backend: cloud, delivery: "+delivery+",", 1))
			if err := os.RemoveAll(filepath.Join(p.Dir, "data")); err != nil {
				t.Fatal(err)
			}
			p.Serve(at)
			for name, data := range files {
				res, got := fetch(t, links[name])
				if res.StatusCode != http.StatusOK || !bytes.Equal(got, data) {
					t.Errorf("the link to %s: %s, %d bytes, want %d", name, res.Status, len(got), len(data))
				}
				// A page could run script, so it never comes from the provider.
				fromProvider := !strings.HasSuffix(at, res.Request.URL.Host)
				if want := delivery == "redirect" && name != "page.html"; fromProvider != want {
					t.Errorf("%s came from %s", name, res.Request.URL.Host)
				}
			}
			// And uploads still work both ways.
			for _, command := range []string{"put", "upload"} {
				p.Run(command, filepath.Join(p.Dir, "film.bin"), "media/b/"+command, "--type", "application/octet-stream")
				p.Run("get", "media/b/"+command, filepath.Join(p.Dir, command+".back"))
				if back, _ := os.ReadFile(filepath.Join(p.Dir, command+".back")); !bytes.Equal(back, big) {
					t.Errorf("%s: %d bytes came back", command, len(back))
				}
			}
		})
	}
}

// A server that is told to stop lets a transfer that is under way finish.
func TestStoppingIsPolite(t *testing.T) {
	key, hash := newKey(t)
	at := binary.Address(t)
	p := binary.New(t, fmt.Sprintf(`
listen: %[1]s
public_url: http://%[1]s
backends: { disk: { kind: local, root: $DIR/data } }
buckets: { media: { backend: disk, max_bytes: 1MiB, allowed_types: ['*/*'] } }
clients: [{ name: app, key_hashes: ['%[2]s'], allow: [{ bucket: media, actions: [read, write] }] }]
`, at, hash), signingKeys)
	server := p.Serve(at)

	body, send := io.Pipe()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, "http://"+at+"/v1/buckets/media/objects/slow.png", body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+key)
	answer := make(chan int, 1)
	go func() {
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			answer <- 0
			return
		}
		_ = res.Body.Close()
		answer <- res.StatusCode
	}()
	if _, err := send.Write(testkit.PNG[:4000]); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if arriving, _ := os.ReadDir(filepath.Join(p.Dir, "data", "tmp")); len(arriving) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the upload never began:\n%s", server.Log())
		}
	}
	stopped := make(chan struct{})
	go func() { defer close(stopped); server.Stop() }()
	for !strings.Contains(server.Log(), `"msg":"stopping"`) {
		time.Sleep(5 * time.Millisecond)
	}
	if _, err := send.Write(testkit.PNG[4000:]); err != nil {
		t.Fatal(err)
	}
	_ = send.Close()
	if status := <-answer; status != http.StatusOK {
		t.Errorf("the upload under way was answered %d", status)
	}
	<-stopped
}
