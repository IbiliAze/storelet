// Package config reads storelet's settings: the defaults, then a YAML file,
// then the environment, then flags, each winning over the one before. A
// mistake is an error that names the setting, and every mistake is reported at
// once. A setting nobody knows is a mistake too, so a typo cannot pass for a
// default.
package config

import (
	"errors"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/IbiliAze/storelet/internal/app"
	"github.com/IbiliAze/storelet/internal/domain"
)

// Config is every setting. The comments are the reference that the README and
// runbooks point to.
type Config struct {
	// Listen is the address to serve on. Default ":8080".
	Listen string `yaml:"listen"`
	// PublicURL is storelet's address as callers see it. Links are made from
	// it. Required.
	PublicURL string `yaml:"public_url"`
	// SigningKeys seal the links and tickets storelet gives out: 32 characters
	// or more, the newest first. Several are how a key is changed. Required.
	SigningKeys List `yaml:"signing_keys" secret:"true"`

	// CORSOrigins are the sites whose pages may use signed uploads and read
	// public files with script, such as "https://app.example.com", or "*".
	CORSOrigins List `yaml:"cors_origins"`
	// StallTimeout is how long a transfer may stand still. Default 60s.
	StallTimeout Duration `yaml:"stall_timeout"`
	// ShutdownDelay is how long to go on taking requests after being told to
	// stop, with /readyz answering 503, so that a load balancer can look away
	// first. Default 0s.
	ShutdownDelay Duration `yaml:"shutdown_delay"`
	// ShutdownTimeout is how long transfers get to finish when storelet is told
	// to stop. Default 30s.
	ShutdownTimeout Duration `yaml:"shutdown_timeout"`
	// SweepEvery is how often abandoned uploads are looked for. Default 1h.
	SweepEvery Duration `yaml:"sweep_every"`
	// SweepAfter is how old an abandoned upload must be. Default 24h.
	SweepAfter Duration `yaml:"sweep_after"`
	// LogLevel is debug, info, warn or error. Default info.
	LogLevel string `yaml:"log_level"`
	// LogFormat is json or text. Default json.
	LogFormat string `yaml:"log_format"`

	// Backends are the places files are kept, by a name of your choosing.
	Backends map[string]Backend `yaml:"backends"`
	// Buckets are what callers see.
	Buckets map[string]Bucket `yaml:"buckets"`
	// Clients are who may call.
	Clients []Client `yaml:"clients"`

	appBuckets []app.Bucket
	policy     app.Policy
	keyring    app.Keyring
}

// Bucket is one bucket.
type Bucket struct {
	// Backend is the name of the backend its files are on. Required.
	Backend string `yaml:"backend"`
	// Visibility is private, or public for files that anybody may read.
	// Default private.
	Visibility string `yaml:"visibility"`
	// Delivery is stream, or redirect to send readers to a short-lived link at
	// the provider. Default stream.
	Delivery string `yaml:"delivery"`
	// Path is the folder within the backend, "/" for all of it. It may be a
	// folder that was there before storelet. Default: the bucket's name.
	Path *string `yaml:"path"`
	// MaxBytes is the largest file taken, such as 10MiB. Required.
	MaxBytes Size `yaml:"max_bytes"`
	// AllowedTypes are media types such as image/png or image/*. "*/*" is any.
	// Required.
	AllowedTypes List `yaml:"allowed_types"`
	// CacheControl is the header sent with every file. Default "private,
	// no-cache", or "public, max-age=300" for a public bucket. For a private
	// one it has to say private, no-cache or no-store.
	CacheControl string `yaml:"cache_control"`
}

// Client is one app that calls storelet.
type Client struct {
	// Name is what the audit log calls it. Required.
	Name string `yaml:"name"`
	// KeyHashes are what `storelet keys new` printed. Two at a time is how a
	// key is changed. Required.
	KeyHashes List `yaml:"key_hashes"`
	// Allow is what it may do. What is not listed is denied.
	Allow []Rule `yaml:"allow"`
}

// Rule allows some actions on part of a bucket.
type Rule struct {
	// Bucket is the bucket's name.
	Bucket string `yaml:"bucket"`
	// Prefix is a folder such as "u/". Default: the whole bucket.
	Prefix string `yaml:"prefix"`
	// Actions are any of read, write, delete and list.
	Actions List `yaml:"actions"`
}

func defaults() Config {
	return Config{
		Listen: ":8080", StallTimeout: Duration(time.Minute), ShutdownTimeout: Duration(30 * time.Second),
		SweepEvery: Duration(time.Hour), SweepAfter: Duration(24 * time.Hour), LogLevel: "info", LogFormat: "json",
	}
}

var backendNameRe = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// minSweepAfter is a ticket's whole life. A shorter wait would delete uploads
// that can still be completed.
const minSweepAfter = app.MaxUploadTTL + app.TicketGrace

// validate checks everything that can be checked without knowing the
// providers, and tidies what it accepts.
func (c *Config) validate() error {
	var errs []error
	fail := func(setting, format string, args ...any) {
		errs = append(errs, fmt.Errorf("%s: "+format, append([]any{setting}, args...)...))
	}

	c.PublicURL = strings.TrimRight(c.PublicURL, "/")
	if u, err := url.Parse(c.PublicURL); err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		fail("public_url", "set it to the address callers use, such as https://media.example.com")
	}
	if len(c.SigningKeys) == 0 {
		fail("signing_keys", "set STORELET_SIGNING_KEYS or signing_keys_file; `openssl rand -base64 32` makes a good one")
	}
	for _, origin := range c.CORSOrigins {
		if origin == "*" {
			continue
		}
		u, err := url.Parse(origin)
		if err != nil || u.Scheme == "" || u.Host == "" || strings.Contains(u.Host, "*") || u.Scheme+"://"+u.Host != origin {
			fail("cors_origins", "%q is not an origin such as https://app.example.com", origin)
		}
	}
	for setting, d := range map[string]Duration{"stall_timeout": c.StallTimeout, "shutdown_timeout": c.ShutdownTimeout, "sweep_every": c.SweepEvery} {
		if d <= 0 {
			fail(setting, "must be more than zero")
		}
	}
	if c.ShutdownDelay < 0 {
		fail("shutdown_delay", "cannot be less than zero")
	}
	if c.SweepAfter.D() < minSweepAfter {
		fail("sweep_after", "must be at least %s, or uploads that can still be completed would be deleted", minSweepAfter)
	}
	oneOf(fail, "log_level", c.LogLevel, "debug", "info", "warn", "error")
	oneOf(fail, "log_format", c.LogFormat, "json", "text")

	if len(c.Backends) == 0 {
		fail("backends", "name at least one place to keep files")
	}
	for _, name := range slices.Sorted(maps.Keys(c.Backends)) {
		if !backendNameRe.MatchString(name) {
			fail("backends", "%q is not a name: use lower-case letters, digits and _", name)
		}
	}
	if len(c.Buckets) == 0 {
		fail("buckets", "define at least one")
	}
	for _, name := range slices.Sorted(maps.Keys(c.Buckets)) {
		b := c.Buckets[name]
		at := "buckets." + name
		if b.Visibility == "" {
			b.Visibility = "private"
		}
		if b.Delivery == "" {
			b.Delivery = "stream"
		}
		if b.CacheControl == "" {
			b.CacheControl = map[string]string{"private": "private, no-cache", "public": "public, max-age=300"}[b.Visibility]
		}
		c.Buckets[name] = b

		oneOf(fail, at+".visibility", b.Visibility, "private", "public")
		oneOf(fail, at+".delivery", b.Delivery, "stream", "redirect")
		if strings.ContainsFunc(b.CacheControl, func(r rune) bool { return r < ' ' || r > '~' }) {
			fail(at+".cache_control", "must be one line of plain text")
		}
		if b.Visibility == "private" && !keepsPrivate(b.CacheControl) {
			fail(at+".cache_control", "needs private, no-cache or no-store, because the bucket is private and a cache on the way could hand its files to anybody")
		}
		if b.Backend == "" {
			fail(at+".backend", "name one of the backends")
		} else if _, ok := c.Backends[b.Backend]; !ok {
			fail(at+".backend", "there is no backend %q", b.Backend)
		}
		parsed, err := appBucket(name, b)
		if err != nil {
			errs = append(errs, err)
		}
		c.appBuckets = append(c.appBuckets, parsed)
	}

	var rules []app.RuleSpec
	hashes := map[string][]string{}
	for i, client := range c.Clients {
		at := fmt.Sprintf("clients[%d]", i)
		if client.Name == "" {
			fail(at, "it needs a name")
			continue
		}
		if _, taken := hashes[client.Name]; taken {
			fail(at, "there are two clients called %q", client.Name)
		}
		hashes[client.Name] = append(hashes[client.Name], client.KeyHashes...)
		for _, r := range client.Allow {
			rules = append(rules, app.RuleSpec{Client: client.Name, Bucket: r.Bucket, Prefix: r.Prefix, Actions: r.Actions})
		}
	}
	var err error
	if c.policy, err = app.NewPolicy(rules, c.appBuckets); err != nil {
		errs = append(errs, err)
	}
	if c.keyring, err = app.NewKeyring(hashes); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// At puts a setting's path before each mistake in err, which has a line for
// every one.
func At(setting string, err error) error {
	return errors.New(setting + ": " + strings.ReplaceAll(err.Error(), "\n", "\n"+setting+": "))
}

func oneOf(fail func(setting, format string, args ...any), setting, value string, allowed ...string) {
	if !slices.Contains(allowed, value) {
		fail(setting, "%q is not one of %s", value, strings.Join(allowed, ", "))
	}
}

func appBucket(name string, b Bucket) (app.Bucket, error) {
	at := "buckets." + name
	var errs []error
	parsed, err := domain.ParseBucketName(name)
	if err != nil {
		errs = append(errs, At(at, err))
	}
	folder := name
	if b.Path != nil {
		if folder, err = domain.ParseFolder(*b.Path); err != nil {
			errs = append(errs, At(at+".path", err))
		}
	}
	rules, err := domain.NewUploadRules(int64(b.MaxBytes), b.AllowedTypes)
	if err != nil {
		errs = append(errs, At(at, err))
	}
	return app.Bucket{
		Name: parsed, Folder: folder, BackendName: b.Backend, Public: b.Visibility == "public",
		Redirect: b.Delivery == "redirect", CacheControl: b.CacheControl, Rules: rules,
	}, errors.Join(errs...)
}

// keepsPrivate reports whether a Cache-Control header keeps the caches between
// storelet and a reader from handing a file to others. With headers named after
// it, a directive is about those headers and not about the file.
func keepsPrivate(header string) bool {
	for directive := range strings.SplitSeq(strings.ToLower(header), ",") {
		switch strings.TrimSpace(directive) {
		case "private", "no-cache", "no-store":
			return true
		}
	}
	return false
}

// AppBuckets is the buckets as the use cases want them, sorted by name.
func (c Config) AppBuckets() []app.Bucket { return c.appBuckets }

// Policy is what each client may do.
func (c Config) Policy() app.Policy { return c.policy }

// Keyring is which client each API key belongs to.
func (c Config) Keyring() app.Keyring { return c.keyring }
