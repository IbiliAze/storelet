package config_test

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/IbiliAze/storelet/internal/app"
	"github.com/IbiliAze/storelet/internal/config"
)

const signingKey = "a-signing-key-that-is-long-enough-to-use"

const full = `
listen: 127.0.0.1:9000
public_url: https://media.example.com/
cors_origins: [https://app.example.com]
stall_timeout: 45s
shutdown_delay: 5s
shutdown_timeout: 10s
sweep_every: 30m
sweep_after: 48h
log_level: debug
log_format: text
backends:
  main: { kind: s3, bucket: media }
  cdn: { kind: cloudinary, cloud_name: example }
buckets:
  receipts:
    backend: main
    max_bytes: 10MiB
    allowed_types: [application/pdf, image/jpeg]
  avatars:
    backend: cdn
    visibility: public
    delivery: redirect
    path: Old Avatars
    max_bytes: 5000000
    allowed_types: [image/*]
    cache_control: public, max-age=60
clients:
  - name: billing
    key_hashes: ['sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa']
    allow:
      - { bucket: receipts, prefix: u/, actions: [read, write] }
`

func load(t *testing.T, yaml string, env ...string) (config.Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "storelet.yaml")
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	return config.Load(path, append([]string{"STORELET_SIGNING_KEYS=" + signingKey, "HOME=/x"}, env...), nil)
}

func mustLoad(t *testing.T, yaml string, env ...string) config.Config {
	t.Helper()
	c, err := load(t, yaml, env...)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestAFullConfig(t *testing.T) {
	c := mustLoad(t, full)
	if c.Listen != "127.0.0.1:9000" || c.PublicURL != "https://media.example.com" || c.StallTimeout.D() != 45*time.Second ||
		c.ShutdownDelay.D() != 5*time.Second || c.ShutdownTimeout.D() != 10*time.Second || c.SweepEvery.D() != 30*time.Minute || c.SweepAfter.D() != 48*time.Hour ||
		c.LogLevel != "debug" || c.LogFormat != "text" || !slices.Equal(c.CORSOrigins, []string{"https://app.example.com"}) {
		t.Errorf("config = %+v", c)
	}
	if !slices.Equal(c.SigningKeys, []string{signingKey}) {
		t.Errorf("signing keys = %v", c.SigningKeys)
	}

	buckets := c.AppBuckets()
	if len(buckets) != 2 {
		t.Fatalf("buckets = %+v", buckets)
	}
	avatars, receipts := buckets[0], buckets[1] // by name
	if receipts.Name.String() != "receipts" || receipts.Folder != "receipts" || receipts.BackendName != "main" || receipts.Public ||
		receipts.Redirect || receipts.Rules.MaxBytes() != 10<<20 || receipts.CacheControl != "private, no-cache" {
		t.Errorf("receipts = %+v", receipts)
	}
	if avatars.Folder != "Old Avatars" || !avatars.Public || !avatars.Redirect || avatars.Rules.MaxBytes() != 5_000_000 || avatars.CacheControl != "public, max-age=60" {
		t.Errorf("avatars = %+v", avatars)
	}
	if b := c.Buckets["receipts"]; b.Visibility != "private" || b.Delivery != "stream" {
		t.Errorf("receipts, with what it did not say = %+v", b)
	}
	policy, err := app.NewPolicy([]app.RuleSpec{{Client: "billing", Bucket: "receipts", Prefix: "u/", Actions: []string{"read", "write"}}}, buckets)
	if err != nil || !reflect.DeepEqual(c.Policy(), policy) {
		t.Errorf("policy = %+v, want %+v; %v", c.Policy(), policy, err)
	}
	keyring, err := app.NewKeyring(map[string][]string{"billing": {"sha256:" + strings.Repeat("a", 64)}})
	if err != nil || !reflect.DeepEqual(c.Keyring(), keyring) {
		t.Errorf("keyring = %+v, want %+v; %v", c.Keyring(), keyring, err)
	}
}

const small = `
public_url: http://localhost:8080
backends:
  main: { kind: local, root: ./data }
buckets:
  avatars: { backend: main, visibility: public, max_bytes: 1KiB, allowed_types: ['*/*'] }
`

func TestDefaults(t *testing.T) {
	c := mustLoad(t, small)
	if c.Listen != ":8080" || c.StallTimeout.D() != time.Minute || c.ShutdownTimeout.D() != 30*time.Second ||
		c.SweepEvery.D() != time.Hour || c.SweepAfter.D() != 24*time.Hour || c.LogLevel != "info" || c.LogFormat != "json" {
		t.Errorf("config = %+v", c)
	}
	buckets := c.AppBuckets()
	if buckets[0].CacheControl != "public, max-age=300" {
		t.Errorf("a public bucket's cache_control = %q", buckets[0].CacheControl)
	}
}

func TestTheSoonestSweep(t *testing.T) {
	mustLoad(t, small+"sweep_after: "+(app.MaxUploadTTL+app.TicketGrace).String())
}

func TestAnySiteMayBeAllowed(t *testing.T) {
	if c := mustLoad(t, small+"cors_origins: ['*']"); !slices.Equal(c.CORSOrigins, []string{"*"}) {
		t.Errorf("cors_origins = %v", c.CORSOrigins)
	}
}

func TestTheRootOfABackend(t *testing.T) {
	for _, path := range []string{`''`, `/`} {
		c := mustLoad(t, strings.Replace(small, "visibility: public", "path: "+path, 1))
		if folder := c.AppBuckets()[0].Folder; folder != "" {
			t.Errorf("path: %s gives folder %q", path, folder)
		}
	}
}

func TestTheEnvironmentWinsAndFlagsWinOverThat(t *testing.T) {
	c := mustLoad(t, small, "STORELET_LISTEN=:1111", "STORELET_CORS_ORIGINS=https://a.example,https://b.example",
		"STORELET_BUCKETS__AVATARS__MAX_BYTES=2KiB", "STORELET_BACKENDS__MAIN__ROOT=/elsewhere",
		"STORELET_URL=for the client commands", "STORELET_API_KEY=as is this", "STORELET_CONFIG=and this")
	if c.Listen != ":1111" || !slices.Equal(c.CORSOrigins, []string{"https://a.example", "https://b.example"}) {
		t.Errorf("config = %+v", c)
	}
	if buckets := c.AppBuckets(); buckets[0].Rules.MaxBytes() != 2048 {
		t.Errorf("max_bytes = %d", buckets[0].Rules.MaxBytes())
	}
	var disk struct {
		Root string `yaml:"root"`
	}
	if err := c.Backends["main"].Decode(&disk); err != nil || disk.Root != "/elsewhere" || c.Backends["main"].Kind != "local" {
		t.Errorf("root = %q, %v", disk.Root, err)
	}

	path := filepath.Join(t.TempDir(), "c.yaml")
	if err := os.WriteFile(path, []byte(small), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := config.Load(path, []string{"STORELET_SIGNING_KEYS=" + signingKey, "STORELET_LISTEN=:1111"}, map[string]string{"listen": ":2222"})
	if err != nil || c.Listen != ":2222" {
		t.Errorf("listen = %q, %v", c.Listen, err)
	}
}

// A container may have nothing but variables.
func TestEverythingFromTheEnvironment(t *testing.T) {
	c := mustLoad(t, "", "STORELET_PUBLIC_URL=https://media.example.com",
		"STORELET_BACKENDS__MAIN__KIND=local", "STORELET_BACKENDS__MAIN__ROOT=/data",
		"STORELET_BUCKETS__AVATARS__BACKEND=main", "STORELET_BUCKETS__AVATARS__MAX_BYTES=1MiB", "STORELET_BUCKETS__AVATARS__ALLOWED_TYPES=image/png,image/webp")
	if buckets := c.AppBuckets(); len(buckets) != 1 || buckets[0].BackendName != "main" || buckets[0].Rules.MaxBytes() != 1<<20 {
		t.Errorf("buckets = %+v", buckets)
	}
	if c.Backends["main"].Kind != "local" {
		t.Errorf("backends = %+v", c.Backends)
	}
}

type provider struct {
	Region string `yaml:"region"`
	ID     string `yaml:"id"`
	Secret string `yaml:"secret" secret:"true"`
	Paths  bool   `yaml:"paths"`
}

func TestSecrets(t *testing.T) {
	file := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(file, []byte("from the file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	with := func(settings string) string {
		return strings.Replace(small, "{ kind: local, root: ./data }", "{ kind: x, "+settings+" }", 1)
	}
	decode := func(c config.Config) (provider, error) {
		p := provider{Region: "the default"}
		err := c.Backends["main"].Decode(&p)
		return p, err
	}

	p, err := decode(mustLoad(t, with("paths: true"), "STORELET_BACKENDS__MAIN__SECRET=from: the {environment}"))
	if err != nil || p.Secret != "from: the {environment}" || !p.Paths || p.Region != "the default" {
		t.Errorf("from the environment: %+v, %v", p, err)
	}
	for name, c := range map[string]config.Config{
		"secret_file in the config":      mustLoad(t, with("secret_file: "+file)),
		"secret_file in the environment": mustLoad(t, with("paths: true"), "STORELET_BACKENDS__MAIN__SECRET_FILE="+file),
	} {
		if p, err := decode(c); err != nil || p.Secret != "from the file" {
			t.Errorf("%s: %+v, %v", name, p, err)
		}
	}
	for name, tc := range map[string]struct {
		config config.Config
		says   string
	}{
		"written in the config": {mustLoad(t, with("secret: hunter2")), "backends.main.secret is a secret and must not be in this file; set STORELET_BACKENDS__MAIN__SECRET, or secret_file"},
		"both ways":             {mustLoad(t, with("secret_file: "+file), "STORELET_BACKENDS__MAIN__SECRET=x"), "not both"},
		"no such file":          {mustLoad(t, with("secret_file: /not/there")), "backends.main.secret_file: open /not/there"},
		"in a YAML merge":       {mustLoad(t, with("<<: { secret: hunter2 }")), "STORELET_BACKENDS__MAIN__SECRET"},
		"misspelt":              {mustLoad(t, with("sekret: x")), "there is region, id, secret_file, paths"},
		"a file, for no secret": {mustLoad(t, with("region_file: "+file)), `no setting "region_file" in backends.main`},
	} {
		_, err := decode(tc.config)
		if err == nil || !strings.Contains(err.Error(), tc.says) || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	// What a file holds is the secret, whatever YAML would make of it.
	if err := os.WriteFile(file, []byte("~\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if p, err := decode(mustLoad(t, with("secret_file: "+file))); err != nil || p.Secret != "~" {
		t.Errorf("a file with a ~ in it: %+v, %v", p, err)
	}
	if _, err := load(t, small+"\nsigning_keys: ["+signingKey+"]"); err == nil || strings.Contains(err.Error(), signingKey) {
		t.Errorf("a signing key in the config file: err = %v", err)
	}
}

func TestSigningKeysFromAFile(t *testing.T) {
	file := filepath.Join(t.TempDir(), "keys")
	if err := os.WriteFile(file, []byte("the-new-key\nthe-old-key\n\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "c.yaml")
	if err := os.WriteFile(path, []byte(small+"\nsigning_keys_file: "+file), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := config.Load(path, nil, nil)
	if err != nil || !slices.Equal(c.SigningKeys, []string{"the-new-key", "the-old-key"}) {
		t.Errorf("keys = %v, %v", c.SigningKeys, err)
	}
}

func TestMistakesNameTheSetting(t *testing.T) {
	const twoBackends = "\n  main: { kind: s3, bucket: media }\n  cdn: { kind: cloudinary, cloud_name: example }"
	change := func(from, to string) string {
		if !strings.Contains(full, from) {
			t.Fatalf("%q is not in the config", from)
		}
		return strings.Replace(full, from, to, 1)
	}
	private := func(cacheControl string) string {
		return strings.Replace(change("visibility: public", "visibility: private"), "public, max-age=60", "'"+cacheControl+"'", 1)
	}
	for name, tc := range map[string]struct {
		yaml string
		env  string
		says []string
	}{
		"not yaml":                     {"a: [", "", []string{"storelet.yaml"}},
		"a list":                       {"- a", "", []string{"storelet.yaml"}},
		"an anchor inside itself":      {"buckets: {a: &x {<<: *x}}", "", []string{"contains itself"}},
		"nothing in it":                {"", "", []string{"public_url", "backends", "buckets"}},
		"a misspelt setting":           {change("stall_timeout", "stal_timeout"), "", []string{"line 5", `"stal_timeout"`, "stall_timeout"}},
		"a misspelt bucket setting":    {change("visibility", "visiblity"), "", []string{"buckets.avatars", `"visiblity"`}},
		"a misspelt client setting":    {change("key_hashes", "key_hash"), "", []string{"clients[0]", `"key_hash"`}},
		"a misspelt setting of a rule": {change("prefix: u/", "prefx: u/"), "", []string{"clients[0].allow[0]", `"prefx"`}},
		"a misspelt variable":          {full, "STORELET_LISTN=:1", []string{"STORELET_LISTN"}},
		"a variable under a scalar":    {full, "STORELET_BUCKETS__AVATARS__MAX_BYTES__TOO=1", []string{"STORELET_BUCKETS__AVATARS__MAX_BYTES__TOO: buckets.avatars.max_bytes holds a value"}},
		"one that is not in the file":  {full, "STORELET_BUCKETS__RECEIPTS__CACHE_CONTROL__TOO=1", []string{"STORELET_BUCKETS__RECEIPTS__CACHE_CONTROL__TOO: buckets.receipts.cache_control holds a value"}},
		"a bad time in a variable":     {full, "STORELET_STALL_TIMEOUT=soon", []string{"STORELET_STALL_TIMEOUT: ", "soon"}},
		"a bad size in a variable":     {full, "STORELET_BUCKETS__AVATARS__MAX_BYTES=lots", []string{"STORELET_BUCKETS__AVATARS__MAX_BYTES: ", "lots"}},
		"clients in a variable":        {full, "STORELET_CLIENTS=billing", []string{"STORELET_CLIENTS: "}},
		"a variable for no backend":    {full, "STORELET_BACKENDS__GONE__BUCKET=x", []string{"STORELET_BACKENDS__GONE__BUCKET: ", `no backend "gone"`}},
		"no public_url":                {change("public_url: https://media.example.com/", ""), "", []string{"public_url"}},
		"a public_url with no scheme":  {change("https://media.example.com/", "media.example.com"), "", []string{"public_url"}},
		"a public_url with a query":    {change("https://media.example.com/", "https://x/?a=b"), "", []string{"public_url"}},
		"a public_url with a fragment": {change("https://media.example.com/", "https://x/#a"), "", []string{"public_url"}},
		"a public_url with a login":    {change("https://media.example.com/", "https://me:pw@x/"), "", []string{"public_url"}},
		"a public_url with no host":    {change("https://media.example.com/", "https://"), "", []string{"public_url"}},
		"a public_url for no browser":  {change("https://media.example.com/", "ftp://media.example.com/"), "", []string{"public_url"}},
		"a bare number for a time":     {change("45s", "45"), "", []string{"line 5", "45s"}},
		"a time that is not one":       {change("45s", "soon"), "", []string{"line 5", "soon"}},
		"no time at all":               {change("45s", "0s"), "", []string{"stall_timeout"}},
		"a wait of less than none":     {change("shutdown_delay: 5s", "shutdown_delay: -5s"), "", []string{"shutdown_delay"}},
		"a size that is not one":       {change("10MiB", "10 megs"), "", []string{"10 megs"}},
		"a size too big to count":      {change("10MiB", "99999999999GiB"), "", []string{"99999999999GiB"}},
		"no size limit":                {change("    max_bytes: 10MiB\n", ""), "", []string{"buckets.receipts", "size limit"}},
		"no types":                     {change("    allowed_types: [application/pdf, image/jpeg]\n", ""), "", []string{"buckets.receipts", "types"}},
		"an unknown visibility":        {change("visibility: public", "visibility: open"), "", []string{"buckets.avatars.visibility", "open"}},
		"an unknown delivery":          {change("delivery: redirect", "delivery: fast"), "", []string{"buckets.avatars.delivery", "fast"}},
		"no backend":                   {change("    backend: main\n", ""), "", []string{"buckets.receipts.backend"}},
		"a backend that is not there":  {change("backend: main", "backend: mian"), "", []string{"buckets.receipts.backend", "mian"}},
		"a backend with no kind":       {change("kind: s3, ", ""), "", []string{"backends.main", "kind"}},
		"a kind that is empty":         {change("kind: s3", "kind: ''"), "", []string{"backends.main: it needs a kind"}},
		"a kind that is a list":        {change("kind: s3", "kind: [s3]"), "", []string{"backends.main: it needs a kind"}},
		"an alias with no kind":        {change(twoBackends, " { main: &m { bucket: media }, cdn: *m }"), "", []string{"backends.cdn: it needs a kind"}},
		"one changed by a variable":    {change(twoBackends, " { main: &m { bucket: media }, cdn: *m }"), "STORELET_BACKENDS__CDN__BUCKET=x", []string{"backends.cdn: it needs a kind"}},
		"backends in a list":           {change(twoBackends, " [{ kind: s3 }, { kind: s3 }]"), "", []string{"line 12", "cannot unmarshal"}},
		"a client that is a list":      {small + "clients: [[name, billing]]", "", []string{"line 7", "cannot unmarshal"}},
		"a backend that is a word":     {change("{ kind: s3, bucket: media }", "s3"), "", []string{"backends.main"}},
		"a bad backend name":           {change("main: { kind", "Main-1: { kind"), "", []string{"Main-1"}},
		"a bad bucket name":            {change("  receipts:\n", "  Receipts:\n"), "", []string{"Receipts"}},
		"a bucket in the holding area": {change("path: Old Avatars", "path: _pending/x"), "", []string{"buckets.avatars.path"}},
		"a cache_control of two lines": {change("cache_control: public, max-age=60", `cache_control: "a\nb"`), "", []string{"cache_control"}},
		"a cache_control with accents": {change("cache_control: public, max-age=60", "cache_control: público"), "", []string{"cache_control"}},
		// A cache in front of storelet would hand a private file to anybody.
		"a private file for every cache":      {change("visibility: public", "visibility: private"), "", []string{"buckets.avatars.cache_control", "private"}},
		"a private file that some may keep":   {private("max-age=60"), "", []string{"buckets.avatars.cache_control"}},
		"a private file with one header kept": {private(`private="x-request-id", max-age=60`), "", []string{"buckets.avatars.cache_control"}},
		"a client with no name":               {change("name: billing", "name: ''"), "", []string{"clients[0]", "name"}},
		"two clients with one name":           {full + "  - { name: billing, key_hashes: [x], allow: [] }\n", "", []string{"clients[1]", "billing"}},
		"a sweep that is too eager":           {change("sweep_after: 48h", "sweep_after: 1h"), "", []string{"sweep_after", "7h"}},
		"an unknown log level":                {change("log_level: debug", "log_level: loud"), "", []string{"log_level", "loud"}},
		"an unknown log format":               {change("log_format: text", "log_format: xml"), "", []string{"log_format", "xml"}},
		"a wildcard among origins":            {change("[https://app.example.com]", "[https://*.example.com]"), "", []string{"cors_origins"}},
		"an origin with no scheme":            {change("[https://app.example.com]", "[app.example.com]"), "", []string{"cors_origins"}},
		"an origin with no host":              {change("[https://app.example.com]", "['https://']"), "", []string{"cors_origins"}},
		"an origin with a path":               {change("[https://app.example.com]", "[https://app.example.com/x]"), "", []string{"cors_origins"}},
		"the wrong type":                      {change("cors_origins: [https://app.example.com]", "cors_origins: {a: b}"), "", []string{"line 4"}},
		"a list of buckets":                   {change("buckets:\n", "buckets: []\nbackends2:\n"), "", []string{"buckets"}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := load(t, tc.yaml, tc.env)
			if err == nil {
				t.Fatal("no error")
			}
			for _, want := range tc.says {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the error does not say %q: %v", want, err)
				}
			}
			if strings.Contains(err.Error(), "line 0") {
				t.Errorf("there is no line 0: %v", err)
			}
			if !strings.HasPrefix(err.Error(), "config: ") || !strings.Contains(err.Error(), "/storelet.yaml:") {
				t.Errorf("it does not say in which file: %v", err)
			}
		})
	}
}

// A first config has more than one thing wrong with it. Each has a line, and
// each line says what it is about.
func TestEveryMistakeIsReportedAtOnce(t *testing.T) {
	_, err := load(t, `
public_url: nope
log_level: loud
backends:
  main: { kind: local }
buckets:
  avatars: { backend: main }
  receipts: { backend: other, path: ../x, max_bytes: 10MiB, allowed_types: [pdf, image/png, png] }
  Photos: { backend: main, max_bytes: 1MiB, allowed_types: ['*/*'] }
clients:
  - name: web
    key_hashes: [stl_abc]
    allow:
      - { bucket: avatar, prefix: u, actions: [reed, list, right] }
      - { bucket: avatars, prefix: ../ }
  - name: billing
    allow: [{ bucket: receipts, actions: [read] }]
  - allow: [{ bucket: avatars, actions: [read] }]
  - { name: web, key_hashes: [] }
`)
	want := []string{
		`public_url: set it to the address callers use, such as https://media.example.com`,
		`log_level: "loud" is not one of debug, info, warn, error`,
		`buckets.Photos: invalid bucket name: "Photos"`,
		`buckets.avatars: invalid upload rules: the size limit must be above zero`,
		`buckets.avatars: invalid upload rules: name the allowed types, or "*/*" for any`,
		`buckets.receipts.backend: there is no backend "other"`,
		`buckets.receipts.path: invalid folder: "../x"`,
		`buckets.receipts: invalid upload rules: type "pdf"`,
		`buckets.receipts: invalid upload rules: type "png"`,
		`clients[2]: it needs a name`,
		`clients[3]: there are two clients called "web"`,
		`client "web": there is no bucket "avatar"`,
		`client "web": prefix "u" must end with a slash: "u/"`,
		`client "web": unknown action "reed"; use read, write, delete or list`,
		`client "web": unknown action "right"; use read, write, delete or list`,
		`client "web": invalid prefix: "../"`,
		`client "web": the rule for bucket "avatars" has no actions`,
		`client "billing" has no key_hashes`,
		"client \"web\": a key hash looks like sha256:<64 hex digits>; make one with `storelet keys new`",
	}
	if err == nil {
		t.Fatal("no error")
	}
	_, said, _ := strings.Cut(err.Error(), "\n") // the first line is the file's name
	if said != strings.Join(want, "\n") {
		t.Errorf("it says:\n%s\n\nwant:\n%s", said, strings.Join(want, "\n"))
	}
}

func TestNoSigningKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.yaml")
	if err := os.WriteFile(path, []byte(small), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := config.Load(path, nil, nil); err == nil || !strings.Contains(err.Error(), "STORELET_SIGNING_KEYS") {
		t.Errorf("err = %v", err)
	}
	if _, err := config.Load("/not/there.yaml", nil, nil); err == nil || !strings.Contains(err.Error(), "/not/there.yaml") {
		t.Errorf("err = %v", err)
	}
}

func TestAFlagForNoSetting(t *testing.T) {
	for _, yaml := range []string{small, small + "listen: ':80'"} {
		path := filepath.Join(t.TempDir(), "c.yaml")
		if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, flag := range []string{"nonsense", "listen.port"} {
			if _, err := config.Load(path, []string{"STORELET_SIGNING_KEYS=x"}, map[string]string{flag: "x"}); err == nil || !strings.Contains(err.Error(), "--"+flag) {
				t.Errorf("--%s: err = %v", flag, err)
			}
		}
	}
}

func TestBackendDecodeRefusesWhatItDoesNotKnow(t *testing.T) {
	c := mustLoad(t, strings.Replace(small, "root: ./data", "rooot: ./data", 1))
	var into struct {
		Root string `yaml:"root"`
	}
	err := c.Backends["main"].Decode(&into)
	if err == nil || !strings.Contains(err.Error(), "backends.main") || !strings.Contains(err.Error(), `"rooot"`) || !strings.Contains(err.Error(), "line 4") {
		t.Errorf("err = %v", err)
	}
	c = mustLoad(t, strings.Replace(small, "root: ./data", "root: [a]", 1))
	if err := c.Backends["main"].Decode(&into); err == nil || !strings.HasPrefix(err.Error(), "backends.main: ") {
		t.Errorf("the wrong type: err = %v", err)
	}
	c = mustLoad(t, small, "STORELET_BACKENDS__MAIN__ID=me", "STORELET_BACKENDS__MAIN__PATHS=maybe")
	var typed struct {
		Root  string `yaml:"root"`
		ID    string `yaml:"id"`
		Paths bool   `yaml:"paths"`
	}
	if err := c.Backends["main"].Decode(&typed); err == nil || !strings.Contains(err.Error(), "STORELET_BACKENDS__MAIN__PATHS: ") || strings.Contains(err.Error(), "line 0") {
		t.Errorf("the wrong type in a variable: err = %v", err)
	}
}

// Kubernetes puts these into every pod beside a Service called storelet, and one
// called storelet-web. They are not from whoever wrote the config.
func TestAKubernetesServiceOfTheSameName(t *testing.T) {
	mustLoad(t, small,
		"STORELET_SERVICE_HOST=10.0.0.11", "STORELET_SERVICE_PORT=8080", "STORELET_SERVICE_PORT_HTTP=8080",
		"STORELET_PORT=tcp://10.0.0.11:8080", "STORELET_PORT_8080_TCP=tcp://10.0.0.11:8080",
		"STORELET_PORT_8080_TCP_PROTO=tcp", "STORELET_PORT_8080_TCP_PORT=8080", "STORELET_PORT_8080_TCP_ADDR=10.0.0.11",
		"STORELET_WEB_SERVICE_HOST=10.0.0.12", "STORELET_WEB_PORT=udp://10.0.0.12:53", "STORELET_WEB_PORT_53_UDP_ADDR=10.0.0.12")
	// These are, from somebody who hopes that they do something.
	for _, kv := range []string{"STORELET_PORT=8080", "STORELET_WEB_PORT=8080", "STORELET_SERVICE=x", "STORELET_HOST=10.0.0.11"} {
		name, _, _ := strings.Cut(kv, "=")
		if _, err := load(t, small, kv); err == nil || !strings.Contains(err.Error(), name+": ") {
			t.Errorf("%s: err = %v; want one that names it", kv, err)
		}
	}
}

// A field that is only for tests is no setting, by any name.
func TestFieldsThatAreNotSettings(t *testing.T) {
	for _, line := range []string{"lisen: x", `"": x`} {
		if _, err := load(t, line); err == nil || !strings.HasSuffix(err.Error(), "buckets, clients") {
			t.Errorf("%s: err = %v; want one that lists the real settings alone", line, err)
		}
	}
	var into struct {
		Root   string `yaml:"root"`
		Hidden any    `yaml:"-"`
	}
	for _, name := range []string{"'-'", "hidden"} {
		c := mustLoad(t, strings.Replace(small, "root: ./data", "root: ./data, "+name+": x", 1))
		if err := c.Backends["main"].Decode(&into); err == nil || !strings.HasSuffix(err.Error(), "there is root") {
			t.Errorf("%s: err = %v; want one that lists the real settings alone", name, err)
		}
	}
}

func TestYAMLAnchors(t *testing.T) {
	c := mustLoad(t, `
public_url: http://localhost:8080
backends:
  main: &disk { kind: local, root: ./data }
  same: *disk
buckets:
  one: &shared { backend: main, max_bytes: 1KiB, allowed_types: ['*/*'] }
  two: { <<: *shared, visibility: public }
  three: *shared
`, "STORELET_BUCKETS__THREE__MAX_BYTES=5KiB")
	buckets := c.AppBuckets()
	if len(buckets) != 3 || !buckets[2].Public || buckets[0].Rules.MaxBytes() != 1024 || buckets[1].Rules.MaxBytes() != 5*1024 {
		t.Errorf("buckets = %+v", buckets)
	}

	// What a variable changes for one stays as it was for the other, however
	// deep it is.
	twins := strings.NewReplacer("main: {", "main: &disk {", "root: ./data }", "inner: { name: a } }\n  same: *disk").Replace(small)
	c = mustLoad(t, twins, "STORELET_BACKENDS__SAME__INNER__NAME=b")
	for name, want := range map[string]string{"main": "a", "same": "b"} {
		var into struct {
			Inner struct {
				Name string `yaml:"name"`
			} `yaml:"inner"`
		}
		if err := c.Backends[name].Decode(&into); err != nil || into.Inner.Name != want {
			t.Errorf("%s has %q, %v; want %q", name, into.Inner.Name, err, want)
		}
	}
}

func TestWhatAPrivateBucketMayTellCaches(t *testing.T) {
	for _, value := range []string{"private", "Private, max-age=60", "max-age=60, private", "no-store", "max-age=0,no-cache"} {
		yaml := strings.NewReplacer("visibility: public", "visibility: private", "public, max-age=60", value).Replace(full)
		buckets := mustLoad(t, yaml).AppBuckets()
		if got := buckets[0]; got.Name.String() != "avatars" || got.CacheControl != value {
			t.Errorf("%s = %q, want %q", got.Name, got.CacheControl, value)
		}
	}
}

// An adapter's struct may hold defaults, which a setting replaces.
func TestAListReplacesItsDefault(t *testing.T) {
	into := struct {
		Words config.List `yaml:"words"`
	}{config.List{"usual"}}
	c := mustLoad(t, strings.Replace(small, "root: ./data", "words: 'a, b'", 1))
	if err := c.Backends["main"].Decode(&into); err != nil || !slices.Equal(into.Words, []string{"a", "b"}) {
		t.Errorf("words = %q, %v", into.Words, err)
	}
}

func FuzzLoad(f *testing.F) {
	f.Add(full)
	f.Add("a: &a [*a]")
	f.Add("buckets: {a: &x {<<: *x}}")
	f.Fuzz(func(t *testing.T, yaml string) {
		c, err := load(t, yaml)
		if err != nil {
			return
		}
		for _, b := range c.AppBuckets() {
			if b.Rules.MaxBytes() <= 0 || b.CacheControl == "" {
				t.Errorf("Load let through %+v", b)
			}
		}
	})
}
