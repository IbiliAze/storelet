package cloudinary

import (
	"cmp"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/IbiliAze/storelet/internal/domain"
)

// Config is the settings of a backend of kind cloudinary.
type Config struct {
	// CloudName is the product environment. Required.
	CloudName string `yaml:"cloud_name"`
	// APIKey and APISecret are one of its keys. Required.
	APIKey    string `yaml:"api_key"`
	APISecret string `yaml:"api_secret" secret:"true"`
	// Prefix keeps to one folder.
	Prefix string `yaml:"prefix"`
	// ResourceType is raw, image or video: which of Cloudinary's three stores the
	// files are in. Default raw, which takes any file and leaves it alone. The
	// others are for files that are already there.
	ResourceType string `yaml:"resource_type"`
	// Type is authenticated, private or upload: who can fetch a file straight
	// from Cloudinary. Default authenticated, which is nobody without a
	// signature. With upload it is anybody who guesses its name.
	Type string `yaml:"type"`
	// Endpoint is another address of Cloudinary's API, such as
	// https://api-eu.cloudinary.com.
	Endpoint string `yaml:"endpoint"`
	// MaxAttempts is how often a call is tried. Default 3.
	MaxAttempts int `yaml:"max_attempts"`
}

func (c Config) withDefaults() Config {
	c.ResourceType = cmp.Or(c.ResourceType, "raw")
	c.Type = cmp.Or(c.Type, "authenticated")
	c.Endpoint = cmp.Or(c.Endpoint, "https://api.cloudinary.com")
	if c.MaxAttempts < 1 {
		c.MaxAttempts = 3
	}
	return c
}

// Location names the real place the files are in. The same name in another
// store, or of another type, is another file.
func (c Config) Location() string {
	c = c.withDefaults()
	root, _ := domain.ParseRoot(c.Prefix) // New refuses a bad one
	return root.Location("cloudinary:" + strings.ToLower(c.CloudName) + "/" + c.ResourceType + "/" + c.Type)
}

// New opens a backend of kind cloudinary. It makes no request.
func New(c Config, hc *http.Client) (*Backend, error) {
	c = c.withDefaults()
	var errs []error
	for _, s := range []struct{ name, value string }{{"cloud_name", c.CloudName}, {"api_key", c.APIKey}, {"api_secret", c.APISecret}} {
		if s.value == "" {
			errs = append(errs, errors.New(s.name+" is required"))
		}
	}
	for _, s := range []struct {
		name, value string
		oneOf       []string
	}{
		{"resource_type", c.ResourceType, []string{"raw", "image", "video"}},
		{"type", c.Type, []string{"authenticated", "private", "upload"}},
	} {
		if !slices.Contains(s.oneOf, s.value) {
			errs = append(errs, fmt.Errorf("%s %q is not %s", s.name, s.value, strings.Join(s.oneOf, " or ")))
		}
	}
	root, err := domain.ParseRoot(c.Prefix)
	if err != nil {
		errs = append(errs, fmt.Errorf("prefix: %w", err))
	}
	base, err := url.Parse(c.Endpoint)
	if err != nil || base.Host == "" || base.Scheme != "http" && base.Scheme != "https" {
		errs = append(errs, errors.New("endpoint must look like https://api.cloudinary.com"))
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	base.Path = cmp.Or(base.Path, "/") // or what is joined to it would not start with one
	return &Backend{c: c, root: root, api: base.JoinPath("v1_1", url.PathEscape(c.CloudName)), http: hc, lanes: newLanes()}, nil
}
