// Package s3 is two backends on one API: s3, for Amazon S3 and the servers
// that speak its language, and r2, for Cloudflare R2, which differs from it in
// how it is addressed and in how it makes a copy that must not replace a file.
package s3

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/s3/transfermanager"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"github.com/IbiliAze/storelet/internal/domain"
	"github.com/IbiliAze/storelet/internal/ports"
)

const (
	// markerKey is the metadata that holds storelet's marker.
	markerKey = "storelet-marker"
	// maxKey is the longest name that S3 gives a file, in bytes.
	maxKey = 1024
	// maxSigned is the largest file one PUT or one copy takes.
	maxSigned = 5 << 30
	// A streamed upload holds four parts in memory: the first, two on their way
	// and one that is filling. That makes 32 MiB, up to a file of 78 GiB. A
	// larger one has larger parts, since there can be only 10,000.
	partSize    = 8 << 20
	concurrency = 2
	// abortWithin is how long to try to clear away the parts of an upload that
	// failed. The request that it belonged to may be long gone.
	abortWithin = 30 * time.Second
)

type settings struct {
	region                   string
	credentials              aws.CredentialsProvider
	bucket                   string
	root                     domain.Root
	endpoint, publicEndpoint string
	pathStyle                bool
	copyOnlyIfNew            string // the header that makes a copy create-only
	attempts                 int
}

// Backend keeps files in one S3 bucket.
type Backend struct {
	bucket        string
	root          domain.Root
	copyOnlyIfNew string

	api      *awss3.Client
	uploader *transfermanager.Client
	signer   *awss3.PresignClient
}

var (
	_ ports.Backend    = (*Backend)(nil)
	_ ports.Redirector = (*Backend)(nil)
)

func open(s settings, hc *http.Client) *Backend {
	client := func(endpoint string) *awss3.Client {
		return awss3.NewFromConfig(aws.Config{Region: s.region, Credentials: s.credentials}, func(o *awss3.Options) {
			o.HTTPClient = hc
			o.UsePathStyle = s.pathStyle
			if endpoint != "" {
				o.BaseEndpoint = &endpoint
			}
			if s.attempts > 0 {
				o.RetryMaxAttempts = s.attempts
			}
		})
	}
	api := client(s.endpoint)
	seen := s.endpoint
	if s.publicEndpoint != "" {
		seen = s.publicEndpoint
	}
	return &Backend{
		bucket: s.bucket, root: s.root, copyOnlyIfNew: s.copyOnlyIfNew, api: api, signer: awss3.NewPresignClient(client(seen)),
		uploader: transfermanager.New(api, func(o *transfermanager.Options) {
			o.PartSizeBytes = partSize
			o.MultipartUploadThreshold = partSize // it holds as much as this besides the parts
			o.Concurrency = concurrency
			o.FailTimeout = abortWithin
			// Other servers than Amazon's do not all know the newer checksums.
			o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
		}),
	}
}

func (b *Backend) MaxPathBytes() int { return b.root.Room(maxKey) }

func (b *Backend) key(p domain.Path) *string { return aws.String(b.root.Join(p.String())) }

// attrs reads what every answer about a file has in it. One with no size is not
// about the file as it is stored.
func attrs(size *int64, mediaType, encoding, etag *string, modified *time.Time, metadata map[string]string) (domain.Attrs, error) {
	tag, err := domain.NewETag(aws.ToString(etag))
	if size == nil {
		err = errors.New("what came is not the file, or not the part that was asked for")
	}
	if err != nil {
		return domain.Attrs{}, fmt.Errorf("%w: s3: %w", ports.ErrUnavailable, err)
	}
	return domain.Attrs{
		Size: *size, MediaType: domain.StoredMediaType(aws.ToString(mediaType)), Encoding: aws.ToString(encoding),
		ETag: tag, ModifiedAt: aws.ToTime(modified).UTC().Truncate(time.Second), Marker: metadata[markerKey],
	}, nil
}

func metadata(marker string) map[string]string {
	if marker == "" {
		return nil
	}
	return map[string]string{markerKey: marker}
}

func (b *Backend) Put(ctx context.Context, in ports.PutInput) (domain.Blob, error) {
	body := &counter{r: in.Body}
	up := &transfermanager.UploadObjectInput{
		Bucket: &b.bucket, Key: b.key(in.Path), Body: body, ContentType: aws.String(in.MediaType.String()), Metadata: metadata(in.Marker),
	}
	if in.Encoding != "" {
		up.ContentEncoding = &in.Encoding
	}
	if in.Size > 0 {
		up.ContentLength = &in.Size // from which the SDK works out how large the parts must be
	}
	if in.OnlyIfNew {
		if err := b.free(ctx, in.Path); err != nil {
			return domain.Blob{}, err
		}
		up.IfNoneMatch = aws.String("*")
	}
	out, err := b.uploader.UploadObject(ctx, up)
	if err != nil {
		err = failure(ctx, "put", err)
		if errors.Is(err, errCondition) { // which was that nothing is there
			err = ports.ErrAlreadyExists
		}
		return domain.Blob{}, err
	}
	// The provider does not say when it stored the file, and asking would cost
	// a call for every upload. It was now, give or take a second.
	now := time.Now()
	a, err := attrs(&body.n, up.ContentType, up.ContentEncoding, out.ETag, &now, metadata(in.Marker))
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

func (b *Backend) Get(ctx context.Context, p domain.Path, r *domain.Range) (domain.Blob, io.ReadCloser, error) {
	in := &awss3.GetObjectInput{Bucket: &b.bucket, Key: b.key(p)}
	if r != nil {
		in.Range = aws.String(fmt.Sprintf("bytes=%d-%d", r.Offset, r.Offset+r.Length-1))
	}
	out, err := b.api.GetObject(ctx, in)
	if err == nil && fileSize(out, r) == nil {
		_ = out.Body.Close()
		out, err = b.api.GetObject(ctx, in, takingGzip)
	}
	if err != nil {
		return domain.Blob{}, nil, failure(ctx, "get", err)
	}
	a, err := attrs(fileSize(out, r), out.ContentType, out.ContentEncoding, out.ETag, out.LastModified, out.Metadata)
	if err != nil {
		_ = out.Body.Close()
		return domain.Blob{}, nil, err
	}
	return domain.Blob{Path: p, Attrs: a}, out.Body, nil
}

// fileSize is how long the whole file is, or nil if what came is not the file, or
// not the part of it that was asked for.
func fileSize(out *awss3.GetObjectOutput, r *domain.Range) *int64 {
	if r == nil || out.ContentLength == nil {
		return out.ContentLength
	}
	said := aws.ToString(out.ContentRange)
	_, whole, _ := strings.Cut(said, "/")
	size, _ := strconv.ParseInt(whole, 10, 64) // what is no number fits nothing below
	length := min(r.Length, size-r.Offset)     // the file may have become shorter
	if *out.ContentLength != length || said != fmt.Sprintf("bytes %d-%d/%d", r.Offset, r.Offset+length-1, size) {
		return nil
	}
	return &size
}

// takingGzip asks a second time for a file that came without its length. R2, and
// some proxies, unpack a file that was stored as gzip for whoever does not say
// that they take gzip. They may also pack a plain one for whoever does, so that
// is not what is asked first.
func takingGzip(o *awss3.Options) {
	o.APIOptions = append(o.APIOptions, func(stack *middleware.Stack) error {
		return stack.Finalize.Insert(middleware.FinalizeMiddlewareFunc("TakingGzip",
			func(ctx context.Context, in middleware.FinalizeInput, next middleware.FinalizeHandler) (middleware.FinalizeOutput, middleware.Metadata, error) {
				in.Request.(*smithyhttp.Request).Header.Set("Accept-Encoding", "gzip")
				return next.HandleFinalize(ctx, in)
			}), "DisableAcceptEncodingGzip", middleware.After)
	})
}

func (b *Backend) Stat(ctx context.Context, p domain.Path) (domain.Blob, error) {
	in := &awss3.HeadObjectInput{Bucket: &b.bucket, Key: b.key(p)}
	out, err := b.api.HeadObject(ctx, in)
	if err == nil && out.ContentLength == nil {
		out, err = b.api.HeadObject(ctx, in, takingGzip)
	}
	if err != nil {
		return domain.Blob{}, failure(ctx, "head", err)
	}
	a, err := attrs(out.ContentLength, out.ContentType, out.ContentEncoding, out.ETag, out.LastModified, out.Metadata)
	return domain.Blob{Path: p, Attrs: a}, err
}

func (b *Backend) Delete(ctx context.Context, p domain.Path) error {
	_, err := b.api.DeleteObject(ctx, &awss3.DeleteObjectInput{Bucket: &b.bucket, Key: b.key(p)})
	if err = failure(ctx, "delete", err); errors.Is(err, ports.ErrNotFound) {
		return nil
	}
	return err
}

func (b *Backend) List(ctx context.Context, in ports.ListInput) (ports.ListPage, error) {
	ask := &awss3.ListObjectsV2Input{Bucket: &b.bucket, Prefix: aws.String(b.root.Join(in.Prefix)), MaxKeys: aws.Int32(int32(in.Limit))} //nolint:gosec // the use cases ask for 1000 at most
	if in.Cursor != "" {
		ask.ContinuationToken = &in.Cursor
	}
	out, err := b.api.ListObjectsV2(ctx, ask)
	if err != nil {
		var refused smithy.APIError
		if in.Cursor != "" && errors.As(err, &refused) && refused.ErrorCode() == "InvalidArgument" {
			return ports.ListPage{}, ports.ErrInvalidCursor
		}
		return ports.ListPage{}, failure(ctx, "list", err)
	}
	page := ports.ListPage{}
	if aws.ToBool(out.IsTruncated) {
		page.Next = aws.ToString(out.NextContinuationToken)
	}
	// The SDK takes any page for an empty listing. One that has more to come and
	// does not say how would look like the last.
	if out.IsTruncated == nil || *out.IsTruncated && page.Next == "" {
		return ports.ListPage{}, fmt.Errorf("%w: s3: list: the answer is no listing, or does not say how it goes on", ports.ErrUnavailable)
	}
	for _, o := range out.Contents {
		a, err := attrs(o.Size, nil, nil, o.ETag, o.LastModified, nil)
		if err != nil {
			return ports.ListPage{}, err
		}
		page.Blobs = append(page.Blobs, domain.Blob{Path: b.root.Strip(aws.ToString(o.Key)), Attrs: a})
	}
	return page, nil
}

// SignUpload signs one PUT with the file's exact size and type in it.
func (b *Backend) SignUpload(ctx context.Context, in ports.SignUploadInput) (domain.SignedRequest, error) {
	if in.Size > maxSigned {
		return domain.SignedRequest{}, fmt.Errorf("%w: a signed upload to this provider is 5 GiB at most", domain.ErrTooLarge)
	}
	mediaType := in.MediaType.String()
	out, err := b.signer.PresignPutObject(ctx, &awss3.PutObjectInput{
		Bucket: &b.bucket, Key: b.key(in.Path), ContentType: &mediaType, ContentLength: &in.Size,
	}, awss3.WithPresignExpires(time.Until(in.ExpiresAt)))
	if err = failure(ctx, "sign", errors.Join(err, ctx.Err())); err != nil { // the SDK may not look at ctx
		return domain.SignedRequest{}, err
	}
	// Content-Length is signed too, but whoever sends the file sets it anyway,
	// and a page may not.
	return domain.SignedRequest{Method: out.Method, URL: out.URL, Headers: map[string]string{"Content-Type": mediaType}}, nil
}

func (b *Backend) SignDownload(ctx context.Context, p domain.Path, expiresAt time.Time) (string, error) {
	out, err := b.signer.PresignGetObject(ctx, &awss3.GetObjectInput{Bucket: &b.bucket, Key: b.key(p)}, awss3.WithPresignExpires(time.Until(expiresAt)))
	if err = failure(ctx, "sign", errors.Join(err, ctx.Err())); err != nil { // the SDK may not look at ctx
		return "", err
	}
	return out.URL, nil
}

// Promote copies on the condition that the source is still the version that
// was checked, which the provider decides as it copies.
func (b *Backend) Promote(ctx context.Context, in ports.PromoteInput) (domain.Blob, error) {
	var options []func(*awss3.Options)
	if in.OnlyIfNew {
		if err := b.free(ctx, in.To); err != nil {
			return domain.Blob{}, err
		}
		options = append(options, awss3.WithAPIOptions(smithyhttp.SetHeaderValue(b.copyOnlyIfNew, "*")))
	}
	source := url.URL{Path: b.bucket + "/" + *b.key(in.From)}
	from := strings.ReplaceAll(source.EscapedPath(), "+", "%2B") // S3 would read it as a space
	out, err := b.api.CopyObject(ctx, &awss3.CopyObjectInput{
		Bucket: &b.bucket, Key: b.key(in.To), CopySource: &from, CopySourceIfMatch: aws.String(in.ETag.Quoted()),
		ContentType: aws.String(in.MediaType.String()), Metadata: metadata(in.Marker), MetadataDirective: types.MetadataDirectiveReplace,
	}, options...)
	if err != nil {
		err = failure(ctx, "copy", err)
		if errors.Is(err, errCondition) {
			// The provider does not say which of the two conditions failed.
			if taken := b.free(ctx, in.To); in.OnlyIfNew && taken != nil {
				return domain.Blob{}, taken
			}
			return domain.Blob{}, ports.ErrChanged
		}
		return domain.Blob{}, err
	}
	_ = b.Delete(ctx, in.From) // what stays behind, the sweep takes

	done := out.CopyObjectResult
	if done == nil {
		done = &types.CopyObjectResult{}
	}
	a, err := attrs(&in.Size, aws.String(in.MediaType.String()), nil, done.ETag, done.LastModified, metadata(in.Marker))
	return domain.Blob{Path: in.To, Attrs: a}, err
}

// free returns ErrAlreadyExists if there is a file at p. A write that is only
// for a new file asks first, because not every server knows the header that
// makes it one. On those that do, the header decides between two at once.
func (b *Backend) free(ctx context.Context, p domain.Path) error {
	switch _, err := b.Stat(ctx, p); {
	case err == nil:
		return ports.ErrAlreadyExists
	case errors.Is(err, ports.ErrNotFound):
		return nil
	default:
		return err
	}
}

// errCondition: something a call was conditional on did not hold.
var errCondition = errors.New("condition failed")

// failure turns the SDK's error into one of the ports'. A missing bucket is
// not a missing file: it is storelet that is set up wrong.
func failure(ctx context.Context, op string, err error) error {
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var refused smithy.APIError
	if errors.As(err, &refused) {
		switch refused.ErrorCode() {
		case "NoSuchKey", "NotFound":
			return ports.ErrNotFound
		case "PreconditionFailed":
			return errCondition
		}
	}
	return fmt.Errorf("%w: s3: %s: %w", ports.ErrUnavailable, op, err)
}
