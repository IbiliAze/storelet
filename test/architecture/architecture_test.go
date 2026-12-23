// Package architecture keeps storelet's layers apart. ADR-0001 says what the
// rules are for; this is where they are enforced.
package architecture

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

const module = "github.com/IbiliAze/storelet"

// pkg is one package and what it imports, its tests left out.
type pkg struct {
	ImportPath string
	Imports    []string
}

// violations lists every import that breaks a rule.
func violations(pkgs []pkg) []string {
	var found []string
	for _, p := range pkgs {
		from := strings.TrimPrefix(p.ImportPath, module+"/")
		for _, imported := range p.Imports {
			to, ours := strings.CutPrefix(imported, module+"/")
			if why := broken(from, to, ours); why != "" {
				found = append(found, fmt.Sprintf("%s imports %s: %s", from, to, why))
			}
		}
	}
	return found
}

func broken(from, to string, ours bool) string {
	standard := !ours && !strings.Contains(strings.SplitN(to, "/", 2)[0], ".")
	switch {
	case from == "internal/domain" && !standard:
		return "the domain uses the standard library only"
	case from == "internal/ports" && !standard && to != "internal/domain":
		return "the ports know the domain only"
	case from == "internal/app" && !standard && to != "internal/domain" && to != "internal/ports":
		return "the use cases know the domain and the ports only"
	case strings.HasPrefix(from, "client") && ours:
		return "the client is for other people's programs and must stand alone"
	case adapter(from) != "" && adapter(to) != "" && adapter(from) != adapter(to):
		return "one adapter never imports another"
	case adapter(to) != "" && adapter(from) == "" && from != "cmd/storelet" && !strings.HasPrefix(from, "test/"):
		return "only cmd/storelet knows which adapters exist"
	case to == "internal/testkit" && !strings.HasPrefix(from, "test/"):
		return "the fakes are for tests"
	}
	return ""
}

// adapter names the adapter a package belongs to, or "".
func adapter(path string) string {
	rest, ok := strings.CutPrefix(path, "internal/adapters/")
	if !ok {
		return ""
	}
	parts := strings.SplitN(rest, "/", 3)
	return strings.Join(parts[:min(2, len(parts))], "/")
}

func TestLayers(t *testing.T) {
	cmd := exec.Command("go", "list", "-json=ImportPath,Imports", module+"/...")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	var pkgs []pkg
	for dec := json.NewDecoder(strings.NewReader(string(out))); ; {
		var p pkg
		if err := dec.Decode(&p); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		pkgs = append(pkgs, p)
	}
	for _, must := range []string{"internal/domain", "internal/ports", "internal/app"} {
		if !slices.ContainsFunc(pkgs, func(p pkg) bool { return p.ImportPath == module+"/"+must }) {
			t.Errorf("%s was not checked", must)
		}
	}
	for _, v := range violations(pkgs) {
		t.Error(v)
	}
}

// A guard that cannot fail guards nothing.
func TestTheGuardCatchesEachMistake(t *testing.T) {
	const (
		s3    = module + "/internal/adapters/driven/s3"
		local = module + "/internal/adapters/driven/local"
		http  = module + "/internal/adapters/driving/httpapi"
	)
	for name, tc := range map[string]struct {
		from, to string
		caught   bool
	}{
		"domain using a library":        {module + "/internal/domain", "github.com/google/uuid", true},
		"domain using the ports":        {module + "/internal/domain", module + "/internal/ports", true},
		"domain using the standard one": {module + "/internal/domain", "encoding/json", false},
		"ports using the app":           {module + "/internal/ports", module + "/internal/app", true},
		"app using an adapter":          {module + "/internal/app", s3, true},
		"app using a library":           {module + "/internal/app", "github.com/aws/aws-sdk-go-v2/aws", true},
		"app using the ports":           {module + "/internal/app", module + "/internal/ports", false},
		"one adapter using another":     {s3, local, true},
		"a driving one using a driven":  {http, local, true},
		"an adapter using its own part": {s3, s3 + "/internal/sign", false},
		"an adapter using the app":      {http, module + "/internal/app", false},
		"config using an adapter":       {module + "/internal/config", s3, true},
		"main using an adapter":         {module + "/cmd/storelet", s3, false},
		"the client using the app":      {module + "/client", module + "/internal/app", true},
		"the app using the fakes":       {module + "/internal/config", module + "/internal/testkit", true},
	} {
		t.Run(name, func(t *testing.T) {
			got := violations([]pkg{{ImportPath: tc.from, Imports: []string{tc.to}}})
			if (len(got) > 0) != tc.caught {
				t.Errorf("violations = %v, want caught=%v", got, tc.caught)
			}
		})
	}
}

// A release is built by other people's actions, with a token that can publish
// it. A tag can be moved to other code, and a commit cannot.
func TestActionsArePinned(t *testing.T) {
	workflows, err := filepath.Glob(filepath.Join("..", "..", ".github", "workflows", "*.yml"))
	if err != nil || len(workflows) == 0 {
		t.Fatal("no workflows", err)
	}
	pinned := regexp.MustCompile(`^[\w.-]+/[\w./-]+@[0-9a-f]{40} # v\d+\.\d+\.\d+$`) // Dependabot keeps both parts up to date
	for _, name := range workflows {
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(data), "\n") {
			if _, action, found := strings.Cut(line, "uses: "); found && !strings.HasPrefix(action, "./") && !pinned.MatchString(action) {
				t.Errorf("%s:%d: %s", filepath.Base(name), i+1, action)
			}
		}
	}
}
