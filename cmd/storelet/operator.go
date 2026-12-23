package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/IbiliAze/storelet/internal/adapters/driven/telemetry"
	"github.com/IbiliAze/storelet/internal/adapters/driving/cli"
	"github.com/IbiliAze/storelet/internal/adapters/driving/httpapi"
	"github.com/IbiliAze/storelet/internal/app"
	"github.com/IbiliAze/storelet/internal/config"
)

// How long storelet waits for others. They are variables only so that a test
// can wait less.
var (
	headersWithin = 10 * time.Second // for a caller to send the whole of a request's headers
	idleAfter     = 2 * time.Minute  // for a caller to use its connection again
	// For a provider to begin its answer, once it has the request, and then for
	// each next piece of it. Copying a file of 5 GiB within the provider is one
	// request.
	answerWithin = 5 * time.Minute
	takenWithin  = time.Minute      // for a provider to take the next bytes of an upload
	sweptWithin  = 30 * time.Minute // for one sweep. What is left then, the next one takes.
	// For the last telemetry to leave a stopping server. It comes on top of
	// shutdown_delay and shutdown_timeout.
	lastWords = 5 * time.Second
)

// operator does the work behind the server commands.
type operator struct {
	environ        []string
	stdout, stderr io.Writer
	http           *http.Client
}

func (o *operator) load(ctx context.Context, s cli.Source, audit io.Writer) (config.Config, *app.Service, error) {
	c, err := config.Load(s.Path, o.environ, s.Flags)
	if err != nil {
		return config.Config{}, nil, err
	}
	svc, err := wire(ctx, c, audit, o.http, nil)
	return c, svc, err
}

func (o *operator) logger(c config.Config) *slog.Logger {
	var level slog.Level
	_ = level.UnmarshalText([]byte(c.LogLevel)) // the config has checked it
	options := &slog.HandlerOptions{Level: level}
	if c.LogFormat == "text" {
		return slog.New(slog.NewTextHandler(o.stderr, options))
	}
	return slog.New(slog.NewJSONHandler(o.stderr, options))
}

// Serve runs until ctx ends. The log goes to standard error, and the audit log
// alone to standard output.
func (o *operator) Serve(ctx context.Context, s cli.Source) error {
	c, err := config.Load(s.Path, o.environ, s.Flags)
	if err != nil {
		return err
	}
	log := o.logger(c)
	tel, err := telemetry.Start(ctx, version, log)
	if err != nil {
		return err
	}
	defer func() {
		limit, cancel := context.WithTimeout(context.WithoutCancel(ctx), lastWords)
		defer cancel()
		if err := tel.Stop(limit); err != nil {
			log.Warn("telemetry was not sent", "error", err)
		}
	}()
	log = slog.New(tel.Log(log.Handler()))
	svc, err := wire(ctx, c, o.stdout, o.http, tel)
	if err != nil {
		return err
	}
	api := httpapi.New(httpapi.Deps{
		Service: svc, Keys: c.Keyring(), IDs: system{}, Log: log, CORSOrigins: c.CORSOrigins, StallTimeout: c.StallTimeout.D(),
	})
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", c.Listen)
	if err != nil {
		return err
	}
	server := &http.Server{
		Handler:           tel.Handler(api, api.Route),
		ReadHeaderTimeout: headersWithin,
		IdleTimeout:       idleAfter,
		MaxHeaderBytes:    64 << 10,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}

	sweeping, stopSweeping := context.WithCancel(ctx)
	swept := make(chan struct{})
	go func() {
		defer close(swept)
		sweepNowAndThen(sweeping, svc, c, log)
	}()
	defer func() { stopSweeping(); <-swept }()

	failed := make(chan error, 1)
	go func() { failed <- server.Serve(listener) }()
	log.Info("listening", "addr", listener.Addr().String(), "version", version, "buckets", len(c.Buckets), "backends", len(c.Backends))

	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	log.Info("stopping", "delay", c.ShutdownDelay.D().String(), "timeout", c.ShutdownTimeout.D().String())
	api.Drain()
	time.Sleep(c.ShutdownDelay.D())
	limit, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.ShutdownTimeout.D())
	defer cancel()
	if err := server.Shutdown(limit); err != nil {
		log.Warn("some transfers were cut off", "error", err)
		_ = server.Close()
	}
	return nil
}

// sweepNowAndThen sweeps at the start too, or a server that is restarted often
// would never get round to it.
func sweepNowAndThen(ctx context.Context, svc *app.Service, c config.Config, log *slog.Logger) {
	tick := time.NewTicker(c.SweepEvery.D())
	defer tick.Stop()
	for {
		limit, cancel := context.WithTimeout(ctx, sweptWithin)
		n, err := svc.Sweep(limit, c.SweepAfter.D())
		cancel()
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			log.Error("sweep failed", "deleted", n, "error", err)
		case n > 0:
			log.Info("swept abandoned uploads", "deleted", n)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (o *operator) Check(ctx context.Context, s cli.Source, connect bool) (string, error) {
	c, svc, err := o.load(ctx, s, io.Discard)
	if err != nil {
		return "", err
	}
	var out strings.Builder
	fmt.Fprintln(&out, "The config is good.")
	for _, b := range svc.Buckets {
		kind := c.Backends[b.BackendName].Kind
		settings := c.Buckets[b.Name.String()]
		fmt.Fprintf(&out, "\nbucket %s on %s (%s): %s, %s, up to %d bytes", b.Name, b.BackendName, kind, settings.Visibility, settings.Delivery, b.Rules.MaxBytes())
	}
	for _, client := range c.Clients {
		fmt.Fprintf(&out, "\nclient %s: %d key(s), %d rule(s)", client.Name, len(client.KeyHashes), len(client.Allow))
	}
	if !connect {
		return out.String(), nil
	}
	var errs []error
	results := svc.Probe(ctx)
	for _, name := range slices.Sorted(maps.Keys(results)) {
		if err := results[name]; err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
			continue
		}
		fmt.Fprintf(&out, "\nbackend %s: ok", name)
	}
	return out.String(), errors.Join(errs...)
}

func (o *operator) Sweep(ctx context.Context, s cli.Source, olderThan time.Duration) (int, error) {
	c, svc, err := o.load(ctx, s, io.Discard)
	if err != nil {
		return 0, err
	}
	if olderThan == 0 {
		olderThan = c.SweepAfter.D()
	}
	return svc.Sweep(ctx, olderThan)
}

func (o *operator) Copy(ctx context.Context, s cli.Source, in app.CopyInput) (app.CopyReport, error) {
	_, svc, err := o.load(ctx, s, io.Discard)
	if err != nil {
		return app.CopyReport{}, err
	}
	return svc.CopyBucket(ctx, in)
}
