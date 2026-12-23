package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"time"

	"github.com/IbiliAze/storelet/internal/app"
)

// maxJSON is far more than any request here needs: a ticket is the longest
// thing in one.
const maxJSON = 64 << 10

func readJSON(w http.ResponseWriter, r *http.Request, into any) error {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxJSON))
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		return fmt.Errorf("%w: the body must be one JSON object as the contract describes: %w", errRequest, err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return fmt.Errorf("%w: there is more after the JSON object", errRequest)
	}
	return nil
}

// lifetime reads expires_in. Leaving it out means the default, which the use
// cases know as zero; zero itself is a mistake. What is too long differs, so a
// use case refuses that itself, and says what its limit is.
func lifetime(seconds *int64) (time.Duration, error) {
	const longest = int64(math.MaxInt64 / time.Second) // past every limit, and it does not run over
	switch {
	case seconds == nil:
		return 0, nil
	case *seconds <= 0:
		return 0, fmt.Errorf("%w: expires_in is in seconds, from 1", app.ErrInvalidExpiry)
	}
	return time.Duration(min(*seconds, longest)) * time.Second, nil
}

func (a *API) startUpload(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Key         string `json:"key"`
		ContentType string `json:"content_type"`
		Size        int64  `json:"size"`
		OnlyIfNew   bool   `json:"only_if_new"`
		ExpiresIn   *int64 `json:"expires_in"`
	}
	if err := readJSON(w, r, &in); err != nil {
		return err
	}
	ttl, err := lifetime(in.ExpiresIn)
	if err != nil {
		return err
	}
	up, err := a.Service.StartUpload(r.Context(), app.StartUploadInput{
		Bucket: r.PathValue("bucket"), Key: in.Key, MediaType: in.ContentType, Size: in.Size, OnlyIfNew: in.OnlyIfNew, ExpiresIn: ttl,
	})
	if err != nil {
		return err
	}
	type request struct {
		Method    string            `json:"method"`
		URL       string            `json:"url"`
		Headers   map[string]string `json:"headers,omitempty"`
		Fields    map[string]string `json:"fields,omitempty"`
		FileField string            `json:"file_field,omitempty"`
	}
	writeJSON(w, http.StatusCreated, struct {
		Request   request   `json:"request"`
		Ticket    string    `json:"ticket"`
		ExpiresAt time.Time `json:"expires_at"`
	}{request(up.Request), up.Ticket, up.ExpiresAt.UTC()})
	return nil
}

func (a *API) completeUpload(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Ticket string `json:"ticket"`
	}
	if err := readJSON(w, r, &in); err != nil {
		return err
	}
	o, err := a.Service.CompleteUpload(r.Context(), in.Ticket)
	if err != nil {
		return err
	}
	writeObject(w, o)
	return nil
}

func (a *API) createLink(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Key       string `json:"key"`
		ExpiresIn *int64 `json:"expires_in"`
	}
	if err := readJSON(w, r, &in); err != nil {
		return err
	}
	ttl, err := lifetime(in.ExpiresIn)
	if err != nil {
		return err
	}
	link, err := a.Service.CreateLink(r.Context(), app.CreateLinkInput{Bucket: r.PathValue("bucket"), Key: in.Key, ExpiresIn: ttl})
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusCreated, struct {
		URL       string    `json:"url"`
		ExpiresAt time.Time `json:"expires_at,omitzero"`
	}{link.URL, link.ExpiresAt.UTC()})
	return nil
}

func (a *API) followLink(w http.ResponseWriter, r *http.Request) error {
	res, err := a.Service.FollowLink(r.Context(), app.FollowLinkInput{
		Token: r.PathValue("token"), Describe: r.Method == http.MethodHead,
		Range: r.Header.Get("Range"), IfRange: r.Header.Get("If-Range"), IfNoneMatch: r.Header.Get("If-None-Match"),
	})
	return a.sendFile(w, r, res, err)
}

func (a *API) receiveTransfer(w http.ResponseWriter, r *http.Request) error {
	err := a.Service.ReceiveTransfer(r.Context(), app.TransferInput{
		Token: r.PathValue("token"), Body: r.Body, Size: r.ContentLength, MediaType: r.Header.Get("Content-Type"),
	})
	if err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}
