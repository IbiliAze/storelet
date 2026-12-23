package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"time"

	"github.com/IbiliAze/storelet/internal/domain"
	"github.com/IbiliAze/storelet/internal/ports"
)

// CopyInput names a bucket and the backend to copy it to.
type CopyInput struct {
	Bucket, To string
	// Progress, when set, hears about each file once it is dealt with. A file is
	// named by its key, or by where it is if nobody can tell its key any more.
	Progress func(file string, outcome CopyOutcome)
}

// CopyOutcome is what a copy did about one file.
type CopyOutcome string

const (
	Copied     CopyOutcome = "copied"
	Unchanged  CopyOutcome = "unchanged"  // already copied, and the same since
	Gone       CopyOutcome = "gone"       // deleted since it was listed
	Unreadable CopyOutcome = "unreadable" // damaged, or it broke off on the way
	TooLong    CopyOutcome = "too long"   // its name, for the other backend
	// Extra is a file that the other backend has and the bucket does not: one
	// deleted since an earlier copy, or somebody else's. It is left alone, and
	// will be in the bucket once the bucket is switched.
	Extra CopyOutcome = "extra"
)

// withdrawnWithin is how long a stopping command stays to clear up.
const withdrawnWithin = 30 * time.Second

// CopyReport counts what a copy did.
type CopyReport struct {
	Copied, Unchanged, Gone, Unreadable, TooLong, Extra int

	Skipped int   // files whose names no key could have
	Bytes   int64 // of the files copied
}

// CopyBucket copies every file in a bucket to another backend, reading each
// copy back to check it. The source is never touched, and a second run copies
// only what changed, so it can be stopped and started at will. It deletes
// nothing on the other side either, and reports what only that side has. For
// that it holds every key in memory, about 100 MB for a million files.
//
// Files that cannot be read at the source do not stop it, so that the rest can
// be got off a failing disk, and nor do names that are too long for the other
// side. They do make it end in ErrCopyIncomplete.
//
// It is the operator's command, not a client's: whoever runs it already holds
// the config and every credential in it.
func (s *Service) CopyBucket(ctx context.Context, in CopyInput) (CopyReport, error) {
	b, ok := s.buckets[in.Bucket]
	if !ok {
		return CopyReport{}, fmt.Errorf("%w: %q", ErrBucketNotFound, in.Bucket)
	}
	to, ok := s.Backends[in.To]
	if !ok {
		return CopyReport{}, fmt.Errorf("there is no backend %q", in.To)
	}
	if in.To == b.BackendName {
		return CopyReport{}, fmt.Errorf("bucket %q is already on backend %q", in.Bucket, in.To)
	}
	if other, taken := s.holder(in.To, b.Folder); taken {
		return CopyReport{}, fmt.Errorf("the copy would go to %s, which has files of bucket %q", s.place(in.To, b.Folder), other)
	}
	e := s.entry(ctx, "copy", in.Bucket, in.To)
	report, err := s.copyBucket(ctx, b, to, in.Progress)
	return report, s.record(ctx, e, err)
}

func (s *Service) copyBucket(ctx context.Context, b Bucket, to ports.Backend, progress func(string, CopyOutcome)) (CopyReport, error) {
	if progress == nil {
		progress = func(string, CopyOutcome) {}
	}
	var report CopyReport
	ours := map[domain.Key]bool{}
	damaged, err := eachFile(ctx, s.backend(b), folderPrefix(b.Folder), func(blob domain.Blob) error {
		key, ok := domain.KeyIn(b.Folder, blob.Path)
		if !ok {
			report.Skipped++
			return nil
		}
		outcome, err := copyFile(ctx, s.backend(b), to, blob)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		switch outcome {
		case Copied:
			report.Copied++
			report.Bytes += blob.Size
		case Unchanged:
			report.Unchanged++
		case Gone:
			report.Gone++
		case Unreadable:
			report.Unreadable++
		case TooLong:
			report.TooLong++
		}
		ours[key] = outcome != Gone
		progress(key.String(), outcome)
		return nil
	})
	for _, place := range damaged {
		report.Unreadable++
		progress(place, Unreadable)
	}
	if err != nil {
		return report, err
	}
	if left := report.Unreadable + report.TooLong; left > 0 {
		// What looks extra now could be the one good copy of a damaged file.
		return report, fmt.Errorf("%w: %d left out", ErrCopyIncomplete, left)
	}
	_, err = eachFile(ctx, to, folderPrefix(b.Folder), func(blob domain.Blob) error {
		if key, ok := domain.KeyIn(b.Folder, blob.Path); ok && !ours[key] {
			report.Extra++
			progress(key.String(), Extra)
		}
		return nil
	})
	return report, err
}

// eachFile goes through every path with a prefix, page by page. It answers with
// the files that the backend could not describe.
func eachFile(ctx context.Context, backend ports.Backend, prefix string, do func(domain.Blob) error) (damaged []string, err error) {
	for cursor := ""; ; {
		page, err := backend.List(ctx, ports.ListInput{Prefix: prefix, Cursor: cursor, Limit: MaxListLimit})
		if err != nil {
			return damaged, err
		}
		damaged = append(damaged, page.Damaged...)
		for _, blob := range page.Blobs {
			if err := do(blob); err != nil {
				return damaged, err
			}
		}
		if cursor = page.Next; cursor == "" {
			return damaged, nil
		}
	}
}

// copyFile copies one file unless the same version is there already.
func copyFile(ctx context.Context, from, to ports.Backend, listed domain.Blob) (outcome CopyOutcome, err error) {
	if len(listed.Path.String()) > to.MaxPathBytes() {
		return TooLong, nil
	}
	marker := copyMarker(listed)
	there, err := to.Stat(ctx, listed.Path)
	if err == nil && there.Marker == marker && there.Size == listed.Size {
		return Unchanged, nil
	}
	if err != nil && !errors.Is(err, ports.ErrNotFound) && !errors.Is(err, ports.ErrDamaged) {
		return "", err
	}

	source, body, err := from.Get(ctx, listed.Path, nil)
	switch {
	case errors.Is(err, ports.ErrNotFound):
		return Gone, nil
	case errors.Is(err, ports.ErrDamaged):
		return Unreadable, nil
	case err != nil:
		return "", err
	}
	// From here on something may be there that says it is a copy of this file.
	defer func() {
		if outcome != Copied {
			err = errors.Join(err, withdraw(ctx, to, listed.Path, marker))
		}
	}()
	sent := sha256.New()
	whole := &meter{r: body, most: math.MaxInt64, want: source.Size}
	_, err = to.Put(ctx, ports.PutInput{
		Path: listed.Path, Body: io.TeeReader(whole, sent), Size: source.Size, MediaType: source.MediaType, Marker: marker, Encoding: source.Encoding,
	})
	_ = body.Close()
	switch {
	case ctx.Err() != nil:
		return "", ctx.Err()
	case whole.failed != nil: // whatever the other side made of it
		return Unreadable, nil
	case err != nil:
		return "", err
	}

	_, back, err := to.Get(ctx, listed.Path, nil)
	if err != nil {
		return "", err
	}
	stored := sha256.New()
	_, err = io.Copy(stored, back)
	_ = back.Close()
	if err != nil {
		return "", fmt.Errorf("%w: reading the copy back: %w", ports.ErrUnavailable, err)
	}
	if !bytes.Equal(sent.Sum(nil), stored.Sum(nil)) {
		return "", ErrCopyDiffers
	}
	return Copied, nil
}

// withdraw deletes a copy that was not seen to be good, or the next run would
// take it for one that was. That is done even while the command is stopping.
func withdraw(ctx context.Context, to ports.Backend, p domain.Path, marker string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), withdrawnWithin)
	defer cancel()
	there, err := to.Stat(ctx, p)
	if err == nil && there.Marker == marker {
		err = to.Delete(ctx, p)
	}
	if err == nil || errors.Is(err, ports.ErrNotFound) || errors.Is(err, ports.ErrDamaged) { // the next run mends what is damaged
		return nil
	}
	return fmt.Errorf("a copy that was not checked may be on the other side; delete it before the next run, which would take it for a good one: %w", err)
}

// copyMarker is what a copy carries to show which version it was made from. The
// time is in it because an etag may stand for the contents alone, and the type
// of a file can change without them.
func copyMarker(listed domain.Blob) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%s %d", listed.ETag, listed.ModifiedAt.UnixNano()))
	return "copy-" + hex.EncodeToString(sum[:16])
}
