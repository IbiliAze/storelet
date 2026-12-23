// Package mimetype is the TypeDetector on the gabriel-vasile/mimetype library,
// which reads a file's signature and never its name.
package mimetype

import (
	"github.com/gabriel-vasile/mimetype"

	"github.com/IbiliAze/storelet/internal/domain"
	"github.com/IbiliAze/storelet/internal/ports"
)

// Detector has no settings.
type Detector struct{}

var _ ports.TypeDetector = Detector{}

func (Detector) Detect(head []byte, declared domain.MediaType) domain.Detection {
	found := mimetype.Detect(head)
	// The library names only valid types.
	name, _ := domain.ParseMediaType(found.String())
	d := domain.Detection{Type: name, Text: within(found, "text/plain")}
	if declared.IsZero() {
		return d
	}
	switch known := mimetype.Lookup(declared.String()); {
	case found.Is(declared.String()):
		d.Declared = domain.SameType
	case within(found, declared.String()), known != nil && within(known, found.String()):
		d.Declared = domain.Compatible
	}
	return d
}

// within reports whether m is the named type or a kind of it. The root of the
// library's tree, which means only "bytes", does not count.
func within(m *mimetype.MIME, name string) bool {
	for ; m.Parent() != nil; m = m.Parent() {
		if m.Is(name) {
			return true
		}
	}
	return false
}
