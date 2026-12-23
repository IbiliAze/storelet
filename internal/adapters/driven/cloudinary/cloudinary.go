// Package cloudinary is a backend on Cloudinary, over its REST API.
//
// Cloudinary has no conditional requests, and no etag that every answer has in
// it. A version of a file is named here by the ID of the asset, its version
// number, which is the time it was uploaded, and its size.
//
// It has no links of its own to redirect to. A signature is over a file's name
// and some settings, and the reference does not say that it is good for one call
// alone. Whoever holds one for reading a file might delete the file with it.
package cloudinary

import (
	"bufio"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/IbiliAze/storelet/internal/domain"
	"github.com/IbiliAze/storelet/internal/ports"
)

const (
	// Tags hold what Cloudinary has no field for. It has "context" for that, but
	// only tags are in every answer about a file.
	typeTag     = "storelet-type="
	markerTag   = "storelet-marker="
	encodingTag = "storelet-encoding="
	// signatureLife is how long a signature lasts from its timestamp.
	signatureLife = time.Hour
	// maxSigned is the largest file that one request takes.
	maxSigned = 100_000_000
	// partSize is how much of an upload is held in memory. Cloudinary wants
	// every part but the last to be over 5 MB.
	partSize = 8 << 20
	// maxName is the most characters in a file's whole name, slashes included.
	maxName = 255
	// maxPage is the most files in one page of a listing.
	maxPage = 500
	// fetchTime is how long storelet gives itself to start a download.
	fetchTime = 5 * time.Minute
)

// Backend keeps files in one of a Cloudinary account's stores.
type Backend struct {
	c    Config
	root domain.Root
	api  *url.URL
	http *http.Client

	lanes *lanes
}

var _ ports.Backend = (*Backend)(nil)

func (b *Backend) id(p domain.Path) string { return b.root.Join(p.String()) }

// about starts the parameters of a call about one file.
func (b *Backend) about(p domain.Path) params {
	return params{"public_id": b.id(p), "type": b.c.Type}
}

func (b *Backend) MaxPathBytes() int { return b.root.Room(maxName) }

func tags(m domain.MediaType, marker, encoding string) string {
	all := typeTag + m.String()
	if marker != "" {
		all += "," + markerTag + marker
	}
	if encoding != "" {
		all += "," + encodingTag + url.QueryEscape(encoding) // which can be a list, with commas
	}
	return all
}

// formats are those whose media type is not simply image/ or video/ and the
// format's own name.
var formats = map[string]string{
	"jpg": "image/jpeg", "svg": "image/svg+xml", "pdf": "application/pdf", "ico": "image/x-icon", "tif": "image/tiff",
	"mov": "video/quicktime", "mp3": "audio/mpeg", "m4a": "audio/mp4", "wav": "audio/wav", "ogg": "audio/ogg", "flac": "audio/flac", "aac": "audio/aac",
}

func (b *Backend) describe(p domain.Path, a asset) domain.Blob {
	etag, _ := domain.NewETag(fmt.Sprintf("%s-%d-%d", url.QueryEscape(a.AssetID), a.Version, a.Bytes)) // which is always valid
	mediaType := formats[a.Format]
	if mediaType == "" {
		mediaType = b.c.ResourceType + "/" + a.Format // which for a raw file is no type at all
	}
	marker, encoding := "", ""
	for _, tag := range a.Tags {
		if v, ok := strings.CutPrefix(tag, typeTag); ok {
			mediaType = v
		}
		if v, ok := strings.CutPrefix(tag, markerTag); ok {
			marker = v
		}
		if v, ok := strings.CutPrefix(tag, encodingTag); ok {
			encoding, _ = url.QueryUnescape(v)
		}
	}
	return domain.Blob{Path: p, Attrs: domain.Attrs{
		Size: a.Bytes, MediaType: domain.StoredMediaType(mediaType), ETag: etag, ModifiedAt: time.Unix(a.Version, 0).UTC(), Marker: marker, Encoding: encoding,
	}}
}

// one reads an answer that is about one file.
func one(a answer, err error) (asset, error) {
	if err == nil && a.AssetID == "" {
		err = fmt.Errorf("%w: cloudinary: an answer about no file", ports.ErrUnavailable)
	}
	return a.asset, err
}

// explicit gives a file new tags, unless there are none to give, and says what
// the file is. The Admin API has a call for asking alone, but it allows only
// some hundreds of calls an hour, and every download needs one.
func (b *Backend) explicit(ctx context.Context, p domain.Path, tags string) (asset, error) {
	about := b.about(p)
	if tags != "" {
		about["tags"] = tags
	}
	return one(b.post(ctx, "explicit", about, nil))
}

// details asks what a file is. If it is not found, but was on its way at any time
// since the question, the answer says nothing: it is asked again after the move.
func (b *Backend) details(ctx context.Context, p domain.Path) (asset, error) {
	for lane := b.lanes.of(p); ; {
		_, ended := lane.look()
		a, err := b.explicit(ctx, p, "")
		if !errors.Is(err, ports.ErrNotFound) {
			return a, err
		}
		if busy, next := lane.look(); !busy && next == ended {
			return asset{}, err
		}
		select {
		case <-ended:
		case <-ctx.Done():
			return asset{}, ctx.Err()
		}
	}
}

func (b *Backend) Stat(ctx context.Context, p domain.Path) (domain.Blob, error) {
	a, err := b.details(ctx, p)
	if err != nil {
		return domain.Blob{}, err
	}
	return b.describe(p, a), nil
}

// Put holds one part of the file in memory at a time. Cloudinary makes a file
// of the parts when the last one arrives, and forgets them if it never does.
func (b *Backend) Put(ctx context.Context, in ports.PutInput) (domain.Blob, error) {
	size := int64(partSize)
	if in.Size >= 0 {
		size = min(size, in.Size+1) // no more memory than the file needs
	}
	body, piece, upload := bufio.NewReaderSize(in.Body, 16), make([]byte, size), rand.Text()
	for start := int64(0); ; {
		n, last, err := fill(body, piece)
		if err != nil {
			return domain.Blob{}, failure(ctx, "upload", err)
		}
		file := &part{data: piece[:n]}
		if end := start + int64(n); start > 0 || !last {
			file.upload, file.span = upload, fmt.Sprintf("bytes %d-%d/-1", start, end-1)
			if last {
				file.span = fmt.Sprintf("bytes %d-%d/%d", start, end-1, end)
			}
		}
		p := b.about(in.Path)
		p["overwrite"], p["tags"] = strconv.FormatBool(!in.OnlyIfNew), tags(in.MediaType, in.Marker, in.Encoding)
		a, err := b.post(ctx, "upload", p, file)
		if err != nil {
			return domain.Blob{}, err
		}
		if a.Existing { // and so ours was not stored
			return domain.Blob{}, ports.ErrAlreadyExists
		}
		if last {
			stored, err := one(a, nil)
			if err != nil {
				return domain.Blob{}, err
			}
			return b.describe(in.Path, stored), nil
		}
		start += int64(n)
	}
}

// fill reads until p is full or the body ends, and says if there is no more.
// io.ReadFull would not do: it reports a body that broke off, and one that came
// to its end, by the same error.
func fill(r *bufio.Reader, p []byte) (n int, last bool, err error) {
	for n < len(p) && err == nil {
		var m int
		m, err = r.Read(p[n:])
		n += m
	}
	if err == nil {
		_, err = r.Peek(1)
	}
	if err == io.EOF { // and not a wrapped one, which would not be the end of the body
		return n, true, nil
	}
	return n, false, err
}

// Get asks what the file is and then fetches it. One that is gone in between can
// be an upload on its way to its key, so it asks once more.
func (b *Backend) Get(ctx context.Context, p domain.Path, r *domain.Range) (domain.Blob, io.ReadCloser, error) {
	for again := false; ; again = true {
		a, err := b.details(ctx, p)
		if err != nil {
			return domain.Blob{}, nil, err
		}
		body, err := b.download(ctx, p, a, r)
		if err == nil {
			return b.describe(p, a), body, nil
		}
		if again || !errors.Is(err, ports.ErrNotFound) {
			return domain.Blob{}, nil, err
		}
	}
}

func (b *Backend) download(ctx context.Context, p domain.Path, a asset, r *domain.Range) (io.ReadCloser, error) {
	about := b.about(p)
	about["expires_at"] = strconv.FormatInt(time.Now().Add(fetchTime).Unix(), 10)
	if a.Format != "" { // a picture or a film, which would be converted to any other
		about["format"] = a.Format
	}
	req := b.request(ctx, http.MethodGet, b.c.ResourceType+"/download", b.signed(about, time.Now()).query())
	req.Header.Set("Accept-Encoding", "identity") // the bytes as they are
	if r != nil {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", r.Offset, r.Offset+r.Length-1))
	}
	res, err := b.send(req)
	if err != nil {
		return nil, failure(ctx, "download", err)
	}
	body, err := opened(res, a, r)
	if err != nil {
		_ = res.Body.Close()
		if !errors.Is(err, ports.ErrNotFound) {
			err = failure(ctx, "download", err)
		}
		return nil, err
	}
	return body, nil
}

// opened is the body of a download, which may or may not have heeded a Range:
// the reference does not say.
func opened(res *http.Response, a asset, r *domain.Range) (io.ReadCloser, error) {
	switch {
	case res.StatusCode == http.StatusNotFound:
		return nil, ports.ErrNotFound
	case r != nil && res.StatusCode == http.StatusPartialContent:
		return res.Body, nil
	case res.StatusCode != http.StatusOK:
		return nil, errors.New(res.Status)
	case res.ContentLength >= 0 && res.ContentLength != a.Bytes:
		return nil, fmt.Errorf("%d bytes came of a file of %d", res.ContentLength, a.Bytes)
	case r == nil:
		return res.Body, nil
	}
	if _, err := io.CopyN(io.Discard, res.Body, r.Offset); err != nil {
		return nil, err
	}
	return struct {
		io.Reader
		io.Closer
	}{io.LimitReader(res.Body, r.Length), res.Body}, nil
}

func (b *Backend) Delete(ctx context.Context, p domain.Path) error {
	// For a file that is not there the answer is a "not found" that is no error.
	_, err := b.post(ctx, "destroy", b.about(p), nil)
	if errors.Is(err, ports.ErrNotFound) {
		return nil
	}
	return err
}

// List is the one call to the Admin API, which allows some hundreds an hour.
func (b *Backend) List(ctx context.Context, in ports.ListInput) (ports.ListPage, error) {
	q := url.Values{"prefix": {b.root.Join(in.Prefix)}, "max_results": {strconv.Itoa(min(in.Limit, maxPage))}}
	if in.Cursor != "" {
		q.Set("next_cursor", in.Cursor)
	}
	req := b.request(ctx, http.MethodGet, "resources/"+b.c.ResourceType+"/"+b.c.Type, q)
	req.SetBasicAuth(b.c.APIKey, b.c.APISecret)
	a, err := b.ask(req, "list")
	if err != nil {
		if r, ok := errors.AsType[refused](err); ok && r.status == http.StatusBadRequest && in.Cursor != "" {
			err = ports.ErrInvalidCursor
		}
		return ports.ListPage{}, err
	}
	page := ports.ListPage{Next: a.NextCursor}
	for _, found := range a.Resources {
		page.Blobs = append(page.Blobs, b.describe(b.root.Strip(found.PublicID), found))
	}
	return page, nil
}

// SignUpload signs a form that can make the file and not replace it. Cloudinary
// cannot be told the size to expect, or the type.
func (b *Backend) SignUpload(ctx context.Context, in ports.SignUploadInput) (domain.SignedRequest, error) {
	if in.Size > maxSigned {
		return domain.SignedRequest{}, fmt.Errorf("%w: a signed upload to this provider is 100 MB at most", domain.ErrTooLarge)
	}
	p := b.about(in.Path)
	p["overwrite"] = "false"
	at := in.ExpiresAt.Add(-signatureLife)
	if now := time.Now(); at.After(now) {
		at = now
	}
	return domain.SignedRequest{
		Method: http.MethodPost, URL: b.address(b.c.ResourceType, "upload").String(), Fields: b.signed(p, at), FileField: "file",
	}, ctx.Err()
}

// Promote has to move the very file that was checked, and `rename` takes no
// condition. The form that the file came with may still be in use. It cannot
// replace a file, but once another request has moved this one, or if `destroy`
// takes the form's signature too, it can put a second file in its place. So the
// file first gets a name that nobody else knows. What has that name is looked at,
// and is what goes to the key.
func (b *Backend) Promote(ctx context.Context, in ports.PromoteInput) (domain.Blob, error) {
	done, err := b.lanes.of(in.From).turn(ctx)
	if err != nil {
		return domain.Blob{}, err
	}
	defer done()
	ours := tags(in.MediaType, in.Marker, "")
	checked, err := b.explicit(ctx, in.From, ours)
	if err != nil {
		return domain.Blob{}, err
	}
	if b.describe(in.From, checked).ETag != in.ETag {
		return domain.Blob{}, ports.ErrChanged
	}

	ctx = context.WithoutCancel(ctx) // a caller who hangs up now must not lose the file
	aside := domain.PendingPath(rand.Text())
	a, err := b.move(ctx, checked.AssetID, in.From, aside, false)
	if err == nil && a.AssetID != checked.AssetID {
		err = ports.ErrChanged
	}
	if err == nil {
		a, err = b.move(ctx, checked.AssetID, aside, in.To, !in.OnlyIfNew)
	}
	if err != nil {
		_, _ = b.move(ctx, checked.AssetID, aside, in.From, false) // back to where the next request looks
		return domain.Blob{}, err
	}
	moved := b.describe(in.To, a)
	if moved.Marker != in.Marker { // it may have lost its tags to the file whose place it took
		if a, err = b.explicit(ctx, in.To, ours); err != nil {
			return domain.Blob{}, err
		}
		moved = b.describe(in.To, a)
	}
	return moved, nil
}

// move renames a file. If that seems to fail, it looks where the file should be
// by now. The answer may have been lost, and a second attempt then finds nothing
// left to move.
func (b *Backend) move(ctx context.Context, assetID string, from, to domain.Path, overwrite bool) (asset, error) {
	a, err := one(b.post(ctx, "rename", params{
		"from_public_id": b.id(from), "to_public_id": b.id(to), "type": b.c.Type, "overwrite": strconv.FormatBool(overwrite),
	}, nil))
	if err != nil {
		if there, notThere := b.explicit(ctx, to, ""); notThere == nil && there.AssetID == assetID {
			return there, nil
		}
	}
	return a, err
}
