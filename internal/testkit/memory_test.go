package testkit_test

import (
	"testing"

	"github.com/IbiliAze/storelet/internal/domain"
	"github.com/IbiliAze/storelet/internal/testkit"
	"github.com/IbiliAze/storelet/test/conformance"
)

// The fake is held to the same contract as the backends it stands in for.
func TestMemoryIsAnHonestBackend(t *testing.T) {
	clock := testkit.NewClock()
	m := testkit.NewMemory(clock)
	conformance.Run(t, conformance.Subject{
		Backend: m, Now: clock.Now,
		Plant: func(_ *testing.T, path string, data []byte, mediaType string) { m.Set(path, data, mediaType) },
		Send: func(_ *testing.T, req domain.SignedRequest, data []byte) int {
			m.Upload(req, data)
			return 200
		},
	})
}
