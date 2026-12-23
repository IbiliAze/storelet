package telemetry

import (
	"context"
	"io"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/IbiliAze/storelet/internal/domain"
	"github.com/IbiliAze/storelet/internal/ports"
)

// Backend times every call to a backend: which operation, and how it ended. A
// get ends when the file is open, not when the last byte is read.
func (t *Telemetry) Backend(name string, b ports.Backend) ports.Backend {
	if t == nil {
		return b
	}
	w := &backend{next: b, t: t, name: name}
	// One that has no links of its own must not seem to: a bucket that
	// redirects is checked for them at boot.
	if r, ok := b.(ports.Redirector); ok {
		return &redirecting{w, r}
	}
	return w
}

type backend struct {
	next ports.Backend
	t    *Telemetry
	name string
}

type redirecting struct {
	*backend
	links ports.Redirector
}

var (
	_ ports.Backend    = (*backend)(nil)
	_ ports.Redirector = (*redirecting)(nil)
)

// watch starts timing an operation. What it returns ends it.
func (b *backend) watch(ctx context.Context, operation string) (context.Context, func(error)) {
	start := time.Now()
	what := []attribute.KeyValue{attribute.String("storelet.backend", b.name), attribute.String("storelet.operation", operation)}
	ctx, span := b.t.tracer.Start(ctx, operation+" "+b.name, trace.WithSpanKind(trace.SpanKindClient), trace.WithAttributes(what...))
	return ctx, func(err error) {
		ended := attribute.String("storelet.outcome", outcome(span, err))
		b.t.backends.Record(ctx, time.Since(start).Seconds(), metric.WithAttributes(append(what, ended)...))
		span.SetAttributes(ended)
		span.End()
	}
}

func (b *backend) MaxPathBytes() int { return b.next.MaxPathBytes() }

func (b *backend) Put(ctx context.Context, in ports.PutInput) (blob domain.Blob, err error) {
	ctx, done := b.watch(ctx, "put")
	defer func() { done(err) }()
	return b.next.Put(ctx, in)
}

func (b *backend) Get(ctx context.Context, path domain.Path, r *domain.Range) (blob domain.Blob, body io.ReadCloser, err error) {
	ctx, done := b.watch(ctx, "get")
	defer func() { done(err) }()
	return b.next.Get(ctx, path, r)
}

func (b *backend) Stat(ctx context.Context, path domain.Path) (blob domain.Blob, err error) {
	ctx, done := b.watch(ctx, "stat")
	defer func() { done(err) }()
	return b.next.Stat(ctx, path)
}

func (b *backend) Delete(ctx context.Context, path domain.Path) (err error) {
	ctx, done := b.watch(ctx, "delete")
	defer func() { done(err) }()
	return b.next.Delete(ctx, path)
}

func (b *backend) List(ctx context.Context, in ports.ListInput) (page ports.ListPage, err error) {
	ctx, done := b.watch(ctx, "list")
	defer func() { done(err) }()
	return b.next.List(ctx, in)
}

func (b *backend) SignUpload(ctx context.Context, in ports.SignUploadInput) (req domain.SignedRequest, err error) {
	ctx, done := b.watch(ctx, "sign_upload")
	defer func() { done(err) }()
	return b.next.SignUpload(ctx, in)
}

func (b *backend) Promote(ctx context.Context, in ports.PromoteInput) (blob domain.Blob, err error) {
	ctx, done := b.watch(ctx, "promote")
	defer func() { done(err) }()
	return b.next.Promote(ctx, in)
}

func (b *redirecting) SignDownload(ctx context.Context, path domain.Path, expiresAt time.Time) (link string, err error) {
	ctx, done := b.watch(ctx, "sign_download")
	defer func() { done(err) }()
	return b.links.SignDownload(ctx, path, expiresAt)
}
