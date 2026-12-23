// Package servers finds the storage servers that the integration tests need.
// `docker compose -f compose.dev.yaml up` starts all of them.
package servers

import (
	"os"
	"testing"
)

// Need returns the address in an environment variable. Without it the test is
// skipped, or fails if STORELET_TEST_REQUIRE_SERVERS is set, as it is in CI:
// a suite that skipped everything would look the same as one that passed.
func Need(t *testing.T, variable string) string {
	t.Helper()
	address := os.Getenv(variable)
	if address == "" {
		if os.Getenv("STORELET_TEST_REQUIRE_SERVERS") != "" {
			t.Fatalf("%s is not set, and this run must not skip", variable)
		}
		t.Skipf("%s is not set; see `make test-integration`", variable)
	}
	return address
}
