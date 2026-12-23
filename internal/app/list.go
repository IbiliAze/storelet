package app

import (
	"context"
	"fmt"

	"github.com/IbiliAze/storelet/internal/domain"
	"github.com/IbiliAze/storelet/internal/ports"
)

const (
	DefaultListLimit = 100
	MaxListLimit     = 1000
)

// ListInput asks for one page of a bucket.
type ListInput struct {
	Bucket, Prefix, Cursor string
	Limit                  int // 0 for the default
}

// ListResult is one page. Next is "" on the last. A page can hold fewer
// objects than the limit and still not be the last.
type ListResult struct {
	Objects []domain.Object
	Next    string
}

// List pages through a bucket. Its objects have no media type, because half
// the providers do not list one and callers should not learn which.
func (s *Service) List(ctx context.Context, in ListInput) (ListResult, error) {
	prefix, err := domain.ParsePrefix(in.Prefix)
	if err != nil {
		return ListResult{}, err
	}
	if in.Limit < 0 || in.Limit > MaxListLimit {
		return ListResult{}, fmt.Errorf("%w: use 1 to %d", ErrInvalidLimit, MaxListLimit)
	}
	limit := in.Limit
	if limit == 0 {
		limit = DefaultListLimit
	}

	var out ListResult
	err = s.guard(ctx, onPrefix(List, in.Bucket, prefix), func(b Bucket) error {
		// A provider's cursor can show where it keeps things, so it is sealed,
		// and for this one listing.
		purpose := "cursor:" + in.Bucket + ":" + in.Prefix
		cursor := ""
		if in.Cursor != "" {
			plain, err := s.Sealer.Open(purpose, in.Cursor)
			if err != nil {
				return ports.ErrInvalidCursor
			}
			cursor = string(plain)
		}
		full := folderPrefix(b.Folder) + prefix.String()
		if len(full) > s.backend(b).MaxPathBytes() {
			return nil // no file here can have a name like that
		}
		page, err := s.backend(b).List(ctx, ports.ListInput{Prefix: full, Cursor: cursor, Limit: limit})
		if err != nil {
			return err
		}
		for _, blob := range page.Blobs {
			key, ok := domain.KeyIn(b.Folder, blob.Path)
			if !ok {
				continue
			}
			out.Objects = append(out.Objects, object(b, key, domain.Attrs{Size: blob.Size, ETag: blob.ETag, ModifiedAt: blob.ModifiedAt}))
		}
		if page.Next != "" {
			out.Next = s.Sealer.Seal(purpose, []byte(page.Next))
		}
		return nil
	})
	return out, err
}

func folderPrefix(folder string) string {
	if folder == "" {
		return ""
	}
	return folder + "/"
}
