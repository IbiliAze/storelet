package domain_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/IbiliAze/storelet/internal/domain"
)

func mt(t testing.TB, s string) domain.MediaType {
	t.Helper()
	m, err := domain.ParseMediaType(s)
	if err != nil {
		t.Fatalf("ParseMediaType(%q): %v", s, err)
	}
	return m
}

func TestParseMediaType(t *testing.T) {
	for in, want := range map[string]string{
		"image/png":                 "image/png",
		"IMAGE/PNG":                 "image/png",
		"text/plain; charset=utf-8": "text/plain",
		"image/svg+xml":             "image/svg+xml",
	} {
		if got := mt(t, in).String(); got != want {
			t.Errorf("ParseMediaType(%q) = %q, want %q", in, got, want)
		}
	}
	for _, in := range []string{"", "png", "image/", "/png", "image/*", "image/png\r\nX: y", "a b/c"} {
		if _, err := domain.ParseMediaType(in); !errors.Is(err, domain.ErrInvalidMediaType) {
			t.Errorf("ParseMediaType(%q) err = %v, want ErrInvalidMediaType", in, err)
		}
	}
	if !(domain.MediaType{}).IsZero() || mt(t, "image/png").IsZero() {
		t.Error("only the zero MediaType is zero")
	}
}

func TestRiskyTypes(t *testing.T) {
	for in, want := range map[string]struct{ risky, harmless bool }{
		"text/html": {risky: true}, "application/xhtml+xml": {risky: true}, "image/svg+xml": {risky: true},
		// XML by its other names. A browser shows what a namespace in it says is a
		// page as one.
		"text/xml": {risky: true}, "application/xml": {risky: true}, "text/xsl": {risky: true}, "text/rdf": {risky: true}, "model/x3d+xml": {risky: true},
		// Parts, each with a type of its own.
		"multipart/x-mixed-replace": {risky: true}, "multipart/mixed": {risky: true},
		"text/javascript": {risky: true}, "application/javascript": {risky: true}, "application/x-javascript": {risky: true},
		"text/ecmascript": {risky: true}, "text/jscript": {risky: true}, "text/javascript1.5": {risky: true}, "text/livescript": {risky: true},

		"image/png": {harmless: true}, "image/x-nobody-knows": {harmless: true}, "video/mp4": {harmless: true}, "audio/mpeg": {harmless: true},
		"font/woff2": {harmless: true}, "application/pdf": {harmless: true}, "text/plain": {harmless: true}, "text/csv": {harmless: true}, "application/json": {harmless: true},

		// Not known to run script, and not known not to.
		"text/x-nobody-knows": {}, "application/zip": {}, "application/octet-stream": {}, "text/css": {},
	} {
		if m := mt(t, in); m.Risky() != want.risky || m.Harmless() != want.harmless {
			t.Errorf("%s: risky %v and harmless %v, want %+v", in, m.Risky(), m.Harmless(), want)
		}
	}
}

// What the bytes are is one thing and what the caller says they are is another.
func TestReconcile(t *testing.T) {
	const docx = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	found := func(name string, declared domain.Relation, text bool) domain.Detection {
		return domain.Detection{Type: mt(t, name), Declared: declared, Text: text}
	}
	tests := []struct {
		name     string
		declared string
		detected domain.Detection
		want     string // "" for refused
	}{
		{"nothing declared takes what the bytes say", "", found("image/png", domain.Unrelated, false), "image/png"},
		{"octet-stream says nothing", "application/octet-stream", found("image/png", domain.Compatible, false), "image/png"},
		{"declared and detected agree", "image/png", found("image/png", domain.SameType, false), "image/png"},
		{"another name becomes the usual one", "image/jpg", found("image/jpeg", domain.SameType, false), "image/jpeg"},
		{"a truthful general name is kept", "application/zip", found(docx, domain.Compatible, false), "application/zip"},
		{"a document that starts like any zip", docx, found("application/zip", domain.Compatible, false), docx},
		{"a program called a picture", "image/png", found("application/x-elf", domain.Unrelated, false), ""},
		{"a picture called another picture", "image/gif", found("image/png", domain.Unrelated, false), ""},
		{"unknown bytes called a picture", "image/png", found("application/octet-stream", domain.Unrelated, false), ""},
		{"unknown bytes, nothing declared", "", found("application/octet-stream", domain.Unrelated, false), "application/octet-stream"},
		{"plain text may be any kind of text", "text/csv", found("text/plain", domain.Unrelated, true), "text/csv"},
		{"plain text may be json", "application/json", found("text/plain", domain.Unrelated, true), "application/json"},
		{"plain text may be a kind of json", "application/ld+json", found("text/plain", domain.Unrelated, true), "application/ld+json"},
		{"plain text may be a kind of xml", "application/atom+xml", found("text/plain", domain.Unrelated, true), "application/atom+xml"},
		{"plain text may be html, which is then risky", "text/html", found("text/plain", domain.Unrelated, true), "text/html"},
		{"markdown that opens with a tag", "text/markdown", found("text/html", domain.Unrelated, true), "text/markdown"},
		{"plain text is not a picture", "image/png", found("text/plain", domain.Unrelated, true), ""},
		{"a picture is not text", "text/plain", found("image/png", domain.Unrelated, false), ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var declared domain.MediaType
			if tc.declared != "" {
				declared = mt(t, tc.declared)
			}
			got, err := domain.Reconcile(declared, tc.detected)
			if tc.want == "" {
				if !errors.Is(err, domain.ErrTypeMismatch) {
					t.Fatalf("err = %v, want ErrTypeMismatch", err)
				}
				return
			}
			if err != nil || got.String() != tc.want {
				t.Errorf("got %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

func TestUploadRules(t *testing.T) {
	rules, err := domain.NewUploadRules(100, []string{"Application/PDF", "image/*"})
	if err != nil {
		t.Fatal(err)
	}
	if rules.MaxBytes() != 100 {
		t.Errorf("MaxBytes = %d", rules.MaxBytes())
	}
	if err := rules.CheckSize(100); err != nil {
		t.Errorf("exactly the limit must pass: %v", err)
	}
	if err := rules.CheckSize(101); !errors.Is(err, domain.ErrTooLarge) {
		t.Errorf("one over the limit: err = %v, want ErrTooLarge", err)
	}
	for in, ok := range map[string]bool{"application/pdf": true, "image/png": true, "video/mp4": false, "application/zip": false} {
		err := rules.CheckType(mt(t, in))
		if ok && err != nil || !ok && !errors.Is(err, domain.ErrTypeNotAllowed) {
			t.Errorf("CheckType(%s) = %v, want allowed=%v", in, err, ok)
		}
	}

	anything, err := domain.NewUploadRules(1, []string{"*/*"})
	if err != nil {
		t.Fatal(err)
	}
	if err := anything.CheckType(mt(t, "application/x-elf")); err != nil {
		t.Errorf("*/* must allow anything: %v", err)
	}
}

func TestNewUploadRulesRefusesNonsense(t *testing.T) {
	for name, tc := range map[string]struct {
		max   int64
		types []string
		says  string
	}{
		"no size limit":  {0, []string{"image/png"}, "the size limit must be above zero"},
		"negative limit": {-1, []string{"image/png"}, "the size limit must be above zero"},
		"no types":       {1, nil, "name the allowed types"},
		"bad type":       {1, []string{"png"}, `"png"`},
		"bad wildcard":   {1, []string{"*/png"}, `"*/png"`},
		"empty family":   {1, []string{"/*"}, `"/*"`},
	} {
		t.Run(name, func(t *testing.T) {
			rules, err := domain.NewUploadRules(tc.max, tc.types)
			if !errors.Is(err, domain.ErrInvalidRules) || !strings.Contains(err.Error(), tc.says) {
				t.Errorf("err = %v, want ErrInvalidRules and %s", err, tc.says)
			}
			if rules.MaxBytes() != 0 {
				t.Errorf("there are rules all the same: %+v", rules)
			}
		})
	}
}

func TestNewUploadRulesSaysAllThatIsWrong(t *testing.T) {
	const none, bad = "invalid upload rules: the size limit must be above zero\n", `invalid upload rules: type "png"`
	if _, err := domain.NewUploadRules(0, []string{"png", "image/*", "jpg"}); err == nil || err.Error() != none+bad+"\n"+`invalid upload rules: type "jpg"` {
		t.Errorf("err = %v", err)
	}
	if _, err := domain.NewUploadRules(0, nil); err == nil || err.Error() != none+`invalid upload rules: name the allowed types, or "*/*" for any` {
		t.Errorf("err = %v", err)
	}
}

func TestStoredMediaType(t *testing.T) {
	for in, want := range map[string]string{
		"image/png": "image/png", "text/plain; charset=utf-8": "text/plain",
		"": "application/octet-stream", "rubbish": "application/octet-stream",
	} {
		if got := domain.StoredMediaType(in).String(); got != want {
			t.Errorf("StoredMediaType(%q) = %q, want %q", in, got, want)
		}
	}
}
