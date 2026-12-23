package cloudinary_test

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

const (
	cloud     = "demo"
	apiKey    = "1234567890"
	apiSecret = "the-api-secret"
)

// fake is as much of Cloudinary as storelet uses. It holds callers to what the
// reference says: signatures, their one hour, names, the size of parts.
//
// The reference is silent on some things that storelet needs, and here the fake
// does what storelet assumes. A run against a real account is what would prove
// them: `explicit` leaves a file's version alone (in the reference's own sample
// it does), a name that is not there is a 404, and a taken name stops a `rename`
// with "already exists".
//
// Where storelet does not need to know, the fake can do either, such as take the
// tags from a file that replaces another. And it takes a signature for whatever
// it is sent with, because what the reference says is signed does not name the
// call.
type fake struct {
	t      *testing.T
	url    string
	ranges bool                // whether downloads heed Range
	ages   bool                // whether a rename makes a new version
	clears bool                // whether a file that takes another's place loses its tags
	before func(*http.Request) // runs as each request comes in
	after  func(*http.Request) // and as each is answered

	mu       sync.Mutex
	files    map[string]file          // by "<resource type>/<type>/<public id>"
	parts    map[string]*bytes.Buffer // uploads under way
	assets   int                      // how many there have been
	requests []string
}

type file struct {
	asset   string // the same for as long as the file is there, whatever its name
	id      string
	data    []byte
	tags    []string
	version int64
	format  string
}

func newFake(t *testing.T) *fake {
	t.Helper()
	f := &fake{t: t, ranges: true, before: func(*http.Request) {}, after: func(*http.Request) {}, files: map[string]file{}, parts: map[string]*bytes.Buffer{}}
	server := httptest.NewServer(f)
	t.Cleanup(server.Close)
	f.url = server.URL
	return f
}

func (f *fake) plant(shelf, id string, data []byte, format string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.files[shelf+"/"+id] = file{asset: f.asset(), id: id, data: data, version: time.Now().Unix(), format: format}
}

func (f *fake) asset() string {
	f.assets++
	return fmt.Sprintf("%032x", f.assets)
}

// at is what is in a place, or nil.
func (f *fake) at(shelf, id string) []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.files[shelf+"/"+id].data
}

func answer(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func refuse(w http.ResponseWriter, status int, format string, args ...any) {
	answer(w, status, map[string]any{"error": map[string]any{"message": fmt.Sprintf(format, args...)}})
}

func (x file) describe(resourceType, kind string) map[string]any {
	d := map[string]any{
		"asset_id": x.asset, "public_id": x.id, "version": x.version, "resource_type": resourceType, "type": kind,
		"created_at": time.Unix(x.version, 0).UTC().Format(time.RFC3339), "bytes": len(x.data), "tags": append([]string{}, x.tags...),
	}
	if x.format != "" {
		d["format"] = x.format
	}
	return d
}

// checkSignature works the signature out again, from the reference: every
// parameter but four, sorted, joined with & and followed by the secret.
func checkSignature(params url.Values) error {
	var line []string
	for _, name := range slices.Sorted(maps.Keys(params)) {
		switch name {
		case "file", "cloud_name", "resource_type", "api_key", "signature":
		default:
			line = append(line, name+"="+strings.ReplaceAll(params.Get(name), "&", "%26"))
		}
	}
	sum := sha256.Sum256([]byte(strings.Join(line, "&") + apiSecret))
	at, err := strconv.ParseInt(params.Get("timestamp"), 10, 64)
	switch {
	case params.Get("api_key") != apiKey:
		return fmt.Errorf("Invalid api_key %s", params.Get("api_key"))
	case params.Get("signature") != hex.EncodeToString(sum[:]):
		return fmt.Errorf("Invalid Signature %s. String to sign - '%s'.", params.Get("signature"), strings.Join(line, "&"))
	case err != nil || time.Since(time.Unix(at, 0)) > time.Hour:
		return fmt.Errorf("Stale request - reported time is %s which is more than 1 hour ago", params.Get("timestamp"))
	}
	return nil
}

func validName(id string) bool {
	return id != "" && !strings.ContainsAny(id, `?&#\%<>+`) && strings.Trim(id, " /") == id && utf8.RuneCountInString(id) <= 255
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.before(r)
	f.serve(w, r)
	f.after(r)
}

func (f *fake) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, r.Method+" "+r.URL.Path)
	path := strings.Split(strings.TrimPrefix(r.URL.Path, "/v1_1/"+cloud+"/"), "/")
	if len(path) == 3 && path[0] == "resources" && r.Method == http.MethodGet {
		f.list(w, r, path[1], path[2])
		return
	}
	if len(path) != 2 {
		refuse(w, http.StatusNotFound, "Invalid path %s", r.URL.Path)
		return
	}
	params := r.URL.Query()
	if r.Method == http.MethodPost {
		if err := r.ParseMultipartForm(64 << 20); err != nil {
			refuse(w, http.StatusBadRequest, "%v", err)
			return
		}
		params = url.Values(r.MultipartForm.Value)
	}
	if err := checkSignature(params); err != nil {
		refuse(w, http.StatusUnauthorized, "%v", err)
		return
	}
	resourceType, kind := path[0], cmp.Or(params.Get("type"), "upload")
	shelf := resourceType + "/" + kind + "/"
	at := shelf + params.Get("public_id")
	switch r.Method + " " + path[1] {
	case "POST upload":
		f.upload(w, r, params, resourceType, kind)
	case "POST explicit":
		x, ok := f.files[at]
		if !ok {
			refuse(w, http.StatusNotFound, "Resource not found - %s", params.Get("public_id"))
			return
		}
		if params.Has("tags") {
			x.tags = strings.Split(params.Get("tags"), ",")
			f.files[at] = x
		}
		answer(w, http.StatusOK, x.describe(resourceType, kind))
	case "POST destroy":
		result := "not found"
		if _, ok := f.files[at]; ok {
			result = "ok"
		}
		delete(f.files, at)
		answer(w, http.StatusOK, map[string]any{"result": result})
	case "POST rename":
		from, to := params.Get("from_public_id"), params.Get("to_public_id")
		x, ok := f.files[shelf+from]
		_, taken := f.files[shelf+to]
		switch {
		case !ok:
			refuse(w, http.StatusNotFound, "Resource not found - %s", from)
		case !validName(to):
			refuse(w, http.StatusBadRequest, "to_public_id (%s) is invalid", to)
		case taken && params.Get("overwrite") != "true":
			refuse(w, http.StatusBadRequest, "to_public_id (%s) already exists", to)
		default:
			delete(f.files, shelf+from)
			x.id = to
			if f.ages {
				x.version++
			}
			if f.clears && taken {
				x.tags = nil
			}
			f.files[shelf+to] = x
			answer(w, http.StatusOK, x.describe(resourceType, kind))
		}
	case "GET download":
		f.download(w, r, params, resourceType, at)
	default:
		refuse(w, http.StatusNotFound, "Invalid method %s", path[1])
	}
}

func (f *fake) upload(w http.ResponseWriter, r *http.Request, params url.Values, resourceType, kind string) {
	in, _, err := r.FormFile("file")
	if err != nil {
		refuse(w, http.StatusBadRequest, "Missing required parameter - file")
		return
	}
	data, err := io.ReadAll(in)
	if err != nil {
		refuse(w, http.StatusBadRequest, "%v", err)
		return
	}
	if id := r.Header.Get("X-Unique-Upload-Id"); id != "" {
		var start, end, total int64
		if _, err := fmt.Sscanf(r.Header.Get("Content-Range"), "bytes %d-%d/%d", &start, &end, &total); err != nil {
			refuse(w, http.StatusBadRequest, "Invalid Content-Range: %v", err)
			return
		}
		so := f.parts[id]
		if so == nil {
			so = &bytes.Buffer{}
			f.parts[id] = so
		}
		last := total == end+1
		switch {
		case int64(so.Len()) != start || end-start+1 != int64(len(data)):
			refuse(w, http.StatusBadRequest, "Invalid Content-Range: %d arrived, and then %s with %d bytes", so.Len(), r.Header.Get("Content-Range"), len(data))
			return
		case !last && len(data) <= 5_000_000:
			refuse(w, http.StatusBadRequest, "All parts except EOF-chunk must be larger than 5mb")
			return
		}
		so.Write(data)
		if !last {
			answer(w, http.StatusOK, map[string]any{"done": false})
			return
		}
		data = so.Bytes()
		delete(f.parts, id)
	} else if len(data) > 100_000_000 {
		refuse(w, http.StatusRequestEntityTooLarge, "File size too large")
		return
	}

	id := params.Get("public_id")
	at := resourceType + "/" + kind + "/" + id
	switch x, taken := f.files[at]; {
	case !validName(id):
		refuse(w, http.StatusBadRequest, "public_id (%s) is invalid", id)
	case len(data) == 0:
		refuse(w, http.StatusBadRequest, "Empty file")
	case taken && params.Get("overwrite") == "false":
		d := x.describe(resourceType, kind)
		d["existing"] = true
		answer(w, http.StatusOK, d)
	default:
		if !taken {
			x.asset = f.asset()
		}
		x = file{asset: x.asset, id: id, data: data, version: time.Now().Unix()}
		if params.Get("tags") != "" {
			x.tags = strings.Split(params.Get("tags"), ",")
		}
		f.files[at] = x
		answer(w, http.StatusOK, x.describe(resourceType, kind))
	}
}

func (f *fake) list(w http.ResponseWriter, r *http.Request, resourceType, kind string) {
	if key, secret, _ := r.BasicAuth(); key != apiKey || secret != apiSecret {
		refuse(w, http.StatusUnauthorized, "Invalid credentials")
		return
	}
	q := r.URL.Query()
	most, err := strconv.Atoi(q.Get("max_results"))
	if err != nil || most < 1 || most > 500 {
		refuse(w, http.StatusBadRequest, "Invalid value %s for parameter max_results", q.Get("max_results"))
		return
	}
	shelf := resourceType + "/" + kind + "/"
	after, ok := strings.CutPrefix(q.Get("next_cursor"), "after:")
	if !ok && q.Get("next_cursor") != "" {
		refuse(w, http.StatusBadRequest, "Invalid value for parameter next_cursor")
		return
	}
	found := []map[string]any{}
	next := ""
	for _, at := range slices.Sorted(maps.Keys(f.files)) {
		id, here := strings.CutPrefix(at, shelf)
		if !here || !strings.HasPrefix(id, q.Get("prefix")) || ok && id <= after {
			continue
		}
		if len(found) == most {
			next = "after:" + found[most-1]["public_id"].(string)
			break
		}
		d := f.files[at].describe(resourceType, kind)
		delete(d, "tags") // they were not asked for
		found = append(found, d)
	}
	out := map[string]any{"resources": found}
	if next != "" {
		out["next_cursor"] = next
	}
	answer(w, http.StatusOK, out)
}

func (f *fake) download(w http.ResponseWriter, r *http.Request, params url.Values, resourceType, at string) {
	expires, err := strconv.ParseInt(params.Get("expires_at"), 10, 64)
	x, ok := f.files[at]
	switch {
	case err != nil || time.Now().Unix() >= expires:
		refuse(w, http.StatusUnauthorized, "The download link has expired")
	case !ok:
		refuse(w, http.StatusNotFound, "Resource not found - %s", params.Get("public_id"))
	case resourceType != "raw" && params.Get("format") != x.format:
		refuse(w, http.StatusBadRequest, "Invalid format %s", params.Get("format"))
	case f.ranges:
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(x.data))
	default:
		w.Header().Set("Content-Length", strconv.Itoa(len(x.data)))
		_, _ = w.Write(x.data)
	}
}
