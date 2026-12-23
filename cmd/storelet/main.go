// Command storelet is one address for the files of every app, whichever
// provider holds them. This package is the only one that knows every adapter.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/IbiliAze/storelet/internal/adapters/driving/cli"
)

// Set by the release build.
var version, commit, date = "dev", "none", "unknown"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Environ(), os.Stdin, os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

// run is the program with nothing about the process baked in.
func run(ctx context.Context, args, environ []string, stdin io.Reader, stdout, stderr io.Writer) int {
	hc := outbound()
	defer hc.CloseIdleConnections()
	root := cli.New(cli.Deps{
		Operator: &operator{environ: environ, stdout: stdout, stderr: stderr, http: hc},
		Version:  fmt.Sprintf("%s (%s, %s)", version, commit, date),
		Getenv:   func(name string) string { return getenv(environ, name) },
	})
	root.SetArgs(args)
	root.SetIn(stdin)
	root.SetOut(stdout)
	root.SetErr(stderr)
	if err := root.ExecuteContext(ctx); err != nil {
		// The client's errors say who they are from already.
		fmt.Fprintln(stderr, "storelet:", strings.TrimPrefix(err.Error(), "storelet: "))
		return 1
	}
	return 0
}

func getenv(environ []string, name string) string {
	for _, kv := range environ {
		if value, ok := strings.CutPrefix(kv, name+"="); ok {
			return value
		}
	}
	return ""
}
