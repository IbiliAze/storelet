package s3

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"

	"github.com/IbiliAze/storelet/internal/domain"
)

// Config is the settings of a backend of kind s3: Amazon S3, or any server
// that speaks its API.
type Config struct {
	// Bucket is the provider's bucket. Required.
	Bucket string `yaml:"bucket"`
	// Prefix keeps to one folder of the bucket.
	Prefix string `yaml:"prefix"`
	// Region is required for Amazon S3, unless AWS_REGION says it.
	Region string `yaml:"region"`
	// Endpoint is the address of another server than Amazon's.
	Endpoint string `yaml:"endpoint"`
	// PublicEndpoint is where callers reach that server, if not at Endpoint.
	// Signed uploads and redirects use it.
	PublicEndpoint string `yaml:"public_endpoint"`
	// PathStyle puts the bucket in the path and not in the host name. Most
	// servers other than Amazon's need it.
	PathStyle bool `yaml:"path_style"`
	// AccessKeyID and SecretAccessKey may both be left out where the machine has
	// a role, or AWS's own settings.
	AccessKeyID     string `yaml:"access_key_id"`
	SecretAccessKey string `yaml:"secret_access_key" secret:"true"`
	// MaxAttempts is how often a call is tried. Default 3.
	MaxAttempts int `yaml:"max_attempts"`
}

// Location names the real place the files are in.
func (c Config) Location() string {
	host := "aws"
	if u, err := url.Parse(c.Endpoint); err == nil && u.Host != "" {
		if h := domain.Host(u); !strings.HasSuffix(h, ".amazonaws.com") {
			host = h
		}
	}
	return location(host, c.Bucket, c.Prefix)
}

func location(host, bucket, prefix string) string {
	root, _ := domain.ParseRoot(prefix) // New refuses a bad one
	return root.Location("s3:" + host + "/" + bucket)
}

func address(setting, value string) error {
	if u, err := url.Parse(value); value != "" && (err != nil || u.Host == "" || u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Errorf("%s must look like https://storage.example.com", setting)
	}
	return nil
}

func required(setting, value string) error {
	if value == "" {
		return errors.New(setting + " is required")
	}
	return nil
}

func folder(prefix string) (domain.Root, error) {
	root, err := domain.ParseRoot(prefix)
	if err != nil {
		return root, fmt.Errorf("prefix: %w", err)
	}
	return root, nil
}

// New opens a backend of kind s3. It makes no request.
func New(ctx context.Context, c Config, hc *http.Client) (*Backend, error) {
	root, err := folder(c.Prefix)
	errs := []error{required("bucket", c.Bucket), address("endpoint", c.Endpoint), address("public_endpoint", c.PublicEndpoint), err}
	if (c.AccessKeyID == "") != (c.SecretAccessKey == "") {
		errs = append(errs, errors.New("access_key_id and secret_access_key go together: set both, or neither to use the machine's own role"))
	}
	var found aws.Config
	if c.AccessKeyID == "" || c.Region == "" && c.Endpoint == "" {
		if found, err = awsconfig.LoadDefaultConfig(ctx, awsconfig.WithHTTPClient(hc)); err != nil {
			errs = append(errs, fmt.Errorf("the AWS settings on this machine: %w", err))
		} else if c.Region == "" && found.Region == "" && c.Endpoint == "" {
			errs = append(errs, errors.New("region is required, such as eu-west-1"))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}

	if c.AccessKeyID != "" {
		found.Credentials = credentials.NewStaticCredentialsProvider(c.AccessKeyID, c.SecretAccessKey, "")
	}
	return open(settings{
		// The last is what other servers take when they do not care.
		region: cmp.Or(c.Region, found.Region, "us-east-1"), credentials: found.Credentials,
		bucket: c.Bucket, root: root, endpoint: c.Endpoint, publicEndpoint: c.PublicEndpoint, pathStyle: c.PathStyle,
		copyOnlyIfNew: "If-None-Match", attempts: c.MaxAttempts,
	}, hc), nil
}

// R2Config is the settings of a backend of kind r2: Cloudflare R2.
type R2Config struct {
	// AccountID is the Cloudflare account. Required.
	AccountID string `yaml:"account_id"`
	// Jurisdiction is eu, us or fedramp for a bucket made in one.
	Jurisdiction string `yaml:"jurisdiction"`
	// Bucket is the R2 bucket. Required.
	Bucket string `yaml:"bucket"`
	// Prefix keeps to one folder of the bucket.
	Prefix string `yaml:"prefix"`
	// AccessKeyID and SecretAccessKey are an R2 API token's. Required.
	AccessKeyID     string `yaml:"access_key_id"`
	SecretAccessKey string `yaml:"secret_access_key" secret:"true"`

	// Endpoint stands in for Cloudflare in tests.
	Endpoint string `yaml:"-"`
}

func (c R2Config) host() string {
	host := c.AccountID
	if c.Jurisdiction != "" {
		host += "." + c.Jurisdiction
	}
	return host + ".r2.cloudflarestorage.com"
}

// Location names the real place the files are in, as Config's does.
func (c R2Config) Location() string { return location(strings.ToLower(c.host()), c.Bucket, c.Prefix) }

// NewR2 opens a backend of kind r2. It makes no request.
func NewR2(c R2Config, hc *http.Client) (*Backend, error) {
	root, err := folder(c.Prefix)
	errs := []error{
		required("account_id", c.AccountID), required("bucket", c.Bucket),
		required("access_key_id", c.AccessKeyID), required("secret_access_key", c.SecretAccessKey), err,
	}
	if !slices.Contains([]string{"", "eu", "us", "fedramp"}, c.Jurisdiction) {
		errs = append(errs, fmt.Errorf("jurisdiction %q is not eu, us or fedramp", c.Jurisdiction))
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	endpoint := c.Endpoint
	if endpoint == "" {
		endpoint = "https://" + c.host()
	}
	return open(settings{
		region: "auto", credentials: credentials.NewStaticCredentialsProvider(c.AccessKeyID, c.SecretAccessKey, ""),
		bucket: c.Bucket, root: root, endpoint: endpoint, pathStyle: true,
		copyOnlyIfNew: "cf-copy-destination-if-none-match",
	}, hc), nil
}
