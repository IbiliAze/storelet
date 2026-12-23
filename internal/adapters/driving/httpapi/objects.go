package httpapi

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/IbiliAze/storelet/internal/app"
	"github.com/IbiliAze/storelet/internal/domain"
	"github.com/IbiliAze/storelet/internal/ports"
)

type objectJSON struct {
	Bucket      string    `json:"bucket,omitempty"`
	Key         string    `json:"key"`
	Size        int64     `json:"size"`
	ContentType string    `json:"content_type,omitempty"`
	ETag        string    `json:"etag"`
	ModifiedAt  time.Time `json:"modified_at"`
}

func toJSON(o domain.Object) objectJSON {
	return objectJSON{
		Bucket: o.Bucket.String(), Key: o.Key.String(), Size: o.Size, ContentType: o.MediaType.String(),
		ETag: o.ETag.String(), ModifiedAt: o.ModifiedAt.UTC(),
	}
}

func writeObject(w http.ResponseWriter, o domain.Object) {
	w.Header().Set("ETag", o.ETag.Quoted())
	writeJSON(w, http.StatusOK, toJSON(o))
}

func (a *API) put(w http.ResponseWriter, r *http.Request) error {
	condition := r.Header.Get("If-None-Match")
	if condition != "" && condition != "*" {
		return fmt.Errorf("%w: the only condition a PUT takes is If-None-Match: *", errRequest)
	}
	if err := unconditional(r, "If-Match", "If-Unmodified-Since"); err != nil {
		return err
	}
	o, err := a.Service.Put(r.Context(), app.PutInput{
		Bucket: r.PathValue("bucket"), Key: r.PathValue("key"), Body: r.Body, Size: r.ContentLength,
		Declared: r.Header.Get("Content-Type"), OnlyIfNew: condition == "*",
	})
	if err != nil {
		return err
	}
	writeObject(w, o)
	return nil
}

func (a *API) get(w http.ResponseWriter, r *http.Request) error {
	bucket, key := r.PathValue("bucket"), r.PathValue("key")
	if r.Method == http.MethodHead {
		res, err := a.Service.Stat(r.Context(), bucket, key)
		return a.sendFile(w, r, res, err)
	}
	res, err := a.Service.Get(r.Context(), app.GetInput{
		Bucket: bucket, Key: key,
		Range: r.Header.Get("Range"), IfRange: r.Header.Get("If-Range"), IfNoneMatch: r.Header.Get("If-None-Match"),
	})
	return a.sendFile(w, r, res, err)
}

func fileHeaders(h http.Header, res app.GetResult) {
	h.Set("Content-Type", res.Object.MediaType.String())
	h.Set("Content-Length", strconv.FormatInt(res.Object.Size, 10))
	if res.Object.Encoding != "" {
		h.Set("Content-Encoding", res.Object.Encoding)
	}
	h.Set("ETag", res.Object.ETag.Quoted())
	h.Set("Last-Modified", res.Object.ModifiedAt.UTC().Format(http.TimeFormat))
	h.Set("Cache-Control", res.CacheControl)
	h.Set("Accept-Ranges", "bytes")
	h.Set("X-Content-Type-Options", "nosniff")
	if !res.Object.MediaType.Harmless() {
		h.Set("Content-Security-Policy", "default-src 'none'; sandbox")
	}
	if res.Object.MediaType.Risky() {
		h.Set("Content-Disposition", "attachment")
	}
}

// sendFile writes whichever of its answers a use case gave.
func (a *API) sendFile(w http.ResponseWriter, r *http.Request, res app.GetResult, err error) error {
	h := w.Header()
	switch {
	case errors.Is(err, domain.ErrRangeNotSatisfiable):
		h.Set("Content-Range", fmt.Sprintf("bytes */%d", res.Object.Size))
		return err
	case err != nil:
		return err
	case res.NotModified:
		h.Set("ETag", res.Object.ETag.Quoted())
		h.Set("Cache-Control", res.CacheControl)
		w.WriteHeader(http.StatusNotModified)
		return nil
	case res.RedirectURL != "":
		h.Set("Location", res.RedirectURL)
		h.Set("Cache-Control", "no-store") // the address dies in minutes
		w.WriteHeader(http.StatusFound)
		return nil
	}

	fileHeaders(h, res)
	if res.Body == nil { // for HEAD, the headers are all there is
		w.WriteHeader(http.StatusOK)
		return nil
	}
	defer func() { _ = res.Body.Close() }()
	status := http.StatusOK
	if res.Range != nil {
		status = http.StatusPartialContent
		h.Set("Content-Range", res.Range.ContentRange(res.Object.Size))
		h.Set("Content-Length", strconv.FormatInt(res.Range.Length, 10))
	}
	w.WriteHeader(status)
	// A reader has stall_timeout for each write. Some bodies would write themselves
	// in one go. As a plain reader, it goes in pieces of 32 KiB.
	if _, err := io.Copy(w, struct{ io.Reader }{res.Body}); err != nil {
		// The headers have gone, so the one honest thing left is to break off:
		// a caller must not take part of a file for all of it.
		a.Log.WarnContext(r.Context(), "download cut off", "request_id", ports.RequestID(r.Context()), "error", err)
		panic(http.ErrAbortHandler)
	}
	return nil
}

// unconditional refuses a request with any of these conditions. To pass over one
// in silence would be to overwrite or delete what the caller wanted left alone.
func unconditional(r *http.Request, conditions ...string) error {
	for _, name := range conditions {
		if r.Header.Values(name) != nil {
			return fmt.Errorf("%w: a %s cannot depend on %s", errRequest, r.Method, name)
		}
	}
	return nil
}

func (a *API) delete(w http.ResponseWriter, r *http.Request) error {
	if err := unconditional(r, "If-Match", "If-None-Match", "If-Unmodified-Since"); err != nil {
		return err
	}
	if err := a.Service.Delete(r.Context(), r.PathValue("bucket"), r.PathValue("key")); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (a *API) list(w http.ResponseWriter, r *http.Request) error {
	q := r.URL.Query()
	in := app.ListInput{Bucket: r.PathValue("bucket"), Prefix: q.Get("prefix"), Cursor: q.Get("cursor")}
	if q.Has("limit") {
		n, err := strconv.Atoi(q.Get("limit"))
		if err != nil || n == 0 {
			return fmt.Errorf("%w: use 1 to %d", app.ErrInvalidLimit, app.MaxListLimit)
		}
		in.Limit = n
	}
	res, err := a.Service.List(r.Context(), in)
	if err != nil {
		return err
	}
	page := struct {
		Objects []objectJSON `json:"objects"`
		Next    string       `json:"next_cursor,omitempty"`
	}{Objects: []objectJSON{}, Next: res.Next}
	for _, o := range res.Objects {
		j := toJSON(o)
		j.Bucket = "" // it is in the address
		page.Objects = append(page.Objects, j)
	}
	writeJSON(w, http.StatusOK, page)
	return nil
}
