package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/IbiliAze/storelet/internal/adapters/driven/aeadseal"
	"github.com/IbiliAze/storelet/internal/adapters/driven/azure"
	"github.com/IbiliAze/storelet/internal/adapters/driven/cloudinary"
	"github.com/IbiliAze/storelet/internal/adapters/driven/gcs"
	"github.com/IbiliAze/storelet/internal/adapters/driven/local"
	"github.com/IbiliAze/storelet/internal/adapters/driven/logaudit"
	"github.com/IbiliAze/storelet/internal/adapters/driven/mimetype"
	"github.com/IbiliAze/storelet/internal/adapters/driven/s3"
	"github.com/IbiliAze/storelet/internal/adapters/driven/telemetry"
	"github.com/IbiliAze/storelet/internal/app"
	"github.com/IbiliAze/storelet/internal/config"
	"github.com/IbiliAze/storelet/internal/ports"
)

// system is the real clock and the real source of ids.
type system struct{}

func (system) Now() time.Time { return time.Now() }

// NewID has 130 random bits.
func (system) NewID() string { return strings.ToLower(rand.Text()) }

// shared is what some adapters need besides their own settings.
type shared struct {
	name      string
	publicURL string
	sealer    ports.Sealer
	http      *http.Client
}

type opener func(context.Context, config.Backend, shared) (app.Backend, error)

// kinds is every kind of backend. To add one, see the add-backend skill.
var kinds = map[string]opener{
	"azure": kind(func(_ context.Context, c azure.Config, s shared) (ports.Backend, error) {
		return azure.New(c, s.http)
	}),
	"cloudinary": kind(func(_ context.Context, c cloudinary.Config, s shared) (ports.Backend, error) {
		return cloudinary.New(c, s.http)
	}),
	"gcs": kind(func(ctx context.Context, c gcs.Config, s shared) (ports.Backend, error) {
		return gcs.New(ctx, c, s.http)
	}),
	"local": kind(func(_ context.Context, c local.Config, s shared) (ports.Backend, error) {
		return local.New(c, local.Deps{Name: s.name, PublicURL: s.publicURL, Sealer: s.sealer, Clock: system{}})
	}),
	"r2": kind(func(_ context.Context, c s3.R2Config, s shared) (ports.Backend, error) {
		return s3.NewR2(c, s.http)
	}),
	"s3": kind(func(ctx context.Context, c s3.Config, s shared) (ports.Backend, error) {
		return s3.New(ctx, c, s.http)
	}),
}

// kind reads a backend's own settings and opens it.
func kind[C interface{ Location() string }](open func(context.Context, C, shared) (ports.Backend, error)) opener {
	return func(ctx context.Context, settings config.Backend, s shared) (app.Backend, error) {
		var c C
		if err := settings.Decode(&c); err != nil {
			return app.Backend{}, err
		}
		b, err := open(ctx, c, s)
		if err != nil {
			return app.Backend{}, config.At("backends."+s.name, err) // an adapter does not know its name
		}
		return app.Backend{Backend: b, Location: c.Location()}, nil
	}
}

// wire builds the use cases from a config. It reports every backend that will
// not open, not only the first. tel may be nil.
func wire(ctx context.Context, c config.Config, audit io.Writer, hc *http.Client, tel *telemetry.Telemetry) (*app.Service, error) {
	var errs []error
	sealer, err := aeadseal.New(c.SigningKeys)
	if err != nil {
		errs = append(errs, err)
	}
	backends := map[string]app.Backend{}
	for _, name := range slices.Sorted(maps.Keys(c.Backends)) {
		settings := c.Backends[name]
		open, ok := kinds[settings.Kind]
		if !ok {
			errs = append(errs, fmt.Errorf("backends.%s: there is no kind %q; there is %s", name, settings.Kind, strings.Join(slices.Sorted(maps.Keys(kinds)), ", ")))
			continue
		}
		b, err := open(ctx, settings, shared{name: name, publicURL: c.PublicURL, sealer: sealer, http: hc})
		if err != nil {
			errs = append(errs, err)
			continue
		}
		b.Backend = tel.Backend(name, b.Backend)
		backends[name] = b
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}

	return app.New(app.Deps{
		Buckets: c.AppBuckets(), Backends: backends, Policy: c.Policy(), Detector: mimetype.Detector{}, Sealer: sealer,
		Audit: logaudit.New(audit), Clock: system{}, IDs: system{}, PublicURL: c.PublicURL,
	})
}
