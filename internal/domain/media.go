package domain

import (
	"errors"
	"fmt"
	"mime"
	"regexp"
	"strings"
)

var (
	ErrInvalidMediaType = errors.New("invalid media type")
	ErrInvalidRules     = errors.New("invalid upload rules")
	ErrTypeMismatch     = errors.New("the file is not the type it was declared as")
	ErrTypeNotAllowed   = errors.New("this type of file is not allowed in this bucket")
	ErrTooLarge         = errors.New("the file is too large")
)

const octetStream = "application/octet-stream"

var mediaTypeRe = regexp.MustCompile(`^[a-z0-9][a-z0-9!#$&^_.+-]*/[a-z0-9][a-z0-9!#$&^_.+-]*$`)

// MediaType is a type and subtype such as "image/png", in lower case and
// without parameters.
type MediaType struct{ name string }

// ParseMediaType reads a Content-Type, dropping its parameters.
func ParseMediaType(s string) (MediaType, error) {
	name, _, err := mime.ParseMediaType(s)
	if err != nil || !mediaTypeRe.MatchString(name) {
		return MediaType{}, fmt.Errorf("%w: %s", ErrInvalidMediaType, clip(s))
	}
	return MediaType{name: name}, nil
}

// StoredMediaType reads what a provider says a file's type is. A file that
// something else put there may have none, or nonsense.
func StoredMediaType(s string) MediaType {
	m, err := ParseMediaType(s)
	if err != nil {
		return MediaType{name: octetStream}
	}
	return m
}

func (m MediaType) String() string { return m.name }

// IsZero reports whether no type was given.
func (m MediaType) IsZero() bool { return m.name == "" }

var (
	riskyRe    = regexp.MustCompile(`^(text/(html|xml|xsl|rdf|jscript|livescript)|application/xml|multipart/.*|.*\+xml|.*(java|ecma)script.*)$`)
	harmlessRe = regexp.MustCompile(`^((image|audio|video|font)/.*|application/(pdf|json)|text/(plain|csv))$`)
)

// Risky reports whether a browser is known to run script from a file of this
// type: pages, script, all of XML, and what has parts with types of their own.
// Such a file is only ever sent as a download, and only by storelet itself.
func (m MediaType) Risky() bool { return riskyRe.MatchString(m.name) }

// Harmless reports whether a file of this type is known to run none. What is
// neither is shown where script cannot run.
func (m MediaType) Harmless() bool { return !m.Risky() && harmlessRe.MatchString(m.name) }

// textual reports whether bytes that are text could be this type. Text has no
// signature, so for text alone the caller's word is taken.
func (m MediaType) textual() bool {
	switch m.name {
	case "application/json", "application/javascript", "application/xml", "application/yaml", "application/toml":
		return true
	}
	return strings.HasPrefix(m.name, "text/") || strings.HasSuffix(m.name, "+json") || strings.HasSuffix(m.name, "+xml")
}

// Relation is how the type a caller declared stands to what the bytes are.
type Relation int

const (
	// Unrelated: the bytes are something else.
	Unrelated Relation = iota
	// SameType: it is this type, perhaps by another of its names.
	SameType
	// Compatible: it is true as well. Either it is broader, as a .docx is also
	// a zip, or the first bytes cannot tell the two apart.
	Compatible
)

// Detection is what a file's first bytes say it is.
type Detection struct {
	Type     MediaType
	Declared Relation
	Text     bool // whatever else it is, it is text
}

// Reconcile settles what to store a file as, given what the caller declared
// and what its bytes say. The bytes win. A declaration survives only if it is
// true, and a false one is an error rather than a correction: a caller that
// is wrong about a file should hear so.
func Reconcile(declared MediaType, d Detection) (MediaType, error) {
	switch {
	case declared.IsZero(), declared.name == octetStream, d.Declared == SameType:
		return d.Type, nil
	case d.Declared == Compatible, d.Text && declared.textual():
		return declared, nil
	}
	return MediaType{}, fmt.Errorf("%w: declared %s, found %s", ErrTypeMismatch, declared, d.Type)
}

// UploadRules is what a bucket accepts.
type UploadRules struct {
	maxBytes int64
	allowed  []string // "image/png", "image/*" or "*/*"
}

// NewUploadRules requires a size limit and at least one type. "*/*" is how a
// bucket says it takes anything, so that nobody gets there by leaving it out.
func NewUploadRules(maxBytes int64, allowed []string) (UploadRules, error) {
	var errs []error
	if maxBytes <= 0 {
		errs = append(errs, fmt.Errorf("%w: the size limit must be above zero", ErrInvalidRules))
	}
	if len(allowed) == 0 {
		errs = append(errs, fmt.Errorf(`%w: name the allowed types, or "*/*" for any`, ErrInvalidRules))
	}
	rules := UploadRules{maxBytes: maxBytes}
	for _, a := range allowed {
		pattern := strings.ToLower(a)
		// A family is checked as if it were one of its members.
		probe := pattern
		if family, ok := strings.CutSuffix(pattern, "/*"); ok && family != "*" {
			probe = family + "/x"
		}
		if probe != "*/*" && !mediaTypeRe.MatchString(probe) {
			errs = append(errs, fmt.Errorf("%w: type %s", ErrInvalidRules, clip(a)))
		}
		rules.allowed = append(rules.allowed, pattern)
	}
	if err := errors.Join(errs...); err != nil {
		return UploadRules{}, err
	}
	return rules, nil
}

// MaxBytes is the largest file the bucket takes.
func (r UploadRules) MaxBytes() int64 { return r.maxBytes }

// CheckSize refuses a file above the limit.
func (r UploadRules) CheckSize(n int64) error {
	if n > r.maxBytes {
		return fmt.Errorf("%w: the limit is %d bytes", ErrTooLarge, r.maxBytes)
	}
	return nil
}

// CheckType refuses a type the bucket does not list.
func (r UploadRules) CheckType(m MediaType) error {
	for _, pattern := range r.allowed {
		if pattern == "*/*" || pattern == m.name {
			return nil
		}
		if family, ok := strings.CutSuffix(pattern, "*"); ok && strings.HasPrefix(m.name, family) {
			return nil
		}
	}
	return fmt.Errorf("%w: %s", ErrTypeNotAllowed, m)
}
