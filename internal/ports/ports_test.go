package ports_test

import (
	"testing"

	"github.com/IbiliAze/storelet/internal/ports"
)

func TestRequestID(t *testing.T) {
	if got := ports.RequestID(t.Context()); got != "" {
		t.Errorf("outside a request: %q", got)
	}
	if got := ports.RequestID(ports.WithRequestID(t.Context(), "a")); got != "a" {
		t.Errorf("got %q", got)
	}
}
