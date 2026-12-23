// Package app holds storelet's use cases, one to a file. Each checks the
// caller's rules, does its work through the ports, and leaves one audit
// record, whether it was allowed or not. It knows no provider, no HTTP and no
// config format.
package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/IbiliAze/storelet/internal/domain"
	"github.com/IbiliAze/storelet/internal/ports"
)

// Bucket is one bucket as the config describes it.
type Bucket struct {
	Name        domain.BucketName
	Folder      string // where it sits within its backend, from domain.ParseFolder
	BackendName string
	Public      bool // anybody may read a file whose address they know
	Redirect    bool // send readers to the provider rather than streaming
	// CacheControl is the header that goes with every file, saying who may keep
	// a copy and for how long.
	CacheControl string
	Rules        domain.UploadRules
}

// Backend is a backend and the real place it keeps files in, whatever name the
// config has for it. Two backends can be the same place.
type Backend struct {
	ports.Backend
	Location string
}

// Deps is everything the use cases need.
type Deps struct {
	Buckets  []Bucket
	Backends map[string]Backend
	Policy   Policy

	Detector ports.TypeDetector
	Sealer   ports.Sealer
	Audit    ports.AuditSink
	Clock    ports.Clock
	IDs      ports.IDs

	PublicURL string // storelet's own address, without a trailing slash
}

// Service is storelet's use cases.
type Service struct {
	Deps
	buckets map[string]Bucket
}

// leastRoom is how many bytes a backend's prefix must leave for a path. The
// holding area alone needs most of them.
const leastRoom = 64

// New checks that the buckets and backends fit together, so that a mistake in
// the config stops the boot rather than a request.
func New(d Deps) (*Service, error) {
	s := &Service{Deps: d, buckets: make(map[string]Bucket, len(d.Buckets))}
	var errs []error
	fail := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }
	for _, name := range slices.Sorted(maps.Keys(d.Backends)) {
		backend := d.Backends[name]
		if backend.Location == "" {
			fail("backend %q does not say where it is", name)
		}
		if room := backend.MaxPathBytes(); room < leastRoom {
			fail("backend %q: its prefix is too long: it leaves %d bytes for the path of a file, and there must be %d", name, max(room, 0), leastRoom)
		}
	}
	for _, b := range d.Buckets {
		name := b.Name.String()
		if _, taken := s.buckets[name]; taken {
			fail("bucket %q is defined twice", name)
			continue
		}
		backend, ok := d.Backends[b.BackendName]
		if !ok {
			fail("bucket %q: there is no backend %q", name, b.BackendName)
			continue
		}
		if _, ok := backend.Backend.(ports.Redirector); b.Redirect && !ok {
			fail("bucket %q: backend %q cannot redirect; use delivery: stream", name, b.BackendName)
		}
		if len(folderPrefix(b.Folder)) >= backend.MaxPathBytes() {
			fail("bucket %q: its path is too long: it leaves no room for a key", name)
		}
		if other, taken := s.holder(b.BackendName, b.Folder); taken {
			fail("buckets %q and %q overlap: both would hold the files in %s", other, name, s.place(b.BackendName, b.Folder))
		}
		s.buckets[name] = b
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Service) backend(b Bucket) ports.Backend { return s.Backends[b.BackendName].Backend }

// locate is where a bucket keeps a key. A provider's names can be only so long,
// and the folders that the config puts before a key take up some of that.
func (s *Service) locate(b Bucket, k domain.Key) (domain.Path, error) {
	p := domain.ObjectPath(b.Folder, k)
	if most := s.backend(b).MaxPathBytes(); len(p.String()) > most {
		return domain.Path{}, fmt.Errorf("%w: in this bucket it can have %d bytes at most", domain.ErrInvalidKey, most-len(folderPrefix(b.Folder)))
	}
	return p, nil
}

// place is where a folder of a backend really is.
func (s *Service) place(backend, folder string) string {
	return strings.TrimSuffix(s.Backends[backend].Location+"/"+folder, "/")
}

// holder finds the bucket that has any of the files in a folder. No two may: a
// rule about one of them would say nothing about the way in through the other.
func (s *Service) holder(backend, folder string) (string, bool) {
	wanted := s.place(backend, folder) + "/"
	for _, name := range slices.Sorted(maps.Keys(s.buckets)) {
		b := s.buckets[name]
		has := s.place(b.BackendName, b.Folder) + "/"
		if strings.HasPrefix(wanted, has) || strings.HasPrefix(has, wanted) {
			return name, true
		}
	}
	return "", false
}

type clientKey struct{}

// WithClient returns a context that carries the client an API key belongs to.
// Only the code that checked the key may call it.
func WithClient(ctx context.Context, client string) context.Context {
	return context.WithValue(ctx, clientKey{}, client)
}

// ClientFrom returns the signed-in client, or false for nobody.
func ClientFrom(ctx context.Context) (string, bool) {
	c, ok := ctx.Value(clientKey{}).(string)
	return c, ok
}

// access is one thing a caller wants to do.
type access struct {
	action  Action
	label   string // the audit record's name for it, when not the action's
	bucket  string
	target  string // the key or prefix, as the audit record shows it
	allowed func(rule Rule) bool
}

func onKey(action Action, bucket string, k domain.Key) access {
	return access{action: action, bucket: bucket, target: k.String(), allowed: func(r Rule) bool { return r.prefix.Matches(k) }}
}

func onPrefix(action Action, bucket string, p domain.Prefix) access {
	return access{action: action, bucket: bucket, target: p.String(), allowed: func(r Rule) bool { return r.prefix.Covers(p) }}
}

// guard decides whether the caller may do a, does it, and records both.
func (s *Service) guard(ctx context.Context, a access, do func(Bucket) error) error {
	e := s.entry(ctx, cmp.Or(a.label, string(a.action)), a.bucket, a.target)
	b, err := s.decide(ctx, a)
	if err != nil {
		return s.deny(ctx, e, err)
	}
	return s.record(ctx, e, do(b))
}

// entry begins the audit record of something that somebody asks for.
func (s *Service) entry(ctx context.Context, action, bucket, target string) ports.AuditEntry {
	client, _ := ClientFrom(ctx)
	return ports.AuditEntry{At: s.Clock.Now(), Client: client, Action: action, Bucket: bucket, Target: target, Decision: "allow"}
}

// record writes an entry with how it ended, and passes that on.
func (s *Service) record(ctx context.Context, e ports.AuditEntry, err error) error {
	e.Outcome = Code(err)
	s.Audit.Record(ctx, e)
	return err
}

// deny is record for what was not allowed.
func (s *Service) deny(ctx context.Context, e ports.AuditEntry, err error) error {
	e.Decision = "deny"
	return s.record(ctx, e, err)
}

// decide is the whole of authorization. What it answers must not tell a caller
// whether a bucket they have no part in exists.
func (s *Service) decide(ctx context.Context, a access) (Bucket, error) {
	b, exists := s.buckets[a.bucket]
	if exists && b.Public && a.action == Read {
		return b, nil
	}
	client, signedIn := ClientFrom(ctx)
	if !signedIn {
		return Bucket{}, ErrUnauthenticated
	}
	rules := s.Policy.rules(client, a.bucket)
	if !exists || len(rules) == 0 && !b.Public {
		return Bucket{}, ErrBucketNotFound
	}
	for _, r := range rules {
		if r.actions[a.action] && a.allowed(r) {
			return b, nil
		}
	}
	return Bucket{}, ErrForbidden
}

func object(b Bucket, k domain.Key, attrs domain.Attrs) domain.Object {
	return domain.Object{Bucket: b.Name, Key: k, Attrs: attrs}
}

var (
	ErrUnauthenticated = errors.New("sign in with an API key")
	ErrBucketNotFound  = errors.New("bucket not found")
	ErrForbidden       = errors.New("this key may not do that here")
	ErrEmptyFile       = errors.New("the file is empty")
	ErrIncompleteBody  = errors.New("the file stopped arriving before its end")
	ErrSizeMismatch    = errors.New("the file is not the size it was declared as")
	ErrInvalidTicket   = errors.New("this ticket is not valid")
	ErrTicketExpired   = errors.New("this ticket has expired; start the upload again")
	ErrUploadMissing   = errors.New("the file has not arrived; send it before completing")
	ErrInvalidLink     = errors.New("this link is not valid")
	ErrLinkExpired     = errors.New("this link has expired")
	ErrInvalidExpiry   = errors.New("invalid expiry")
	ErrInvalidLimit    = errors.New("invalid limit")
	ErrCopyDiffers     = errors.New("the copy is not the same as the source")
	ErrCopyIncomplete  = errors.New("the copy is not complete")
)

// codes gives each kind of failure the name that callers and the audit record
// see. They are part of the API: add to them, never rename one.
var codes = []struct {
	err  error
	code string
}{
	{ErrUnauthenticated, "unauthenticated"},
	{ErrBucketNotFound, "bucket_not_found"},
	{ErrForbidden, "forbidden"},
	{ErrEmptyFile, "empty_file"},
	{ErrIncompleteBody, "incomplete_body"},
	{ErrSizeMismatch, "size_mismatch"},
	{ErrInvalidTicket, "invalid_ticket"},
	{ErrTicketExpired, "ticket_expired"},
	{ErrUploadMissing, "upload_missing"},
	{ErrInvalidLink, "invalid_link"},
	{ErrLinkExpired, "link_expired"},
	{ErrInvalidExpiry, "invalid_expiry"},
	{ErrInvalidLimit, "invalid_limit"},
	{domain.ErrInvalidKey, "invalid_key"},
	{domain.ErrInvalidPrefix, "invalid_prefix"},
	{domain.ErrInvalidMediaType, "invalid_media_type"},
	{domain.ErrTooLarge, "too_large"},
	{domain.ErrTypeMismatch, "type_mismatch"},
	{domain.ErrTypeNotAllowed, "type_not_allowed"},
	{domain.ErrRangeNotSatisfiable, "range_not_satisfiable"},
	{ports.ErrNotFound, "not_found"},
	{ports.ErrAlreadyExists, "already_exists"},
	{ports.ErrChanged, "changed"},
	{ports.ErrInvalidCursor, "invalid_cursor"},
	{context.Canceled, "canceled"},
	{context.DeadlineExceeded, "timeout"},
	{ports.ErrUnavailable, "backend_unavailable"},
}

// Code names the kind of failure err is: "ok" for none, "internal" for one
// nobody planned for.
func Code(err error) string {
	if err == nil {
		return "ok"
	}
	for _, c := range codes {
		if errors.Is(err, c.err) {
			return c.code
		}
	}
	return "internal"
}

// Codes lists every code that Code can answer with, but for "ok".
func Codes() []string {
	list := []string{"internal"}
	for _, c := range codes {
		list = append(list, c.code)
	}
	return list
}
