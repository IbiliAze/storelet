package app

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/IbiliAze/storelet/internal/domain"
	"github.com/IbiliAze/storelet/internal/ports"
)

// RedirectTTL is how long a provider's link works after storelet redirects to
// it: long enough to start a slow download, short enough not to be worth saving.
const RedirectTTL = 5 * time.Minute

// GetInput asks for a file. The last three are the HTTP headers of those names.
type GetInput struct {
	Bucket, Key                 string
	Range, IfRange, IfNoneMatch string
}

// GetResult is one of three answers: NotModified, a RedirectURL, or a Body the
// caller must close.
type GetResult struct {
	Object       domain.Object
	CacheControl string
	NotModified  bool
	RedirectURL  string
	Body         io.ReadCloser
	Range        *domain.Range // nil for the whole file
}

// Get opens a file, or says where to fetch it.
func (s *Service) Get(ctx context.Context, in GetInput) (GetResult, error) {
	key, err := domain.ParseKey(in.Key)
	if err != nil {
		return GetResult{}, err
	}
	var res GetResult
	err = s.guard(ctx, onKey(Read, in.Bucket, key), func(b Bucket) error {
		var err error
		res, err = s.open(ctx, b, key, in)
		return err
	})
	return res, err
}

func (s *Service) open(ctx context.Context, b Bucket, key domain.Key, in GetInput) (GetResult, error) {
	res := GetResult{CacheControl: b.CacheControl}
	path, err := s.locate(b, key)
	if err != nil {
		return res, err
	}
	backend := s.backend(b)

	// Most requests need only one call. The rest must know the file first.
	if !b.Redirect && in.Range == "" && in.IfNoneMatch == "" {
		blob, body, err := backend.Get(ctx, path, nil)
		res.Object, res.Body = object(b, key, blob.Attrs), body
		return res, err
	}

	blob, err := backend.Stat(ctx, path)
	if err != nil {
		return res, err
	}
	res.Object = object(b, key, blob.Attrs)
	if in.IfNoneMatch != "" && blob.ETag.MatchesHeader(in.IfNoneMatch) {
		res.NotModified = true
		return res, nil
	}
	// A provider's link cannot carry storelet's headers against script in the
	// file, so a risky one is always streamed.
	if redirector, ok := backend.(ports.Redirector); ok && b.Redirect && !blob.MediaType.Risky() {
		res.RedirectURL, err = redirector.SignDownload(ctx, path, s.Clock.Now().Add(RedirectTTL))
		return res, err
	}

	if in.Range != "" && (in.IfRange == "" || in.IfRange == blob.ETag.Quoted()) {
		r, err := domain.ParseRange(in.Range, blob.Size)
		if errors.Is(err, domain.ErrRangeNotSatisfiable) {
			return res, err
		}
		if err == nil {
			res.Range = &r
		}
	}
	opened, body, err := backend.Get(ctx, path, res.Range)
	if err != nil {
		return res, err
	}
	if res.Range != nil && opened.ETag != blob.ETag {
		_ = body.Close()
		return res, ports.ErrChanged // the range was worked out for another version
	}
	res.Object, res.Body = object(b, key, opened.Attrs), body
	return res, nil
}
