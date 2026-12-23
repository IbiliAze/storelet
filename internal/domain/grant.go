package domain

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Storelet has no database. What it must remember between two requests goes
// out to the caller in a sealed token and comes back with them. These are the
// three things a token can hold. The sealing is a port; this file is only
// what is inside.

// ErrInvalidGrant means a token opened but held something storelet never writes.
var ErrInvalidGrant = errors.New("invalid grant")

// The purposes a token is sealed for. A token sealed for one never opens as another.
const (
	PurposeTicket   = "ticket"
	PurposeLink     = "link"
	PurposeTransfer = "transfer"
)

// Ticket is an upload that was started and not yet completed.
type Ticket struct {
	UploadID  string
	Client    string
	Bucket    BucketName
	Key       Key
	MediaType MediaType
	Size      int64
	OnlyIfNew bool
	ExpiresAt time.Time
}

// Pending is where the upload's bytes land.
func (t Ticket) Pending() Path { return PendingPath(t.UploadID) }

// LinkGrant lets whoever holds it read one file for a while, on the authority
// of the client that made it.
type LinkGrant struct {
	Client    string
	Bucket    BucketName
	Key       Key
	ExpiresAt time.Time
}

// UploadGrant lets whoever holds it send one file through storelet into the
// holding area. Only local disk needs it: every other backend signs its own.
type UploadGrant struct {
	Backend   string
	Path      Path
	MediaType MediaType
	Size      int64
	ExpiresAt time.Time
}

// Expired reports whether a grant's time is up.
func Expired(expiresAt, now time.Time) bool { return !now.Before(expiresAt) }

type wireGrant struct {
	UploadID  string `json:"id,omitempty"`
	Client    string `json:"client,omitempty"`
	Bucket    string `json:"bucket,omitempty"`
	Key       string `json:"key,omitempty"`
	Backend   string `json:"backend,omitempty"`
	Path      string `json:"path,omitempty"`
	MediaType string `json:"type,omitempty"`
	Size      int64  `json:"size,omitempty"`
	OnlyIfNew bool   `json:"new,omitempty"`
	ExpiresAt int64  `json:"exp"`
}

func (w wireGrant) encode() []byte {
	raw, _ := json.Marshal(w) // strings, numbers and booleans always marshal
	return raw
}

func (w wireGrant) expiry() time.Time { return time.Unix(w.ExpiresAt, 0).UTC() }

func decodeWire(raw []byte) (wireGrant, error) {
	var w wireGrant
	if err := json.Unmarshal(raw, &w); err != nil {
		return wireGrant{}, fmt.Errorf("%w: %w", ErrInvalidGrant, err)
	}
	if w.ExpiresAt == 0 {
		return wireGrant{}, fmt.Errorf("%w: no expiry", ErrInvalidGrant)
	}
	return w, nil
}

// file reads the client, bucket and key that tickets and links share.
func (w wireGrant) file() (BucketName, Key, error) {
	bucket, bucketErr := ParseBucketName(w.Bucket)
	key, keyErr := ParseKey(w.Key)
	if err := errors.Join(bucketErr, keyErr); err != nil {
		return BucketName{}, Key{}, fmt.Errorf("%w: %w", ErrInvalidGrant, err)
	}
	return bucket, key, nil
}

func (w wireGrant) mediaType() (MediaType, error) {
	m, err := ParseMediaType(w.MediaType)
	if err != nil {
		return MediaType{}, fmt.Errorf("%w: %w", ErrInvalidGrant, err)
	}
	return m, nil
}

// Encode is what goes inside the sealed token.
func (t Ticket) Encode() []byte {
	return wireGrant{
		UploadID: t.UploadID, Client: t.Client, Bucket: t.Bucket.name, Key: t.Key.key,
		MediaType: t.MediaType.name, Size: t.Size, OnlyIfNew: t.OnlyIfNew, ExpiresAt: t.ExpiresAt.Unix(),
	}.encode()
}

// DecodeTicket reads what Encode wrote.
func DecodeTicket(raw []byte) (Ticket, error) {
	w, err := decodeWire(raw)
	if err != nil {
		return Ticket{}, err
	}
	if w.UploadID == "" {
		return Ticket{}, fmt.Errorf("%w: no upload id", ErrInvalidGrant)
	}
	bucket, key, err := w.file()
	if err != nil {
		return Ticket{}, err
	}
	m, err := w.mediaType()
	if err != nil {
		return Ticket{}, err
	}
	return Ticket{
		UploadID: w.UploadID, Client: w.Client, Bucket: bucket, Key: key, MediaType: m,
		Size: w.Size, OnlyIfNew: w.OnlyIfNew, ExpiresAt: w.expiry(),
	}, nil
}

// Encode is what goes inside the sealed token.
func (g LinkGrant) Encode() []byte {
	return wireGrant{Client: g.Client, Bucket: g.Bucket.name, Key: g.Key.key, ExpiresAt: g.ExpiresAt.Unix()}.encode()
}

// DecodeLinkGrant reads what Encode wrote.
func DecodeLinkGrant(raw []byte) (LinkGrant, error) {
	w, err := decodeWire(raw)
	if err != nil {
		return LinkGrant{}, err
	}
	bucket, key, err := w.file()
	if err != nil {
		return LinkGrant{}, err
	}
	return LinkGrant{Client: w.Client, Bucket: bucket, Key: key, ExpiresAt: w.expiry()}, nil
}

// Encode is what goes inside the sealed token.
func (g UploadGrant) Encode() []byte {
	return wireGrant{
		Backend: g.Backend, Path: g.Path.path, MediaType: g.MediaType.name, Size: g.Size, ExpiresAt: g.ExpiresAt.Unix(),
	}.encode()
}

// DecodeUploadGrant reads what Encode wrote. A grant for anywhere but the
// holding area is refused, whoever sealed it.
func DecodeUploadGrant(raw []byte) (UploadGrant, error) {
	w, err := decodeWire(raw)
	if err != nil {
		return UploadGrant{}, err
	}
	if w.Backend == "" || !strings.HasPrefix(w.Path, PendingPrefix) {
		return UploadGrant{}, fmt.Errorf("%w: not an upload to the holding area", ErrInvalidGrant)
	}
	m, err := w.mediaType()
	if err != nil {
		return UploadGrant{}, err
	}
	return UploadGrant{
		Backend: w.Backend, Path: RawPath(w.Path), MediaType: m, Size: w.Size, ExpiresAt: w.expiry(),
	}, nil
}

// SignedRequest is one HTTP request a caller may make straight to a provider.
type SignedRequest struct {
	Method string
	URL    string
	// Headers must be sent exactly as given.
	Headers map[string]string
	// Fields are sent as a multipart form, with the file last under FileField.
	// Without a FileField the file is the request's body.
	Fields    map[string]string
	FileField string
}
