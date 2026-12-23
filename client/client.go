// Package client calls storelet from Go. It uses the standard library only.
//
//	c, err := client.New("https://media.example.com", os.Getenv("STORELET_API_KEY"))
//	o, err := c.Put(ctx, "receipts", "u/42/may.pdf", file, client.PutOptions{})
//
// To have a browser or a phone send a file itself, call StartUpload, hand the
// SignedRequest over, and call CompleteUpload with the ticket once the file has
// been sent. Upload does all three from here.
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"maps"
	"mime/multipart"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Client calls one storelet. It is safe for use by several goroutines.
type Client struct {
	base string
	key  string
	http *http.Client
}

// Option changes how a Client works.
type Option func(*Client)

// WithHTTPClient sets the HTTP client used, for its timeouts or its transport.
func WithHTTPClient(h *http.Client) Option { return func(c *Client) { c.http = h } }

// New returns a client for the storelet at baseURL.
func New(baseURL, apiKey string, options ...Option) (*Client, error) {
	u, err := url.Parse(baseURL)
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" {
		return nil, errors.New("storelet: the address must look like https://media.example.com")
	}
	c := &Client{base: strings.TrimRight(baseURL, "/"), key: apiKey, http: http.DefaultClient}
	for _, o := range options {
		o(c)
	}
	ours := *c.http // theirs may be in use elsewhere
	ours.CheckRedirect = follow(c.http.CheckRedirect)
	c.http = &ours
	return c, nil
}

// follow adds two rules to how Go follows a redirect. One that would change the
// method is an answer and not a way on: a deletion would become a download, and
// succeed. And the API key is for storelet's own address, where Go would also
// send it to another port or a subdomain.
func follow(next func(*http.Request, []*http.Request) error) func(*http.Request, []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		first := via[0]
		if req.Method != first.Method {
			return http.ErrUseLastResponse
		}
		if req.URL.Scheme != first.URL.Scheme || req.URL.Host != first.URL.Host {
			req.Header.Del("Authorization")
		}
		if next != nil {
			return next(req, via)
		}
		if len(via) == 10 { // as Go does when nobody says otherwise
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
}

// Object describes a stored file.
type Object struct {
	Bucket      string    `json:"bucket"`
	Key         string    `json:"key"`
	Size        int64     `json:"size"`
	ContentType string    `json:"content_type"` // empty in a listing
	ETag        string    `json:"etag"`
	ModifiedAt  time.Time `json:"modified_at"`
}

// Error is storelet, or a provider in Send, saying no.
type Error struct {
	Status    int    `json:"status"`
	Code      string `json:"code"` // stable: see the API's contract. "" from a provider
	Title     string `json:"title"`
	Detail    string `json:"detail"`
	RequestID string `json:"request_id"`
}

func (e *Error) Error() string {
	s := "storelet: " + strconv.Itoa(e.Status)
	for _, part := range []string{e.Code, e.Detail} {
		if part != "" {
			s += ": " + part
		}
	}
	return s
}

// PutOptions go with Put.
type PutOptions struct {
	// ContentType is checked against the file's bytes. "" has storelet work it
	// out.
	ContentType string
	// Size is the file's length, if you know it and the reader does not show it.
	Size int64
	// OnlyIfNew refuses to replace a file, with the code already_exists.
	OnlyIfNew bool
}

// Put stores a file through storelet.
func (c *Client) Put(ctx context.Context, bucket, key string, body io.Reader, o PutOptions) (Object, error) {
	return read[Object](c.call(ctx, http.MethodPut, objectPath(bucket, key), body, func(req *http.Request) { //nolint:bodyclose // read closes it
		if o.Size > 0 {
			req.ContentLength = o.Size
		}
		if o.ContentType != "" {
			req.Header.Set("Content-Type", o.ContentType)
		}
		if o.OnlyIfNew {
			req.Header.Set("If-None-Match", "*")
		}
	}))
}

// File is an open file. Close it. One that something other than storelet stored
// as gzip is unpacked as it is read. Its Size is then -1, since nobody has said
// how long it will be, where Stat tells the size that is stored.
type File struct {
	Object
	io.ReadCloser
}

// Get opens a file, following a redirect to the provider if the bucket sends one.
func (c *Client) Get(ctx context.Context, bucket, key string) (*File, error) {
	res, err := c.call(ctx, http.MethodGet, objectPath(bucket, key), nil, nil) //nolint:bodyclose // whoever gets the File closes it
	if err != nil {
		return nil, err
	}
	return &File{Object: described(bucket, key, res), ReadCloser: res.Body}, nil
}

// Stat describes a file.
func (c *Client) Stat(ctx context.Context, bucket, key string) (Object, error) {
	res, err := c.call(ctx, http.MethodHead, objectPath(bucket, key), nil, nil)
	if err != nil {
		return Object{}, err
	}
	_ = res.Body.Close()
	return described(bucket, key, res), nil
}

func described(bucket, key string, res *http.Response) Object {
	modified, _ := http.ParseTime(res.Header.Get("Last-Modified")) // zero if a provider sends none
	return Object{
		Bucket: bucket, Key: key, Size: res.ContentLength, ContentType: res.Header.Get("Content-Type"),
		ETag: strings.Trim(res.Header.Get("ETag"), `"`), ModifiedAt: modified,
	}
}

// Delete removes a file. One that is already gone is not an error.
func (c *Client) Delete(ctx context.Context, bucket, key string) error {
	res, err := c.call(ctx, http.MethodDelete, objectPath(bucket, key), nil, nil)
	if err != nil {
		return err
	}
	return res.Body.Close()
}

// ListOptions go with List.
type ListOptions struct {
	Prefix   string // only keys that start with this
	PageSize int    // 0 for storelet's default
}

// List goes through a bucket's files, fetching pages as it needs them. After an
// error it stops.
func (c *Client) List(ctx context.Context, bucket string, o ListOptions) iter.Seq2[Object, error] {
	return func(yield func(Object, error) bool) {
		query := url.Values{"prefix": {o.Prefix}}
		if o.PageSize > 0 {
			query.Set("limit", strconv.Itoa(o.PageSize))
		}
		for {
			page, err := read[struct {
				Objects []Object `json:"objects"`
				Next    string   `json:"next_cursor"`
			}](c.call(ctx, http.MethodGet, "/v1/buckets/"+url.PathEscape(bucket)+"/objects?"+query.Encode(), nil, nil)) //nolint:bodyclose // read closes it
			if err != nil {
				yield(Object{}, err)
				return
			}
			for _, object := range page.Objects {
				object.Bucket = bucket
				if !yield(object, nil) {
					return
				}
			}
			if page.Next == "" {
				return
			}
			query.Set("cursor", page.Next)
		}
	}
}

// Link is an address that anybody can fetch the file at.
type Link struct {
	URL       string    `json:"url"`
	ExpiresAt time.Time `json:"expires_at"` // zero if it does not expire
}

// Link makes a link that works for a while. 0 is storelet's default.
func (c *Client) Link(ctx context.Context, bucket, key string, expiresIn time.Duration) (Link, error) {
	return post[Link](ctx, c, "/v1/buckets/"+url.PathEscape(bucket)+"/links", struct {
		Key       string `json:"key"`
		ExpiresIn int64  `json:"expires_in,omitempty"`
	}{key, seconds(expiresIn)})
}

// UploadOptions describe a file that will be sent straight to the provider.
type UploadOptions struct {
	ContentType string // required
	Size        int64  // required, and exact
	OnlyIfNew   bool
	ExpiresIn   time.Duration // how long there is to start sending. 0 is storelet's default
}

// SignedRequest is one HTTP request that anybody holding it can make. It
// marshals to the JSON that storelet sent, to be handed on.
type SignedRequest struct {
	Method    string            `json:"method"`
	URL       string            `json:"url"`
	Headers   map[string]string `json:"headers,omitempty"`
	Fields    map[string]string `json:"fields,omitempty"`
	FileField string            `json:"file_field,omitempty"`
}

// StartedUpload is the request to make and the ticket to complete it with.
type StartedUpload struct {
	Request   SignedRequest `json:"request"`
	Ticket    string        `json:"ticket"`
	ExpiresAt time.Time     `json:"expires_at"`
}

// StartUpload has storelet sign one upload.
func (c *Client) StartUpload(ctx context.Context, bucket, key string, o UploadOptions) (StartedUpload, error) {
	return post[StartedUpload](ctx, c, "/v1/buckets/"+url.PathEscape(bucket)+"/uploads", struct {
		Key         string `json:"key"`
		ContentType string `json:"content_type"`
		Size        int64  `json:"size"`
		OnlyIfNew   bool   `json:"only_if_new,omitempty"`
		ExpiresIn   int64  `json:"expires_in,omitempty"`
	}{key, o.ContentType, o.Size, o.OnlyIfNew, seconds(o.ExpiresIn)})
}

// CompleteUpload has storelet check a file that was sent, and put it in place.
func (c *Client) CompleteUpload(ctx context.Context, ticket string) (Object, error) {
	return post[Object](ctx, c, "/v1/uploads/complete", struct {
		Ticket string `json:"ticket"`
	}{ticket})
}

// Upload starts an upload, sends the file to the provider and completes it.
func (c *Client) Upload(ctx context.Context, bucket, key string, body io.Reader, o UploadOptions) (Object, error) {
	up, err := c.StartUpload(ctx, bucket, key, o)
	if err != nil {
		return Object{}, err
	}
	if err := c.Send(ctx, up.Request, body, o.Size); err != nil {
		return Object{}, err
	}
	return c.CompleteUpload(ctx, up.Ticket)
}

// Send makes a signed request with a file. It never sends the API key.
func (c *Client) Send(ctx context.Context, signed SignedRequest, body io.Reader, size int64) error {
	contentType := ""
	if signed.FileField != "" {
		var form bytes.Buffer // everything but the file, which goes in the gap
		w := multipart.NewWriter(&form)
		for _, name := range slices.Sorted(maps.Keys(signed.Fields)) {
			_ = w.WriteField(name, signed.Fields[name]) // a Buffer never fails
		}
		_, _ = w.CreateFormFile(signed.FileField, "file")
		before := slices.Clone(form.Bytes())
		_ = w.Close()
		after := form.Bytes()[len(before):]
		body = io.MultiReader(bytes.NewReader(before), body, bytes.NewReader(after))
		size += int64(form.Len())
		contentType = w.FormDataContentType()
	}
	req, err := http.NewRequestWithContext(ctx, signed.Method, signed.URL, body)
	if err != nil {
		return errors.New("storelet: the signed request is not one that can be made")
	}
	req.ContentLength = size
	for name, value := range signed.Headers {
		req.Header.Set(name, value)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	res, err := c.do(req)
	if err != nil {
		return err
	}
	return res.Body.Close()
}

func seconds(d time.Duration) int64 { return int64(d / time.Second) }

func objectPath(bucket, key string) string {
	segments := strings.Split(key, "/")
	for i := range segments {
		segments[i] = url.PathEscape(segments[i])
	}
	return "/v1/buckets/" + url.PathEscape(bucket) + "/objects/" + strings.Join(segments, "/")
}

// call makes a request to storelet. edit, if there is one, has the last word on
// what is sent.
func (c *Client) call(ctx context.Context, method, path string, body io.Reader, edit func(*http.Request)) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return nil, fmt.Errorf("storelet: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	if edit != nil {
		edit(req)
	}
	return c.do(req)
}

func post[T any](ctx context.Context, c *Client, path string, in any) (T, error) {
	// Only strings, numbers and booleans come here, and those always encode.
	raw, _ := json.Marshal(in)
	return read[T](c.call(ctx, http.MethodPost, path, bytes.NewReader(raw), func(req *http.Request) { //nolint:bodyclose // read closes it
		req.Header.Set("Content-Type", "application/json")
	}))
}

// read decodes the answer to a call.
func read[T any](res *http.Response, err error) (T, error) {
	var out T
	if err != nil {
		return out, err
	}
	err = json.NewDecoder(res.Body).Decode(&out)
	if err := errors.Join(err, res.Body.Close()); err != nil {
		return out, fmt.Errorf("storelet: the answer cannot be read: %w", err)
	}
	return out, nil
}

// do makes a request and turns a refusal into an *Error.
func (c *Client) do(req *http.Request) (*http.Response, error) {
	res, err := c.http.Do(req)
	if err != nil {
		var u *url.Error
		if errors.As(err, &u) {
			err = u.Err // the address may hold a signature
		}
		return nil, fmt.Errorf("storelet: %s %s: %w", req.Method, req.URL.Host, err)
	}
	if res.StatusCode < 300 {
		return res, nil
	}
	defer func() { _ = res.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 4<<10))
	e := &Error{}
	if json.Unmarshal(raw, e) != nil || e.Code == "" {
		// A HEAD has no body, and a provider speaks its own language.
		*e = Error{Title: http.StatusText(res.StatusCode), Detail: strings.TrimSpace(string(raw)), RequestID: res.Header.Get("X-Request-Id")}
		if e.Detail == "" {
			e.Detail = e.Title
		}
	}
	e.Status = res.StatusCode
	return nil, e
}
