// Package httpapi serves storelet over HTTP. It turns requests into calls on
// the use cases and their answers into responses, and decides nothing itself.
// The contract is api/openapi.yaml.
package httpapi

import (
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/IbiliAze/storelet/api"
	"github.com/IbiliAze/storelet/internal/app"
	"github.com/IbiliAze/storelet/internal/ports"
)

// Deps is what the API needs.
type Deps struct {
	Service *app.Service
	Keys    app.Keyring
	IDs     ports.IDs
	Log     *slog.Logger
	// CORSOrigins are the sites whose pages may send signed uploads here and
	// read files, or "*" for any.
	CORSOrigins []string
	// StallTimeout is how long a transfer may stand still. A slow one that
	// keeps moving is never cut off.
	StallTimeout time.Duration
}

// API is storelet's HTTP handler.
type API struct {
	Deps
	mux      *http.ServeMux
	draining atomic.Bool
}

type handler func(a *API, w http.ResponseWriter, r *http.Request) error

// signIn says what a route does about API keys.
type signIn bool

const (
	withKey signIn = true  // an API key is read, and checked if there is one
	noKey   signIn = false // the address is its own permission, or needs none
)

var routes = map[string]struct {
	signIn signIn
	handle handler
}{
	"GET /v1/buckets/{bucket}/objects":             {withKey, (*API).list},
	"PUT /v1/buckets/{bucket}/objects/{key...}":    {withKey, (*API).put},
	"GET /v1/buckets/{bucket}/objects/{key...}":    {withKey, (*API).get},
	"DELETE /v1/buckets/{bucket}/objects/{key...}": {withKey, (*API).delete},
	"POST /v1/buckets/{bucket}/uploads":            {withKey, (*API).startUpload},
	"POST /v1/uploads/complete":                    {withKey, (*API).completeUpload},
	"POST /v1/buckets/{bucket}/links":              {withKey, (*API).createLink},
	"GET /v1/transfers/{token}":                    {noKey, (*API).followLink},
	"PUT /v1/transfers/{token}":                    {noKey, (*API).receiveTransfer},
	"GET /v1/openapi.yaml":                         {noKey, (*API).openapi},
	"GET /healthz":                                 {noKey, (*API).healthz},
	"GET /readyz":                                  {noKey, (*API).readyz},
}

// Routes lists what is served, sorted, for the test that compares it with the
// contract.
func Routes() []string {
	var list []string
	for pattern := range routes {
		list = append(list, pattern)
	}
	slices.Sort(list)
	return list
}

// New builds the handler.
func New(d Deps) *API {
	a := &API{Deps: d, mux: http.NewServeMux()}
	for pattern, route := range routes {
		a.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if route.signIn == withKey {
				ctx, err := a.signIn(r)
				if err != nil {
					a.fail(w, r, err)
					return
				}
				r = r.WithContext(ctx)
			}
			if err := route.handle(a, w, r); err != nil {
				a.fail(w, r, err)
			}
		})
	}
	return a
}

// Drain makes /readyz answer 503, so that a load balancer stops sending work
// before the server stops taking it.
func (a *API) Drain() { a.draining.Store(true) }

// Route names the pattern a request matches, such as "GET /v1/transfers/{token}",
// or "" for none. Unlike the request's own address, it is safe to write down.
func (a *API) Route(r *http.Request) string {
	_, pattern := a.mux.Handler(r)
	return pattern
}

func (a *API) dispatch(w http.ResponseWriter, r *http.Request) {
	if a.cors(w, r) {
		return
	}
	// Keys are refused and never tidied up, so the mux must not get to redirect
	// "a//b" to "a/b" first.
	if untidy(r.URL.Path) {
		a.fail(w, r, errUntidyPath)
		return
	}
	h, pattern := a.mux.Handler(r)
	if pattern == "" {
		// The mux knows whether another method would do; ask it, and answer in
		// our own words.
		probe := &silent{header: http.Header{}}
		h.ServeHTTP(probe, r)
		if probe.status == http.StatusMethodNotAllowed {
			w.Header().Set("Allow", probe.header.Get("Allow"))
			a.fail(w, r, errMethod)
			return
		}
		a.fail(w, r, errNoRoute)
		return
	}
	a.mux.ServeHTTP(w, r)
}

func untidy(path string) bool {
	if strings.Contains(path, "//") {
		return true
	}
	for part := range strings.SplitSeq(path, "/") {
		if part == "." || part == ".." {
			return true
		}
	}
	return false
}

// silent takes an answer and sends it nowhere.
type silent struct {
	header http.Header
	status int
}

func (s *silent) Header() http.Header         { return s.header }
func (s *silent) Write(p []byte) (int, error) { return len(p), nil }
func (s *silent) WriteHeader(status int)      { s.status = status }

// browserRoutes are what a page on another site has any use for.
func browserRoute(path string) bool {
	return strings.HasPrefix(path, "/v1/transfers/") || strings.HasPrefix(path, "/v1/buckets/") && strings.Contains(path, "/objects/")
}

// cors lets pages on the configured sites use browserRoutes, and reports
// whether the request was only a browser asking first. API keys stay out of
// it: a page holds none.
func (a *API) cors(w http.ResponseWriter, r *http.Request) (answered bool) {
	if len(a.CORSOrigins) == 0 || !browserRoute(r.URL.Path) {
		return false
	}
	h := w.Header()
	if slices.Contains(a.CORSOrigins, "*") {
		h.Set("Access-Control-Allow-Origin", "*")
	} else {
		// Said to everybody: a browser keeps what an <img> fetched, which names no
		// origin, and would hand it to a script on a page that does.
		h.Add("Vary", "Origin")
		origin := r.Header.Get("Origin")
		if !slices.Contains(a.CORSOrigins, origin) {
			return false
		}
		h.Set("Access-Control-Allow-Origin", origin)
	}
	h.Set("Access-Control-Expose-Headers", "ETag, Content-Range, X-Request-Id")
	if r.Method != http.MethodOptions || r.Header.Get("Access-Control-Request-Method") == "" {
		return false
	}
	h.Set("Access-Control-Allow-Methods", "GET, HEAD, PUT")
	h.Set("Access-Control-Allow-Headers", "Content-Type, Range, If-Range, If-None-Match")
	h.Set("Access-Control-Max-Age", "600")
	w.WriteHeader(http.StatusNoContent)
	return true
}

func (a *API) openapi(w http.ResponseWriter, _ *http.Request) error {
	w.Header().Set("Content-Type", "application/yaml")
	_, _ = w.Write(api.OpenAPI)
	return nil
}

func (a *API) healthz(w http.ResponseWriter, _ *http.Request) error {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	return nil
}

func (a *API) readyz(w http.ResponseWriter, _ *http.Request) error {
	if a.draining.Load() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "shutting down"})
		return nil
	}
	return a.healthz(w, nil)
}
