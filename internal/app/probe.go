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

// Probe tries each backend with a small file in the holding area, so that a
// wrong credential or a missing permission shows before a caller meets it. The
// answer has an entry for every backend: nil for one that works.
func (s *Service) Probe(ctx context.Context) map[string]error {
	out := map[string]error{}
	for name, backend := range s.Backends {
		out[name] = s.probe(ctx, backend)
	}
	return out
}

func (s *Service) probe(ctx context.Context, backend ports.Backend) (err error) {
	const content = "storelet was here"
	path := domain.RawPath(domain.PendingPrefix + "probe-" + s.IDs.NewID() + ".txt")
	text, _ := domain.ParseMediaType("text/plain")
	if _, err := backend.Put(ctx, ports.PutInput{Path: path, Body: bytes.NewReader([]byte(content)), Size: int64(len(content)), MediaType: text}); err != nil {
		return fmt.Errorf("put: %w", err)
	}
	defer func() {
		if deleteErr := backend.Delete(ctx, path); deleteErr != nil && err == nil {
			err = fmt.Errorf("delete: %w", deleteErr)
		}
	}()

	_, body, err := backend.Get(ctx, path, nil)
	if err != nil {
		return fmt.Errorf("get: %w", err)
	}
	got, err := io.ReadAll(body)
	if err := errors.Join(err, body.Close()); err != nil || string(got) != content {
		return fmt.Errorf("get: what came back is not what was sent: %w", errors.Join(ErrCopyDiffers, err))
	}
	if _, err := backend.List(ctx, ports.ListInput{Prefix: domain.PendingPrefix, Limit: 1}); err != nil {
		return fmt.Errorf("list: %w", err)
	}
	return nil
}
