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
	DefaultUploadTTL = 15 * time.Minute
	// MaxUploadTTL is the longest any provider's signature is good for that
	// all of them support.
	MaxUploadTTL = time.Hour
	// TicketGrace is how long after the signed request expires its ticket
	// still works. An upload that began in time may take a while to arrive.
	TicketGrace = 6 * time.Hour
)

// StartUploadInput describes a file the caller will send straight to the
// provider.
type StartUploadInput struct {
	Bucket, Key string
	MediaType   string
	Size        int64
	OnlyIfNew   bool
	ExpiresIn   time.Duration // 0 for the default
}

// StartedUpload is the request to make and the ticket to bring back.
type StartedUpload struct {
	Request   domain.SignedRequest
	Ticket    string
	ExpiresAt time.Time // when the request stops working
}

// StartUpload signs one upload into the holding area. Nothing appears under
// the key until CompleteUpload has checked what arrived.
func (s *Service) StartUpload(ctx context.Context, in StartUploadInput) (StartedUpload, error) {
	key, err := domain.ParseKey(in.Key)
	if err != nil {
		return StartedUpload{}, err
	}
	mediaType, err := domain.ParseMediaType(in.MediaType)
	if err != nil {
		return StartedUpload{}, err
	}
	if in.Size <= 0 {
		return StartedUpload{}, fmt.Errorf("%w: say how many bytes it has", ErrEmptyFile)
	}
	ttl, err := lifetime(in.ExpiresIn, DefaultUploadTTL, MaxUploadTTL)
	if err != nil {
		return StartedUpload{}, err
	}

	var out StartedUpload
	err = s.guard(ctx, onKey(Write, in.Bucket, key), func(b Bucket) error {
		// Better now than once the file has been sent.
		if _, err := s.locate(b, key); err != nil {
			return err
		}
		if err := errors.Join(b.Rules.CheckSize(in.Size), b.Rules.CheckType(mediaType)); err != nil {
			return err
		}
		client, _ := ClientFrom(ctx)
		out.ExpiresAt = s.Clock.Now().Add(ttl)
		ticket := domain.Ticket{
			UploadID: s.IDs.NewID(), Client: client, Bucket: b.Name, Key: key, MediaType: mediaType,
			Size: in.Size, OnlyIfNew: in.OnlyIfNew, ExpiresAt: out.ExpiresAt.Add(TicketGrace),
		}
		var err error
		out.Request, err = s.backend(b).SignUpload(ctx, ports.SignUploadInput{
			Path: ticket.Pending(), MediaType: mediaType, Size: in.Size, ExpiresAt: out.ExpiresAt,
		})
		out.Ticket = s.Sealer.Seal(domain.PurposeTicket, ticket.Encode())
		return err
	})
	if err != nil {
		return StartedUpload{}, err
	}
	return out, nil
}

// CompleteUpload checks what arrived and moves it to its key. Completing again
// gives the same answer.
func (s *Service) CompleteUpload(ctx context.Context, token string) (domain.Object, error) {
	t, err := s.openTicket(ctx, token)
	a := onKey(Write, t.Bucket.String(), t.Key)
	if err != nil {
		return domain.Object{}, s.deny(ctx, s.entry(ctx, string(a.action), a.bucket, a.target), err)
	}
	var out domain.Object
	err = s.guard(ctx, a, func(b Bucket) error {
		blob, err := s.complete(ctx, b, t)
		out = object(b, t.Key, blob.Attrs)
		return err
	})
	return out, err
}

// openTicket reads a ticket for the client that it was given to. One that is
// refused is still answered with, as far as it can be read, for the audit
// record.
func (s *Service) openTicket(ctx context.Context, token string) (domain.Ticket, error) {
	client, signedIn := ClientFrom(ctx)
	if !signedIn {
		return domain.Ticket{}, ErrUnauthenticated
	}
	raw, err := s.Sealer.Open(domain.PurposeTicket, token)
	if err != nil {
		return domain.Ticket{}, ErrInvalidTicket
	}
	t, err := domain.DecodeTicket(raw)
	switch {
	case err != nil:
		return domain.Ticket{}, fmt.Errorf("%w: %w", ErrInvalidTicket, err)
	case client != t.Client:
		return t, ErrInvalidTicket
	case domain.Expired(t.ExpiresAt, s.Clock.Now()):
		return t, ErrTicketExpired
	}
	return t, nil
}

func (s *Service) complete(ctx context.Context, b Bucket, t domain.Ticket) (domain.Blob, error) {
	to, err := s.locate(b, t.Key)
	if err != nil {
		return domain.Blob{}, err
	}
	backend := s.backend(b)

	// An upload is completed once. Its signed request may work for a while yet,
	// and what else is sent with it is left for the sweep. Only the file at the
	// key says so, though: once that has been replaced or deleted, the ticket
	// works again for as long as it lives.
	blob, done, err := alreadyDone(ctx, backend, to, t)
	if done || err != nil {
		return blob, err
	}
	arrived, err := backend.Stat(ctx, t.Pending())
	if err == nil {
		blob, err = s.checkAndMove(ctx, b, t, arrived, to)
	}
	// Nothing waiting, a key that is taken, a file that is no longer the one that
	// was looked at: each can be the work of another request for this same
	// upload, since this one began.
	if errors.Is(err, ports.ErrNotFound) || errors.Is(err, ports.ErrAlreadyExists) || errors.Is(err, ports.ErrChanged) {
		other, done, statErr := alreadyDone(ctx, backend, to, t)
		if done || statErr != nil {
			return other, statErr
		}
		if errors.Is(err, ports.ErrNotFound) {
			err = ErrUploadMissing
		}
	}
	if condemns(err) {
		// If this fails the sweep gets it, so its error adds nothing for the
		// caller.
		_ = backend.Delete(context.WithoutCancel(ctx), t.Pending())
	}
	return blob, err
}

// alreadyDone looks for the file that this upload put at its key.
func alreadyDone(ctx context.Context, backend ports.Backend, to domain.Path, t domain.Ticket) (domain.Blob, bool, error) {
	blob, err := backend.Stat(ctx, to)
	switch {
	case err == nil && blob.Marker == t.UploadID:
		return blob, true, nil
	case err != nil && !errors.Is(err, ports.ErrNotFound):
		return domain.Blob{}, false, err
	}
	return domain.Blob{}, false, nil
}

// condemns reports whether err means an upload is no good and never will be.
// Anything else, a provider being down or a caller hanging up, leaves it in
// place to be completed again.
func condemns(err error) bool {
	for _, final := range []error{
		domain.ErrTooLarge, domain.ErrTypeMismatch, domain.ErrTypeNotAllowed, ErrSizeMismatch, ports.ErrChanged, ports.ErrAlreadyExists,
	} {
		if errors.Is(err, final) {
			return true
		}
	}
	return false
}

func (s *Service) checkAndMove(ctx context.Context, b Bucket, t domain.Ticket, arrived domain.Blob, to domain.Path) (domain.Blob, error) {
	if err := b.Rules.CheckSize(arrived.Size); err != nil {
		return domain.Blob{}, err
	}
	if arrived.Size != t.Size {
		return domain.Blob{}, fmt.Errorf("%w: got %d bytes, not %d", ErrSizeMismatch, arrived.Size, t.Size)
	}

	backend := s.backend(b)
	first := domain.Range{Length: min(arrived.Size, sniffBytes)}
	opened, body, err := backend.Get(ctx, t.Pending(), &first)
	if err != nil {
		return domain.Blob{}, err
	}
	head, err := io.ReadAll(body)
	_ = body.Close()
	if err != nil {
		return domain.Blob{}, fmt.Errorf("%w: reading the upload: %w", ports.ErrUnavailable, err)
	}
	if opened.ETag != arrived.ETag {
		return domain.Blob{}, ports.ErrChanged
	}
	mediaType, err := s.checkType(b, t.MediaType, head)
	if err != nil {
		return domain.Blob{}, err
	}
	// From here on it is finished, whoever is still waiting. A move is two steps
	// on most backends, and between them the file is in both places.
	return backend.Promote(context.WithoutCancel(ctx), ports.PromoteInput{
		From: t.Pending(), To: to, ETag: arrived.ETag, Size: arrived.Size, MediaType: mediaType, Marker: t.UploadID, OnlyIfNew: t.OnlyIfNew,
	})
}

func lifetime(asked, usual, most time.Duration) (time.Duration, error) {
	if asked == 0 {
		return usual, nil
	}
	if asked < 0 || asked > most {
		return 0, fmt.Errorf("%w: it can be up to %s", ErrInvalidExpiry, most)
	}
	return asked, nil
}
