package app

import (
	"context"

	"github.com/IbiliAze/storelet/internal/domain"
)

// Delete removes a file. Deleting one that is already gone succeeds, so a
// request can be repeated safely.
func (s *Service) Delete(ctx context.Context, bucket, rawKey string) error {
	key, err := domain.ParseKey(rawKey)
	if err != nil {
		return err
	}
	return s.guard(ctx, onKey(Delete, bucket, key), func(b Bucket) error {
		path, err := s.locate(b, key)
		if err != nil {
			return err
		}
		return s.backend(b).Delete(ctx, path)
	})
}
