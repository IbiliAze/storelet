// Package testkit holds the fakes that tests share. The in-memory backend is
// held to test/conformance like every real one, so a test that passes on it is
// not passing on wishful thinking.
package testkit

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/IbiliAze/storelet/internal/domain"
	"github.com/IbiliAze/storelet/internal/ports"
)

// Memory is a ports.Backend in a map.
type Memory struct {
	Clock ports.Clock
	// Before, when set, runs at the start of every call with the method's
	// name. An error it returns is the call's answer.
	Before func(method string, path domain.Path) error
	// Stored, when set, runs once Put has a whole file, before it answers.
	Stored func()
	// WrapBody, when set, stands between Get and what its caller reads.
	WrapBody func(io.ReadCloser) io.ReadCloser
	// MaxSigned caps signed uploads, as one real provider does. 0 is no cap.
	MaxSigned int64
	// MaxPath is the longest path it takes. 0 is no limit.
	MaxPath int
	// Damaged is what a listing says it could not read.
	Damaged []string

	mu    sync.Mutex
	files map[string]memoryFile
	calls []string
	open  int
}

type memoryFile struct {
	blob domain.Blob
	data []byte
}

// NewMemory returns an empty backend.
func NewMemory(clock ports.Clock) *Memory {
	return &Memory{Clock: clock, files: map[string]memoryFile{}}
}

func (m *Memory) enter(ctx context.Context, method string, p domain.Path) error {
	m.mu.Lock()
	m.calls = append(m.calls, method)
	before := m.Before
	m.mu.Unlock()
	if most := m.MaxPathBytes(); len(p.String()) > most {
		return fmt.Errorf("memory: asked for a path of %d bytes, and %d is the most", len(p.String()), most)
	}
	if before != nil {
		if err := before(method, p); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (m *Memory) MaxPathBytes() int { return cmp.Or(m.MaxPath, math.MaxInt) }

// Calls lists the methods called so far, in order.
func (m *Memory) Calls() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.calls)
}

// Open is how many of the files that Get handed out are not closed yet. On a
// real backend each of them holds on to a connection.
func (m *Memory) Open() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.open
}

// Paths lists what is stored, sorted.
func (m *Memory) Paths() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sorted("")
}

func (m *Memory) sorted(prefix string) []string {
	paths := []string{}
	for p := range m.files {
		if strings.HasPrefix(p, prefix) {
			paths = append(paths, p)
		}
	}
	slices.Sort(paths)
	return paths
}

// Set stores a file directly, as something other than storelet would.
func (m *Memory) Set(path string, data []byte, mediaType string) domain.Blob {
	mt, _ := domain.ParseMediaType(mediaType)
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.set(domain.RawPath(path), data, mt, "", "")
}

func (m *Memory) set(p domain.Path, data []byte, mt domain.MediaType, marker, encoding string) domain.Blob {
	sum := sha256.Sum256(data)
	tag, _ := domain.NewETag(hex.EncodeToString(sum[:16]))
	blob := domain.Blob{Path: p, Attrs: domain.Attrs{
		Size: int64(len(data)), MediaType: mt, ETag: tag, ModifiedAt: m.Clock.Now(), Marker: marker, Encoding: encoding,
	}}
	m.files[p.String()] = memoryFile{blob: blob, data: data}
	return blob
}

func (m *Memory) Put(ctx context.Context, in ports.PutInput) (domain.Blob, error) {
	if err := m.enter(ctx, "Put", in.Path); err != nil {
		return domain.Blob{}, err
	}
	data, err := io.ReadAll(in.Body)
	if err != nil {
		return domain.Blob{}, fmt.Errorf("memory: read body: %w", err)
	}
	if in.Size >= 0 && in.Size != int64(len(data)) {
		return domain.Blob{}, wrongSize(in.Size, len(data))
	}
	if m.Stored != nil {
		m.Stored()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, taken := m.files[in.Path.String()]; taken && in.OnlyIfNew {
		return domain.Blob{}, ports.ErrAlreadyExists
	}
	return m.set(in.Path, data, in.MediaType, in.Marker, in.Encoding), nil
}

func (m *Memory) Get(ctx context.Context, p domain.Path, r *domain.Range) (domain.Blob, io.ReadCloser, error) {
	if err := m.enter(ctx, "Get", p); err != nil {
		return domain.Blob{}, nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	f, ok := m.files[p.String()]
	if !ok {
		return domain.Blob{}, nil, ports.ErrNotFound
	}
	data := f.data
	if r != nil {
		data = data[r.Offset : r.Offset+r.Length]
	}
	body := io.NopCloser(bytes.NewReader(data))
	if m.WrapBody != nil {
		body = m.WrapBody(body)
	}
	m.open++
	return f.blob, &counted{ReadCloser: body, closed: sync.OnceFunc(func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.open--
	})}, nil
}

type counted struct {
	io.ReadCloser
	closed func()
}

func (c *counted) Close() error {
	c.closed()
	return c.ReadCloser.Close()
}

func (m *Memory) Stat(ctx context.Context, p domain.Path) (domain.Blob, error) {
	if err := m.enter(ctx, "Stat", p); err != nil {
		return domain.Blob{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	f, ok := m.files[p.String()]
	if !ok {
		return domain.Blob{}, ports.ErrNotFound
	}
	return f.blob, nil
}

func (m *Memory) Delete(ctx context.Context, p domain.Path) error {
	if err := m.enter(ctx, "Delete", p); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.files, p.String())
	return nil
}

func (m *Memory) List(ctx context.Context, in ports.ListInput) (ports.ListPage, error) {
	if err := m.enter(ctx, "List", domain.RawPath(in.Prefix)); err != nil {
		return ports.ListPage{}, err
	}
	page := ports.ListPage{Damaged: m.Damaged}
	after := ""
	if in.Cursor != "" {
		page.Damaged = nil // the first page said so
		var ok bool
		if after, ok = strings.CutPrefix(in.Cursor, "after:"); !ok {
			return ports.ListPage{}, ports.ErrInvalidCursor
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, p := range m.sorted(in.Prefix) {
		if p <= after {
			continue
		}
		if len(page.Blobs) == in.Limit {
			page.Next = "after:" + page.Blobs[in.Limit-1].Path.String()
			break
		}
		page.Blobs = append(page.Blobs, m.files[p].blob)
	}
	return page, nil
}

// SignUpload answers with a made-up address. Upload plays the browser's part.
func (m *Memory) SignUpload(ctx context.Context, in ports.SignUploadInput) (domain.SignedRequest, error) {
	if err := m.enter(ctx, "SignUpload", in.Path); err != nil {
		return domain.SignedRequest{}, err
	}
	if m.MaxSigned > 0 && in.Size > m.MaxSigned {
		return domain.SignedRequest{}, domain.ErrTooLarge
	}
	return domain.SignedRequest{
		Method: "PUT", URL: "https://memory.invalid/" + in.Path.String(),
		Headers: map[string]string{"Content-Type": in.MediaType.String()},
	}, nil
}

// Upload does what a caller holding a signed request does.
func (m *Memory) Upload(req domain.SignedRequest, data []byte) {
	path := strings.TrimPrefix(req.URL, "https://memory.invalid/")
	m.Set(path, data, req.Headers["Content-Type"])
}

func (m *Memory) SignDownload(ctx context.Context, p domain.Path, expiresAt time.Time) (string, error) {
	if err := m.enter(ctx, "SignDownload", p); err != nil {
		return "", err
	}
	return fmt.Sprintf("https://memory.invalid/%s?expires=%d", p, expiresAt.Unix()), nil
}

func (m *Memory) Promote(ctx context.Context, in ports.PromoteInput) (domain.Blob, error) {
	if err := m.enter(ctx, "Promote", in.From); err != nil {
		return domain.Blob{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	f, ok := m.files[in.From.String()]
	if !ok {
		return domain.Blob{}, ports.ErrNotFound
	}
	if f.blob.ETag != in.ETag {
		return domain.Blob{}, ports.ErrChanged
	}
	if in.Size != f.blob.Size {
		return domain.Blob{}, wrongSize(in.Size, len(f.data))
	}
	if _, taken := m.files[in.To.String()]; taken && in.OnlyIfNew {
		return domain.Blob{}, ports.ErrAlreadyExists
	}
	delete(m.files, in.From.String())
	return m.set(in.To, f.data, in.MediaType, in.Marker, ""), nil
}

// wrongSize is for a mistake in the code under test. A provider would send its
// caller the wrong answer, or wait for bytes that never come.
func wrongSize(said int64, got int) error {
	return fmt.Errorf("memory: told to expect %d bytes, and there are %d", said, got)
}

var (
	_ ports.Backend    = (*Memory)(nil)
	_ ports.Redirector = (*Memory)(nil)
)
