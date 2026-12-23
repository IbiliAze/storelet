package main

import (
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/IbiliAze/storelet/internal/adapters/driven/aeadseal"
	"github.com/IbiliAze/storelet/internal/config"
	"github.com/IbiliAze/storelet/test/conformance"
)

// enforced is what each provider holds a signed upload to by itself. The local
// disk is not here: its provider is storelet.
var enforced = map[string]conformance.Enforces{
	"azure":      {Expiry: true},
	"cloudinary": {Expiry: true},
	"gcs":        {Type: true, Size: true, Expiry: true},
	"r2":         {Type: true, Size: true, Expiry: true},
	"s3":         {Type: true, Size: true, Expiry: true},
}

// large is a file that a backend sends in several parts. They are of 8 MiB, and
// a free Cloudinary account takes no raw file over 10 MB.
func large(kind string) int {
	if kind == "cloudinary" {
		return 9 << 20
	}
	return 20 << 20
}

// TestLive runs the conformance suite on real providers. STORELET_LIVE_CONFIG
// names an ordinary config, whose secrets are in the environment as usual, and
// every backend in it is tried. The suite keeps to a folder of its own and
// empties it afterwards, but give it a bucket that nothing else uses.
func TestLive(t *testing.T) {
	path := os.Getenv("STORELET_LIVE_CONFIG")
	if path == "" {
		t.Skip("STORELET_LIVE_CONFIG is not set; see `make test-live`")
	}
	// Config refuses a STORELET_ variable that is no setting, and this is none.
	environ := slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, "STORELET_LIVE_CONFIG=") })
	c, err := config.Load(path, environ, nil)
	if err != nil {
		t.Fatal(err)
	}
	sealer, err := aeadseal.New(c.SigningKeys)
	if err != nil {
		t.Fatal(err)
	}
	hc := outbound()
	defer hc.CloseIdleConnections()
	for _, name := range slices.Sorted(maps.Keys(c.Backends)) {
		settings := c.Backends[name]
		t.Run(settings.Kind+" "+name, func(t *testing.T) {
			provider, remote := enforced[settings.Kind]
			if !remote {
				t.Skipf("a %s backend has no provider to try", settings.Kind)
			}
			b, err := kinds[settings.Kind](t.Context(), settings, shared{name: name, publicURL: c.PublicURL, sealer: sealer, http: hc})
			if err != nil {
				t.Fatal(err)
			}
			conformance.Run(t, conformance.Subject{Backend: b.Backend, Large: large(settings.Kind), Provider: provider})
		})
	}
}

func TestEveryProviderCanBeTriedLive(t *testing.T) {
	for kind := range kinds {
		if _, ok := enforced[kind]; !ok && kind != "local" {
			t.Errorf("TestLive does not know what a %s provider enforces", kind)
		}
	}
}
