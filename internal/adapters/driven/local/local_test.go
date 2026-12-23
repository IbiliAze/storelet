package local_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/iotest"
	"time"

	"go.uber.org/goleak"

	"github.com/IbiliAze/storelet/internal/adapters/driven/aeadseal"
	"github.com/IbiliAze/storelet/internal/adapters/driven/local"
	"github.com/IbiliAze/storelet/internal/adapters/driven/mimetype"
	"github.com/IbiliAze/storelet/internal/app"
	"github.com/IbiliAze/storelet/internal/domain"
	"github.com/IbiliAze/storelet/internal/ports"
	"github.com/IbiliAze/storelet/internal/testkit"
	"github.com/IbiliAze/storelet/test/conformance"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

func open(t *testing.T, root, publicURL string) *local.Backend {
	t.Helper()
	sealer, err := aeadseal.New([]string{strings.Repeat("k", 40)})
	if err != nil {
		t.Fatal(err)
	}
	b, err := local.New(local.Config{Root: root}, local.Deps{Name: "disk", PublicURL: publicURL, Sealer: sealer, Clock: realClock{}})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestConformance(t *testing.T) {
	// Local disk's signed uploads come back to storelet, so the test needs the
	// part of storelet that receives them.
	var svc *app.Service
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		err := svc.ReceiveTransfer(r.Context(), app.TransferInput{
			Token: strings.TrimPrefix(r.URL.Path, "/v1/transfers/"), Body: r.Body,
			Size: r.ContentLength, MediaType: r.Header.Get("Content-Type"),
		})
		if err != nil {
			http.Error(w, app.Code(err), http.StatusBadRequest)
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(http.DefaultClient.CloseIdleConnections)

	backend := open(t, t.TempDir(), server.URL)
	sealer, _ := aeadseal.New([]string{strings.Repeat("k", 40)})
	svc, err := app.New(app.Deps{
		Backends: map[string]app.Backend{"disk": {Backend: backend, Location: "local:"}}, Detector: mimetype.Detector{}, Sealer: sealer,
		Audit: &testkit.Audit{}, Clock: realClock{}, IDs: &testkit.IDs{}, PublicURL: server.URL,
	})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Run(t, conformance.Subject{Backend: backend, Provider: conformance.Enforces{Type: true, Size: true, Expiry: true}})
}

func put(t *testing.T, b *local.Backend, path string, data []byte) domain.Blob {
	t.Helper()
	blob, err := b.Put(t.Context(), ports.PutInput{Path: domain.RawPath(path), Body: bytes.NewReader(data), Size: int64(len(data)), MediaType: testkit.MediaType("image/png")})
	if err != nil {
		t.Fatal(err)
	}
	return blob
}

// files lists every file under a root by its suffix.
func files(t *testing.T, root, suffix string) []string {
	t.Helper()
	var found []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(p, suffix) {
			found = append(found, p)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

func TestNamesThatWouldClashOnDisk(t *testing.T) {
	b := open(t, t.TempDir(), "")
	names := []string{"b/a", "b/a/b", "b/A", "b/a.data", "b/" + strings.Repeat("long/", 180) + "x"}
	for _, n := range names {
		put(t, b, n, []byte(n))
	}
	for _, n := range names {
		_, body, err := b.Get(t.Context(), domain.RawPath(n), nil)
		if err != nil {
			t.Fatalf("%s: %v", n, err)
		}
		got, _ := io.ReadAll(body)
		_ = body.Close()
		if string(got) != n {
			t.Errorf("%s holds %.20q", n, got)
		}
	}
}

func TestNothingIsLeftOver(t *testing.T) {
	root := t.TempDir()
	b := open(t, root, "")
	for i := range 3 {
		put(t, b, "b/a.png", testkit.PNG[:100+i])
	}
	if got := files(t, root, ".data"); len(got) != 1 {
		t.Errorf("replacing left %v", got)
	}
	_, err := b.Put(t.Context(), ports.PutInput{Path: domain.RawPath("b/bad"), Body: io.MultiReader(strings.NewReader("x"), broken{}), Size: -1})
	if !errors.Is(err, errBroken) || errors.Is(err, ports.ErrUnavailable) {
		t.Errorf("err = %v, want the body's own, which is not the disk's", err)
	}
	in := ports.PutInput{Path: domain.RawPath("b/new"), Body: strings.NewReader("x"), Size: 1, OnlyIfNew: true}
	if _, err := b.Put(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	waiting := put(t, b, "_pending/storelet-id", testkit.PNG)
	_, err = b.Promote(t.Context(), ports.PromoteInput{From: waiting.Path, To: in.Path, ETag: waiting.ETag, OnlyIfNew: true})
	if !errors.Is(err, ports.ErrAlreadyExists) {
		t.Errorf("err = %v, want ErrAlreadyExists", err)
	}
	for _, p := range []domain.Path{in.Path, waiting.Path} {
		if err := b.Delete(t.Context(), p); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.Delete(t.Context(), domain.RawPath("b/a.png")); err != nil {
		t.Fatal(err)
	}
	if got := files(t, root, ""); len(got) != 0 {
		t.Errorf("left on disk: %v", got)
	}
	if got, err := filepath.Glob(filepath.Join(root, "objects", "*", "*")); err != nil || len(got) != 0 {
		t.Errorf("empty folders left on disk: %v, %v", got, err)
	}
}

// A reader keeps the version it opened while the file is replaced or deleted.
func TestAReaderKeepsItsVersion(t *testing.T) {
	b := open(t, t.TempDir(), "")
	put(t, b, "b/a.png", testkit.PNG)
	_, body, err := b.Get(t.Context(), domain.RawPath("b/a.png"), nil)
	if err != nil {
		t.Fatal(err)
	}
	put(t, b, "b/a.png", testkit.JPEG)
	if err := b.Delete(t.Context(), domain.RawPath("b/a.png")); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(body)
	_ = body.Close()
	if err != nil || !bytes.Equal(got, testkit.PNG) {
		t.Errorf("read %d bytes, %v", len(got), err)
	}
}

func TestReadsNeverMissWhileAFileIsReplaced(t *testing.T) {
	b := open(t, t.TempDir(), "")
	put(t, b, "b/a.png", testkit.PNG)
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; ctx.Err() == nil; i++ {
			_, _ = b.Put(ctx, ports.PutInput{Path: domain.RawPath("b/a.png"), Body: bytes.NewReader(testkit.PNG[:4000+i%1000]), Size: -1})
		}
	}()
	for range 300 {
		blob, body, err := b.Get(t.Context(), domain.RawPath("b/a.png"), nil)
		if err != nil {
			t.Fatal(err)
		}
		n, _ := io.Copy(io.Discard, body)
		_ = body.Close()
		if n != blob.Size {
			t.Fatalf("a size of %d with %d bytes", blob.Size, n)
		}
	}
	stop()
	<-done
}

func TestARestartFindsTheFiles(t *testing.T) {
	root := t.TempDir()
	want := put(t, open(t, root, ""), "b/a.png", testkit.PNG)
	stale := filepath.Join(root, "tmp", "stale")
	fresh := filepath.Join(root, "tmp", "fresh")
	for _, p := range []string{stale, fresh} {
		if err := os.WriteFile(p, []byte("half a file"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}

	b := open(t, root, "")
	got, err := b.Stat(t.Context(), domain.RawPath("b/a.png"))
	if err != nil || got != want {
		t.Errorf("Stat = %+v, %v\nwant   %+v", got, err, want)
	}
	if left := files(t, filepath.Join(root, "tmp"), ""); len(left) != 1 || left[0] != fresh {
		t.Errorf("tmp holds %v; want only the one another process may still be writing", left)
	}
}

func TestOnlyTheOwnerCanReadTheFiles(t *testing.T) {
	root := filepath.Join(t.TempDir(), "new")
	put(t, open(t, root, ""), "b/a.png", testkit.PNG)
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err == nil && info.Mode().Perm()&0o077 != 0 {
			t.Errorf("%s is %v", p, info.Mode())
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestTheSignedRequestIsForOneFile(t *testing.T) {
	b := open(t, t.TempDir(), "https://media.example.com")
	req, err := b.SignUpload(t.Context(), ports.SignUploadInput{
		Path: domain.RawPath("_pending/storelet-id1"), MediaType: testkit.MediaType("image/png"), Size: 10, ExpiresAt: time.Now().Add(time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	token, ok := strings.CutPrefix(req.URL, "https://media.example.com/v1/transfers/")
	if !ok || req.Method != http.MethodPut || req.Headers["Content-Type"] != "image/png" {
		t.Errorf("req = %+v", req)
	}
	sealer, _ := aeadseal.New([]string{strings.Repeat("k", 40)})
	plain, err := sealer.Open(domain.PurposeTransfer, token)
	if err != nil {
		t.Fatal(err)
	}
	g, err := domain.DecodeUploadGrant(plain)
	if err != nil || g.Backend != "disk" || g.Path.String() != "_pending/storelet-id1" || g.Size != 10 {
		t.Errorf("grant = %+v, %v", g, err)
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := b.SignUpload(cancelled, ports.SignUploadInput{}); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
}

func TestDamage(t *testing.T) {
	path := domain.RawPath("b/a.png")
	for name, damage := range map[string]func(t *testing.T, root string){
		"meta.json is not json": func(t *testing.T, root string) {
			write(t, files(t, root, "meta.json")[0], "{")
		},
		"meta.json has no etag": func(t *testing.T, root string) {
			write(t, files(t, root, "meta.json")[0], `{"path":"b/a.png"}`)
		},
		"meta.json points out of its folder": func(t *testing.T, root string) {
			const secret = "not a file of storelet's"
			write(t, filepath.Join(root, "secret"), secret)
			write(t, files(t, root, "meta.json")[0], fmt.Sprintf(`{"path":"b/a.png","etag":"x","data":"../../../secret","size":%d}`, len(secret)))
		},
		"the data is gone": func(t *testing.T, root string) {
			if err := os.Remove(files(t, root, ".data")[0]); err != nil {
				t.Fatal(err)
			}
		},
		// As a full disk or a restore that was cut off can leave it.
		"the data is cut short": func(t *testing.T, root string) {
			if err := os.Truncate(files(t, root, ".data")[0], int64(len(testkit.PNG)-1)); err != nil {
				t.Fatal(err)
			}
		},
		"the data is longer": func(t *testing.T, root string) {
			if err := os.Truncate(files(t, root, ".data")[0], int64(len(testkit.PNG)+1)); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			b := open(t, root, "")
			put(t, b, path.String(), testkit.PNG)
			damage(t, root)
			for _, r := range []*domain.Range{nil, {Offset: 0, Length: 1}} {
				if _, body, err := b.Get(t.Context(), path, r); !errors.Is(err, ports.ErrDamaged) || body != nil {
					t.Errorf("Get with range %v: %v, want ErrDamaged", r, err)
				}
			}
			if _, err := b.Stat(t.Context(), path); strings.HasPrefix(name, "meta.json") && !errors.Is(err, ports.ErrDamaged) {
				t.Errorf("Stat: %v, want ErrDamaged", err)
			}
			// The way out is to store the file again or delete it.
			put(t, b, path.String(), testkit.PNG)
			if _, body, err := b.Get(t.Context(), path, nil); err != nil {
				t.Errorf("after storing it again: %v", err)
			} else {
				_ = body.Close()
			}
			if left := files(t, root, ".data"); len(left) != 1 {
				t.Errorf("the damaged version's data is still there: %v", left)
			}
			damage(t, root)
			if err := b.Delete(t.Context(), path); err != nil {
				t.Errorf("Delete: %v", err)
			}
			if _, err := b.Stat(t.Context(), path); !errors.Is(err, ports.ErrNotFound) {
				t.Errorf("after deleting it: %v", err)
			}
		})
	}
}

// A listing goes on past damaged files, and says once where each of them is.
// A disk can change a file without a word. Whoever reads all of it is told, and
// is told before the last of it has gone out, so that nobody has it whole and
// takes it for a good one.
func TestAFileThatRotted(t *testing.T) {
	for _, size := range []int{1, 5000, 200_000} {
		for name, at := range map[string]int{"first": 0, "middle": size / 2, "last": size - 1} {
			t.Run(fmt.Sprintf("%s byte of %d", name, size), func(t *testing.T) {
				root := t.TempDir()
				b := open(t, root, "")
				data := make([]byte, size)
				_, _ = rand.Read(data)
				put(t, b, "a.bin", data)
				stored := files(t, root, ".data")[0]
				rotted := bytes.Clone(data)
				rotted[at] ^= 1
				write(t, stored, string(rotted))
				_, body, err := b.Get(t.Context(), domain.RawPath("a.bin"), nil)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = body.Close() }()
				read, err := io.ReadAll(body)
				if !errors.Is(err, ports.ErrDamaged) || len(read) == size {
					t.Errorf("read %d of %d bytes, and then %v; want ErrDamaged before the end", len(read), size, err)
				}
				if again, err := io.ReadAll(body); !errors.Is(err, ports.ErrDamaged) || len(again) != 0 {
					t.Errorf("reading on gave %d bytes and %v", len(again), err)
				}
			})
		}
	}
}

func TestAWholeFileReadsAsItShould(t *testing.T) {
	b := open(t, t.TempDir(), "")
	for _, size := range []int{0, 1, 3000} {
		data := make([]byte, size)
		_, _ = rand.Read(data)
		put(t, b, "a.bin", data)
		_, body, err := b.Get(t.Context(), domain.RawPath("a.bin"), nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(iotest.TestReader(body, data), body.Close()); err != nil {
			t.Errorf("%d bytes: %v", size, err)
		}
		if _, err := body.Read(make([]byte, 1)); !errors.Is(err, fs.ErrClosed) {
			t.Errorf("reading on after Close: %v; the file is still open", err)
		}
	}
}

// storelet never changes a file in place, so this is something else at work.
func TestAFileThatIsChangedWhileItIsRead(t *testing.T) {
	for name, size := range map[string]int64{"cut short": 9, "longer": int64(len(testkit.PNG)) + 9} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			b := open(t, root, "")
			put(t, b, "a.png", testkit.PNG)
			_, body, err := b.Get(t.Context(), domain.RawPath("a.png"), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = body.Close() }()
			if err := os.Truncate(files(t, root, ".data")[0], size); err != nil {
				t.Fatal(err)
			}
			if read, err := io.ReadAll(body); !errors.Is(err, ports.ErrDamaged) || len(read) >= len(testkit.PNG) {
				t.Errorf("read %d of %d bytes, and then %v; want ErrDamaged before the end", len(read), len(testkit.PNG), err)
			}
		})
	}
}

// What a disk cannot read it has lost, and storing the file again is the way
// out. That goes for one file and not for the backend. Linux has a file that
// answers any attempt to read it as a broken disk does.
func TestAFileThatTheDiskCannotRead(t *testing.T) {
	const unreadable = "/proc/self/mem"
	if _, err := os.ReadFile(unreadable); !errors.Is(err, syscall.EIO) {
		t.Skipf("this system has no such file: %v", err)
	}
	for _, suffix := range []string{"meta.json", ".data"} {
		t.Run(suffix, func(t *testing.T) {
			root := t.TempDir()
			b := open(t, root, "")
			put(t, b, "a.png", nil)
			lost := files(t, root, suffix)[0]
			if err := errors.Join(os.Remove(lost), os.Symlink(unreadable, lost)); err != nil {
				t.Fatal(err)
			}
			_, body, err := b.Get(t.Context(), domain.RawPath("a.png"), nil)
			if err == nil {
				_, err = io.ReadAll(body)
				_ = body.Close()
			}
			if !errors.Is(err, ports.ErrDamaged) {
				t.Errorf("err = %v, want ErrDamaged", err)
			}
			put(t, b, "a.png", testkit.PNG)
			if _, err := b.Stat(t.Context(), domain.RawPath("a.png")); err != nil {
				t.Errorf("after storing it again: %v", err)
			}
		})
	}
}

func TestOneDamagedFileDoesNotHideTheRest(t *testing.T) {
	root := t.TempDir()
	b := open(t, root, "")
	var damaged []string
	for i := range 3 {
		put(t, b, fmt.Sprintf("b/damaged-%d.png", i), testkit.PNG)
	}
	for _, name := range files(t, root, "meta.json") {
		write(t, name, "{")
		where, err := filepath.Rel(root, filepath.Dir(name))
		if err != nil {
			t.Fatal(err)
		}
		damaged = append(damaged, where)
	}
	for i := range 20 {
		put(t, b, fmt.Sprintf("b/%d.png", i), testkit.PNG)
	}
	put(t, b, "elsewhere/a.png", testkit.PNG)
	write(t, filepath.Join(root, "objects", "notes.txt"), "left by somebody")
	// What a deletion looks like half-way.
	if err := os.MkdirAll(filepath.Join(root, "objects", "00", "00"+strings.Repeat("a", 62)), 0o700); err != nil {
		t.Fatal(err)
	}

	for _, limit := range []int{1, 7, 1000} {
		var got []string
		found := 0
		for in := (ports.ListInput{Prefix: "b/", Limit: limit}); ; {
			page, err := b.List(t.Context(), in)
			if err != nil {
				t.Fatal(err)
			}
			found += len(page.Blobs)
			got = append(got, page.Damaged...)
			if in.Cursor = page.Next; in.Cursor == "" {
				break
			}
		}
		slices.Sort(got)
		slices.Sort(damaged)
		if found != 20 || !slices.Equal(got, damaged) {
			t.Errorf("%d at a time: %d files, and damaged ones at %v; want 20, and %v", limit, found, got, damaged)
		}
	}
}

// Folders come in 256 groups, and a page can end between two in one group.
func TestAPageEndsInsideAGroup(t *testing.T) {
	b := open(t, t.TempDir(), "")
	var want, got []string
	for i := 0; len(want) < 3; i++ {
		name := fmt.Sprintf("b/%d", i)
		if sum := sha256.Sum256([]byte(name)); sum[0] == 0x5e {
			put(t, b, name, []byte("x"))
			want = append(want, name)
		}
	}
	for in := (ports.ListInput{Prefix: "b/", Limit: 1}); ; {
		page, err := b.List(t.Context(), in)
		if err != nil {
			t.Fatal(err)
		}
		for _, blob := range page.Blobs {
			got = append(got, blob.Path.String())
		}
		if in.Cursor = page.Next; in.Cursor == "" {
			break
		}
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// Whatever order writers and deleters come in, a file is there in full or not
// at all, and nothing is left of the versions that lost.
func TestWritersAndDeletersAtOnce(t *testing.T) {
	root := t.TempDir()
	b := open(t, root, "")
	path := domain.RawPath("b/a.png")
	for range 25 {
		var wg sync.WaitGroup
		for i := range 8 {
			wg.Go(func() {
				if i%4 == 3 {
					if err := b.Delete(t.Context(), path); err != nil {
						t.Errorf("Delete: %v", err)
					}
					return
				}
				if _, err := b.Put(t.Context(), ports.PutInput{Path: path, Body: bytes.NewReader(testkit.PNG[:100+i]), Size: -1}); err != nil {
					t.Errorf("Put: %v", err)
				}
			})
		}
		wg.Wait()
		_, body, err := b.Get(t.Context(), path, nil)
		switch data := files(t, root, ".data"); {
		case errors.Is(err, ports.ErrNotFound) && len(data) != 0:
			t.Fatalf("there is no file, and on disk there is %v", data)
		case errors.Is(err, ports.ErrNotFound):
			continue
		case err != nil:
			t.Fatal(err)
		case len(data) != 1:
			t.Fatalf("one file, and on disk there is %v", data)
		}
		_ = body.Close()
	}
}

// Another process, such as a copy from the command line, may have put a data
// file in place and not yet the meta.json that will name it.
func TestAnotherWritersDataIsLeftAlone(t *testing.T) {
	root := t.TempDir()
	b := open(t, root, "")
	put(t, b, "b/a.png", testkit.PNG)
	other := filepath.Join(filepath.Dir(files(t, root, "meta.json")[0]), "OTHER.data")
	write(t, other, "half-way")
	put(t, b, "b/a.png", testkit.JPEG)
	if _, err := os.Stat(other); err != nil {
		t.Errorf("replacing a file took what another writer had put there: %v", err)
	}
}

func TestListRefusesAForeignCursor(t *testing.T) {
	b := open(t, t.TempDir(), "")
	for _, cursor := range []string{"x", "after:zz", "after:../../etc"} {
		if _, err := b.List(t.Context(), ports.ListInput{Cursor: cursor, Limit: 1}); !errors.Is(err, ports.ErrInvalidCursor) {
			t.Errorf("%q: err = %v", cursor, err)
		}
	}
}

// Each of these is the disk refusing, which callers see as the backend being
// down and not as their own mistake.
func TestWhenTheDiskRefuses(t *testing.T) {
	path := domain.RawPath("b/a.png")
	up := func(b *local.Backend, onlyIfNew bool) error {
		_, err := b.Put(context.Background(), ports.PutInput{Path: path, Body: bytes.NewReader(testkit.PNG), Size: -1, OnlyIfNew: onlyIfNew})
		return err
	}
	for name, tc := range map[string]struct {
		dir string
		try func(b *local.Backend) error
	}{
		"Put, no room to write": {"tmp", func(b *local.Backend) error { return up(b, false) }},
		"Put, no folder":        {"objects", func(b *local.Backend) error { return up(b, false) }},
		"Put only if new":       {"objects", func(b *local.Backend) error { return up(b, true) }},
		"Stat":                  {"objects", func(b *local.Backend) error { _, err := b.Stat(context.Background(), path); return err }},
		"Delete":                {"objects", func(b *local.Backend) error { return b.Delete(context.Background(), path) }},
		"List": {"objects", func(b *local.Backend) error {
			_, err := b.List(context.Background(), ports.ListInput{Limit: 1})
			return err
		}},
		"Promote, nothing readable": {"objects", func(b *local.Backend) error {
			_, err := b.Promote(context.Background(), ports.PromoteInput{From: path, To: path})
			return err
		}},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			b := open(t, root, "")
			spoil(t, filepath.Join(root, tc.dir))
			if err := tc.try(b); !errors.Is(err, ports.ErrUnavailable) {
				t.Errorf("err = %v, want ErrUnavailable", err)
			} else if strings.Contains(err.Error(), root) {
				t.Errorf("the error shows where the files are: %v", err)
			}
			if tc.dir == "tmp" {
				return
			}
			if got := files(t, filepath.Join(root, "tmp"), ""); len(got) != 0 {
				t.Errorf("left in tmp: %v", got)
			}
		})
	}
}

func TestNewRefuses(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	write(t, file, "x")
	for name, root := range map[string]string{"no root": "", "a file": file, "under a file": filepath.Join(file, "x")} {
		if _, err := local.New(local.Config{Root: root}, local.Deps{Clock: realClock{}}); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if os.Geteuid() == 0 {
		return
	}
	locked := t.TempDir()
	if err := os.MkdirAll(filepath.Join(locked, "tmp"), 0o000); err != nil {
		t.Fatal(err)
	}
	if _, err := local.New(local.Config{Root: locked}, local.Deps{Clock: realClock{}}); err == nil {
		t.Error("a folder it may not read: no error")
	}
}

func TestLocation(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	for spelt, want := range map[string]string{
		dir:                      "local:" + dir,
		dir + "/x/../":           "local:" + dir,
		link:                     "local:" + dir,
		link + "/not/there/yet":  "local:" + dir + "/not/there/yet",
		"/not-there-at-all/data": "local:/not-there-at-all/data",
	} {
		if got := (local.Config{Root: spelt}).Location(); got != want {
			t.Errorf("%s: got %s, want %s", spelt, got, want)
		}
	}
}

func TestPromoteWhenTheUploadIsHalfThere(t *testing.T) {
	root := t.TempDir()
	b := open(t, root, "")
	pending := put(t, b, "_pending/storelet-id1", testkit.PNG)
	in := ports.PromoteInput{From: pending.Path, To: domain.RawPath("b/a.png"), ETag: pending.ETag}

	mend := spoil(t, filepath.Join(root, "tmp"))
	if _, err := b.Promote(t.Context(), in); !errors.Is(err, ports.ErrUnavailable) || strings.Contains(err.Error(), root) {
		t.Errorf("no room to work in: err = %v", err)
	}
	mend()
	if err := os.Remove(files(t, root, ".data")[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Promote(t.Context(), in); !errors.Is(err, ports.ErrChanged) {
		t.Errorf("the bytes are gone: err = %v, want ErrChanged", err)
	}
}

// What another process put there between the look and the write still counts.
func TestOnlyIfNewIsDecidedByTheDisk(t *testing.T) {
	root := t.TempDir()
	b := open(t, root, "")
	put(t, b, "b/a.png", testkit.PNG)
	write(t, files(t, root, "meta.json")[0], "{") // there, though unreadable
	_, err := b.Put(t.Context(), ports.PutInput{Path: domain.RawPath("b/a.png"), Body: strings.NewReader("x"), Size: 1, OnlyIfNew: true})
	if !errors.Is(err, ports.ErrAlreadyExists) {
		t.Errorf("err = %v, want ErrAlreadyExists", err)
	}
	if got := files(t, root, ".data"); len(got) != 1 {
		t.Errorf("data files: %v; want the first alone", got)
	}
}

func TestCancelledPartWay(t *testing.T) {
	root := t.TempDir()
	b := open(t, root, "")
	put(t, b, "b/a.png", testkit.PNG)
	ctx, cancel := context.WithCancel(t.Context())
	body := io.MultiReader(strings.NewReader("first part"), readerFunc(func(p []byte) (int, error) { cancel(); return copy(p, "more"), nil }))
	if _, err := b.Put(ctx, ports.PutInput{Path: domain.RawPath("b/b.png"), Body: body, Size: -1}); !errors.Is(err, context.Canceled) {
		t.Errorf("Put: err = %v", err)
	}
	if err := b.Delete(ctx, domain.RawPath("b/a.png")); !errors.Is(err, context.Canceled) {
		t.Errorf("Delete: err = %v", err)
	}
	if _, err := b.List(ctx, ports.ListInput{Limit: 1}); !errors.Is(err, context.Canceled) {
		t.Errorf("List: err = %v", err)
	}
	if got := files(t, root, ".data"); len(got) != 1 {
		t.Errorf("data files: %v; want a.png's alone", got)
	}
}

// Trying again can help here, and storing the file again would be the wrong
// advice.
func TestAFileThatTheDiskWillNotOpen(t *testing.T) {
	root := t.TempDir()
	b := open(t, root, "")
	put(t, b, "b/a.png", testkit.PNG)
	data := files(t, root, ".data")[0]
	if err := errors.Join(os.Remove(data), os.Symlink(data, data)); err != nil { // which leads nowhere but to itself
		t.Fatal(err)
	}
	_, body, err := b.Get(t.Context(), domain.RawPath("b/a.png"), nil)
	if body != nil || !errors.Is(err, ports.ErrUnavailable) || errors.Is(err, ports.ErrDamaged) || strings.Contains(err.Error(), root) {
		t.Errorf("err = %v, want ErrUnavailable without the folder's name", err)
	}
}

func TestListReportsAFolderItCannotRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("nothing is refused to root")
	}
	root := t.TempDir()
	b := open(t, root, "")
	put(t, b, "b/a.png", testkit.PNG)
	group := filepath.Dir(filepath.Dir(files(t, root, "meta.json")[0]))
	if err := os.Chmod(group, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(group, 0o700) })
	// A listing that silently left files out would make a copy that did too.
	if _, err := b.List(t.Context(), ports.ListInput{Limit: 1}); !errors.Is(err, ports.ErrUnavailable) {
		t.Errorf("err = %v, want ErrUnavailable", err)
	}
}

// spoil puts a file where a folder should be. The disk then refuses everybody,
// where taking away permissions would leave root with a way in.
func spoil(t *testing.T, folder string) (mend func()) {
	t.Helper()
	if err := os.Rename(folder, folder+".aside"); err != nil {
		t.Fatal(err)
	}
	write(t, folder, "in the way")
	return func() {
		t.Helper()
		if err := errors.Join(os.Remove(folder), os.Rename(folder+".aside", folder)); err != nil {
			t.Fatal(err)
		}
	}
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

var errBroken = errors.New("the caller hung up")

type broken struct{}

func (broken) Read([]byte) (int, error) { return 0, errBroken }
