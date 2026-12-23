package telemetry_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	colmetricspb "go.opentelemetry.io/proto/slim/otlp/collector/metrics/v1"
	slimcommonpb "go.opentelemetry.io/proto/slim/otlp/common/v1"
	"go.uber.org/goleak"
	"google.golang.org/protobuf/proto"

	"github.com/IbiliAze/storelet/internal/adapters/driven/telemetry"
	"github.com/IbiliAze/storelet/internal/domain"
	"github.com/IbiliAze/storelet/internal/ports"
	"github.com/IbiliAze/storelet/internal/testkit"
	"github.com/IbiliAze/storelet/test/conformance"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

// collector is what storelet sends its telemetry to. It keeps the raw bodies,
// in which every name and value can be read as plain text.
type collector struct {
	url string

	mu   sync.Mutex
	sent map[string]string
}

func newCollector(t *testing.T) *collector {
	t.Helper()
	c := &collector{sent: map[string]string{}}
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		c.mu.Lock()
		defer c.mu.Unlock()
		c.sent[r.URL.Path] += string(body)
	}))
	t.Cleanup(server.Close)
	c.url = server.URL
	return c
}

func (c *collector) got(path string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sent[path]
}

// span is what was told of one request or one call.
type span struct {
	name, kind, status, message string
	attrs                       string
}

// spans reads back every span that was sent. Messages of this format that
// follow each other are one longer message.
func (c *collector) spans(t *testing.T) []span {
	t.Helper()
	var sent coltracepb.ExportTraceServiceRequest
	if err := proto.Unmarshal([]byte(c.got("/v1/traces")), &sent); err != nil {
		t.Fatal(err)
	}
	var out []span
	for _, r := range sent.GetResourceSpans() {
		for _, s := range r.GetScopeSpans() {
			for _, sp := range s.GetSpans() {
				attrs := map[string]string{}
				for _, a := range sp.GetAttributes() {
					attrs[a.GetKey()] = a.GetValue().GetStringValue()
					if n, ok := a.GetValue().GetValue().(*commonpb.AnyValue_IntValue); ok {
						attrs[a.GetKey()] = strconv.FormatInt(n.IntValue, 10)
					}
				}
				out = append(out, span{
					strings.TrimSpace(sp.GetName()), strings.TrimPrefix(sp.GetKind().String(), "SPAN_KIND_"),
					strings.TrimPrefix(sp.GetStatus().GetCode().String(), "STATUS_CODE_"), sp.GetStatus().GetMessage(), text(attrs),
				})
			}
		}
	}
	return out
}

// counted reads back what a metric counted: how often, for each set of
// attributes.
func (c *collector) counted(t *testing.T, metric string) map[string]uint64 {
	t.Helper()
	var sent colmetricspb.ExportMetricsServiceRequest
	if err := proto.Unmarshal([]byte(c.got("/v1/metrics")), &sent); err != nil {
		t.Fatal(err)
	}
	out := map[string]uint64{}
	for _, r := range sent.GetResourceMetrics() {
		for _, s := range r.GetScopeMetrics() {
			for _, m := range s.GetMetrics() {
				if m.GetName() != metric {
					continue
				}
				if m.GetUnit() != "s" {
					t.Errorf("%s is in %q", metric, m.GetUnit())
				}
				for _, p := range m.GetHistogram().GetDataPoints() {
					attrs := map[string]string{}
					for _, a := range p.GetAttributes() {
						attrs[a.GetKey()] = a.GetValue().GetStringValue()
						if n, ok := a.GetValue().GetValue().(*slimcommonpb.AnyValue_IntValue); ok {
							attrs[a.GetKey()] = strconv.FormatInt(n.IntValue, 10)
						}
					}
					out[text(attrs)] += p.GetCount()
				}
			}
		}
	}
	return out
}

func text(attrs map[string]string) string {
	var out []string
	for _, k := range slices.Sorted(maps.Keys(attrs)) {
		out = append(out, k+"="+attrs[k])
	}
	return strings.Join(out, " ")
}

func start(t *testing.T, c *collector) *telemetry.Telemetry {
	t.Helper()
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", c.url)
	tel, err := telemetry.Start(t.Context(), "1.2.3", slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	return tel
}

func stop(t *testing.T, tel *telemetry.Telemetry) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := tel.Stop(ctx); err != nil {
		t.Fatal(err)
	}
}

// connection is a writer whose deadlines can be set, as a real one's can.
type connection struct{ *httptest.ResponseRecorder }

func (connection) SetWriteDeadline(time.Time) error { return nil }

func pattern(*http.Request) string { return "GET /v1/transfers/{token}" }

func TestRequests(t *testing.T) {
	c := newCollector(t)
	tel := start(t, c)
	var log bytes.Buffer
	logger := slog.New(tel.Log(slog.NewJSONHandler(&log, nil))).With("app", "storelet").WithGroup("g")
	h := tel.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		logger.InfoContext(r.Context(), "hello")
		if err := http.NewResponseController(w).SetWriteDeadline(time.Now()); err != nil {
			t.Error("deadlines no longer reach the connection:", err)
		}
		if r.Method == "BREW" {
			w.WriteHeader(http.StatusTeapot)
			w.WriteHeader(http.StatusOK) // too late, and not what was answered
		}
		_, _ = io.WriteString(w, "ok")
	}), pattern)

	r := httptest.NewRequest(http.MethodGet, "/v1/transfers/the-secret-token?cursor=the-secret-cursor", nil)
	r.Header.Set("traceparent", "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01")
	r.Header.Set("Authorization", "Bearer the-secret-key")
	h.ServeHTTP(connection{httptest.NewRecorder()}, r)
	brew := httptest.NewRequest("BREW", "https://media.example.com/", nil)
	h.ServeHTTP(connection{httptest.NewRecorder()}, brew)
	stop(t, tel)

	traces, metrics := c.got("/v1/traces"), c.got("/v1/metrics")
	for _, want := range []string{"GET /v1/transfers/{token}", "http.response.status_code", "service.name", "storelet", "1.2.3", "https", "\x0a\xf7\x65\x19\x16\xcd\x43\xdd"} {
		if !strings.Contains(traces, want) {
			t.Errorf("no %q in the traces", want)
		}
	}
	for _, want := range []string{"http.server.request.duration", "/v1/transfers/{token}", "_OTHER"} {
		if !strings.Contains(metrics, want) {
			t.Errorf("no %q in the metrics", want)
		}
	}
	// A link is a permission, and so is a key. Neither may leave with a trace.
	for _, secret := range []string{"the-secret", "BREW"} {
		if strings.Contains(traces+metrics, secret) {
			t.Errorf("%q was sent to the collector", secret)
		}
	}
	if !strings.Contains(log.String(), `"app":"storelet","g":{"trace_id":"0af7651916cd43dd8448eb211c80319c"`) {
		t.Errorf("log = %s", log.String())
	}
}

// The whole of what is told of a request: anything more would be a leak, and
// what the caller got must be what the collector hears of.
func TestWhatIsToldOfARequest(t *testing.T) {
	status := func(code int) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }
	}
	const route = "GET /v1/things/{thing}"
	for name, tc := range map[string]struct {
		target, route string
		answer        http.HandlerFunc
		got           int
		want          span
	}{
		"a file": {
			"http://a.test/v1/things/secret", route, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") }, 200,
			span{route, "SERVER", "UNSET", "", "http.request.method=GET http.response.status_code=200 http.route=/v1/things/{thing} url.scheme=http"},
		},
		"over TLS": {
			"https://a.test/v1/things/secret", route, status(204), 204,
			span{route, "SERVER", "UNSET", "", "http.request.method=GET http.response.status_code=204 http.route=/v1/things/{thing} url.scheme=https"},
		},
		"no such route": {
			"http://a.test/secret", "", status(404), 404,
			span{"GET", "SERVER", "UNSET", "", "http.request.method=GET http.response.status_code=404 url.scheme=http"},
		},
		"a second status comes too late": {
			"http://a.test/v1/things/secret", route, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNotFound)
				w.WriteHeader(http.StatusOK)
			}, 404,
			span{route, "SERVER", "UNSET", "", "http.request.method=GET http.response.status_code=404 http.route=/v1/things/{thing} url.scheme=http"},
		},
		"the last that is the caller's own fault": {
			"http://a.test/v1/things/secret", route, status(499), 499,
			span{route, "SERVER", "UNSET", "", "http.request.method=GET http.response.status_code=499 http.route=/v1/things/{thing} url.scheme=http"},
		},
		"the first that is storelet's": {
			"http://a.test/v1/things/secret", route, status(500), 500,
			span{route, "SERVER", "ERROR", "500", "error.type=500 http.request.method=GET http.response.status_code=500 http.route=/v1/things/{thing} url.scheme=http"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newCollector(t)
			tel := start(t, c)
			w := httptest.NewRecorder()
			tel.Handler(tc.answer, func(*http.Request) string { return tc.route }).ServeHTTP(w, httptest.NewRequest(http.MethodGet, tc.target, nil))
			stop(t, tel)
			if w.Code != tc.got {
				t.Errorf("the caller got %d, want %d", w.Code, tc.got)
			}
			if got := c.spans(t); !slices.Equal(got, []span{tc.want}) {
				t.Errorf("spans:\n got %+v\nwant %+v", got, tc.want)
			}
			if got := c.counted(t, "http.server.request.duration"); !maps.Equal(got, map[string]uint64{tc.want.attrs: 1}) {
				t.Errorf("counted:\n got %v\nwant %v", got, tc.want.attrs)
			}
		})
	}
}

func TestAPanicIsStillRecorded(t *testing.T) {
	c := newCollector(t)
	tel := start(t, c)
	h := tel.Handler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }), pattern)
	func() {
		defer func() {
			if p := recover(); p != http.ErrAbortHandler { //nolint:errorlint // the very value
				t.Errorf("recovered %v", p)
			}
		}()
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	}()
	stop(t, tel)
	want := span{"GET /v1/transfers/{token}", "SERVER", "ERROR", "aborted", "error.type=aborted http.request.method=GET http.route=/v1/transfers/{token} url.scheme=http"}
	if got := c.spans(t); !slices.Equal(got, []span{want}) {
		t.Errorf("spans:\n got %+v\nwant %+v", got, want)
	}
	if got := c.counted(t, "http.server.request.duration"); !maps.Equal(got, map[string]uint64{want.attrs: 1}) {
		t.Errorf("counted %v, want %v", got, want.attrs)
	}
}

// The same for a call to a backend. A file's name, and the provider's own
// words, stay here.
func TestWhatIsToldOfABackend(t *testing.T) {
	for want, err := range map[string]error{
		"ok":                  nil,
		"not_found":           fmt.Errorf("%w: secret", ports.ErrNotFound),
		"canceled":            context.Canceled,
		"backend_unavailable": fmt.Errorf("%w: secret", ports.ErrUnavailable),
		"timeout":             context.DeadlineExceeded,
		"internal":            errors.New("secret"),
	} {
		t.Run(want, func(t *testing.T) {
			c := newCollector(t)
			tel := start(t, c)
			m := testkit.NewMemory(testkit.NewClock())
			m.Before = func(string, domain.Path) error { return err }
			if got := tel.Backend("main", m).Delete(t.Context(), domain.RawPath("secret.png")); !errors.Is(got, err) {
				t.Errorf("err = %v, want %v", got, err)
			}
			stop(t, tel)
			told := span{"delete main", "CLIENT", "UNSET", "", "storelet.backend=main storelet.operation=delete storelet.outcome=" + want}
			if slices.Contains([]string{"backend_unavailable", "timeout", "internal"}, want) {
				told.status, told.message = "ERROR", want
			}
			if got := c.spans(t); !slices.Equal(got, []span{told}) {
				t.Errorf("spans:\n got %+v\nwant %+v", got, told)
			}
			if got := c.counted(t, "storelet.backend.duration"); !maps.Equal(got, map[string]uint64{told.attrs: 1}) {
				t.Errorf("counted %v, want %v", got, told.attrs)
			}
			if strings.Contains(c.got("/v1/traces")+c.got("/v1/metrics"), "secret") {
				t.Error("a file's name, or a provider's own words, were sent")
			}
		})
	}
}

// Another handler may hold the same line, so it must not be written on.
func TestALineOfTheLogIsNotWrittenOn(t *testing.T) {
	tel := start(t, newCollector(t))
	defer stop(t, tel)
	var log bytes.Buffer
	h := tel.Log(slog.NewJSONHandler(&log, nil))
	served := tel.Handler(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		line := slog.NewRecord(time.Now(), slog.LevelInfo, "hello", 0)
		for i := range 20 { // some of these lengths leave room at the end of the list
			line.Add(strconv.Itoa(i), i)
			for range 2 {
				if err := h.Handle(r.Context(), line); err != nil {
					t.Error(err)
				}
			}
		}
	}), pattern)
	served.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	if got := log.String(); strings.Contains(got, "!BUG") || strings.Count(got, `"trace_id"`) != 40 {
		t.Errorf("log = %s", got)
	}
}

// A backend that is watched is still a backend, in every way.
func TestAWatchedBackendConforms(t *testing.T) {
	tel := start(t, newCollector(t))
	defer stop(t, tel)
	m := testkit.NewMemory(testkit.NewClock())
	conformance.Run(t, conformance.Subject{
		Backend: tel.Backend("main", m), Now: m.Clock.Now,
		Plant: func(_ *testing.T, path string, data []byte, mediaType string) { m.Set(path, data, mediaType) },
		Send: func(_ *testing.T, req domain.SignedRequest, data []byte) int {
			m.Upload(req, data)
			return http.StatusOK
		},
	})
}

type plain struct{ ports.Backend }

func TestOnlyWhatCanRedirectSaysSo(t *testing.T) {
	tel := start(t, newCollector(t))
	defer stop(t, tel)
	if _, ok := tel.Backend("disk", plain{testkit.NewMemory(testkit.NewClock())}).(ports.Redirector); ok {
		t.Error("a backend with no links of its own now claims to have them")
	}
	if _, ok := tel.Backend("main", testkit.NewMemory(testkit.NewClock())).(ports.Redirector); !ok {
		t.Error("a backend with links of its own has lost them")
	}
}

func TestOffUnlessItIsToldWhere(t *testing.T) {
	const at = "http://127.0.0.1:1"
	for name, env := range map[string]map[string]string{
		"nothing is set":                {"OTEL_EXPORTER_OTLP_ENDPOINT": "", "OTEL_SERVICE_NAME": "x"},
		"a way to send, and no address": {"OTEL_EXPORTER_OTLP_PROTOCOL": "grpc"},
		"switched off":                  {"OTEL_EXPORTER_OTLP_ENDPOINT": at, "OTEL_SDK_DISABLED": "true"},
		"switched off, in capitals":     {"OTEL_EXPORTER_OTLP_ENDPOINT": at, "OTEL_SDK_DISABLED": "TRUE"},
		"switched off, with mistakes":   {"OTEL_EXPORTER_OTLP_ENDPOINT": "nonsense", "OTEL_SDK_DISABLED": "true"},
	} {
		t.Run(name, func(t *testing.T) {
			for k, v := range env {
				t.Setenv(k, v)
			}
			tel, err := telemetry.Start(t.Context(), "1", slog.New(slog.DiscardHandler))
			if tel != nil || err != nil {
				t.Fatalf("%v, %v", tel, err)
			}
			// Everything still works, and is handed back as it was.
			m, log := testkit.NewMemory(testkit.NewClock()), slog.DiscardHandler
			if tel.Backend("main", m) != ports.Backend(m) || tel.Log(log) != log || tel.Handler(http.NotFoundHandler(), nil) == nil || tel.Stop(t.Context()) != nil {
				t.Error("something was wrapped")
			}
		})
	}
}

// Some collectors take traces and nothing else.
func TestOneSignalAlone(t *testing.T) {
	for signal, path := range map[string]string{"TRACES": "/v1/traces", "METRICS": "/v1/metrics"} {
		t.Run(signal, func(t *testing.T) {
			c := newCollector(t)
			t.Setenv("OTEL_EXPORTER_OTLP_"+signal+"_ENDPOINT", c.url+path)
			tel, err := telemetry.Start(t.Context(), "1", slog.New(slog.DiscardHandler))
			if err != nil {
				t.Fatal(err)
			}
			tel.Handler(http.NotFoundHandler(), pattern).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
			stop(t, tel)
			if got := slices.Collect(maps.Keys(c.sent)); !slices.Equal(got, []string{path}) {
				t.Errorf("sent to %v", got)
			}
		})
	}
}

func TestOnWhenItIsToldWhere(t *testing.T) {
	for name, env := range map[string]map[string]string{
		"an address with TLS":          {"OTEL_EXPORTER_OTLP_ENDPOINT": "https://127.0.0.1:1"},
		"the one protocol, spelt out":  {"OTEL_EXPORTER_OTLP_ENDPOINT": "http://127.0.0.1:1", "OTEL_EXPORTER_OTLP_PROTOCOL": "http/protobuf"},
		"each signal has its own rule": {"OTEL_EXPORTER_OTLP_ENDPOINT": "http://127.0.0.1:1", "OTEL_EXPORTER_OTLP_PROTOCOL": "grpc", "OTEL_EXPORTER_OTLP_TRACES_PROTOCOL": "http/protobuf", "OTEL_EXPORTER_OTLP_METRICS_PROTOCOL": "http/protobuf"},
	} {
		t.Run(name, func(t *testing.T) {
			for k, v := range env {
				t.Setenv(k, v)
			}
			t.Setenv("OTEL_EXPORTER_OTLP_TIMEOUT", "1")
			tel, err := telemetry.Start(t.Context(), "1", slog.New(slog.DiscardHandler))
			if tel == nil || err != nil {
				t.Fatalf("%v, %v", tel, err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
			defer cancel()
			_ = tel.Stop(ctx) // nobody is there to take it
		})
	}
}

func TestMistakes(t *testing.T) {
	const at = "http://127.0.0.1:1"
	for name, tc := range map[string]struct{ setting, value, want string }{
		"a protocol storelet does not speak": {"OTEL_EXPORTER_OTLP_PROTOCOL", "grpc", "http/protobuf"},
		"and for one signal":                 {"OTEL_EXPORTER_OTLP_TRACES_PROTOCOL", "grpc", "http/protobuf"},
		"JSON, which metrics cannot go as":   {"OTEL_EXPORTER_OTLP_PROTOCOL", "http/json", "http/protobuf"},
		"an address without http":            {"OTEL_EXPORTER_OTLP_ENDPOINT", "localhost:4318", "http://localhost:4318"},
		"an address of another kind":         {"OTEL_EXPORTER_OTLP_ENDPOINT", "ftp://localhost:4318", "http://localhost:4318"},
		"an address with nobody in it":       {"OTEL_EXPORTER_OTLP_ENDPOINT", "http:///v1", "http://localhost:4318"},
		"no address at all":                  {"OTEL_EXPORTER_OTLP_ENDPOINT", "http://[::1", "http://localhost:4318"},
		"and for one signal ":                {"OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", "collector", "http://localhost:4318"},
		"attributes that cannot be read":     {"OTEL_RESOURCE_ATTRIBUTES", "team", "OTEL_RESOURCE_ATTRIBUTES"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", at)
			t.Setenv(tc.setting, tc.value)
			_, err := telemetry.Start(t.Context(), "1", slog.New(slog.DiscardHandler))
			if err == nil || !strings.Contains(err.Error(), tc.setting) || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v", err)
			}
		})
	}
	t.Run("a start that was called off", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", at)
		if _, err := telemetry.Start(ctx, "1", slog.New(slog.DiscardHandler)); !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v", err)
		}
	})
}

// A collector that is down is a line in the log and nothing more.
func TestACollectorThatIsDown(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:1")
	t.Setenv("OTEL_EXPORTER_OTLP_TIMEOUT", "200")
	var log bytes.Buffer
	tel, err := telemetry.Start(t.Context(), "1", slog.New(slog.NewTextHandler(&log, nil)))
	if err != nil {
		t.Fatal(err)
	}
	otel.Handle(errors.New("no route to the collector")) // as the SDK does
	h := tel.Handler(http.NotFoundHandler(), pattern)
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if err := tel.Stop(ctx); err == nil {
		t.Error("Stop says all was sent")
	}
	if !strings.Contains(log.String(), "no route to the collector") {
		t.Errorf("log = %s", log.String())
	}
}
