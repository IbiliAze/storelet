// Package local is the backend that keeps files on this machine's disk.
//
// Every file has a folder of its own, named by a hash of its path:
//
//	<root>/objects/<first two digits>/<sha256 of the path>/meta.json
//	                                                       <random>.data
//	<root>/tmp/<random>        files still arriving
//
// The hash is why "a" and "a/b" can both exist, why two names that differ only
// in case stay apart on a disk that ignores case, and why no key can climb out
// of the root. meta.json names the data file, so putting meta.json in place is
// the one step that makes a new version real. Up to then a crash leaves the
// old version untouched.
package local

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"hash/fnv"
	"io"
	"io/fs"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/IbiliAze/storelet/internal/domain"
	"github.com/IbiliAze/storelet/internal/ports"
)

// Config is the backend's part of the config file.
type Config struct {
	Root string `yaml:"root"`
}

// Location names the real place the files go, however the config spells it, so
// that two backends on one folder are noticed.
func (c Config) Location() string {
	root, _ := filepath.Abs(c.Root)
	// The root may not exist yet, so follow the links of what does.
	for exists, rest := root, ""; ; exists, rest = filepath.Dir(exists), filepath.Join(filepath.Base(exists), rest) {
		if real, err := filepath.EvalSymlinks(exists); err == nil {
			return "local:" + filepath.Join(real, rest)
		}
		if exists == filepath.Dir(exists) {
			return "local:" + root
		}
	}
}

// Deps is what the backend needs besides its config.
type Deps struct {
	Name      string // the backend's name in the config
	PublicURL string // storelet's own address, which signed uploads come back to
	Sealer    ports.Sealer
	Clock     ports.Clock
}

// Backend keeps files under one root folder.
type Backend struct {
	Deps
	objects, tmp string
	locks        [256]sync.Mutex // one for each group of paths
}

var _ ports.Backend = (*Backend)(nil)

// staleAfter is how old an unfinished file must be before a start clears it
// away. A younger one may belong to a storelet that is still writing it.
const staleAfter = 24 * time.Hour

// New opens the root, making it if need be.
func New(c Config, d Deps) (*Backend, error) {
	if c.Root == "" {
		return nil, errors.New("root is required")
	}
	b := &Backend{Deps: d, objects: filepath.Join(c.Root, "objects"), tmp: filepath.Join(c.Root, "tmp")}
	for _, dir := range []string{b.objects, b.tmp} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("root: %w", err)
		}
	}
	unfinished, err := os.ReadDir(b.tmp)
	if err != nil {
		return nil, fmt.Errorf("root: %w", err)
	}
	for _, f := range unfinished {
		if info, err := f.Info(); err == nil && d.Clock.Now().Sub(info.ModTime()) > staleAfter {
			_ = os.Remove(filepath.Join(b.tmp, f.Name()))
		}
	}
	return b, nil
}

// meta is what meta.json holds.
type meta struct {
	Path       string    `json:"path"`
	Data       string    `json:"data"` // the data file beside this one
	Size       int64     `json:"size"`
	MediaType  string    `json:"media_type"`
	ETag       string    `json:"etag"` // the contents' sha256
	ModifiedAt time.Time `json:"modified_at"`
	Marker     string    `json:"marker,omitempty"`
	Encoding   string    `json:"encoding,omitempty"`
}

var dataName = regexp.MustCompile(`^[A-Z0-9]+\.data$`)

func (m meta) blob() (domain.Blob, error) {
	etag, err := domain.NewETag(m.ETag)
	if err != nil || !dataName.MatchString(m.Data) {
		return domain.Blob{}, ports.ErrDamaged
	}
	mediaType, _ := domain.ParseMediaType(m.MediaType) // none at all is allowed
	return domain.Blob{Path: domain.RawPath(m.Path), Attrs: domain.Attrs{
		Size: m.Size, MediaType: mediaType, ETag: etag, ModifiedAt: m.ModifiedAt, Marker: m.Marker, Encoding: m.Encoding,
	}}, nil
}

func (b *Backend) folder(p domain.Path) string {
	sum := sha256.Sum256([]byte(p.String()))
	name := hex.EncodeToString(sum[:])
	return filepath.Join(b.objects, name[:2], name)
}

// lock keeps two writers in this process off one path. It does not hold off
// another process, which could take a data file that has only just been put in
// place. So a folder has one server, and the commands that run beside it work
// where it does not: copy on a bucket that is not served from there yet, and
// sweep on uploads that are too old to be sent again.
func (b *Backend) lock(p domain.Path) (unlock func()) {
	h := fnv.New32a()
	_, _ = h.Write([]byte(p.String()))
	mu := &b.locks[h.Sum32()%uint32(len(b.locks))]
	mu.Lock()
	return mu.Unlock
}

// MaxPathBytes is no limit: a file's folder is named by a hash.
func (b *Backend) MaxPathBytes() int { return math.MaxInt }

func (b *Backend) Put(ctx context.Context, in ports.PutInput) (domain.Blob, error) {
	name, m, err := b.receive(ctx, in.Body)
	if err != nil {
		return domain.Blob{}, err
	}
	defer func() { _ = os.Remove(name) }() // a no-op once the file has moved

	m.Path, m.MediaType, m.Marker, m.Encoding, m.ModifiedAt = in.Path.String(), in.MediaType.String(), in.Marker, in.Encoding, b.now()
	defer b.lock(in.Path)()
	return m.blobAfter(b.commit(name, m, in.OnlyIfNew))
}

func (b *Backend) now() time.Time { return b.Clock.Now().UTC().Round(0) }

func (m meta) blobAfter(err error) (domain.Blob, error) {
	if err != nil {
		return domain.Blob{}, err
	}
	return m.blob()
}

// receive writes a body to tmp and works out what can be known from it alone.
func (b *Backend) receive(ctx context.Context, body io.Reader) (name string, m meta, err error) {
	m.Data = rand.Text() + ".data"
	name = filepath.Join(b.tmp, m.Data)
	src := &source{ctx: ctx, r: body}
	hash := sha256.New()
	err = writeFile(name, func(f io.Writer) error {
		var err error
		m.Size, err = io.Copy(io.MultiWriter(f, hash), src)
		return err
	})
	if err != nil {
		_ = os.Remove(name)
		if src.err != nil {
			return "", meta{}, fmt.Errorf("local: read body: %w", src.err)
		}
		return "", meta{}, unavailable("write", err)
	}
	m.ETag = hex.EncodeToString(hash.Sum(nil))
	return name, m, nil
}

// source remembers a body's own failure, which is not the disk's, and stops
// when the request does.
type source struct {
	ctx context.Context
	r   io.Reader
	err error
}

func (s *source) Read(p []byte) (int, error) {
	if s.err = s.ctx.Err(); s.err != nil {
		return 0, s.err
	}
	n, err := s.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		s.err = err
	}
	return n, err
}

// commit moves a finished file into its folder and then makes it the current
// version. The caller holds the path's lock.
func (b *Backend) commit(data string, m meta, onlyIfNew bool) error {
	folder := b.folder(domain.RawPath(m.Path))
	old, err := readMeta(folder)
	if err == nil && onlyIfNew {
		return ports.ErrAlreadyExists
	}
	if err != nil && !errors.Is(err, ports.ErrNotFound) && !errors.Is(err, ports.ErrDamaged) {
		return err
	}

	newMeta := filepath.Join(b.tmp, m.Data+".json")
	defer func() { _ = os.Remove(newMeta) }()
	placed := filepath.Join(folder, m.Data)
	place := func() error {
		if err := os.MkdirAll(folder, 0o700); err != nil {
			return err
		}
		if err := os.Rename(data, placed); err != nil {
			return err
		}
		if err := writeFile(newMeta, func(f io.Writer) error { return json.NewEncoder(f).Encode(m) }); err != nil {
			return err
		}
		if onlyIfNew { // unlike a rename, a link never replaces what is there
			return os.Link(newMeta, filepath.Join(folder, "meta.json"))
		}
		return os.Rename(newMeta, filepath.Join(folder, "meta.json"))
	}
	if err := place(); err != nil {
		_ = os.Remove(placed)
		if onlyIfNew && errors.Is(err, fs.ErrExist) {
			return ports.ErrAlreadyExists
		}
		return unavailable("write", err)
	}
	if dataName.MatchString(old.Data) {
		_ = os.Remove(filepath.Join(folder, old.Data))
	} else {
		removeOthers(folder, m.Data)
	}
	syncDir(folder)
	syncDir(filepath.Dir(folder))
	return nil
}

// removeOthers clears a folder whose meta.json could not say what was in it.
func removeOthers(folder, keep string) {
	entries, _ := os.ReadDir(folder)
	for _, e := range entries {
		if dataName.MatchString(e.Name()) && e.Name() != keep {
			_ = os.Remove(filepath.Join(folder, e.Name()))
		}
	}
}

// Get checks a whole file against its hash while it is read. A part of one has
// nothing to be checked against.
func (b *Backend) Get(ctx context.Context, p domain.Path, r *domain.Range) (domain.Blob, io.ReadCloser, error) {
	folder := b.folder(p)
	// A replacement between reading meta.json and opening the file it names
	// takes that file away. The next look finds the new one.
	for attempt := 1; ; attempt++ {
		m, blob, err := b.stat(ctx, folder)
		if err != nil {
			return domain.Blob{}, nil, err
		}
		f, err := os.Open(filepath.Join(folder, m.Data))
		if errors.Is(err, fs.ErrNotExist) {
			if attempt < 100 {
				continue
			}
			return domain.Blob{}, nil, ports.ErrDamaged
		}
		if err != nil {
			return domain.Blob{}, nil, unreadable("open", err)
		}
		if info, err := f.Stat(); err != nil || info.Size() != m.Size {
			_ = f.Close()
			return domain.Blob{}, nil, ports.ErrDamaged
		}
		if r == nil {
			return blob, &checked{f: f, hash: sha256.New(), left: m.Size, want: m.ETag}, nil
		}
		return blob, struct {
			io.Reader
			io.Closer
		}{io.NewSectionReader(f, r.Offset, r.Length), f}, nil
	}
}

// checked reads a file to its end, and does not give out the last of it unless
// all of it is what was stored. Disks do change files without a word. It hides
// what else a file can do, or a caller could copy around it.
type checked struct {
	f    *os.File
	hash hash.Hash
	left int64
	want string
}

func (c *checked) Read(p []byte) (int, error) {
	n, err := c.f.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		return 0, unreadable("read", err)
	}
	_, _ = c.hash.Write(p[:n])
	if c.left -= int64(n); c.left > 0 && err == nil {
		return n, nil
	}
	if hex.EncodeToString(c.hash.Sum(nil)) != c.want {
		return 0, ports.ErrDamaged
	}
	return n, err
}

func (c *checked) Close() error { return c.f.Close() }

func (b *Backend) Stat(ctx context.Context, p domain.Path) (domain.Blob, error) {
	_, blob, err := b.stat(ctx, b.folder(p))
	return blob, err
}

func (b *Backend) stat(ctx context.Context, folder string) (meta, domain.Blob, error) {
	if err := ctx.Err(); err != nil {
		return meta{}, domain.Blob{}, err
	}
	m, err := readMeta(folder)
	if err != nil {
		return meta{}, domain.Blob{}, err
	}
	blob, err := m.blob()
	return m, blob, err
}

func (b *Backend) Delete(ctx context.Context, p domain.Path) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	defer b.lock(p)()
	return b.remove(p)
}

// remove takes meta.json first: from then on the file does not exist, whatever
// happens to the rest.
func (b *Backend) remove(p domain.Path) error {
	folder := b.folder(p)
	if err := os.Remove(filepath.Join(folder, "meta.json")); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return unavailable("delete", err)
	}
	removeOthers(folder, "")
	_ = os.Remove(folder)
	return nil
}

// List reads the folders in the order of their hashes, which is as good as any
// other and needs nothing kept in memory. It opens every meta.json it passes,
// so it suits thousands of files and not millions.
func (b *Backend) List(ctx context.Context, in ports.ListInput) (ports.ListPage, error) {
	after, err := cursorHash(in.Cursor)
	if err != nil {
		return ports.ListPage{}, err
	}
	groups, err := os.ReadDir(b.objects)
	if err != nil {
		return ports.ListPage{}, unavailable("list", err)
	}
	var page ports.ListPage
	last := ""
	for _, group := range groups {
		if len(after) > 0 && group.Name() < after[:2] || !group.IsDir() {
			continue
		}
		folders, err := os.ReadDir(filepath.Join(b.objects, group.Name()))
		if err != nil {
			return ports.ListPage{}, unavailable("list", err)
		}
		for _, folder := range folders {
			if folder.Name() <= after {
				continue
			}
			if len(page.Blobs) == in.Limit {
				page.Next = cursorPrefix + last
				return page, nil
			}
			last = folder.Name()
			_, blob, err := b.stat(ctx, filepath.Join(b.objects, group.Name(), folder.Name()))
			switch {
			case ctx.Err() != nil:
				return ports.ListPage{}, ctx.Err()
			case errors.Is(err, ports.ErrNotFound): // deleted since
			case err != nil: // and whose it is, nobody can tell
				page.Damaged = append(page.Damaged, filepath.Join("objects", group.Name(), folder.Name()))
			case strings.HasPrefix(blob.Path.String(), in.Prefix):
				page.Blobs = append(page.Blobs, blob)
			}
		}
	}
	return page, nil
}

const cursorPrefix = "after:"

func cursorHash(cursor string) (string, error) {
	if cursor == "" {
		return "", nil
	}
	hash, ok := strings.CutPrefix(cursor, cursorPrefix)
	if raw, err := hex.DecodeString(hash); !ok || err != nil || len(raw) != sha256.Size {
		return "", ports.ErrInvalidCursor
	}
	return hash, nil
}

// SignUpload answers with an address on storelet itself, since a disk has none
// of its own. The token in it is good for this one file.
func (b *Backend) SignUpload(ctx context.Context, in ports.SignUploadInput) (domain.SignedRequest, error) {
	grant := domain.UploadGrant{Backend: b.Name, Path: in.Path, MediaType: in.MediaType, Size: in.Size, ExpiresAt: in.ExpiresAt}
	return domain.SignedRequest{
		Method:  http.MethodPut,
		URL:     b.PublicURL + "/v1/transfers/" + b.Sealer.Seal(domain.PurposeTransfer, grant.Encode()),
		Headers: map[string]string{"Content-Type": in.MediaType.String()},
	}, ctx.Err()
}

func (b *Backend) Promote(ctx context.Context, in ports.PromoteInput) (domain.Blob, error) {
	from := b.folder(in.From)
	m, blob, err := b.stat(ctx, from)
	if err != nil {
		return domain.Blob{}, err
	}
	if blob.ETag != in.ETag {
		return domain.Blob{}, ports.ErrChanged
	}

	// A link holds on to exactly the bytes that were checked, even if another
	// upload replaces the pending file from here on.
	data := m.Data
	m.Data = rand.Text() + ".data"
	held := filepath.Join(b.tmp, m.Data)
	if err := os.Link(filepath.Join(from, data), held); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return domain.Blob{}, ports.ErrChanged
		}
		return domain.Blob{}, unavailable("promote", err)
	}
	defer func() { _ = os.Remove(held) }()

	m.Path, m.MediaType, m.Marker, m.Encoding, m.ModifiedAt = in.To.String(), in.MediaType.String(), in.Marker, "", b.now()
	unlock := b.lock(in.To)
	err = b.commit(held, m, in.OnlyIfNew)
	unlock()
	if err != nil {
		return domain.Blob{}, err
	}

	// The file is in place. If its pending copy stays, the sweep takes it.
	unlock = b.lock(in.From)
	_ = b.remove(in.From)
	unlock()
	return m.blob()
}

func readMeta(folder string) (meta, error) {
	raw, err := os.ReadFile(filepath.Join(folder, "meta.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return meta{}, ports.ErrNotFound
	}
	if err != nil {
		return meta{}, unreadable("read", err)
	}
	var m meta
	if err := json.Unmarshal(raw, &m); err != nil {
		return meta{}, ports.ErrDamaged
	}
	return m, nil
}

// writeFile makes a new file and sees it all the way to the disk.
func writeFile(name string, write func(io.Writer) error) error {
	f, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	return errors.Join(write(f), f.Sync(), f.Close())
}

// syncDir helps the names in a folder survive a power cut. It only asks: some
// network filesystems cannot, and refuse.
func syncDir(folder string) {
	if d, err := os.Open(folder); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
}

// unreadable tells a file that the disk has lost from one that it may give up
// another time.
func unreadable(op string, err error) error {
	if errors.Is(err, syscall.EIO) {
		return ports.ErrDamaged
	}
	return unavailable(op, err)
}

// unavailable reports the disk's reason without its path, which is nobody's
// business outside the machine.
func unavailable(op string, err error) error {
	var pathErr *fs.PathError
	var linkErr *os.LinkError
	switch {
	case errors.As(err, &pathErr):
		err = pathErr.Err
	case errors.As(err, &linkErr):
		err = linkErr.Err
	}
	return fmt.Errorf("%w: local disk: %s: %w", ports.ErrUnavailable, op, err)
}
