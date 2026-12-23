// Package gcs is a backend on Google Cloud Storage. A file's etag is its
// generation, the number Google gives each version of an object, because every
// kind of answer has it and a copy can name it.
package gcs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/storage"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	htransport "google.golang.org/api/transport/http"

	"github.com/IbiliAze/storelet/internal/domain"
	"github.com/IbiliAze/storelet/internal/ports"
)

const (
	// markerKey is the metadata that holds storelet's marker.
	markerKey = "storelet-marker"
	// maxName is the longest name that Google gives a file, in bytes.
	maxName = 1024
	// chunkSize is how much of a streamed upload is held in memory, so that a
	// part that failed can be sent again.
	chunkSize = 8 << 20
	// sizeRange is the header that holds an upload to its size.
	sizeRange = "X-Goog-Content-Length-Range"
)

// Config is the settings of a backend of kind gcs: Google Cloud Storage.
type Config struct {
	// Bucket is the provider's bucket. Required.
	Bucket string `yaml:"bucket"`
	// Prefix keeps to one folder of the bucket.
	Prefix string `yaml:"prefix"`
	// Credentials is a service account's key, the whole JSON file. Leave it out
	// on Google's own machines, and storelet acts as the machine does.
	Credentials string `yaml:"credentials" secret:"true"`
	// MaxAttempts is how often a call is tried. Default 3.
	MaxAttempts int `yaml:"max_attempts"`

	// Endpoint stands in for Google in tests, with nobody signed in.
	Endpoint string `yaml:"-"`
}

// Location names the real place the files are in.
func (c Config) Location() string {
	root, _ := domain.ParseRoot(c.Prefix) // New refuses a bad one
	return root.Location("gcs:" + c.Bucket)
}

// Backend keeps files in one Google Cloud Storage bucket.
type Backend struct {
	bucket *storage.BucketHandle
	root   domain.Root
	signer storage.SignedURLOptions // who signs, and for which address
}

var (
	_ ports.Backend    = (*Backend)(nil)
	_ ports.Redirector = (*Backend)(nil)
)

// New opens a backend of kind gcs, whose calls go through hc.
func New(ctx context.Context, c Config, hc *http.Client) (*Backend, error) {
	var errs []error
	if c.Bucket == "" {
		errs = append(errs, errors.New("bucket is required"))
	}
	root, err := domain.ParseRoot(c.Prefix)
	if err != nil {
		errs = append(errs, fmt.Errorf("prefix: %w", err))
	}
	signer := storage.SignedURLOptions{Scheme: storage.SigningSchemeV4, Insecure: strings.HasPrefix(c.Endpoint, "http://")}
	options := []option.ClientOption{option.WithScopes(storage.ScopeReadWrite)}
	if c.Credentials != "" {
		var key struct {
			Type       option.CredentialsType `json:"type"`
			Email      string                 `json:"client_email"`
			PrivateKey string                 `json:"private_key"`
		}
		if err := json.Unmarshal([]byte(c.Credentials), &key); err != nil {
			errs = append(errs, errors.New("credentials is not a Google key file: it must be the whole JSON file"))
		}
		options = append(options, option.WithAuthCredentialsJSON(key.Type, []byte(c.Credentials)))
		// Without a private key here, the SDK asks Google to sign.
		if key.PrivateKey != "" {
			signer.GoogleAccessID, signer.PrivateKey = key.Email, []byte(key.PrivateKey)
		}
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}

	if c.Endpoint != "" {
		options = []option.ClientOption{option.WithEndpoint(c.Endpoint + "/storage/v1/"), option.WithoutAuthentication()}
	}
	// The SDK signs nobody in for a client that it is given, so that is done here.
	signedIn, err := htransport.NewTransport(ctx, hc.Transport, options...)
	if err == nil {
		own := *hc
		own.Transport = signedIn
		options = append(options, option.WithHTTPClient(&own))
	}
	client, err := storage.NewClient(ctx, options...)
	if err != nil {
		if c.Credentials == "" {
			return nil, fmt.Errorf("no credentials are set, and there are no Google credentials here: %w", err)
		}
		return nil, fmt.Errorf("credentials: %w", err)
	}
	attempts := c.MaxAttempts
	if attempts < 1 {
		attempts = 3
	}
	// Every call says the whole of what it wants, so any can be made twice. A
	// create-only one that is may be told that its own file is in the way.
	client.SetRetry(storage.WithPolicy(storage.RetryAlways), storage.WithMaxAttempts(attempts))
	return &Backend{bucket: client.Bucket(c.Bucket), root: root, signer: signer}, nil
}

func (b *Backend) MaxPathBytes() int { return b.root.Room(maxName) }

func (b *Backend) object(p domain.Path) *storage.ObjectHandle {
	return b.bucket.Object(b.root.Join(p.String()))
}

func attrs(size int64, mediaType, encoding string, generation int64, modified time.Time, metadata map[string]string) domain.Attrs {
	etag, _ := domain.NewETag(strconv.FormatInt(generation, 10)) // digits are always valid
	a := domain.Attrs{Size: size, MediaType: domain.StoredMediaType(mediaType), Encoding: encoding, ETag: etag, ModifiedAt: modified.UTC().Truncate(time.Second)}
	for k, v := range metadata {
		if strings.EqualFold(k, markerKey) { // a read gives names back as headers, in another case
			a.Marker = v
		}
	}
	return a
}

func described(p domain.Path, a *storage.ObjectAttrs) domain.Blob {
	return domain.Blob{Path: p, Attrs: attrs(a.Size, a.ContentType, a.ContentEncoding, a.Generation, a.Updated, a.Metadata)}
}

func metadata(marker string) map[string]string {
	if marker == "" {
		return nil
	}
	return map[string]string{markerKey: marker}
}

func (b *Backend) Put(ctx context.Context, in ports.PutInput) (domain.Blob, error) {
	// Nothing is stored until Close, and Close after a cancel stores nothing.
	sending, abandon := context.WithCancel(ctx)
	defer abandon()
	o := b.object(in.Path)
	if in.OnlyIfNew {
		o = o.If(storage.Conditions{DoesNotExist: true})
	}
	w := o.NewWriter(sending)
	w.ContentType, w.ContentEncoding, w.Metadata, w.ChunkSize = in.MediaType.String(), in.Encoding, metadata(in.Marker), chunkSize
	if in.Size >= 0 && in.Size < chunkSize {
		w.ChunkSize = int(in.Size) + 1 // no more memory than the file needs
	}
	_, err := io.Copy(w, in.Body)
	if err != nil {
		abandon()
	}
	if err = errors.Join(err, w.Close()); err != nil {
		err = failure(ctx, "put", err)
		if errors.Is(err, errCondition) {
			err = ports.ErrAlreadyExists
		}
		return domain.Blob{}, err
	}
	return described(in.Path, w.Attrs()), nil
}

func (b *Backend) Get(ctx context.Context, p domain.Path, r *domain.Range) (domain.Blob, io.ReadCloser, error) {
	offset, length := int64(0), int64(-1)
	if r != nil {
		offset, length = r.Offset, r.Length
	}
	// Google would unpack a file stored as gzip, and then its size would be wrong.
	body, err := b.object(p).ReadCompressed(true).NewRangeReader(ctx, offset, length)
	if errors.Is(err, storage.ErrObjectNotExist) {
		// Here the SDK does not say whether it is the file or the bucket that is
		// missing. A question about the file's attributes does.
		if _, err := b.Stat(ctx, p); err != nil {
			return domain.Blob{}, nil, err
		}
		return domain.Blob{}, nil, ports.ErrNotFound // it was, when we looked
	}
	if err != nil {
		return domain.Blob{}, nil, failure(ctx, "get", err)
	}
	a := body.Attrs
	return domain.Blob{Path: p, Attrs: attrs(a.Size, a.ContentType, a.ContentEncoding, a.Generation, a.LastModified, body.Metadata())}, body, nil
}

func (b *Backend) Stat(ctx context.Context, p domain.Path) (domain.Blob, error) {
	a, err := b.object(p).Attrs(ctx)
	if err != nil {
		return domain.Blob{}, failure(ctx, "stat", err)
	}
	return described(p, a), nil
}

func (b *Backend) Delete(ctx context.Context, p domain.Path) error {
	err := failure(ctx, "delete", b.object(p).Delete(ctx))
	if errors.Is(err, ports.ErrNotFound) {
		return nil
	}
	return err
}

func (b *Backend) List(ctx context.Context, in ports.ListInput) (ports.ListPage, error) {
	query := &storage.Query{Prefix: b.root.Join(in.Prefix), Projection: storage.ProjectionNoACL}
	var found []*storage.ObjectAttrs
	next, err := iterator.NewPager(b.bucket.Objects(ctx, query), in.Limit, in.Cursor).NextPage(&found)
	if err != nil {
		var refused *googleapi.Error
		if in.Cursor != "" && errors.As(err, &refused) && refused.Code == http.StatusBadRequest {
			return ports.ListPage{}, ports.ErrInvalidCursor
		}
		return ports.ListPage{}, failure(ctx, "list", err)
	}
	page := ports.ListPage{Next: next}
	for _, a := range found {
		page.Blobs = append(page.Blobs, described(b.root.Strip(a.Name), a))
	}
	return page, nil
}

// sign takes no context, because the SDK does not. With a private key it asks
// nobody.
func (b *Backend) sign(ctx context.Context, p domain.Path, o storage.SignedURLOptions) (string, error) {
	link, err := b.bucket.SignedURL(b.root.Join(p.String()), &o)
	if err := failure(ctx, "sign", errors.Join(err, ctx.Err())); err != nil {
		return "", err
	}
	return link, nil
}

// SignUpload signs one PUT with the file's exact size and type in it.
func (b *Backend) SignUpload(ctx context.Context, in ports.SignUploadInput) (domain.SignedRequest, error) {
	size := fmt.Sprintf("%d,%d", in.Size, in.Size)
	o := b.signer
	o.Method, o.Expires, o.ContentType, o.Headers = http.MethodPut, in.ExpiresAt, in.MediaType.String(), []string{sizeRange + ":" + size}
	link, err := b.sign(ctx, in.Path, o)
	if err != nil {
		return domain.SignedRequest{}, err
	}
	return domain.SignedRequest{Method: o.Method, URL: link, Headers: map[string]string{"Content-Type": o.ContentType, sizeRange: size}}, nil
}

func (b *Backend) SignDownload(ctx context.Context, p domain.Path, expiresAt time.Time) (string, error) {
	o := b.signer
	o.Method, o.Expires = http.MethodGet, expiresAt
	return b.sign(ctx, p, o)
}

// Promote copies one generation by its number, so no other version of the file
// can be what arrives.
func (b *Backend) Promote(ctx context.Context, in ports.PromoteInput) (domain.Blob, error) {
	generation, err := strconv.ParseInt(in.ETag.String(), 10, 64)
	if err != nil {
		return domain.Blob{}, b.replaced(ctx, in.From) // no version of anything here
	}
	to := b.object(in.To)
	if in.OnlyIfNew {
		to = to.If(storage.Conditions{DoesNotExist: true})
	}
	c := to.CopierFrom(b.object(in.From).Generation(generation))
	c.ContentType, c.Metadata = in.MediaType.String(), metadata(in.Marker)
	a, err := c.Run(ctx)
	if err != nil {
		err = failure(ctx, "copy", err)
		switch {
		case errors.Is(err, errCondition):
			err = ports.ErrAlreadyExists
		case errors.Is(err, ports.ErrNotFound):
			err = b.replaced(ctx, in.From)
		}
		return domain.Blob{}, err
	}
	_ = b.Delete(ctx, in.From) // what stays behind, the sweep takes
	return described(in.To, a), nil
}

// replaced says why a version of a file is not there: because another is, or
// because the file is gone.
func (b *Backend) replaced(ctx context.Context, p domain.Path) error {
	if _, err := b.Stat(ctx, p); err != nil {
		return err
	}
	return ports.ErrChanged
}

// errCondition: something a call was conditional on did not hold.
var errCondition = errors.New("condition failed")

// failure turns the SDK's error into one of the ports'. The SDK calls any 404
// a missing object, and a missing bucket is not one: it is storelet that is
// set up wrong.
func failure(ctx context.Context, op string, err error) error {
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var refused *googleapi.Error
	if errors.As(err, &refused) {
		says := refused.Message + refused.Body
		switch {
		case refused.Code == http.StatusPreconditionFailed:
			return errCondition
		case refused.Code == http.StatusNotFound && !strings.Contains(says, "bucket does not exist") && !strings.Contains(says, "NoSuchBucket"):
			return ports.ErrNotFound
		}
	}
	return fmt.Errorf("%w: gcs: %s: %w", ports.ErrUnavailable, op, err)
}
