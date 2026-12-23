package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/IbiliAze/storelet/internal/domain"
	"github.com/IbiliAze/storelet/internal/ports"
)

// sniffBytes is how much of a file is read to tell its type.
const sniffBytes = 3072

// PutInput is a file sent through storelet.
type PutInput struct {
	Bucket, Key string
	Body        io.Reader
	Size        int64  // -1 when the caller did not say
	Declared    string // the Content-Type, or ""
	OnlyIfNew   bool
}

// Put checks a file as it streams past and stores it. Only its first bytes are
// ever held in memory.
func (s *Service) Put(ctx context.Context, in PutInput) (domain.Object, error) {
	key, err := domain.ParseKey(in.Key)
	if err != nil {
		return domain.Object{}, err
	}
	var declared domain.MediaType
	if in.Declared != "" {
		if declared, err = domain.ParseMediaType(in.Declared); err != nil {
			return domain.Object{}, err
		}
	}

	var out domain.Object
	err = s.guard(ctx, onKey(Write, in.Bucket, key), func(b Bucket) error {
		path, err := s.locate(b, key)
		if err != nil {
			return err
		}
		if err := b.Rules.CheckSize(in.Size); err != nil {
			return err
		}
		m := &meter{r: in.Body, most: b.Rules.MaxBytes(), want: in.Size}
		head, err := readHead(m)
		if err != nil {
			return err
		}
		mediaType, err := s.checkType(b, declared, head)
		if err != nil {
			return err
		}
		blob, err := s.backend(b).Put(ctx, ports.PutInput{
			Path: path, Body: io.MultiReader(bytes.NewReader(head), m),
			Size: in.Size, MediaType: mediaType, OnlyIfNew: in.OnlyIfNew,
		})
		if m.failed != nil {
			return m.failed // the body's fault, whatever the backend made of it
		}
		out = object(b, key, blob.Attrs)
		return err
	})
	return out, err
}

// checkType settles a file's type from its first bytes and holds it to the
// bucket's rules.
func (s *Service) checkType(b Bucket, declared domain.MediaType, head []byte) (domain.MediaType, error) {
	m, err := domain.Reconcile(declared, s.Detector.Detect(head, declared))
	if err != nil {
		return domain.MediaType{}, err
	}
	return m, b.Rules.CheckType(m)
}

func readHead(m *meter) ([]byte, error) {
	head := make([]byte, sniffBytes)
	n, err := io.ReadFull(m, head)
	if m.failed != nil {
		return nil, m.failed
	}
	if errors.Is(err, io.EOF) {
		return nil, ErrEmptyFile
	}
	return head[:n], nil // io.ErrUnexpectedEOF here only means a short file
}

// meter passes a body through while holding it to its limits, and remembers
// why it stopped. A backend may wrap or replace the error it was given.
type meter struct {
	r      io.Reader
	most   int64
	want   int64 // -1 for any size
	n      int64
	failed error
}

func (m *meter) Read(p []byte) (int, error) {
	n, err := m.r.Read(p)
	m.n += int64(n)
	switch {
	case m.n > m.most:
		m.failed = fmt.Errorf("%w: the limit is %d bytes", domain.ErrTooLarge, m.most)
	case errors.Is(err, io.EOF) && m.want >= 0 && m.n != m.want:
		m.failed = fmt.Errorf("%w: got %d of %d bytes", ErrIncompleteBody, m.n, m.want)
	case err != nil && !errors.Is(err, io.EOF):
		m.failed = fmt.Errorf("%w: %w", ErrIncompleteBody, err)
	default:
		return n, err
	}
	return n, m.failed
}
