// Package logaudit is the AuditSink that writes one JSON line for each entry.
package logaudit

import (
	"context"
	"io"
	"log/slog"

	"github.com/IbiliAze/storelet/internal/ports"
)

// Sink writes entries to w. A write that fails is lost: a full disk must not
// stop people reading their files.
type Sink struct{ handler slog.Handler }

var _ ports.AuditSink = (*Sink)(nil)

// New returns a sink. The handler does its own locking.
func New(w io.Writer) *Sink { return &Sink{handler: slog.NewJSONHandler(w, nil)} }

func (s *Sink) Record(ctx context.Context, e ports.AuditEntry) {
	r := slog.NewRecord(e.At, slog.LevelInfo, "audit", 0)
	for _, f := range []struct{ name, value string }{
		{"request_id", ports.RequestID(ctx)}, {"client", e.Client}, {"action", e.Action}, {"bucket", e.Bucket},
		{"target", e.Target}, {"decision", e.Decision}, {"outcome", e.Outcome},
	} {
		if f.value != "" {
			r.AddAttrs(slog.String(f.name, f.value))
		}
	}
	_ = s.handler.Handle(ctx, r)
}
