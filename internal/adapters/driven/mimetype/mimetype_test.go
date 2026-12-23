package mimetype_test

import (
	"archive/zip"
	"bytes"
	"strings"
	"testing"

	"github.com/IbiliAze/storelet/internal/adapters/driven/mimetype"
	"github.com/IbiliAze/storelet/internal/domain"
	"github.com/IbiliAze/storelet/internal/testkit"
)

func zipOf(t *testing.T, names ...string) []byte {
	t.Helper()
	var b bytes.Buffer
	w := zip.NewWriter(&b)
	for _, n := range names {
		f, err := w.Create(n)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write([]byte("<xml/>")); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestDetect(t *testing.T) {
	const docx = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	wav := []byte("RIFF\x24\x00\x00\x00WAVEfmt \x10\x00\x00\x00")
	mp4 := []byte("\x00\x00\x00\x18ftypisom\x00\x00\x02\x00isomiso2")
	for name, tc := range map[string]struct {
		head     []byte
		declared string
		want     string
		relation domain.Relation
		text     bool
	}{
		"a picture, as declared":             {testkit.PNG, "image/png", "image/png", domain.SameType, false},
		"nothing declared":                   {testkit.PNG, "", "image/png", domain.Unrelated, false},
		"a picture called another":           {testkit.PNG, "image/jpeg", "image/png", domain.Unrelated, false},
		"another name for the same thing":    {wav, "audio/x-wav", "audio/wav", domain.SameType, false},
		"a program called a picture":         {testkit.Program, "image/png", "", domain.Unrelated, false},
		"a document":                         {zipOf(t, "[Content_Types].xml", "_rels/.rels", "word/document.xml"), docx, docx, domain.SameType, false},
		"a document called what it also is":  {zipOf(t, "[Content_Types].xml", "_rels/.rels", "word/document.xml"), "application/zip", docx, domain.Compatible, false},
		"a document that looks like any zip": {zipOf(t, "a", "b", "c", "d", "e", "f", "g"), docx, "application/zip", domain.Compatible, false},
		"sound in a container used for film": {mp4, "audio/mp4", "video/mp4", domain.Compatible, false},
		"unknown bytes called a picture":     {[]byte{0, 1, 2, 3, 0xfe}, "image/png", "application/octet-stream", domain.Unrelated, false},
		"plain text":                         {[]byte("hello there"), "text/markdown", "text/plain", domain.Unrelated, true},
		"a page":                             {[]byte("<html><script>1</script></html>"), "text/html", "text/html", domain.SameType, true},
		"a page called plain text":           {[]byte("<html><script>1</script></html>"), "text/plain", "text/html", domain.Compatible, true},
		"a drawing with script":              {[]byte(`<svg xmlns="http://www.w3.org/2000/svg"><script/></svg>`), "image/png", "image/svg+xml", domain.Unrelated, true},
	} {
		t.Run(name, func(t *testing.T) {
			var declared domain.MediaType
			if tc.declared != "" {
				declared = testkit.MediaType(tc.declared)
			}
			got := mimetype.Detector{}.Detect(tc.head, declared)
			if tc.want != "" && got.Type.String() != tc.want {
				t.Errorf("Type = %s, want %s", got.Type, tc.want)
			}
			if got.Declared != tc.relation || got.Text != tc.text {
				t.Errorf("Declared = %v, Text = %v; want %v, %v", got.Declared, got.Text, tc.relation, tc.text)
			}
		})
	}
}

// The fakes in testkit and the real library must agree, or the use-case tests
// prove nothing about the program.
func TestTheFakeDetectorAgrees(t *testing.T) {
	for _, head := range [][]byte{testkit.PNG, testkit.JPEG, testkit.PDF, []byte("some text")} {
		real, fake := mimetype.Detector{}.Detect(head, domain.MediaType{}), testkit.Detector{}.Detect(head, domain.MediaType{})
		if real != fake {
			t.Errorf("%q: real %+v, fake %+v", head[:4], real, fake)
		}
	}
}

func FuzzDetect(f *testing.F) {
	f.Add([]byte("PK\x03\x04"), "application/zip")
	f.Add([]byte("<svg"), "image/svg+xml")
	f.Fuzz(func(t *testing.T, head []byte, declared string) {
		m, err := domain.ParseMediaType(declared)
		if err != nil {
			t.Skip()
		}
		d := mimetype.Detector{}.Detect(head, m)
		if d.Type.IsZero() || strings.Contains(d.Type.String(), ";") {
			t.Errorf("Type = %q", d.Type)
		}
	})
}
