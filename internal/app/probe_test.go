package app_test

import (
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/IbiliAze/storelet/internal/domain"
	"github.com/IbiliAze/storelet/internal/ports"
	"github.com/IbiliAze/storelet/internal/testkit"
)

func TestProbeUsesEveryPermissionAndLeavesNothing(t *testing.T) {
	w := newWorld(t)
	w.main.Before = func(method string, p domain.Path) error {
		if !p.IsPending() {
			t.Errorf("%s of %q, outside the holding area", method, p)
		}
		return nil
	}
	if got := w.svc.Probe(t.Context()); len(got) != 2 || got["main"] != nil || got["cdn"] != nil {
		t.Errorf("Probe = %v", got)
	}
	if calls := w.main.Calls(); !slices.Equal(calls, []string{"Put", "Get", "List", "Delete"}) {
		t.Errorf("calls = %v", calls)
	}
	if left := w.main.Paths(); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
}

func TestProbeSaysWhatIsNotAllowed(t *testing.T) {
	for _, step := range []string{"Put", "Get", "List", "Delete"} {
		w := newWorld(t)
		w.main.Before = failAt(step, ports.ErrUnavailable)
		got := w.svc.Probe(t.Context())
		if !errors.Is(got["main"], ports.ErrUnavailable) || !strings.HasPrefix(got["main"].Error(), strings.ToLower(step)) {
			t.Errorf("%s: %v", step, got["main"])
		}
		if got["cdn"] != nil {
			t.Errorf("%s: the other backend is blamed too: %v", step, got["cdn"])
		}
		if step == "Get" && len(w.main.Paths()) != 0 {
			t.Errorf("left behind: %v", w.main.Paths())
		}
	}
	w := newWorld(t)
	w.main.Before = func(method string, p domain.Path) error {
		if method == "Get" {
			w.main.Set(p.String(), testkit.PNG, "image/png")
		}
		return nil
	}
	if got := w.svc.Probe(t.Context()); got["main"] == nil || !strings.HasPrefix(got["main"].Error(), "get: what came back is not what was sent") {
		t.Errorf("another file came back: %v", got["main"])
	}

	w = newWorld(t)
	w.main.WrapBody = func(body io.ReadCloser) io.ReadCloser { return io.NopCloser(io.MultiReader(body, broken{})) }
	if got := w.svc.Probe(t.Context()); got["main"] == nil || !strings.Contains(got["main"].Error(), "connection reset") {
		t.Errorf("the file never ended: %v; want why", got["main"])
	}

	// With more than one thing wrong, the first is what to look into.
	w = newWorld(t)
	w.main.Before = func(method string, _ domain.Path) error {
		if method == "Get" || method == "Delete" {
			return ports.ErrUnavailable
		}
		return nil
	}
	if got := w.svc.Probe(t.Context()); got["main"] == nil || !strings.HasPrefix(got["main"].Error(), "get") {
		t.Errorf("neither read nor deleted: %v", got["main"])
	}
}
