package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"

	"github.com/IbiliAze/storelet/internal/app"
	"github.com/IbiliAze/storelet/internal/domain"
	"github.com/IbiliAze/storelet/internal/ports"
)

// Mistakes that only an HTTP request can have.
var (
	errRequest    = errors.New("invalid request")
	errNoRoute    = errors.New("there is nothing at this address; see /v1/openapi.yaml")
	errMethod     = errors.New("this address does not take this method; see the Allow header")
	errUntidyPath = fmt.Errorf("%w: a path cannot hold empty, . or .. segments", domain.ErrInvalidKey)
	errPanicked   = errors.New("panicked")
)

// statuses maps the code of each failure to its HTTP status.
var statuses = map[string]int{
	"invalid_request":       http.StatusBadRequest,
	"invalid_key":           http.StatusBadRequest,
	"invalid_prefix":        http.StatusBadRequest,
	"invalid_media_type":    http.StatusBadRequest,
	"invalid_expiry":        http.StatusBadRequest,
	"invalid_limit":         http.StatusBadRequest,
	"invalid_cursor":        http.StatusBadRequest,
	"invalid_ticket":        http.StatusBadRequest,
	"empty_file":            http.StatusBadRequest,
	"incomplete_body":       http.StatusBadRequest,
	"size_mismatch":         http.StatusBadRequest,
	"unauthenticated":       http.StatusUnauthorized,
	"forbidden":             http.StatusForbidden,
	"not_found":             http.StatusNotFound,
	"bucket_not_found":      http.StatusNotFound,
	"invalid_link":          http.StatusNotFound,
	"no_such_route":         http.StatusNotFound,
	"method_not_allowed":    http.StatusMethodNotAllowed,
	"upload_missing":        http.StatusConflict,
	"changed":               http.StatusConflict,
	"ticket_expired":        http.StatusGone,
	"link_expired":          http.StatusGone,
	"already_exists":        http.StatusPreconditionFailed,
	"too_large":             http.StatusRequestEntityTooLarge,
	"type_mismatch":         http.StatusUnsupportedMediaType,
	"type_not_allowed":      http.StatusUnsupportedMediaType,
	"range_not_satisfiable": http.StatusRequestedRangeNotSatisfiable,
	"canceled":              499, // the caller left; only the log sees this
	"internal":              http.StatusInternalServerError,
	"backend_unavailable":   http.StatusServiceUnavailable,
	"timeout":               http.StatusGatewayTimeout,
}

// Statuses is the HTTP status of every code.
func Statuses() map[string]int { return maps.Clone(statuses) }

func code(err error) string {
	switch {
	case errors.Is(err, errRequest):
		return "invalid_request"
	case errors.Is(err, errNoRoute):
		return "no_such_route"
	case errors.Is(err, errMethod):
		return "method_not_allowed"
	}
	return app.Code(err)
}

// problem is an RFC 9457 problem document.
type problem struct {
	Title     string `json:"title"`
	Status    int    `json:"status"`
	Code      string `json:"code"`
	Detail    string `json:"detail"`
	RequestID string `json:"request_id"`
}

// fail answers with a problem. What went wrong on storelet's side of the line
// goes to the log and not to the caller.
func (a *API) fail(w http.ResponseWriter, r *http.Request, err error) {
	c := code(err)
	p := problem{Status: statuses[c], Code: c, Detail: err.Error(), RequestID: ports.RequestID(r.Context())}
	p.Title = http.StatusText(p.Status)
	if p.Status >= 499 {
		level := slog.LevelError
		if c == "canceled" {
			level = slog.LevelInfo // somebody closed a tab, and nobody need be woken for it
		}
		a.Log.Log(r.Context(), level, "request failed", "request_id", p.RequestID, "code", c, "error", err)
		p.Detail = "Nothing is wrong with the request. Try again, and quote the request id if it goes on."
	}
	if p.Status == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", `Bearer realm="storelet"`)
	}
	w.Header().Set("Content-Type", "application/problem+json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(p.Status)
	_ = json.NewEncoder(w).Encode(p)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
