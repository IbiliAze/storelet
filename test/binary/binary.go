// Package binary builds storelet and runs it the way people do: as a program,
// with a config file and an environment of its own.
package binary

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

var built string // the program's path, set by Main

// Main is what a package that uses this one calls from TestMain. It builds the
// program, with the flags in STORELET_TEST_BUILDFLAGS if there are any:
// `make cover` asks for -cover there and names the place for the counts in
// GOCOVERDIR.
func Main(m *testing.M) { os.Exit(run(m)) }

func run(m *testing.M) (code int) {
	dir, err := os.MkdirTemp("", "storelet-binary-")
	if err == nil {
		defer func() { _ = os.RemoveAll(dir) }()
		built = filepath.Join(dir, "storelet")
		args := append([]string{"build", "-tags", "disable_grpc_modules", "-o", built}, strings.Fields(os.Getenv("STORELET_TEST_BUILDFLAGS"))...)
		cmd := exec.Command("go", append(args, "github.com/IbiliAze/storelet/cmd/storelet")...)
		cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
		err = cmd.Run()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "building storelet:", err)
		return 1
	}
	return m.Run()
}

// readSources lets Go know that a test depends on the program. Go answers from
// its cache when nothing has changed that a test opened, and it does not see
// that Main ran a build.
var readSources = sync.OnceFunc(func() {
	root := filepath.Join("..", "..")
	_, _ = os.Stat(filepath.Join(root, "go.mod"))
	for _, folder := range []string{"api", "client", "cmd", "internal"} {
		_ = filepath.WalkDir(filepath.Join(root, folder), func(_ string, _ fs.DirEntry, err error) error { return err })
	}
})

// Program is storelet with a config and an environment.
type Program struct {
	Dir    string   // a folder of the test's own
	Config string   // the config file in it
	Env    []string // the whole environment, but for what every program needs

	t *testing.T
}

// New writes a config down.
func New(t *testing.T, config string, env ...string) *Program {
	t.Helper()
	readSources()
	p := &Program{t: t, Dir: t.TempDir(), Env: env}
	p.Config = filepath.Join(p.Dir, "storelet.yaml")
	p.Write(config)
	return p
}

// Write changes the config, in which $DIR is the program's folder.
func (p *Program) Write(config string) {
	p.t.Helper()
	if err := os.WriteFile(p.Config, []byte(strings.ReplaceAll(config, "$DIR", p.Dir)), 0o600); err != nil {
		p.t.Fatal(err)
	}
}

// command inherits nothing that could change what storelet does.
func (p *Program) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, built, args...)
	cmd.Dir = p.Dir
	cmd.Env = append([]string{"STORELET_CONFIG=" + p.Config}, p.Env...)
	for _, name := range []string{"PATH", "HOME", "TMPDIR", "GOCOVERDIR"} {
		if v, ok := os.LookupEnv(name); ok {
			cmd.Env = append(cmd.Env, name+"="+v)
		}
	}
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 20 * time.Second
	return cmd
}

// Try runs one command to its end.
func (p *Program) Try(args ...string) (code int, stdout, stderr string) {
	p.t.Helper()
	var out, errOut bytes.Buffer
	cmd := p.command(p.t.Context(), args...)
	cmd.Stdout, cmd.Stderr = &out, &errOut
	var exit *exec.ExitError
	if err := cmd.Run(); err != nil && !errors.As(err, &exit) {
		p.t.Fatalf("storelet %v: %v", args, err)
	}
	return cmd.ProcessState.ExitCode(), out.String(), errOut.String()
}

// Run is Try for a command that must succeed.
func (p *Program) Run(args ...string) (stdout string) {
	p.t.Helper()
	code, stdout, stderr := p.Try(args...)
	if code != 0 {
		p.t.Fatalf("storelet %s: exit code %d\n%s%s", strings.Join(args, " "), code, stdout, stderr)
	}
	return stdout
}

// Server is a running `storelet serve`.
type Server struct {
	t          *testing.T
	cmd        *exec.Cmd
	cancel     context.CancelFunc
	log, audit *buffer
	stopped    bool
}

// Serve starts a server and waits until address answers.
func (p *Program) Serve(address string) *Server {
	p.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{t: p.t, cancel: cancel, log: &buffer{}, audit: &buffer{}}
	s.cmd = p.command(ctx, "serve")
	s.cmd.Stdout, s.cmd.Stderr = s.audit, s.log
	if err := s.cmd.Start(); err != nil {
		cancel()
		p.t.Fatal(err)
	}
	p.t.Cleanup(s.Stop)
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+address+"/readyz", nil)
		if res, err := http.DefaultClient.Do(req); err == nil {
			_ = res.Body.Close()
			if res.StatusCode == http.StatusOK {
				return s
			}
		}
		if time.Now().After(deadline) || s.exited() {
			p.t.Fatalf("storelet serve never answered at %s:\n%s", address, s.log)
		}
	}
}

// exited reports whether the server has given up. A signal of 0 only asks.
func (s *Server) exited() bool { return strings.HasPrefix(s.log.String(), "storelet:") }

// Stop ends the server as an operator's machine would, and expects it to go
// quietly.
func (s *Server) Stop() {
	s.t.Helper()
	if s.stopped {
		return
	}
	s.stopped = true
	// Go's client may have opened a connection it never used, and Go's server
	// gives such a one five seconds before it stops.
	http.DefaultClient.CloseIdleConnections()
	s.cancel()
	_ = s.cmd.Wait()
	if code := s.cmd.ProcessState.ExitCode(); code != 0 {
		s.t.Errorf("storelet serve: exit code %d\n%s", code, s.log)
	}
}

// Log is what the server has written to standard error so far.
func (s *Server) Log() string { return s.log.String() }

// Audit is what it has written to standard output.
func (s *Server) Audit() string { return s.audit.String() }

// Address finds a free port on this machine. The config needs to know it, to
// say where links point.
func Address(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().String()
}

type buffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *buffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *buffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}
