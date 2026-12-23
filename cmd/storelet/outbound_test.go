package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/IbiliAze/storelet/internal/testkit"
)

func TestAProviderThatIsNotThere(t *testing.T) {
	nobody, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_ = nobody.Close()
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+nobody.Addr().String(), nil)
	res, err := outbound().Do(req)
	if err == nil {
		_ = res.Body.Close()
	}
	if failed := new(net.OpError); !errors.As(err, &failed) || failed.Op != "dial" {
		t.Errorf("err = %v", err)
	}
}

// Go sends a redirected PUT on as a GET, and what it finds there looks like the
// answer to an upload.
func TestAProviderThatRedirects(t *testing.T) {
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/there":
			_, _ = io.WriteString(w, r.Method)
		case "/round":
			http.Redirect(w, r, "/round", http.StatusTemporaryRedirect)
		default:
			status, _ := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/"))
			http.Redirect(w, r, "/there", status)
		}
	}))
	defer provider.Close()
	hc := outbound()
	defer hc.CloseIdleConnections()
	for _, tc := range []struct {
		method, path string
		status       int
		reached      string
	}{
		{http.MethodPut, "/301", 301, ""},
		{http.MethodPost, "/302", 302, ""},
		{http.MethodPut, "/307", 200, "PUT"},
		{http.MethodGet, "/302", 200, "GET"},
		{http.MethodGet, "/round", 307, ""},
	} {
		req, _ := http.NewRequestWithContext(t.Context(), tc.method, provider.URL+tc.path, strings.NewReader("x"))
		res, err := hc.Do(req)
		if err != nil {
			t.Errorf("%s %s: %v", tc.method, tc.path, err)
			continue
		}
		body, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		if res.StatusCode != tc.status || tc.reached != "" && string(body) != tc.reached {
			t.Errorf("%s %s: %d %q, want %d %q", tc.method, tc.path, res.StatusCode, body, tc.status, tc.reached)
		}
	}
}

// slowly is an endless body that takes its time over each of its pieces.
type slowly struct{ pause time.Duration }

func (s slowly) Read(p []byte) (int, error) {
	time.Sleep(s.pause)
	return len(p), nil
}

// A provider may be slow for as long as it likes, and may not stand still. In
// this test time is not real, so the limits are the ones that storelet has.
func TestHowLongAProviderMayTake(t *testing.T) {
	const piece, pieces = 32 << 10, 12
	for what, tc := range map[string]struct {
		taking, answering, going time.Duration // the provider's pauses: before each piece of an upload, before its answer, and before each piece of that
		sending, reading         time.Duration // the caller's: before each piece that it sends, and in the middle of the answer
		over                     bool
	}{
		"it takes an upload slowly":                       {taking: takenWithin - time.Second},
		"it stops taking an upload":                       {taking: takenWithin + time.Second, over: true},
		"it is slow to answer":                            {answering: answerWithin - time.Second},
		"it never answers":                                {answering: answerWithin + time.Second, over: true},
		"it answers slowly":                               {going: answerWithin - time.Second},
		"it stops in its answer":                          {going: answerWithin + time.Second, over: true},
		"the caller sends slowly, which is not its doing": {sending: 2 * takenWithin},
		"the caller reads slowly, which is not its doing": {reading: 2 * answerWithin},
	} {
		t.Run(what, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				network := testkit.NewNetwork()
				provider := &http.Server{ReadHeaderTimeout: time.Minute, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					buf := make([]byte, piece)
					for range pieces {
						time.Sleep(tc.taking)
						if _, err := io.ReadFull(r.Body, buf); err != nil {
							return
						}
					}
					_, _ = r.Body.Read(buf) // the end of it
					time.Sleep(tc.answering)
					w.Header().Set("Content-Length", strconv.Itoa(pieces*piece))
					w.WriteHeader(http.StatusOK)
					for range pieces {
						_ = http.NewResponseController(w).Flush()
						time.Sleep(tc.going)
						_, _ = w.Write(buf)
					}
				})}
				go func() { _ = provider.Serve(network) }()
				defer func() { _ = provider.Shutdown(context.Background()) }() // which waits for it to wake up
				hc := outbound()
				defer hc.CloseIdleConnections()
				hc.Transport.(*http.Transport).DialContext = impatiently(network.Dial)

				req, _ := http.NewRequestWithContext(t.Context(), http.MethodPut, "http://provider.test", io.LimitReader(slowly{tc.sending}, pieces*piece))
				res, err := hc.Do(req)
				var got int64
				if err == nil {
					got, _ = io.CopyN(io.Discard, res.Body, piece)
					time.Sleep(tc.reading)
					var rest int64
					rest, err = io.Copy(io.Discard, res.Body)
					got += rest
					_ = res.Body.Close()
				}
				if tc.over != (err != nil) || !tc.over && got != pieces*piece {
					t.Errorf("%d bytes of %d, %v", got, pieces*piece, err)
				}
			})
		})
	}
}

// The same with a socket. An upload that a provider stops taking must not hold
// its memory for as long as its sender stays. Nor may the uploads after it wait
// behind it, which they would on a connection that they shared.
func TestAProviderThatStopsTaking(t *testing.T) {
	shorten(t, &takenWithin, 200*time.Millisecond)
	leave := make(chan struct{})
	provider := httptest.NewUnstartedServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/stuck" {
			<-leave
		}
		_, _ = io.Copy(io.Discard, r.Body)
	}))
	provider.EnableHTTP2 = true // as most providers have it
	provider.StartTLS()
	defer provider.Close()
	defer close(leave)
	hc := outbound()
	defer hc.CloseIdleConnections()
	hc.Transport.(*http.Transport).TLSClientConfig = provider.Client().Transport.(*http.Transport).TLSClientConfig.Clone()

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	put := func(path string, body io.Reader) error {
		req, _ := http.NewRequestWithContext(ctx, http.MethodPut, provider.URL+path, body)
		res, err := hc.Do(req)
		if err == nil {
			_ = res.Body.Close()
		}
		return err
	}
	if err := put("/stuck", slowly{}); err == nil || ctx.Err() != nil {
		t.Errorf("the upload that it stopped taking: %v", err)
	}
	if err := put("/", io.LimitReader(slowly{}, 1<<20)); err != nil {
		t.Errorf("the next one: %v", err)
	}
}

// timeless is a connection that takes no deadline. Any use of it would panic.
type timeless struct{ net.Conn }

func (timeless) SetReadDeadline(time.Time) error  { return os.ErrNoDeadline }
func (timeless) SetWriteDeadline(time.Time) error { return os.ErrNoDeadline }

func TestNothingIsSentOrAwaitedWithoutALimit(t *testing.T) {
	c := impatient{timeless{}}
	for what, call := range map[string]func([]byte) (int, error){"Read": c.Read, "Write": c.Write} {
		if n, err := call([]byte("x")); n != 0 || !errors.Is(err, os.ErrNoDeadline) {
			t.Errorf("%s: %d bytes, %v", what, n, err)
		}
	}
}

// A server's calls all go to one or two addresses. Go would keep two
// connections to each and open the others anew, TLS and all.
func TestConnectionsToAProviderAreKept(t *testing.T) {
	const many = 20
	var opened atomic.Int64
	var together sync.WaitGroup // so that each request needs a connection of its own
	provider := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		together.Done()
		together.Wait()
	}))
	provider.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			opened.Add(1)
		}
	}
	provider.Start()
	defer provider.Close()
	hc := outbound()
	defer hc.CloseIdleConnections()
	for range 2 {
		together.Add(many)
		var calls sync.WaitGroup
		for range many {
			calls.Go(func() {
				res, err := hc.Get(provider.URL)
				if err != nil {
					t.Error(err)
					return
				}
				_ = res.Body.Close()
			})
		}
		calls.Wait()
	}
	if n := opened.Load(); n != many {
		t.Errorf("%d connections were opened for %d calls at a time, twice", n, many)
	}
}
