package testkit

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/IbiliAze/storelet/internal/domain"
	"github.com/IbiliAze/storelet/internal/ports"
)

// Clock is a clock that moves only when told to.
type Clock struct {
	mu  sync.Mutex
	now time.Time
}

// NewClock starts at a fixed moment, and is not set to UTC: few machines are.
func NewClock() *Clock {
	return &Clock{now: time.Date(2026, 12, 23, 15, 0, 0, 0, time.FixedZone("elsewhere", 3*60*60))}
}

func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// Advance moves the clock on.
func (c *Clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// IDs counts: id1, id2, id3.
type IDs struct {
	mu sync.Mutex
	n  int
}

func (i *IDs) NewID() string {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.n++
	return fmt.Sprintf("id%d", i.n)
}

// Audit remembers every entry.
type Audit struct {
	mu      sync.Mutex
	entries []ports.AuditEntry
}

func (a *Audit) Record(_ context.Context, e ports.AuditEntry) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.entries = append(a.entries, e)
}

// Take returns the entries so far and forgets them.
func (a *Audit) Take() []ports.AuditEntry {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := a.entries
	a.entries = nil
	return out
}

// Sealer marks tokens with their purpose and hides nothing.
type Sealer struct{}

func (Sealer) Seal(purpose string, plain []byte) string {
	return purpose + "." + base64.RawURLEncoding.EncodeToString(plain)
}

func (Sealer) Open(purpose, token string) ([]byte, error) {
	body, ok := strings.CutPrefix(token, purpose+".")
	if !ok {
		return nil, ports.ErrInvalidToken
	}
	plain, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil {
		return nil, ports.ErrInvalidToken
	}
	return plain, nil
}

// Detector knows the few formats the tests use, by their real signatures.
type Detector struct{}

func (Detector) Detect(head []byte, declared domain.MediaType) domain.Detection {
	for _, f := range []struct{ magic, name string }{
		{"\x89PNG\r\n\x1a\n", "image/png"}, {"\xff\xd8\xff", "image/jpeg"},
		{"%PDF-", "application/pdf"}, {"\x7fELF", "application/x-elf"},
	} {
		if bytes.HasPrefix(head, []byte(f.magic)) {
			d := domain.Detection{Type: MediaType(f.name)}
			if d.Type == declared {
				d.Declared = domain.SameType
			}
			return d
		}
	}
	return domain.Detection{Type: MediaType("text/plain"), Text: true}
}

// Contents that the detectors, fake and real, agree about.
var (
	PNG     = append([]byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"), bytes.Repeat([]byte{7}, 5000)...)
	JPEG    = append([]byte("\xff\xd8\xff\xe0\x00\x10JFIF\x00"), bytes.Repeat([]byte{8}, 5000)...)
	PDF     = append([]byte("%PDF-1.7\n"), bytes.Repeat([]byte{9}, 5000)...)
	Program = append([]byte("\x7fELF\x02\x01\x01\x00\x00\x00\x00\x00\x00\x00\x00\x00\x02\x00\x3e\x00"), bytes.Repeat([]byte{1}, 5000)...)
)

// MediaType parses a type a test wrote by hand.
func MediaType(s string) domain.MediaType {
	m, err := domain.ParseMediaType(s)
	if err != nil {
		panic(err)
	}
	return m
}

// Key parses a key a test wrote by hand.
func Key(s string) domain.Key {
	k, err := domain.ParseKey(s)
	if err != nil {
		panic(err)
	}
	return k
}

// Bucket parses a bucket name a test wrote by hand.
func Bucket(s string) domain.BucketName {
	b, err := domain.ParseBucketName(s)
	if err != nil {
		panic(err)
	}
	return b
}

var (
	_ ports.Clock        = (*Clock)(nil)
	_ ports.IDs          = (*IDs)(nil)
	_ ports.AuditSink    = (*Audit)(nil)
	_ ports.Sealer       = Sealer{}
	_ ports.TypeDetector = Detector{}
)

// GoogleKey is a service account's key file, made up for one test.
func GoogleKey(t testing.TB) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	file, err := json.Marshal(map[string]string{
		"type": "service_account", "project_id": "p", "client_email": "storelet@p.iam.gserviceaccount.com", "token_uri": "https://token.invalid",
		"private_key": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(file)
}
