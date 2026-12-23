// Package telemetry sends traces and metrics to an OpenTelemetry collector. It
// is off until the standard OTEL_EXPORTER_OTLP_ENDPOINT says where one is.
//
// Nothing it sends holds a key, a link, a file's name or who asked for it. That
// is why the ready-made instrumentation for net/http is not used, and why
// OpenTelemetry's process-wide provider is left unset for the providers' own
// SDKs: both record whole addresses, and here an address can be a permission.
package telemetry

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/metric"
	nometrics "go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
	"go.opentelemetry.io/otel/semconv/v1.45.0/httpconv"
	"go.opentelemetry.io/otel/trace"
	notraces "go.opentelemetry.io/otel/trace/noop"

	"github.com/IbiliAze/storelet/internal/app"
)

const scope = "github.com/IbiliAze/storelet"

// Telemetry watches a server. A nil one is off: every method works on it and
// changes nothing.
type Telemetry struct {
	tracer   trace.Tracer
	requests httpconv.ServerRequestDuration
	backends metric.Float64Histogram
	stop     []func(context.Context) error
}

// Start reads the standard OTEL_* environment. It returns nil if that names no
// collector. What goes wrong later is written to log and stops nothing.
func Start(ctx context.Context, version string, log *slog.Logger) (*Telemetry, error) {
	if strings.EqualFold(os.Getenv("OTEL_SDK_DISABLED"), "true") {
		return nil, nil
	}
	traces, tracesErr := wanted("TRACES")
	metrics, metricsErr := wanted("METRICS")
	if err := errors.Join(tracesErr, metricsErr); err != nil {
		return nil, err
	}
	if !traces && !metrics {
		return nil, nil
	}
	about, err := resource.New(ctx, resource.WithService(), resource.WithTelemetrySDK(),
		resource.WithAttributes(semconv.ServiceName("storelet"), semconv.ServiceVersion(version)),
		resource.WithFromEnv()) // last, so that OTEL_SERVICE_NAME and OTEL_RESOURCE_ATTRIBUTES win
	if err != nil {
		return nil, fmt.Errorf("OTEL_RESOURCE_ATTRIBUTES: %w", err)
	}
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) { log.Warn("telemetry was not sent", "error", err) }))

	t := &Telemetry{}
	var tracers trace.TracerProvider = notraces.NewTracerProvider()
	var meters metric.MeterProvider = nometrics.NewMeterProvider()
	if traces {
		exporter, err := otlptracehttp.New(ctx)
		if err != nil {
			return nil, err
		}
		p := sdktrace.NewTracerProvider(sdktrace.WithResource(about), sdktrace.WithBatcher(exporter))
		tracers, t.stop = p, append(t.stop, p.Shutdown)
	}
	if metrics {
		exporter, err := otlpmetrichttp.New(ctx)
		if err != nil {
			return nil, errors.Join(err, t.Stop(ctx))
		}
		p := sdkmetric.NewMeterProvider(sdkmetric.WithResource(about), sdkmetric.WithReader(sdkmetric.NewPeriodicReader(exporter)))
		meters, t.stop = p, append(t.stop, p.Shutdown)
	}

	t.tracer = tracers.Tracer(scope, trace.WithInstrumentationVersion(version))
	meter := meters.Meter(scope, metric.WithInstrumentationVersion(version))
	var requestsErr, backendsErr error
	t.requests, requestsErr = httpconv.NewServerRequestDuration(meter)
	t.backends, backendsErr = meter.Float64Histogram("storelet.backend.duration", metric.WithUnit("s"),
		metric.WithDescription("How long a backend took to do what it was asked."),
		metric.WithExplicitBucketBoundaries(0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60))
	return t, errors.Join(requestsErr, backendsErr)
}

// wanted reports whether a signal, TRACES or METRICS, has somewhere to go.
func wanted(signal string) (bool, error) {
	name, address := setting(signal, "ENDPOINT")
	if address == "" {
		return false, nil
	}
	if u, err := url.Parse(address); err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" {
		return false, fmt.Errorf("%s: set it to the collector's address for OTLP over HTTP, such as http://localhost:4318", name)
	}
	// The exporter for metrics knows no other, and would send this one anyway.
	if name, protocol := setting(signal, "PROTOCOL"); protocol != "" && protocol != "http/protobuf" {
		return false, fmt.Errorf("%s: storelet sends http/protobuf, not %q", name, protocol)
	}
	return true, nil
}

// setting reads one of OpenTelemetry's own variables: the one for this signal
// or, without it, the one for both.
func setting(signal, what string) (name, value string) {
	for _, name := range []string{"OTEL_EXPORTER_OTLP_" + signal + "_" + what, "OTEL_EXPORTER_OTLP_" + what} {
		if value := os.Getenv(name); value != "" {
			return name, value
		}
	}
	return "", ""
}

// Stop sends what has not been sent yet.
func (t *Telemetry) Stop(ctx context.Context) error {
	if t == nil {
		return nil
	}
	var errs []error
	for _, stop := range t.stop {
		errs = append(errs, stop(ctx))
	}
	return errors.Join(errs...)
}

var methods = []string{
	http.MethodGet, http.MethodHead, http.MethodPut, http.MethodPost, http.MethodDelete, http.MethodOptions, http.MethodPatch,
}

// Handler times every request. route names the pattern a request matches, such
// as "GET /v1/transfers/{token}", and that is all that is told of its address.
func (t *Telemetry) Handler(next http.Handler, route func(*http.Request) string) http.Handler {
	if t == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		method, name := r.Method, r.Method
		if !slices.Contains(methods, method) {
			method, name = "_OTHER", "HTTP" // anybody can make up a new one for each request
		}
		var attrs []attribute.KeyValue
		if _, path, matched := strings.Cut(route(r), " "); matched {
			name += " " + path
			attrs = append(attrs, semconv.HTTPRoute(path))
		}
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		ctx := propagation.TraceContext{}.Extract(r.Context(), propagation.HeaderCarrier(r.Header))
		ctx, span := t.tracer.Start(ctx, name, trace.WithSpanKind(trace.SpanKindServer),
			trace.WithAttributes(semconv.HTTPRequestMethodKey.String(method), semconv.URLScheme(scheme)))
		out, finished := &answer{ResponseWriter: w}, false
		// A panic is recorded on its way past, and is not stopped here.
		defer func() {
			if out.status != 0 {
				attrs = append(attrs, semconv.HTTPResponseStatusCode(out.status))
			}
			problem := ""
			switch {
			case !finished:
				problem = "aborted"
			case out.status >= http.StatusInternalServerError:
				problem = strconv.Itoa(out.status)
			}
			if problem != "" {
				attrs = append(attrs, semconv.ErrorTypeKey.String(problem))
				span.SetStatus(codes.Error, problem)
			}
			t.requests.Record(ctx, time.Since(start).Seconds(), httpconv.RequestMethodAttr(method), scheme, attrs...)
			span.SetAttributes(attrs...)
			span.End()
		}()
		next.ServeHTTP(out, r.WithContext(ctx))
		finished = true
	})
}

// answer remembers the status that was sent.
type answer struct {
	http.ResponseWriter
	status int
}

func (a *answer) Unwrap() http.ResponseWriter { return a.ResponseWriter }

func (a *answer) WriteHeader(status int) {
	if a.status == 0 {
		a.status = status
	}
	a.ResponseWriter.WriteHeader(status)
}

func (a *answer) Write(p []byte) (int, error) {
	if a.status == 0 {
		a.status = http.StatusOK
	}
	return a.ResponseWriter.Write(p)
}

// Log adds the ids of the trace to every line written while serving a request.
func (t *Telemetry) Log(h slog.Handler) slog.Handler {
	if t == nil {
		return h
	}
	return traced{h}
}

type traced struct{ slog.Handler }

func (h traced) Handle(ctx context.Context, r slog.Record) error {
	if at := trace.SpanContextFromContext(ctx); at.IsValid() {
		r = r.Clone()
		r.AddAttrs(slog.String("trace_id", at.TraceID().String()), slog.String("span_id", at.SpanID().String()))
	}
	return h.Handler.Handle(ctx, r)
}

func (h traced) WithAttrs(attrs []slog.Attr) slog.Handler { return traced{h.Handler.WithAttrs(attrs)} }
func (h traced) WithGroup(name string) slog.Handler       { return traced{h.Handler.WithGroup(name)} }

// outcome is how a call to a backend ended, in the words of the API's error
// codes and the audit log.
func outcome(span trace.Span, err error) string {
	code := app.Code(err)
	switch code {
	case "backend_unavailable", "timeout", "internal":
		span.SetStatus(codes.Error, code)
	}
	return code
}
