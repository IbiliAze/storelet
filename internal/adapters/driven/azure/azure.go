// Package azure is a backend on Azure Blob Storage.
package azure

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/bloberror"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blockblob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/container"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/sas"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/service"

	"github.com/IbiliAze/storelet/internal/domain"
	"github.com/IbiliAze/storelet/internal/ports"
)

const (
	// markerKey is the metadata that holds storelet's marker. Azure takes only
	// names that would do for a variable, and gives them back in another case.
	markerKey = "storelet_marker"
	// maxName is the longest name that Azure gives a file. It counts characters,
	// of which there are never more than bytes.
	maxName = 1024
	// maxSigned is the largest file one PUT or one copy takes.
	maxSigned = 5000 << 20
	// A streamed upload holds a few parts in memory at a time.
	partSize    = 8 << 20
	concurrency = 2
)

// Config is the settings of a backend of kind azure: Azure Blob Storage.
type Config struct {
	// Account is the storage account. Required.
	Account string `yaml:"account"`
	// Container is Azure's word for a bucket. Required.
	Container string `yaml:"container"`
	// Prefix keeps to one folder of the container.
	Prefix string `yaml:"prefix"`
	// AccountKey is one of the account's two keys. Leave it out where the
	// machine has a managed identity, or Azure's own settings.
	AccountKey string `yaml:"account_key" secret:"true"`
	// Endpoint is the account's address, if not
	// https://<account>.blob.core.windows.net.
	Endpoint string `yaml:"endpoint"`
	// MaxAttempts is how often a call is tried. Default 3.
	MaxAttempts int `yaml:"max_attempts"`

	// Credential stands in for the machine's identity in tests.
	Credential azcore.TokenCredential `yaml:"-"`
}

func (c Config) address() string {
	if c.Endpoint == "" {
		return "https://" + c.Account + ".blob.core.windows.net"
	}
	return strings.TrimRight(c.Endpoint, "/")
}

// Location names the real place the files are in.
func (c Config) Location() string {
	at, err := url.Parse(strings.ToLower(c.address()))
	if err != nil {
		at = &url.URL{} // New refuses a bad one, and a bad prefix too
	}
	root, _ := domain.ParseRoot(c.Prefix)
	return root.Location("azure:" + domain.Host(at) + at.Path + "/" + c.Container)
}

// Backend keeps files in one Azure container.
type Backend struct {
	name      string
	container *container.Client
	root      domain.Root
	protocol  sas.Protocol
	sign      func(context.Context, sas.BlobSignatureValues) (sas.QueryParameters, error)
}

var (
	_ ports.Backend    = (*Backend)(nil)
	_ ports.Redirector = (*Backend)(nil)
)

// New opens a backend of kind azure. It makes no request.
func New(c Config, hc *http.Client) (*Backend, error) {
	var errs []error
	if c.Account == "" {
		errs = append(errs, errors.New("account is required"))
	}
	if c.Container == "" {
		errs = append(errs, errors.New("container is required"))
	}
	root, err := domain.ParseRoot(c.Prefix)
	if err != nil {
		errs = append(errs, fmt.Errorf("prefix: %w", err))
	}
	address, err := url.Parse(c.address())
	if err != nil || address.Host == "" || address.Scheme != "http" && address.Scheme != "https" {
		errs = append(errs, errors.New("endpoint must look like https://account.blob.core.windows.net"))
	}
	var key *service.SharedKeyCredential
	if c.AccountKey != "" {
		if key, err = service.NewSharedKeyCredential(c.Account, c.AccountKey); err != nil {
			errs = append(errs, errors.New("account_key is not an Azure storage key")) // the SDK's error may quote it
		}
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}

	attempts := c.MaxAttempts
	if attempts < 1 {
		attempts = 3
	}
	retries := int32(attempts - 1) // nobody asks for two billion
	if retries == 0 {
		retries = -1 // the SDK takes 0 for "not set"
	}
	o := azcore.ClientOptions{Transport: hc, Retry: policy.RetryOptions{MaxRetries: retries}}
	b := &Backend{name: c.Container, root: root, protocol: sas.ProtocolHTTPS}
	if address.Scheme == "http" {
		b.protocol = sas.ProtocolHTTPSandHTTP
	}
	if key != nil {
		b.sign = func(_ context.Context, v sas.BlobSignatureValues) (sas.QueryParameters, error) {
			return v.SignWithSharedKey(key)
		}
		b.container, err = container.NewClientWithSharedKeyCredential(c.address()+"/"+c.Container, key, &container.ClientOptions{ClientOptions: o})
		return b, err
	}

	if c.Credential == nil {
		if c.Credential, err = azidentity.NewDefaultAzureCredential(&azidentity.DefaultAzureCredentialOptions{ClientOptions: o}); err != nil {
			return nil, fmt.Errorf("no account_key is set, and Azure's settings here do not work: %w", err)
		}
	}
	lender, err := service.NewClient(c.address(), c.Credential, &service.ClientOptions{ClientOptions: o})
	if err != nil {
		return nil, err
	}
	b.sign = (&lentKey{lender: lender}).sign
	b.container, err = container.NewClient(c.address()+"/"+c.Container, c.Credential, &container.ClientOptions{ClientOptions: o})
	return b, err
}

// lentKey signs with a key that Azure lends to an identity, for a day at a time.
type lentKey struct {
	lender *service.Client

	mu    sync.Mutex
	key   *service.UserDelegationCredential
	until time.Time
}

func (l *lentKey) sign(ctx context.Context, v sas.BlobSignatureValues) (sas.QueryParameters, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if v.ExpiryTime.After(l.until) {
		from, until := time.Now().UTC().Add(-5*time.Minute), time.Now().UTC().Add(24*time.Hour) // nothing is signed for that long
		key, err := l.lender.GetUserDelegationCredential(ctx, service.KeyInfo{
			Start: to.Ptr(from.Format(sas.TimeFormat)), Expiry: to.Ptr(until.Format(sas.TimeFormat)),
		}, nil)
		if err != nil {
			return sas.QueryParameters{}, err
		}
		l.key, l.until = key, until
	}
	return v.SignWithUserDelegation(l.key)
}

func (b *Backend) MaxPathBytes() int { return b.root.Room(maxName) }

func (b *Backend) blob(p domain.Path) *blockblob.Client {
	return b.container.NewBlockBlobClient(b.root.Join(p.String()))
}

// attrs reads what every answer about a file has in it.
func attrs(size *int64, mediaType, encoding *string, etag *azcore.ETag, modified *time.Time, metadata map[string]*string) (domain.Attrs, error) {
	tag, err := domain.NewETag(string(value(etag)))
	if err != nil {
		return domain.Attrs{}, fmt.Errorf("%w: azure: %w", ports.ErrUnavailable, err)
	}
	a := domain.Attrs{
		Size: value(size), MediaType: domain.StoredMediaType(value(mediaType)), Encoding: value(encoding), ETag: tag, ModifiedAt: value(modified).UTC().Truncate(time.Second),
	}
	for k, v := range metadata {
		if strings.EqualFold(k, markerKey) {
			a.Marker = value(v)
		}
	}
	return a, nil
}

// value is what p points at, or nothing: any part of an answer can be missing.
func value[T any](p *T) T {
	if p == nil {
		return *new(T)
	}
	return *p
}

func metadata(marker string) map[string]*string {
	if marker == "" {
		return nil
	}
	return map[string]*string{markerKey: &marker}
}

func onlyIf(isNew bool) *blob.AccessConditions {
	if !isNew {
		return nil
	}
	return &blob.AccessConditions{ModifiedAccessConditions: &blob.ModifiedAccessConditions{IfNoneMatch: to.Ptr(azcore.ETagAny)}}
}

func (b *Backend) Put(ctx context.Context, in ports.PutInput) (domain.Blob, error) {
	body := &counter{r: in.Body}
	headers := blob.HTTPHeaders{BlobContentType: to.Ptr(in.MediaType.String())}
	if in.Encoding != "" {
		headers.BlobContentEncoding = &in.Encoding
	}
	out, err := b.blob(in.Path).UploadStream(ctx, body, &blockblob.UploadStreamOptions{
		BlockSize: partSize, Concurrency: concurrency, Metadata: metadata(in.Marker), HTTPHeaders: &headers, AccessConditions: onlyIf(in.OnlyIfNew),
	})
	if err != nil {
		err = failure(ctx, "put", err)
		if in.OnlyIfNew && errors.Is(err, ports.ErrChanged) {
			err = ports.ErrAlreadyExists
		}
		return domain.Blob{}, err
	}
	a, err := attrs(&body.n, headers.BlobContentType, headers.BlobContentEncoding, out.ETag, out.LastModified, metadata(in.Marker))
	return domain.Blob{Path: in.Path, Attrs: a}, err
}

type counter struct {
	r io.Reader
	n int64
}

func (c *counter) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// asStored keeps Go's HTTP client from unpacking a file that is stored as gzip.
var asStored = http.Header{"Accept-Encoding": {"identity"}}

func (b *Backend) Get(ctx context.Context, p domain.Path, r *domain.Range) (domain.Blob, io.ReadCloser, error) {
	o := &blob.DownloadStreamOptions{}
	if r != nil {
		o.Range = blob.HTTPRange{Offset: r.Offset, Count: r.Length}
	}
	out, err := b.blob(p).DownloadStream(policy.WithHTTPHeader(ctx, asStored), o)
	if err != nil {
		return domain.Blob{}, nil, failure(ctx, "get", err)
	}
	size := out.ContentLength
	if _, whole, ok := strings.Cut(value(out.ContentRange), "/"); ok {
		if n, err := strconv.ParseInt(whole, 10, 64); err == nil {
			size = &n
		}
	}
	a, err := attrs(size, out.ContentType, out.ContentEncoding, out.ETag, out.LastModified, out.Metadata)
	if err != nil {
		_ = out.Body.Close()
		return domain.Blob{}, nil, err
	}
	return domain.Blob{Path: p, Attrs: a}, out.Body, nil
}

func (b *Backend) Stat(ctx context.Context, p domain.Path) (domain.Blob, error) {
	out, err := b.blob(p).GetProperties(ctx, nil)
	if err != nil {
		return domain.Blob{}, failure(ctx, "stat", err)
	}
	a, err := attrs(out.ContentLength, out.ContentType, out.ContentEncoding, out.ETag, out.LastModified, out.Metadata)
	return domain.Blob{Path: p, Attrs: a}, err
}

// Delete takes a waiting file's snapshots with it. Whoever may create a file may
// also make one, and it would keep the file for good. A file in place can have
// snapshots that the operator made to keep, and Azure refuses to delete it.
func (b *Backend) Delete(ctx context.Context, p domain.Path) error {
	var options blob.DeleteOptions
	if p.IsPending() {
		options.DeleteSnapshots = to.Ptr(blob.DeleteSnapshotsOptionTypeInclude)
	}
	_, err := b.blob(p).Delete(ctx, &options)
	if err = failure(ctx, "delete", err); errors.Is(err, ports.ErrNotFound) {
		return nil
	}
	return err
}

func (b *Backend) List(ctx context.Context, in ports.ListInput) (ports.ListPage, error) {
	o := &container.ListBlobsFlatOptions{Prefix: to.Ptr(b.root.Join(in.Prefix)), MaxResults: to.Ptr(int32(in.Limit))} //nolint:gosec // the use cases ask for 1000 at most
	if in.Cursor != "" {
		o.Marker = &in.Cursor
	}
	out, err := b.container.NewListBlobsFlatPager(o).NextPage(ctx)
	if err != nil {
		var refused *azcore.ResponseError
		if in.Cursor != "" && errors.As(err, &refused) && refused.StatusCode == http.StatusBadRequest {
			return ports.ListPage{}, ports.ErrInvalidCursor
		}
		return ports.ListPage{}, failure(ctx, "list", err)
	}
	if out.Segment == nil { // the SDK takes any page for an empty listing
		return ports.ListPage{}, fmt.Errorf("%w: azure: list: the answer is no listing", ports.ErrUnavailable)
	}
	page := ports.ListPage{Next: value(out.NextMarker)}
	for _, item := range out.Segment.BlobItems {
		props := value(item.Properties)
		a, err := attrs(props.ContentLength, props.ContentType, props.ContentEncoding, props.ETag, props.LastModified, nil)
		if err != nil {
			return ports.ListPage{}, err
		}
		page.Blobs = append(page.Blobs, domain.Blob{Path: b.root.Strip(value(item.Name)), Attrs: a})
	}
	return page, nil
}

// signed is the address of a file with leave to do one thing to it.
func (b *Backend) signed(ctx context.Context, p domain.Path, allow sas.BlobPermissions, expiresAt time.Time) (string, error) {
	q, err := b.sign(ctx, sas.BlobSignatureValues{
		Protocol: b.protocol, ExpiryTime: expiresAt, Permissions: allow.String(), ContainerName: b.name, BlobName: b.root.Join(p.String()),
	})
	if err := failure(ctx, "sign", errors.Join(err, ctx.Err())); err != nil {
		return "", err
	}
	return b.blob(p).URL() + "?" + q.Encode(), nil
}

// SignUpload signs one PUT that can make the file and not replace it. Azure
// cannot be told the size or the type to expect.
func (b *Backend) SignUpload(ctx context.Context, in ports.SignUploadInput) (domain.SignedRequest, error) {
	if in.Size > maxSigned {
		return domain.SignedRequest{}, fmt.Errorf("%w: a signed upload to this provider is 5000 MiB at most", domain.ErrTooLarge)
	}
	link, err := b.signed(ctx, in.Path, sas.BlobPermissions{Create: true}, in.ExpiresAt)
	if err != nil {
		return domain.SignedRequest{}, err
	}
	return domain.SignedRequest{Method: http.MethodPut, URL: link, Headers: map[string]string{"Content-Type": in.MediaType.String(), "X-Ms-Blob-Type": "BlockBlob"}}, nil
}

func (b *Backend) SignDownload(ctx context.Context, p domain.Path, expiresAt time.Time) (string, error) {
	return b.signed(ctx, p, sas.BlobPermissions{Read: true}, expiresAt)
}

// Promote has Azure write the new file from the old one's address, on the
// condition that it is still the version that was checked. Azure's other way
// to copy can show a half-made file, and keeps whatever type was uploaded. This
// one would keep the other headers that the sender gave the file.
func (b *Backend) Promote(ctx context.Context, in ports.PromoteInput) (domain.Blob, error) {
	source, err := b.signed(ctx, in.From, sas.BlobPermissions{Read: true}, time.Now().Add(time.Hour))
	if err != nil {
		return domain.Blob{}, err
	}
	mediaType := in.MediaType.String()
	out, err := b.blob(in.To).UploadBlobFromURL(ctx, source, &blockblob.UploadBlobFromURLOptions{
		HTTPHeaders: &blob.HTTPHeaders{BlobContentType: &mediaType}, Metadata: metadata(in.Marker), AccessConditions: onlyIf(in.OnlyIfNew),
		SourceModifiedAccessConditions: &blob.SourceModifiedAccessConditions{SourceIfMatch: to.Ptr(azcore.ETag(in.ETag.Quoted()))},
		CopySourceBlobProperties:       to.Ptr(false),
	})
	if err != nil {
		return domain.Blob{}, failure(ctx, "copy", err)
	}
	_ = b.Delete(ctx, in.From) // what stays behind, the sweep takes
	a, err := attrs(&in.Size, &mediaType, nil, out.ETag, out.LastModified, metadata(in.Marker))
	return domain.Blob{Path: in.To, Attrs: a}, err
}

// failure turns the SDK's error into one of the ports'. A missing container is
// not a missing file: it is storelet that is set up wrong.
func failure(ctx context.Context, op string, err error) error {
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var refused *azcore.ResponseError
	if errors.As(err, &refused) {
		switch code := bloberror.Code(refused.ErrorCode); {
		case code == bloberror.BlobNotFound, code == bloberror.CannotVerifyCopySource && refused.StatusCode == http.StatusNotFound:
			return ports.ErrNotFound
		case code == bloberror.BlobAlreadyExists:
			return ports.ErrAlreadyExists
		case code == bloberror.ConditionNotMet, code == bloberror.TargetConditionNotMet, code == bloberror.SourceConditionNotMet,
			code == bloberror.CannotVerifyCopySource && refused.StatusCode == http.StatusPreconditionFailed,
			code == bloberror.InvalidBlockList: // another writer finished first
			return ports.ErrChanged
		}
	}
	return fmt.Errorf("%w: azure: %s: %w", ports.ErrUnavailable, op, err)
}
