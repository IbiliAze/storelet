package cloudinary

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime/multipart"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/IbiliAze/storelet/internal/ports"
)

// params are the parameters of one call.
type params map[string]string

// signed adds what makes them a request of ours: the time, the key, and a
// signature over all the others.
func (b *Backend) signed(p params, at time.Time) params {
	p["timestamp"] = strconv.FormatInt(at.Unix(), 10)
	line := make([]string, 0, len(p))
	for _, name := range slices.Sorted(maps.Keys(p)) {
		line = append(line, name+"="+strings.ReplaceAll(p[name], "&", "%26"))
	}
	sum := sha256.Sum256([]byte(strings.Join(line, "&") + b.c.APISecret))
	p["signature"], p["api_key"] = hex.EncodeToString(sum[:]), b.c.APIKey
	return p
}

func (p params) query() url.Values {
	q := url.Values{}
	for name, value := range p {
		q.Set(name, value)
	}
	return q
}

// asset is what Cloudinary says about a file.
type asset struct {
	AssetID  string   `json:"asset_id"` // the same whatever the file is called, and never used again
	PublicID string   `json:"public_id"`
	Format   string   `json:"format"`
	Version  int64    `json:"version"`
	Bytes    int64    `json:"bytes"`
	Tags     []string `json:"tags"`
	Existing bool     `json:"existing"`
}

// answer is any of Cloudinary's: about one file, about many, or an error.
type answer struct {
	asset
	Resources  []asset `json:"resources"`
	NextCursor string  `json:"next_cursor"`
	Error      struct {
		Message string `json:"message"`
	} `json:"error"`
}

// part is a file, or a piece of one that is sent in several.
type part struct {
	data   []byte
	upload string // the same for every piece; "" for a whole file
	span   string // a Content-Range
}

// post calls one method of the Upload API, which Cloudinary does not limit.
func (b *Backend) post(ctx context.Context, method string, p params, file *part) (answer, error) {
	var form bytes.Buffer // which cannot fail
	w := multipart.NewWriter(&form)
	for name, value := range b.signed(p, time.Now()) {
		_ = w.WriteField(name, value)
	}
	req := b.request(ctx, http.MethodPost, b.c.ResourceType+"/"+method, nil)
	var data []byte
	if file != nil {
		data = file.data
		_, _ = w.CreateFormFile("file", "file")
		if file.upload != "" {
			req.Header.Set("X-Unique-Upload-Id", file.upload)
			req.Header.Set("Content-Range", file.span)
		}
	}
	before := bytes.Clone(form.Bytes())
	form.Reset()
	_ = w.Close()
	after := form.Bytes()

	req.Header.Set("Content-Type", w.FormDataContentType())
	req.ContentLength = int64(len(before) + len(data) + len(after))
	req.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(io.MultiReader(bytes.NewReader(before), bytes.NewReader(data), bytes.NewReader(after))), nil
	}
	return b.ask(req, method)
}

// address is one of the API's. Its parts are constants, or settings that New has
// checked.
func (b *Backend) address(parts ...string) *url.URL {
	return b.api.JoinPath(parts...) //nolint:gosec // nothing of a caller's is in it
}

func (b *Backend) request(ctx context.Context, method, path string, q url.Values) *http.Request {
	u := b.address(path)
	u.RawQuery = q.Encode()
	return (&http.Request{Method: method, URL: u, Header: http.Header{}}).WithContext(ctx)
}

// ask makes a request whose answer is JSON.
func (b *Backend) ask(req *http.Request, op string) (answer, error) {
	res, err := b.send(req)
	if err != nil {
		return answer{}, failure(req.Context(), op, err)
	}
	defer func() { _ = res.Body.Close() }()
	var a answer
	err = json.NewDecoder(io.LimitReader(res.Body, 16<<20)).Decode(&a)
	switch says := a.Error.Message; {
	case err != nil:
		return a, failure(req.Context(), op, fmt.Errorf("%s, and an answer that is not Cloudinary's: %w", res.Status, err))
	case res.StatusCode == http.StatusNotFound:
		return a, ports.ErrNotFound
	case res.StatusCode == http.StatusConflict, strings.Contains(says, "already exists"):
		return a, ports.ErrAlreadyExists
	case res.StatusCode >= http.StatusBadRequest:
		return a, refused{res.StatusCode, fmt.Errorf("%w: cloudinary: %s: %s: %s", ports.ErrUnavailable, op, res.Status, says)}
	}
	return a, nil
}

// refused is an error that remembers its status.
type refused struct {
	status int
	error
}

func (r refused) Unwrap() error { return r.error }

// send makes a request, and makes it again if Cloudinary could not be reached
// or had an accident.
func (b *Backend) send(req *http.Request) (*http.Response, error) {
	for attempt := 1; ; attempt++ {
		if req.GetBody != nil {
			req.Body, _ = req.GetBody() // ours never fails
		}
		res, err := b.http.Do(req)
		if err == nil && res.StatusCode < http.StatusInternalServerError || attempt >= b.c.MaxAttempts {
			return res, err
		}
		if err == nil {
			_ = res.Body.Close()
		}
		select {
		case <-req.Context().Done():
			return nil, req.Context().Err()
		case <-time.After(time.Duration(attempt) * 250 * time.Millisecond):
		}
	}
}

// failure is an error of the connection, not one that Cloudinary answered with.
func failure(ctx context.Context, op string, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if at, ok := errors.AsType[*url.Error](err); ok {
		err = at.Err // without the address, which holds a signature
	}
	return fmt.Errorf("%w: cloudinary: %s: %w", ports.ErrUnavailable, op, err)
}
