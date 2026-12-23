package httpapi

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"regexp"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"time"

	"github.com/IbiliAze/storelet/internal/app"
	"github.com/IbiliAze/storelet/internal/ports"
)

var requestIDRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// ServeHTTP wraps every request in what they all need: an id, a line in the
// log, deadlines, and an answer even if the code panics.
func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	id := r.Header.Get("X-Request-Id")
	if !requestIDRe.MatchString(id) {
		id = a.IDs.NewID()
	}
	w.Header().Set("X-Request-Id", id)
	out := &response{ResponseWriter: w, rc: http.NewResponseController(w), stall: a.StallTimeout}
	r = r.WithContext(ports.WithRequestID(r.Context(), id))
	if r.Body != http.NoBody {
		out.request = &body{ReadCloser: r.Body, rc: out.rc, stall: a.StallTimeout}
		r.Body = out.request
	}

	start := time.Now()
	defer func() {
		p := recover()
		if p != nil && p != http.ErrAbortHandler { //nolint:errorlint // the very value net/http documents
			a.Log.ErrorContext(r.Context(), "panic", "request_id", id, "panic", p, "stack", string(debug.Stack()))
			a.fail(out, r, errPanicked)
		}
		a.logRequest(r, out, id, time.Since(start))
		if p == http.ErrAbortHandler { //nolint:errorlint // as above
			panic(p)
		}
	}()
	a.dispatch(out, r)
}

// logRequest writes the access log. A transfer's path is a permission in
// itself, and an address that leads nowhere may be one of those with a slip in
// it. Queries hold cursors. None of them is written.
func (a *API) logRequest(r *http.Request, out *response, id string, took time.Duration) {
	route, path := a.Route(r), r.URL.Path
	if route == "" || strings.HasSuffix(route, "/{token}") {
		path = "…"
	}
	a.Log.LogAttrs(r.Context(), slog.LevelInfo, "request",
		slog.String("request_id", id), slog.String("method", r.Method), slog.String("route", route), slog.String("path", path),
		slog.Int("status", out.status), slog.Int64("bytes", out.bytes), slog.Float64("took_ms", float64(took.Microseconds())/1000))
}

// signIn reads the API key. No key at all is fine here: the use cases know what
// somebody without one may do. A wrong key is always an error, so that nobody
// takes a typo for a missing file.
func (a *API) signIn(r *http.Request) (context.Context, error) {
	header := r.Header.Get("Authorization")
	if header == "" {
		return r.Context(), nil
	}
	scheme, key, _ := strings.Cut(header, " ")
	client, ok := a.Keys.Client(key)
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return nil, app.ErrUnauthenticated
	}
	return app.WithClient(r.Context(), client), nil
}

// response counts what is sent and gives up on a reader that stands still.
type response struct {
	http.ResponseWriter
	rc      *http.ResponseController
	request *body // nil if it has none
	stall   time.Duration
	status  int
	bytes   int64
}

func (w *response) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
		_ = w.rc.SetWriteDeadline(time.Now().Add(w.stall))
		if w.request != nil && !w.request.ended.Load() {
			// Go's server takes in the rest of a request before it answers, however
			// long that takes. It gets half the time, or none would be left to answer.
			_ = w.rc.SetReadDeadline(time.Now().Add(w.stall / 2))
		}
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *response) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	_ = w.rc.SetWriteDeadline(time.Now().Add(w.stall))
	n, err := w.ResponseWriter.Write(p)
	w.bytes += int64(n)
	return n, err
}

// body gives up on a sender that stands still.
type body struct {
	io.ReadCloser
	rc    *http.ResponseController
	stall time.Duration
	ended atomic.Bool
}

func (b *body) Read(p []byte) (int, error) {
	// From its end on, Go's server listens for a caller who hangs up. It would
	// take a deadline for that, and give up this request and all that come after it
	// on the connection.
	if b.ended.Load() {
		return 0, io.EOF
	}
	_ = b.rc.SetReadDeadline(time.Now().Add(b.stall))
	n, err := b.ReadCloser.Read(p)
	b.ended.Store(errors.Is(err, io.EOF))
	if op, ok := errors.AsType[*net.OpError](err); ok {
		err = op.Err // without the addresses at both ends. The caller is told what is left.
	}
	return n, err
}
