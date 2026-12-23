package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"go.uber.org/goleak"

	"github.com/IbiliAze/storelet/internal/adapters/driving/cli"
	"github.com/IbiliAze/storelet/internal/app"
	"github.com/IbiliAze/storelet/internal/domain"
	"github.com/IbiliAze/storelet/internal/testkit"
	"github.com/IbiliAze/storelet/test/site"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

// operator records what the command line asked of it.
type operator struct {
	source  cli.Source
	served  bool
	connect bool
	age     time.Duration
	copied  app.CopyInput

	idle bool // Sweep and Copy find nothing to do, and Check nothing to say
	err  error
}

func (o *operator) Serve(_ context.Context, s cli.Source) error {
	o.source, o.served = s, true
	return o.err
}

func (o *operator) Check(_ context.Context, s cli.Source, connect bool) (string, error) {
	o.source, o.connect = s, connect
	if o.idle {
		return "", o.err
	}
	return "2 buckets", o.err
}

func (o *operator) Sweep(_ context.Context, s cli.Source, age time.Duration) (int, error) {
	o.source, o.age = s, age
	if o.idle {
		return 0, o.err
	}
	return 3, o.err
}

func (o *operator) Copy(_ context.Context, s cli.Source, in app.CopyInput) (app.CopyReport, error) {
	o.source, o.copied = s, in
	if o.idle {
		return app.CopyReport{}, o.err
	}
	in.Progress("u/1.png", app.Copied)
	in.Progress("u/2.png", app.Unchanged)
	in.Progress("u/3.png", app.Extra)
	in.Progress("u/4.png", app.Gone)
	in.Progress("objects/3f", app.Unreadable)
	in.Progress("u/5.png", app.TooLong)
	return app.CopyReport{Copied: 1, Unchanged: 1, Extra: 1, Gone: 4, Unreadable: 3, TooLong: 5, Skipped: 2, Bytes: 1 << 20}, o.err
}

type result struct {
	out, errOut string
	err         error
}

func run(t *testing.T, op cli.Operator, env map[string]string, args ...string) result {
	t.Helper()
	return runWith(t, op, env, "", args...)
}

func runWith(t *testing.T, op cli.Operator, env map[string]string, stdin string, args ...string) result {
	t.Helper()
	var out, errOut bytes.Buffer
	root := cli.New(cli.Deps{Operator: op, Version: "1.2.3 (abc)", Getenv: func(k string) string { return env[k] }})
	root.SetArgs(args)
	root.SetIn(strings.NewReader(stdin))
	root.SetOut(&out)
	root.SetErr(&errOut)
	err := root.ExecuteContext(t.Context())
	return result{out.String(), errOut.String(), err}
}

func (r result) ok(t *testing.T) result {
	t.Helper()
	if r.err != nil {
		t.Fatalf("%v\n%s", r.err, r.errOut)
	}
	return r
}

func TestOperatorCommands(t *testing.T) {
	op := &operator{}
	run(t, op, nil, "serve", "--config", "/etc/s.yaml", "--listen", ":9").ok(t)
	if !op.served || op.source.Path != "/etc/s.yaml" || len(op.source.Flags) != 1 || op.source.Flags["listen"] != ":9" {
		t.Errorf("serve: %+v", op)
	}
	run(t, op, nil, "serve").ok(t)
	if op.source.Path != "storelet.yaml" || len(op.source.Flags) != 0 {
		t.Errorf("serve with no flags: %+v", op.source)
	}
	run(t, op, map[string]string{"STORELET_CONFIG": "/from/env.yaml"}, "serve").ok(t)
	if op.source.Path != "/from/env.yaml" {
		t.Errorf("STORELET_CONFIG: %+v", op.source)
	}

	if r := run(t, op, nil, "config", "check").ok(t); !strings.Contains(r.out, "2 buckets") || op.connect {
		t.Errorf("config check: %q %+v", r.out, op)
	}
	if run(t, op, nil, "config", "check", "--connect").ok(t); !op.connect {
		t.Error("--connect did nothing")
	}
	if r := run(t, op, nil, "sweep").ok(t); op.age != 0 || !strings.Contains(r.out, "3") {
		t.Errorf("sweep: %q %v", r.out, op.age)
	}
	if run(t, op, nil, "sweep", "--older-than", "48h").ok(t); op.age != 48*time.Hour {
		t.Errorf("sweep --older-than: %v", op.age)
	}

	r := run(t, op, nil, "copy", "receipts", "--to", "main").ok(t)
	if op.copied.Bucket != "receipts" || op.copied.To != "main" {
		t.Errorf("copy: %+v", op.copied)
	}
	for _, want := range []string{"1 copied", "1.0 MiB", "1 already there", "2 skipped", "4 deleted from receipts meanwhile", "3 could not be read: copy again", "5 left out: their names are longer than main takes", "1 on main that receipts does not have"} {
		if !strings.Contains(r.out, want) {
			t.Errorf("copy does not say %q: %s", want, r.out)
		}
	}
	if r.errOut != "unreadable  objects/3f\ntoo long    u/5.png\n" {
		t.Errorf("copy names %q unasked, want what somebody has to see to and no more", r.errOut)
	}
	r = run(t, op, nil, "copy", "receipts", "--to", "main", "-v").ok(t)
	for _, want := range []string{"copied      u/1.png", "unchanged   u/2.png", "extra       u/3.png", "gone        u/4.png", "unreadable  objects/3f", "too long    u/5.png"} {
		if !strings.Contains(r.errOut, want+"\n") {
			t.Errorf("copy -v does not say %q: %s", want, r.errOut)
		}
	}
}

func TestOperatorFailures(t *testing.T) {
	op := &operator{err: errors.New("the disk is full")}
	for _, args := range [][]string{{"serve"}, {"config", "check"}, {"sweep"}, {"copy", "b", "--to", "x"}} {
		r := run(t, op, nil, append(args, "--config", "/etc/s.yaml")...)
		if !errors.Is(r.err, op.err) || op.source.Path != "/etc/s.yaml" {
			t.Errorf("%v: err = %v, config %q", args, r.err, op.source.Path)
		}
		if args[0] != "copy" && r.errOut != "" || strings.Contains(r.out+r.errOut, "Usage:") {
			t.Errorf("%v: a failure that is not about the command line prints %q %q; telling it is the caller's part", args, r.errOut, r.out)
		}
	}
	// How far they got is worth knowing when they stop.
	if r := run(t, op, nil, "copy", "b", "--to", "x"); !strings.Contains(r.out, "1 copied") {
		t.Errorf("a copy that stopped: %q", r.out)
	}
	if r := run(t, op, nil, "sweep"); r.out != "3 deleted\n" {
		t.Errorf("a sweep that stopped: %q", r.out)
	}
	if r := run(t, op, nil, "config", "check", "--connect"); r.out != "2 buckets\n" {
		t.Errorf("a check with a backend that fails: %q", r.out)
	}
	op.idle = true
	for _, args := range [][]string{{"copy", "b", "--to", "x"}, {"sweep"}, {"config", "check"}} {
		if r := run(t, op, nil, args...); r.out != "" || !errors.Is(r.err, op.err) {
			t.Errorf("%v never started, and says %q, %v", args, r.out, r.err)
		}
	}
}

func TestNothingToDo(t *testing.T) {
	op := &operator{idle: true}
	if r := run(t, op, nil, "copy", "b", "--to", "x").ok(t); r.out != "0 copied (0 B), 0 already there\n" {
		t.Errorf("copy: %q", r.out)
	}
	if r := run(t, op, nil, "sweep").ok(t); r.out != "0 deleted\n" {
		t.Errorf("sweep: %q", r.out)
	}
}

func TestHelp(t *testing.T) {
	r := run(t, nil, nil, "--help").ok(t)
	if !regexp.MustCompile(`(?s)Usage:\n  storelet \[command\]\n\nRunning a server:\n  config .*\n  sweep [^\n]*\n\n` +
		`Using one \(needs STORELET_URL and STORELET_API_KEY\):\n  get .*\n  upload [^\n]*\n\nAdditional Commands:\n  completion `).MatchString(r.out) {
		t.Errorf("the commands are not in their groups:\n%s", r.out)
	}
	var walk func(*cobra.Command)
	walk = func(cmd *cobra.Command) {
		if cmd.Short == "" {
			t.Errorf("%s does not say what it is for", cmd.CommandPath())
		}
		for _, c := range cmd.Commands() {
			walk(c)
		}
	}
	walk(cli.New(cli.Deps{Getenv: func(string) string { return "" }}))
}

// A word too many is a mistake, such as a flag without its dashes.
func TestTheWrongNumberOfArguments(t *testing.T) {
	about := regexp.MustCompile(`arg\(s\)|unknown command|required flag`)
	for _, line := range []string{
		"serve x", "config check x", "sweep x", "copy a", "copy --to x", "copy a b --to x", "keys new x", "version x", "mv a b",
		"put a", "put a b c", "upload a", "upload a b c", "get", "get a b c", "stat", "stat a b", "ls", "ls a b", "rm", "link", "link a b",
	} {
		op := &operator{}
		if r := run(t, op, nil, strings.Fields(line)...); r.err == nil || !about.MatchString(r.err.Error()) || op.source.Path != "" {
			t.Errorf("storelet %s: err = %v", line, r.err)
		}
	}
}

func TestKeysNew(t *testing.T) {
	r := run(t, nil, nil, "keys", "new").ok(t)
	key := regexp.MustCompile(`stl_[A-Z2-7]+`).FindString(r.out)
	hash := regexp.MustCompile(`sha256:[0-9a-f]{64}`).FindString(r.out)
	ring, err := app.NewKeyring(map[string][]string{"c": {hash}})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := ring.Client(key); !ok {
		t.Errorf("the hash is not the key's:\n%s", r.out)
	}
	var j struct{ Key, Hash string }
	if err := json.Unmarshal([]byte(run(t, nil, nil, "keys", "new", "--json").ok(t).out), &j); err != nil || j.Key == "" || j.Key == key || j.Hash == "" {
		t.Errorf("--json: %+v, %v", j, err)
	}
}

func TestVersion(t *testing.T) {
	if r := run(t, nil, nil, "version").ok(t); strings.TrimSpace(r.out) != "storelet 1.2.3 (abc)" {
		t.Errorf("%q", r.out)
	}
	if r := run(t, nil, nil, "--version").ok(t); !strings.Contains(r.out, "1.2.3") {
		t.Errorf("%q", r.out)
	}
}

func TestFileCommands(t *testing.T) {
	s := site.New(t)
	t.Cleanup(http.DefaultClient.CloseIdleConnections)
	env := map[string]string{"STORELET_URL": s.URL, "STORELET_API_KEY": s.Key}
	dir := t.TempDir()
	png := filepath.Join(dir, "photo.png")
	if err := os.WriteFile(png, testkit.PNG, 0o600); err != nil {
		t.Fatal(err)
	}
	now := s.Clock.Now().UTC().Format(time.RFC3339)

	if r := run(t, nil, env, "put", png, "files/u/a.png").ok(t); !strings.Contains(r.out, "files/u/a.png") || !strings.Contains(r.out, "image/png") {
		t.Errorf("put: %q", r.out)
	}
	if r := run(t, nil, env, "put", png, "files/u/").ok(t); !strings.Contains(r.out, "files/u/photo.png") {
		t.Errorf("put into a folder: %q", r.out)
	}
	if r := run(t, nil, env, "put", png, "media").ok(t); !strings.Contains(r.out, "media/photo.png") {
		t.Errorf("put into a bucket: %q", r.out)
	}
	if r := run(t, nil, env, "put", png, "files/u/a.png", "--only-if-new"); r.err == nil || !strings.Contains(r.err.Error(), "already_exists") {
		t.Errorf("put --only-if-new: %v", r.err)
	}
	if r := run(t, nil, env, "put", png, "files/x", "--type", "application/pdf"); r.err == nil || !strings.Contains(r.err.Error(), "type_mismatch") {
		t.Errorf("put --type: %v", r.err)
	}
	piped := strings.Repeat("from a pipe ... ", 1024/16)
	runWith(t, nil, env, piped, "put", "-", "files/pipe.txt").ok(t)
	if r := run(t, nil, env, "get", "files/pipe.txt", "-").ok(t); r.out != piped {
		t.Errorf("get to stdout: %q", r.out)
	}
	if r := run(t, nil, env, "upload", png, "files/b.png").ok(t); !strings.Contains(r.out, "files/b.png") {
		t.Errorf("upload: %q", r.out)
	}
	if r := run(t, nil, env, "upload", png, "files/b.png", "--only-if-new"); r.err == nil || !strings.Contains(r.err.Error(), "already_exists") {
		t.Errorf("upload --only-if-new: %v", r.err)
	}
	short := filepath.Join(dir, "short.txt")
	if err := os.WriteFile(short, []byte("a line\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if r := run(t, nil, env, "upload", short, "media/").ok(t); !strings.Contains(r.out, "media/short.txt") || !strings.Contains(r.out, "text/plain") {
		t.Errorf("upload of a short file: %q", r.out)
	}

	got := filepath.Join(dir, "got.png")
	run(t, nil, env, "get", "files/u/a.png", got).ok(t)
	if data, err := os.ReadFile(got); err != nil || !bytes.Equal(data, testkit.PNG) {
		t.Errorf("get: %d bytes, %v", len(data), err)
	}
	t.Chdir(dir)
	run(t, nil, env, "get", "files/b.png").ok(t)
	if data, err := os.ReadFile("b.png"); err != nil || !bytes.Equal(data, testkit.PNG) {
		t.Errorf("get with no file name: %d bytes, %v", len(data), err)
	}

	if r := run(t, nil, env, "ls", "files/u/").ok(t); !strings.Contains(r.out, "u/a.png") || !strings.Contains(r.out, "4.9 KiB") || strings.Contains(r.out, "pipe.txt") {
		t.Errorf("ls: %q", r.out)
	}
	if r := run(t, nil, env, "ls", "files/pipe").ok(t); r.out != now+"     1.0 KiB  pipe.txt\n" {
		t.Errorf("ls of exactly 1024 bytes: %q", r.out)
	}
	r := run(t, nil, env, "ls", "files", "--json").ok(t)
	if lines := strings.Split(strings.TrimSpace(r.out), "\n"); len(lines) != 4 || !json.Valid([]byte(lines[0])) {
		t.Errorf("ls --json: %q", r.out)
	}
	if r := run(t, nil, env, "stat", "files/u/a.png").ok(t); !strings.Contains(r.out, "image/png") || !strings.Contains(r.out, "5016") || !strings.Contains(r.out, now) {
		t.Errorf("stat: %q", r.out)
	}
	for _, args := range [][]string{{"put", png, "files/u/a.png"}, {"upload", png, "files/u/a.png"}, {"stat", "files/u/a.png"}} {
		var o struct{ Key string }
		if err := json.Unmarshal([]byte(run(t, nil, env, append(args, "--json")...).ok(t).out), &o); err != nil || o.Key != "u/a.png" {
			t.Errorf("%s --json: %+v, %v", args[0], o, err)
		}
	}
	until := s.Clock.Now().Add(time.Hour).Local().Format("2006-01-02 15:04 MST")
	if r := run(t, nil, env, "link", "files/u/a.png", "--expires", "1h").ok(t); !strings.HasPrefix(r.out, s.URL+"/v1/transfers/") || r.errOut != "works until "+until+"\n" {
		t.Errorf("link: %q %q", r.out, r.errOut)
	}
	var link struct{ URL string }
	if err := json.Unmarshal([]byte(run(t, nil, env, "link", "files/u/a.png", "--json").ok(t).out), &link); err != nil || !strings.HasPrefix(link.URL, s.URL+"/v1/transfers/") {
		t.Errorf("link --json: %+v, %v", link, err)
	}
	run(t, nil, env, "rm", "files/u/a.png", "files/b.png").ok(t)
	if left := strings.Join(s.Memory.Paths(), " "); left != "files/pipe.txt files/u/photo.png media/photo.png media/short.txt" {
		t.Errorf("after rm: %s", left)
	}
}

// An upload begins with a look at the file. Linux has one that opens like any
// other and cannot be read.
func TestUploadOfAFileThatCannotBeRead(t *testing.T) {
	const unreadable = "/proc/self/mem"
	if _, err := os.ReadFile(unreadable); !errors.Is(err, syscall.EIO) {
		t.Skipf("this system has no such file: %v", err)
	}
	s := site.New(t)
	t.Cleanup(http.DefaultClient.CloseIdleConnections)
	env := map[string]string{"STORELET_URL": s.URL, "STORELET_API_KEY": s.Key}
	if r := run(t, nil, env, "upload", unreadable, "files/a"); !errors.Is(r.err, syscall.EIO) {
		t.Errorf("err = %v, want the disk's own", r.err)
	}
}

func TestGetLeavesNoHalfFiles(t *testing.T) {
	s := site.New(t)
	t.Cleanup(http.DefaultClient.CloseIdleConnections)
	env := map[string]string{"STORELET_URL": s.URL, "STORELET_API_KEY": s.Key}
	s.Memory.Set("files/a.png", testkit.PNG, "image/png")
	dir := t.TempDir()
	kept := filepath.Join(dir, "kept.png")
	if err := os.WriteFile(kept, []byte("precious"), 0o600); err != nil {
		t.Fatal(err)
	}
	calls := 0
	s.Memory.Before = func(string, domain.Path) error { calls++; return errors.New("down") }
	if r := run(t, nil, env, "get", "files/a.png", kept); r.err == nil {
		t.Error("no error")
	}
	if data, _ := os.ReadFile(kept); string(data) != "precious" || calls == 0 {
		t.Errorf("a failed get replaced the file with %q", data)
	}
	s.Memory.Before = nil
	s.Memory.WrapBody = func(r io.ReadCloser) io.ReadCloser { return io.NopCloser(io.LimitReader(r, 100)) }
	if r := run(t, nil, env, "get", "files/a.png", kept); r.err == nil {
		t.Error("a download that broke off: no error")
	}
	if data, _ := os.ReadFile(kept); string(data) != "precious" {
		t.Errorf("a download that broke off replaced the file with %d bytes", len(data))
	}
	s.Memory.WrapBody = nil
	if r := run(t, nil, env, "get", "files/a.png", filepath.Join(dir, "no", "such", "folder.png")); r.err == nil {
		t.Error("a folder that is not there: no error")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Errorf("left behind: %v", entries)
	}
}

func TestFileCommandMistakes(t *testing.T) {
	s := site.New(t)
	t.Cleanup(http.DefaultClient.CloseIdleConnections)
	env := map[string]string{"STORELET_URL": s.URL, "STORELET_API_KEY": s.Key}
	png, empty := filepath.Join(t.TempDir(), "a.png"), filepath.Join(t.TempDir(), "empty.txt")
	if err := errors.Join(os.WriteFile(png, testkit.PNG, 0o600), os.WriteFile(empty, nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		env  map[string]string
		args []string
		says string
	}{
		"no address":               {map[string]string{"STORELET_API_KEY": "x"}, []string{"ls", "files"}, "STORELET_URL"},
		"a bad address":            {map[string]string{"STORELET_API_KEY": "x", "STORELET_URL": "nope"}, []string{"ls", "files"}, "https://"},
		"no key":                   {map[string]string{"STORELET_URL": s.URL}, []string{"ls", "files"}, "STORELET_API_KEY"},
		"a bucket without a key":   {env, []string{"stat", "files"}, "BUCKET/KEY"},
		"a folder for a file":      {env, []string{"stat", "files/u/"}, "BUCKET/KEY"},
		"a key without a bucket":   {env, []string{"put", png, "/a.png"}, "BUCKET/KEY"},
		"rm without a key":         {env, []string{"rm", "files/"}, "BUCKET/KEY"},
		"get without a key":        {env, []string{"get", "files"}, "BUCKET/KEY"},
		"link without a key":       {env, []string{"link", "files"}, "BUCKET/KEY"},
		"put from a pipe, no name": {env, []string{"put", "-", "files/"}, "BUCKET/KEY"},
		"put a missing file":       {env, []string{"put", "/not/there", "files/a"}, "/not/there"},
		"put a folder":             {env, []string{"put", t.TempDir(), "files/a"}, "not a file"},
		"put an empty file":        {env, []string{"put", empty, "files/a"}, "empty_file"},
		"upload a missing file":    {env, []string{"upload", "/not/there", "files/a"}, "/not/there"},
		"upload an empty file":     {env, []string{"upload", empty, "files/a"}, "empty_file"},
		"upload to no key":         {env, []string{"upload", "-", "files/"}, "BUCKET/KEY"},
		"upload from a pipe":       {env, []string{"upload", "-", "files/a"}, "put"},
		"upload of another type":   {env, []string{"upload", png, "files/a", "--type", "image/gif"}, "type_mismatch"},
		"a missing file":           {env, []string{"stat", "files/none"}, "404"},
		"a missing bucket":         {env, []string{"ls", "none"}, "bucket_not_found"},
		"a link to nothing":        {env, []string{"link", "files/none"}, "not_found"},
		"rm in a missing bucket":   {env, []string{"rm", "none/a"}, "bucket_not_found"},
		"rm of several":            {env, []string{"rm", "files/a", "none/b", "files/c"}, "none/b: "},
		"an unknown command":       {env, []string{"mv", "a", "b"}, "unknown command"},
		"too few arguments":        {env, []string{"put", png}, "arg"},
	} {
		if r := run(t, &operator{}, tc.env, tc.args...); r.err == nil || !strings.Contains(r.err.Error(), tc.says) {
			t.Errorf("%s: err = %v, want it to mention %q", name, r.err, tc.says)
		}
	}
	for _, args := range [][]string{{"put", png, "files/a"}, {"upload", png, "files/a"}, {"get", "files/a"}, {"stat", "files/a"}, {"rm", "files/a"}, {"link", "files/a"}} {
		if r := run(t, nil, nil, args...); r.err == nil || !strings.Contains(r.err.Error(), "STORELET_URL") {
			t.Errorf("%v with no address: err = %v", args, r.err)
		}
	}
	if r := run(t, nil, map[string]string{}, "ls", "files", "--url", s.URL, "--api-key-file", png); r.err == nil || !strings.Contains(r.err.Error(), "unauthenticated") && !strings.Contains(r.err.Error(), "header") {
		t.Errorf("a key file that holds a picture: %v", r.err)
	}
	keyFile := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(keyFile, []byte(s.Key+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run(t, nil, map[string]string{}, "ls", "files", "--url", s.URL, "--api-key-file", keyFile).ok(t)
	if r := run(t, nil, map[string]string{}, "ls", "files", "--url", s.URL, "--api-key-file", "/not/there"); r.err == nil {
		t.Error("no key file: no error")
	}
}
