package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/IbiliAze/storelet/internal/domain"
	"github.com/IbiliAze/storelet/internal/ports"
)

const (
	DefaultLinkTTL = 15 * time.Minute
	MaxLinkTTL     = 7 * 24 * time.Hour
)

// CreateLinkInput asks for a link to one file.
type CreateLinkInput struct {
	Bucket, Key string
	ExpiresIn   time.Duration // 0 for the default
}

// Link is an address on storelet itself, so it outlives a change of provider.
// ExpiresAt is zero for a public file, whose address simply works.
type Link struct {
	URL       string
	ExpiresAt time.Time
}

// CreateLink makes a link that anybody holding it can follow.
func (s *Service) CreateLink(ctx context.Context, in CreateLinkInput) (Link, error) {
	key, err := domain.ParseKey(in.Key)
	if err != nil {
		return Link{}, err
	}
	ttl, err := lifetime(in.ExpiresIn, DefaultLinkTTL, MaxLinkTTL)
	if err != nil {
		return Link{}, err
	}
	var out Link
	err = s.guard(ctx, onKey(Read, in.Bucket, key), func(b Bucket) error {
		if _, err := s.describe(ctx, b, key); err != nil {
			return err
		}
		if b.Public {
			// A key's grammar has nothing in it that a URL would need to escape.
			out.URL = s.PublicURL + "/v1/buckets/" + in.Bucket + "/objects/" + key.String()
			return nil
		}
		client, _ := ClientFrom(ctx)
		out.ExpiresAt = s.Clock.Now().Add(ttl)
		grant := domain.LinkGrant{Client: client, Bucket: b.Name, Key: key, ExpiresAt: out.ExpiresAt}
		out.URL = s.PublicURL + "/v1/transfers/" + s.Sealer.Seal(domain.PurposeLink, grant.Encode())
		return nil
	})
	return out, err
}

// FollowLinkInput is a link being opened, with the HTTP headers of those names.
type FollowLinkInput struct {
	Token                       string
	Range, IfRange, IfNoneMatch string
	Describe                    bool // what Stat answers, instead of the file
}

// FollowLink opens the file a link is for. It works on the authority of the
// client that made it, as it is now: a client that loses its access, or is
// removed, takes its links with it.
func (s *Service) FollowLink(ctx context.Context, in FollowLinkInput) (GetResult, error) {
	g, err := s.openLink(in.Token)
	ctx = WithClient(ctx, g.Client)
	a := onKey(Read, g.Bucket.String(), g.Key)
	a.label = "follow-link"
	if err != nil {
		return GetResult{}, s.deny(ctx, s.entry(ctx, a.label, a.bucket, a.target), err)
	}
	var res GetResult
	err = s.guard(ctx, a, func(b Bucket) error {
		var err error
		if in.Describe {
			res, err = s.describe(ctx, b, g.Key)
		} else {
			res, err = s.open(ctx, b, g.Key, GetInput{Range: in.Range, IfRange: in.IfRange, IfNoneMatch: in.IfNoneMatch})
		}
		return err
	})
	if errors.Is(err, ErrBucketNotFound) || errors.Is(err, ErrForbidden) {
		err = ErrInvalidLink
	}
	return res, err
}

// openLink reads a link. One that is refused is still answered with, as far as
// it can be read, for the audit record.
func (s *Service) openLink(token string) (domain.LinkGrant, error) {
	raw, err := s.Sealer.Open(domain.PurposeLink, token)
	if err != nil {
		return domain.LinkGrant{}, ErrInvalidLink
	}
	g, err := domain.DecodeLinkGrant(raw)
	if err != nil {
		return domain.LinkGrant{}, fmt.Errorf("%w: %w", ErrInvalidLink, err)
	}
	if domain.Expired(g.ExpiresAt, s.Clock.Now()) {
		return g, ErrLinkExpired
	}
	return g, nil
}

// TransferInput is a file sent on the strength of a signed request that
// storelet made for a backend with no signing of its own.
type TransferInput struct {
	Token     string
	Body      io.Reader
	Size      int64 // -1 when the caller did not say
	MediaType string
}

// ReceiveTransfer puts the file in the holding area. Like any signed upload it
// still has to be completed, which is where its bytes are checked.
func (s *Service) ReceiveTransfer(ctx context.Context, in TransferInput) error {
	g, err := s.openTransfer(in.Token)
	e := s.entry(ctx, "transfer", "", g.Path.String())
	if err != nil {
		return s.deny(ctx, e, err)
	}
	return s.record(ctx, e, s.receive(ctx, s.Backends[g.Backend], g, in))
}

// openTransfer is openLink for leave to send a file.
func (s *Service) openTransfer(token string) (domain.UploadGrant, error) {
	raw, err := s.Sealer.Open(domain.PurposeTransfer, token)
	if err != nil {
		return domain.UploadGrant{}, ErrInvalidLink
	}
	g, err := domain.DecodeUploadGrant(raw)
	if err != nil {
		return domain.UploadGrant{}, fmt.Errorf("%w: %w", ErrInvalidLink, err)
	}
	if _, ok := s.Backends[g.Backend]; !ok {
		return g, ErrInvalidLink
	}
	if domain.Expired(g.ExpiresAt, s.Clock.Now()) {
		return g, ErrLinkExpired
	}
	return g, nil
}

func (s *Service) receive(ctx context.Context, backend ports.Backend, g domain.UploadGrant, in TransferInput) error {
	if m, err := domain.ParseMediaType(in.MediaType); err != nil || m != g.MediaType {
		return fmt.Errorf("%w: send Content-Type: %s", domain.ErrTypeMismatch, g.MediaType)
	}
	if in.Size >= 0 && in.Size != g.Size {
		return fmt.Errorf("%w: got %d bytes, not %d", ErrSizeMismatch, in.Size, g.Size)
	}
	m := &meter{r: in.Body, most: g.Size, want: g.Size}
	_, err := backend.Put(ctx, ports.PutInput{Path: g.Path, Body: m, Size: g.Size, MediaType: g.MediaType})
	if m.failed != nil {
		return m.failed
	}
	return err
}
