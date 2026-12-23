package app

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/IbiliAze/storelet/internal/domain"
	"github.com/IbiliAze/storelet/internal/ports"
)

// Sweep deletes uploads that were started and never completed. It must be
// given more than a ticket's whole life, or it would take uploads that can
// still be completed. It goes through the backends side by side, so that one
// that fails or is slow keeps no other from being swept.
func (s *Service) Sweep(ctx context.Context, olderThan time.Duration) (int, error) {
	names := slices.Sorted(maps.Keys(s.Backends))
	counts, failures := make([]int, len(names)), make([]error, len(names))
	var all sync.WaitGroup
	for i, name := range names {
		all.Go(func() {
			e := s.entry(ctx, "sweep", "", name)
			var err error
			counts[i], err = s.sweep(ctx, s.Backends[name], e.At.Add(-olderThan))
			if s.record(ctx, e, err) != nil {
				failures[i] = fmt.Errorf("backend %q: %w", name, err)
			}
		})
	}
	all.Wait()
	total := 0
	for _, n := range counts {
		total += n
	}
	return total, errors.Join(failures...)
}

// sweep goes on past a file that it cannot delete, because whoever sent it may
// have seen to that, and it would keep all the others.
func (s *Service) sweep(ctx context.Context, backend ports.Backend, before time.Time) (int, error) {
	deleted, kept := 0, 0
	var first error
	_, err := eachFile(ctx, backend, domain.PendingPrefix, func(blob domain.Blob) error {
		if blob.ModifiedAt.After(before) {
			return nil
		}
		err := backend.Delete(ctx, blob.Path)
		switch {
		case err == nil:
			deleted++
		case ctx.Err() != nil:
			return ctx.Err()
		default:
			if kept++; kept == 1 {
				first = fmt.Errorf("%s: %w", blob.Path, err)
			}
		}
		return nil
	})
	if kept > 0 {
		err = errors.Join(err, fmt.Errorf("%d could not be deleted, the first being %w", kept, first))
	}
	return deleted, err
}
