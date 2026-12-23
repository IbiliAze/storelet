package app

import (
	"context"

	"github.com/IbiliAze/storelet/internal/domain"
)

// Stat describes a file without opening it: the result has no Body.
func (s *Service) Stat(ctx context.Context, bucket, rawKey string) (GetResult, error) {
	key, err := domain.ParseKey(rawKey)
	if err != nil {
		return GetResult{}, err
	}
	var out GetResult
	err = s.guard(ctx, onKey(Read, bucket, key), func(b Bucket) error {
		var err error
		out, err = s.describe(ctx, b, key)
		return err
	})
	return out, err
}

func (s *Service) describe(ctx context.Context, b Bucket, key domain.Key) (GetResult, error) {
	path, err := s.locate(b, key)
	if err != nil {
		return GetResult{}, err
	}
	blob, err := s.backend(b).Stat(ctx, path)
	return GetResult{Object: object(b, key, blob.Attrs), CacheControl: b.CacheControl}, err
}
