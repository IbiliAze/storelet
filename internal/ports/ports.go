// Package ports says what storelet's core needs from the outside world. The
// core calls these interfaces; adapters implement them. An adapter turns its
// vendor's errors into the ones here, so no vendor type crosses this line.
package ports

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/IbiliAze/storelet/internal/domain"
)

var (
	// ErrNotFound: there is no file at this path.
	ErrNotFound = errors.New("file not found")
	// ErrAlreadyExists: the write was "only if new" and a file is there.
	ErrAlreadyExists = errors.New("a file is already there")
	// ErrChanged: the file is no longer the version the caller looked at.
	ErrChanged = errors.New("the file changed in the meantime")
	// ErrUnavailable: the provider could not be reached, or refused storelet.
	ErrUnavailable = errors.New("the storage backend is unavailable")
	// ErrDamaged: the file is there, and is no longer what was stored. For most
	// callers that is one more way to be unavailable.
	ErrDamaged = fmt.Errorf("%w: the file is damaged; store it again, or delete it", ErrUnavailable)
	// ErrInvalidCursor: a listing's cursor is not one this backend gave out.
	ErrInvalidCursor = errors.New("invalid cursor")
	// ErrInvalidToken: a sealed token was altered, or sealed for something else.
	ErrInvalidToken = errors.New("invalid token")
)

// Backend is one place files are kept. Every adapter passes the suite in
// test/conformance, which is this interface's real definition.
type Backend interface {
	ObjectStore
	UploadSigner
	Promoter
	// MaxPathBytes is the longest path that fits. The core asks for none longer.
	MaxPathBytes() int
}

// ObjectStore keeps files.
type ObjectStore interface {
	// Put stores a file and answers with what is now there. If the body fails
	// part-way, nothing is left behind and any earlier file is untouched.
	Put(ctx context.Context, in PutInput) (domain.Blob, error)
	// Get opens a file, or the part of it in r. The caller closes the reader.
	// Attrs.Size is always the whole file's.
	Get(ctx context.Context, path domain.Path, r *domain.Range) (domain.Blob, io.ReadCloser, error)
	// Stat describes a file without opening it.
	Stat(ctx context.Context, path domain.Path) (domain.Blob, error)
	// Delete removes a file. One that is already gone counts as deleted.
	Delete(ctx context.Context, path domain.Path) error
	// List pages through the paths that start with a prefix. Each backend
	// chooses its own order, and a page may be short before the last one.
	List(ctx context.Context, in ListInput) (ListPage, error)
}

// PutInput is one file to store.
type PutInput struct {
	Path      domain.Path
	Body      io.Reader
	Size      int64 // -1 when it is not known
	MediaType domain.MediaType
	OnlyIfNew bool
	Marker    string
	Encoding  string // as in domain.Attrs. Only a copy of an older file has one
}

// ListInput asks for one page.
type ListInput struct {
	Prefix string
	Cursor string // "" for the first page
	Limit  int
}

// ListPage is one page. Next is "" on the last and on no other, because a copy
// takes what is listed for all that there is. An answer that may be short of
// something, or is no listing at all, is an error.
type ListPage struct {
	Blobs []domain.Blob
	Next  string
	// Damaged names files that are there and cannot be described, in words that
	// help to find them. A listing goes on without them. A copy has to say so.
	Damaged []string
}

// UploadSigner lets a caller send one file straight to the provider.
type UploadSigner interface {
	// SignUpload may refuse with domain.ErrTooLarge when the provider takes
	// less in one request than the bucket allows.
	SignUpload(ctx context.Context, in SignUploadInput) (domain.SignedRequest, error)
}

// SignUploadInput is the one upload to allow. A backend signs as much of it as
// its provider can enforce. Completing the upload checks all of it regardless.
type SignUploadInput struct {
	Path      domain.Path
	MediaType domain.MediaType
	Size      int64
	ExpiresAt time.Time
}

// Promoter moves a checked upload out of the holding area.
type Promoter interface {
	// Promote moves exactly the version named by ETag, or fails: with
	// ErrChanged if the bytes are no longer those, or ErrNotFound if they are
	// gone. It leaves nothing at From. The core lets it finish even if the
	// caller leaves.
	Promote(ctx context.Context, in PromoteInput) (domain.Blob, error)
}

// PromoteInput is one move. ETag and Size are the checked version's.
type PromoteInput struct {
	From, To  domain.Path
	ETag      domain.ETag
	Size      int64
	MediaType domain.MediaType
	Marker    string
	OnlyIfNew bool
}

// Redirector is implemented by backends that can hand out short-lived links of
// their own. A bucket that redirects needs one, which is checked at boot.
type Redirector interface {
	SignDownload(ctx context.Context, path domain.Path, expiresAt time.Time) (string, error)
}

// TypeDetector reads a file's type from its first bytes, and says how the type
// it was declared as, if any, stands to that.
type TypeDetector interface {
	Detect(head []byte, declared domain.MediaType) domain.Detection
}

// Sealer makes tokens that callers can hold but neither read nor alter.
type Sealer interface {
	Seal(purpose string, plain []byte) string
	Open(purpose, token string) ([]byte, error)
}

// AuditEntry is one thing somebody asked for, allowed or not.
type AuditEntry struct {
	At       time.Time
	Client   string // "" for nobody signed in
	Action   string
	Bucket   string
	Target   string // a key or a prefix
	Decision string // "allow" or "deny"
	Outcome  string // "ok", or the kind of failure
}

// AuditSink keeps the audit record. It must not fail a request, so it returns
// nothing.
type AuditSink interface {
	Record(ctx context.Context, e AuditEntry)
}

// Clock tells the time.
type Clock interface{ Now() time.Time }

// IDs makes ids that cannot be guessed.
type IDs interface{ NewID() string }

type requestIDKey struct{}

// WithRequestID returns a context that carries the id of the request being
// served, so that everything written about it can be found together.
func WithRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, requestIDKey{}, id)
}

// RequestID returns the id of the request being served, or "".
func RequestID(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey{}).(string)
	return id
}
