//go:build unix

package local_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"
	"time"

	"github.com/IbiliAze/storelet/internal/adapters/driven/local"
	"github.com/IbiliAze/storelet/internal/domain"
	"github.com/IbiliAze/storelet/internal/ports"
	"github.com/IbiliAze/storelet/internal/testkit"
)

// paused runs call up to where it reads the file's meta.json, changes the disk
// under it, and lets it read what change returns. A pipe in the place of
// meta.json is what makes it wait. The real one is put back first.
func paused(t *testing.T, meta string, call func(), change func(current []byte) []byte) {
	t.Helper()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	current, err := os.ReadFile(meta)
	must(err)
	must(os.Rename(meta, meta+".aside"))
	must(syscall.Mkfifo(meta, 0o600))
	done := make(chan struct{})
	go func() {
		defer close(done)
		call()
	}()
	pipe, err := os.OpenFile(meta, os.O_WRONLY, 0) // returns once somebody is reading
	must(err)
	must(os.Rename(meta+".aside", meta))
	_, err = pipe.Write(change(current))
	must(err)
	must(pipe.Close())
	<-done
}

// A file may be replaced after Get has learnt which data file to open and
// before it opens it.
func TestAFileReplacedWhileItIsBeingOpened(t *testing.T) {
	root := t.TempDir()
	b := open(t, root, "")
	put(t, b, "b/a.png", []byte("the new version"))
	paused(t, files(t, root, "meta.json")[0], func() {
		_, body, err := b.Get(t.Context(), domain.RawPath("b/a.png"), nil)
		if err != nil {
			t.Error(err)
			return
		}
		data, _ := io.ReadAll(body)
		_ = body.Close()
		if string(data) != "the new version" {
			t.Errorf("Get answered %q", data)
		}
	}, func(current []byte) []byte {
		return regexp.MustCompile(`[A-Z0-9]+\.data`).ReplaceAll(current, []byte("GONE.data")) // the version before
	})
}

// Calls that change the same file take turns. Without that, one could take the
// data that the other has only just put in place, and what is left would
// describe a file that is not there.
func TestChangesToOneFileTakeTurns(t *testing.T) {
	key, upload := domain.RawPath("b/a.png"), domain.RawPath("_pending/storelet-id")
	store := func(p domain.Path) func(*local.Backend, domain.ETag) error {
		return func(b *local.Backend, _ domain.ETag) error {
			_, err := b.Put(context.Background(), ports.PutInput{Path: p, Body: bytes.NewReader(testkit.JPEG), Size: -1})
			return err
		}
	}
	move := func(b *local.Backend, checked domain.ETag) error {
		_, err := b.Promote(context.Background(), ports.PromoteInput{From: upload, To: key, ETag: checked})
		return err
	}
	remove := func(b *local.Backend, _ domain.ETag) error { return b.Delete(context.Background(), key) }
	for name, tc := range map[string]struct {
		file          domain.Path // that both of them change
		first, second func(*local.Backend, domain.ETag) error
		left          int
	}{
		"a deletion, after a Put":              {key, store(key), remove, 1},
		"a deletion, after a move":             {key, move, remove, 0},
		"a move, after a second file was sent": {upload, store(upload), move, 1},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			b := open(t, root, "")
			etag := put(t, b, tc.file.String(), testkit.PNG).ETag // the same bytes for both, and so the same etag
			meta := files(t, root, "meta.json")[0]
			for _, p := range []domain.Path{key, upload} {
				put(t, b, p.String(), testkit.PNG)
			}
			second := make(chan error, 1)
			paused(t, meta, func() {
				if err := tc.first(b, etag); err != nil {
					t.Errorf("the first: %v", err)
				}
			}, func(current []byte) []byte {
				go func() { second <- tc.second(b, etag) }()
				select {
				case err := <-second:
					t.Errorf("the second did not wait, and ended with: %v", err)
					second <- nil
				case <-time.After(50 * time.Millisecond): // more than it needs if it does not wait
				}
				return current
			})
			if err := <-second; err != nil {
				t.Errorf("the second: %v", err)
			}
			if data, described := files(t, root, ".data"), files(t, root, "meta.json"); len(data) != tc.left || len(described) != tc.left {
				t.Errorf("on disk there is %v and %v; want %d of each", data, described, tc.left)
			}
		})
	}
}

// A disk that is full takes the start of a file and no more. So it is with a
// limit on how large this process may make a file, which holds for root too.
func TestAFullDisk(t *testing.T) {
	root := t.TempDir()
	b := open(t, root, "")
	there, fresh := domain.RawPath("b/a.png"), domain.RawPath("b/new.png")
	put(t, b, there.String(), testkit.JPEG)

	var usual syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &usual); err != nil {
		t.Fatal(err)
	}
	full := usual
	full.Cur = 100
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &full); err != nil {
		t.Fatal(err)
	}
	failed := map[string]error{}
	for name, in := range map[string]ports.PutInput{
		"no room for the file":                               {Path: there, Body: bytes.NewReader(testkit.PNG)},
		"no room for a file whose bytes and end come as one": {Path: there, Body: iotest.DataErrReader(bytes.NewReader(testkit.PNG[:500]))},
		"no room for the description":                        {Path: there, Body: strings.NewReader("short")},
		"no room for the description of a new file":          {Path: fresh, Body: strings.NewReader("short"), OnlyIfNew: true},
	} {
		in.Size = -1
		_, failed[name] = b.Put(t.Context(), in)
	}
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &usual); err != nil {
		t.Fatal(err)
	}

	for name, err := range failed {
		if !errors.Is(err, ports.ErrUnavailable) {
			t.Errorf("%s: err = %v, want ErrUnavailable", name, err)
		}
	}
	_, body, err := b.Get(t.Context(), there, nil)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(body)
	if err := errors.Join(err, body.Close()); err != nil || !bytes.Equal(data, testkit.JPEG) {
		t.Errorf("the file from before has %d bytes now: %v", len(data), err)
	}
	if left := files(t, root, ""); len(left) != 2 {
		t.Errorf("on disk there is %v; want one file and its description", left)
	}
}

// A write that could not be finished must never look like one that was.
func TestTheDiskFailsHalfWayThroughAPut(t *testing.T) {
	path := domain.RawPath("b/a.png")
	for name, fail := range map[string]func(t *testing.T, root, folder string){
		"its folder cannot be used": func(t *testing.T, _, folder string) {
			if err := errors.Join(os.RemoveAll(folder), os.WriteFile(folder, []byte("in the way"), 0o600)); err != nil {
				t.Error(err)
			}
		},
		"what had arrived is gone": func(t *testing.T, root, _ string) {
			arrived := files(t, filepath.Join(root, "tmp"), "")
			if len(arrived) != 1 {
				t.Errorf("tmp holds %v", arrived)
			}
			for _, f := range arrived {
				_ = os.Remove(f)
			}
		},
		"there is no room for its description": func(t *testing.T, root, _ string) {
			for _, f := range files(t, filepath.Join(root, "tmp"), "") {
				if err := os.Mkdir(f+".json", 0o700); err != nil { // where the description goes
					t.Error(err)
				}
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			b := open(t, root, "")
			put(t, b, path.String(), testkit.PNG)
			meta := files(t, root, "meta.json")[0]
			paused(t, meta, func() {
				_, err := b.Put(t.Context(), ports.PutInput{Path: path, Body: bytes.NewReader(testkit.JPEG), Size: -1})
				if !errors.Is(err, ports.ErrUnavailable) || strings.Contains(err.Error(), root) {
					t.Errorf("err = %v, want ErrUnavailable without the folder's name", err)
				}
			}, func(current []byte) []byte {
				fail(t, root, filepath.Dir(meta))
				return current
			})
			if left := files(t, filepath.Join(root, "tmp"), ""); len(left) != 0 {
				t.Errorf("left in tmp: %v", left)
			}
			if name == "its folder cannot be used" {
				return
			}
			_, body, err := b.Get(t.Context(), path, nil)
			if err != nil {
				t.Fatalf("the version before it: %v", err)
			}
			defer func() { _ = body.Close() }()
			if data, _ := io.ReadAll(body); !bytes.Equal(data, testkit.PNG) || len(files(t, root, ".data")) != 1 {
				t.Errorf("%d bytes are left of the version before it, among %v", len(data), files(t, root, ".data"))
			}
		})
	}
}
