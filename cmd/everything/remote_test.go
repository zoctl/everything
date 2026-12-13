package main

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zoctl/everything/internal/auth"
	"github.com/zoctl/everything/internal/build"
	"github.com/zoctl/everything/internal/cas"
	"github.com/zoctl/everything/internal/fetch"
	"github.com/zoctl/everything/internal/remote"
	"github.com/zoctl/everything/internal/rpc"
	"github.com/zoctl/everything/internal/sandbox"
	"github.com/zoctl/everything/internal/server"
	"github.com/zoctl/everything/internal/worker"
)

// serveRemote starts a server on a port of its own and returns its URL.
func serveRemote(t *testing.T, token string) string {
	t.Helper()
	return serveWith(t, &auth.Policy{Token: token})
}

// serveWith is serveRemote for a server with a policy of its own.
func serveWith(t *testing.T, policy *auth.Policy) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("can't listen: %v", err)
	}
	store, err := cas.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := server.New(store, server.Options{Auth: policy})
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); s.Run(ctx) }()
	go func() { defer wg.Done(); s.RPC().Serve(ctx, l, "", "") }()
	t.Cleanup(func() { cancel(); wg.Wait() })
	return "grpc://" + l.Addr().String()
}

func needSandbox(t *testing.T) {
	t.Helper()
	if err := sandbox.Check(t.TempDir()); err != nil {
		if os.Getenv("EVERYTHING_REQUIRE_SANDBOX") != "" {
			t.Fatalf("no sandbox: %v", err)
		}
		t.Skipf("no sandbox here: %v", err)
	}
}

func remoteWorkspace(t *testing.T, config string) string {
	t.Helper()
	ws := filepath.Join(t.TempDir(), "ws")
	for name, body := range map[string]string{
		"everything.hcl": config,
		"in.txt":         "hi\n",
		"BUILD.hcl": `
genrule "hi" {
  srcs = ["in.txt"]
  outs = ["hi.txt"]
  cmd  = "cp $SRCS $OUT"
}

test "ok" {
  srcs = [":hi"]
  cmd  = "grep -q hi $SRCS"
}
`,
	} {
		os.MkdirAll(ws, 0o755)
		if err := os.WriteFile(filepath.Join(ws, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return ws
}

// fresh points the build cache at a new directory: another machine.
func fresh(t *testing.T) {
	t.Helper()
	t.Setenv("EVERYTHING_CACHE", filepath.Join(t.TempDir(), "cache"))
}

func TestRemoteCacheFlag(t *testing.T) {
	needSandbox(t)
	url := serveRemote(t, "s3cret")
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("s3cret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ws := remoteWorkspace(t, "")
	for _, v := range []string{"EVERYTHING_REMOTE_CACHE", "EVERYTHING_REMOTE_EXEC", "EVERYTHING_REMOTE_TOKEN", "EVERYTHING_REMOTE_TOKEN_FILE", "EVERYTHING_REMOTE_CA"} {
		t.Setenv(v, "")
	}

	// Without the token the cache is a warning, and the build goes on.
	fresh(t)
	_, errs, code := everything(t, "-C", ws, "test", "-remote-cache", url, "//...")
	if code != 0 || !strings.Contains(errs, "warning: the remote cache "+url) || !strings.Contains(errs, "building without it") || !strings.HasSuffix(errs, "1 action: 1 ran, 0 cached; 1 test: 1 passed\n") {
		t.Errorf("without the token = %d, stderr %q", code, errs)
	}

	// With it, what ran is shared: the next machine runs nothing.
	t.Setenv("EVERYTHING_REMOTE_TOKEN_FILE", token)
	fresh(t)
	_, errs, code = everything(t, "-C", ws, "test", "-remote-cache", url, "//...")
	if code != 0 || !strings.HasSuffix(errs, "1 action: 1 ran, 0 cached; 1 test: 1 passed\n") {
		t.Errorf("the first build = %d, stderr %q", code, errs)
	}
	fresh(t)
	t.Setenv("EVERYTHING_REMOTE_CACHE", url)
	out, errs, code := everything(t, "-C", ws, "test", "//...")
	if code != 0 || !strings.Contains(out, "PASS   //:ok (remote cache)\n") || !strings.HasSuffix(errs, "1 action: 0 ran, 1 cached; 1 test: 1 passed; 2 remote\n") {
		t.Errorf("the second build = %d %q, stderr %q", code, out, errs)
	}
	if got, err := os.ReadFile(filepath.Join(ws, ".everything", "out", "hi.txt")); err != nil || string(got) != "hi\n" {
		t.Errorf("hi.txt = %q, %v", got, err)
	}
	// off overrides the environment.
	fresh(t)
	_, errs, code = everything(t, "-C", ws, "build", "-remote-cache", "off", "//...")
	if code != 0 || !strings.HasSuffix(errs, "1 action: 1 ran, 0 cached\n") {
		t.Errorf("with -remote-cache off = %d, stderr %q", code, errs)
	}
	t.Setenv("EVERYTHING_REMOTE_CACHE", "")
	t.Setenv("EVERYTHING_REMOTE_TOKEN_FILE", "")

	// The workspace's remote block, with upload off: it reads the cache
	// and adds nothing.
	ws = remoteWorkspace(t, "remote {\n  cache      = \""+url+"\"\n  token_file = \""+token+"\"\n  upload     = false\n}\n")
	fresh(t)
	_, errs, code = everything(t, "-C", ws, "build", "//...")
	if code != 0 || !strings.HasSuffix(errs, "1 action: 0 ran, 1 cached; 1 remote\n") {
		t.Errorf("with a remote block = %d, stderr %q", code, errs)
	}
	if err := os.WriteFile(filepath.Join(ws, "in.txt"), []byte("hi there\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		fresh(t)
		_, errs, code = everything(t, "-C", ws, "build", "//...")
		if code != 0 || !strings.HasSuffix(errs, "1 action: 1 ran, 0 cached\n") {
			t.Errorf("with upload = false, build %d = %d, stderr %q", i, code, errs)
		}
	}
	// -remote-upload turns it back on for one build.
	fresh(t)
	if _, errs, code = everything(t, "-C", ws, "build", "-remote-upload", "//..."); code != 0 {
		t.Errorf("with -remote-upload = %d, stderr %q", code, errs)
	}
	fresh(t)
	_, errs, code = everything(t, "-C", ws, "build", "//...")
	if code != 0 || !strings.HasSuffix(errs, "1 action: 0 ran, 1 cached; 1 remote\n") {
		t.Errorf("after -remote-upload = %d, stderr %q", code, errs)
	}

	// A server that isn't there: a warning for a cache, an error when
	// the actions were to run on it.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := "grpc://" + l.Addr().String()
	l.Close()
	fresh(t)
	_, errs, code = everything(t, "-C", ws, "build", "-remote-cache", dead, "//...")
	if code != 0 || !strings.Contains(errs, "warning: the remote cache "+dead) || !strings.HasSuffix(errs, "1 action: 1 ran, 0 cached\n") {
		t.Errorf("with a dead cache = %d, stderr %q", code, errs)
	}
	_, errs, code = everything(t, "-C", ws, "build", "-remote-cache", "off", "-remote-exec", dead, "//...")
	if code != 1 || !strings.Contains(errs, "the remote server "+dead) {
		t.Errorf("with a dead server to run on = %d, stderr %q", code, errs)
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"-remote-cache", url, "-remote-exec", dead}, "name one"},
		{[]string{"-remote-cache", "http://example.com"}, "isn't grpc://host:port or grpcs://host:port"},
		{[]string{"-remote-cache", "off", "-remote-exec", "grpc://"}, "isn't grpc://host:port or grpcs://host:port"},
	} {
		_, errs, code := everything(t, append(append([]string{"-C", ws, "build"}, tc.args...), "//...")...)
		if code != 1 || !strings.Contains(errs, tc.want) {
			t.Errorf("build %s = %d, stderr %q, want %q", strings.Join(tc.args, " "), code, errs, tc.want)
		}
	}
}

func TestRemoteExecFlag(t *testing.T) {
	needSandbox(t)
	url := serveRemote(t, "")
	for _, v := range []string{"EVERYTHING_REMOTE_CACHE", "EVERYTHING_REMOTE_EXEC", "EVERYTHING_REMOTE_TOKEN", "EVERYTHING_REMOTE_TOKEN_FILE", "EVERYTHING_REMOTE_CA"} {
		t.Setenv(v, "")
	}
	client, err := remote.Dial(url, rpc.Options{})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	w, err := worker.New(client, worker.Options{Dir: dir, Jobs: 2})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); w.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done; client.Close(); fetch.RemoveAll(dir) })

	ws := remoteWorkspace(t, "")
	fresh(t)
	t.Setenv("EVERYTHING_REMOTE_EXEC", url)
	out, errs, code := everything(t, "-C", ws, "test", "//...")
	if code != 0 || !strings.Contains(errs, "built  //:hi ") || !strings.Contains(errs, " remote\n") ||
		!strings.Contains(out, "PASS   //:ok ") || !strings.HasSuffix(errs, "1 action: 1 ran, 0 cached; 1 test: 1 passed; 2 remote\n") {
		t.Errorf("test on the server = %d %q, stderr %q", code, out, errs)
	}
	if got, err := os.ReadFile(filepath.Join(ws, ".everything", "out", "hi.txt")); err != nil || string(got) != "hi\n" {
		t.Errorf("hi.txt = %q, %v", got, err)
	}
	// -remote-exec off runs here, and nothing is said about a cache.
	fresh(t)
	_, errs, code = everything(t, "-C", ws, "build", "-remote-exec", "off", "//...")
	if code != 0 || !strings.HasSuffix(errs, "1 action: 1 ran, 0 cached\n") {
		t.Errorf("with -remote-exec off = %d, stderr %q", code, errs)
	}
}

func TestServeAndWorkerFlags(t *testing.T) {
	for _, v := range []string{"EVERYTHING_REMOTE_TOKEN", "EVERYTHING_REMOTE_TOKEN_FILE", "EVERYTHING_REMOTE_CA", "EVERYTHING_REMOTE_CERT", "EVERYTHING_REMOTE_KEY", "EVERYTHING_CACHE_SIZE", "EVERYTHING_CACHE_AGE"} {
		t.Setenv(v, "")
	}
	dir := t.TempDir()
	empty := filepath.Join(dir, "empty")
	os.WriteFile(empty, []byte("\n"), 0o600)
	badUsers := filepath.Join(dir, "bad-users")
	os.WriteFile(badUsers, []byte("alice\n"), 0o600)
	for _, tc := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{"serve", "-dir", dir, "-listen", "0.0.0.0:0"}, 1, "reachable from other machines"},
		{[]string{"serve", "-dir", dir, "-listen", ":0"}, 1, "reachable from other machines"},
		{[]string{"serve", "-dir", dir, "-tls-cert", "c.pem"}, 1, "-tls-cert and -tls-key go together"},
		{[]string{"serve", "-dir", dir, "-token-file", filepath.Join(dir, "none")}, 1, "no such file"},
		{[]string{"serve", "-dir", dir, "-token-file", empty}, 1, "holds no token"},
		{[]string{"serve", "-dir", dir, "-size", "lots"}, 1, "lots"},
		{[]string{"serve", "-dir", dir, "-users", filepath.Join(dir, "none")}, 1, "no such file"},
		{[]string{"serve", "-dir", dir, "-users", badUsers}, 1, "line 1: want a name, roles and sha256:<hex> or cert"},
		{[]string{"serve", "-dir", dir, "-tls-client-ca", "ca.pem"}, 1, "-tls-client-ca takes TLS"},
		{[]string{"token"}, 2, "Usage: everything token"},
		{[]string{"token", "a", "b"}, 2, "Usage: everything token"},
		{[]string{"token", "-role", "admin", "a"}, 1, `"admin" isn't a role`},
		{[]string{"token", "two words"}, 1, "isn't a name"},
		{[]string{"token", "-users", badUsers, "a"}, 1, "line 1: want a name"},
		{[]string{"worker", "-dir", dir, "-cert", "c.pem", "grpcs://127.0.0.1:1"}, 1, "a client certificate and its key go together"},
		{[]string{"serve", "extra"}, 2, "Usage: everything serve"},
		{[]string{"worker"}, 2, "Usage: everything worker"},
		{[]string{"worker", "-dir", dir, "-platform", "pool", "grpc://127.0.0.1:1"}, 1, "-platform takes name=value pairs"},
		{[]string{"worker", "-dir", dir, "-sandbox=false", "http://127.0.0.1:1"}, 1, "isn't grpc://host:port or grpcs://host:port"},
		{[]string{"worker", "-dir", dir, "-age", "soon", "grpc://127.0.0.1:1"}, 1, "isn't an age"},
	} {
		_, errs, code := everything(t, tc.args...)
		if code != tc.code || !strings.Contains(errs, tc.want) {
			t.Errorf("everything %s = %d %q, want %d %q", strings.Join(tc.args, " "), code, errs, tc.code, tc.want)
		}
	}
	// A token: the flag's file, then the environment, then the block's.
	file := func(name, token string) string {
		p := filepath.Join(dir, name)
		os.WriteFile(p, []byte(token+"\n"), 0o600)
		return p
	}
	flagFile, envFile, blockFile := file("flag", "from-flag"), file("env", "from-env-file"), file("block", "from-block")
	for _, tc := range []struct{ flag, env, envFile, block, want string }{
		{"", "", "", "", ""},
		{"", "", "", blockFile, "from-block"},
		{"", "", envFile, blockFile, "from-env-file"},
		{"", "from-env", envFile, blockFile, "from-env"},
		{flagFile, "from-env", envFile, "", "from-flag"},
	} {
		t.Setenv("EVERYTHING_REMOTE_TOKEN", tc.env)
		t.Setenv("EVERYTHING_REMOTE_TOKEN_FILE", tc.envFile)
		if got, err := remoteToken(tc.flag, tc.block); err != nil || got != tc.want {
			t.Errorf("remoteToken(%q, %q) with %q and %q = %q, %v; want %q", tc.flag, tc.block, tc.env, tc.envFile, got, err, tc.want)
		}
	}
	t.Setenv("EVERYTHING_REMOTE_CACHE", "grpc://from-env:1")
	for _, tc := range []struct{ flag, block, want string }{
		{"", "grpc://block:1", "grpc://from-env:1"},
		{"grpc://flag:1", "grpc://block:1", "grpc://flag:1"},
		{"off", "grpc://block:1", ""},
	} {
		if got := pick(tc.flag, "EVERYTHING_REMOTE_CACHE", tc.block); got != tc.want {
			t.Errorf("pick(%q, env, %q) = %q, want %q", tc.flag, tc.block, got, tc.want)
		}
	}
	t.Setenv("EVERYTHING_REMOTE_CACHE", "off")
	if got := pick("", "EVERYTHING_REMOTE_CACHE", "grpc://block:1"); got != "" {
		t.Errorf("pick with off in the environment = %q", got)
	}
	t.Setenv("EVERYTHING_REMOTE_CACHE", "")
	if got := pick("", "EVERYTHING_REMOTE_CACHE", "grpc://block:1"); got != "grpc://block:1" {
		t.Errorf("pick with only a block = %q", got)
	}

	for addr, want := range map[string]bool{"127.0.0.1:8980": true, "localhost:1": true, "[::1]:1": true, ":8980": false, "0.0.0.0:1": false, "10.0.0.1:1": false, "example.com:1": false, "nonsense": false} {
		if loopback(addr) != want {
			t.Errorf("loopback(%q) = %v", addr, !want)
		}
	}
}

// TestTokens makes users with everything token and builds as them: the
// writer fills the cache, the reader builds from it and adds nothing,
// and one taken out of the file is a stranger.
func TestTokens(t *testing.T) {
	needSandbox(t)
	for _, v := range []string{"EVERYTHING_REMOTE_CACHE", "EVERYTHING_REMOTE_EXEC", "EVERYTHING_REMOTE_TOKEN", "EVERYTHING_REMOTE_TOKEN_FILE", "EVERYTHING_REMOTE_CA", "EVERYTHING_REMOTE_CERT", "EVERYTHING_REMOTE_KEY"} {
		t.Setenv(v, "")
	}
	dir := t.TempDir()
	file := filepath.Join(dir, "users")
	token := func(args ...string) string {
		t.Helper()
		out, errs, code := everything(t, append([]string{"-C", dir, "token"}, args...)...)
		if code != 0 || len(strings.TrimSpace(out)) != 64 {
			t.Fatalf("everything token %s = %d %q, stderr %q", strings.Join(args, " "), code, out, errs)
		}
		return strings.TrimSpace(out)
	}
	writer := token("-users", "users", "alice")
	reader := token("-users", "users", "-role", "read", "ci")
	// Without -users the line is for whoever keeps the file.
	out, errs, code := everything(t, "token", "-role", "worker,write", "worker1")
	line := auth.Line("worker1", []auth.Role{auth.Work, auth.Write}, strings.TrimSpace(out))
	if code != 0 || !strings.Contains(errs, "\n"+line+"\n") {
		t.Errorf("everything token worker1 = %d %q, stderr %q; want the line %q", code, out, errs, line)
	}
	got, err := os.ReadFile(file)
	want := auth.Line("alice", []auth.Role{auth.Write}, writer) + "\n" + auth.Line("ci", []auth.Role{auth.Read}, reader) + "\n"
	if err != nil || string(got) != want {
		t.Fatalf("the users file = %q, %v; want %q", got, err, want)
	}
	if strings.Contains(string(got), writer) || strings.Contains(string(got), reader) {
		t.Error("the users file holds a token")
	}
	if fi, err := os.Stat(file); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("the users file's mode: %v, %v", fi.Mode(), err)
	}
	// A file that ends without a newline gets one first.
	if err := os.WriteFile(file, got[:len(got)-1], 0o600); err != nil {
		t.Fatal(err)
	}
	gone := token("-users", file, "-role", "write", "bob")
	users, err := auth.Load(file)
	if err != nil || users.Len() != 3 {
		t.Fatalf("the users file after a third: %v, %v", users, err)
	}

	url := serveWith(t, &auth.Policy{Users: users})
	ws := remoteWorkspace(t, "")
	build := func(token string) (string, string) {
		t.Helper()
		fresh(t)
		t.Setenv("EVERYTHING_REMOTE_TOKEN", token)
		out, errs, code := everything(t, "-C", ws, "test", "-remote-cache", url, "//...")
		if code != 0 {
			t.Fatalf("the build = %d %q, stderr %q", code, out, errs)
		}
		return out, errs
	}
	// The reader first: nothing's there, it runs here, and what it
	// made stays here, without a word about it.
	if _, errs := build(reader); !strings.HasSuffix(errs, "1 action: 1 ran, 0 cached; 1 test: 1 passed\n") || strings.Contains(errs, "warning") {
		t.Errorf("the reader's first build: stderr %q", errs)
	}
	if _, errs := build(reader); !strings.HasSuffix(errs, "1 action: 1 ran, 0 cached; 1 test: 1 passed\n") {
		t.Errorf("the reader's second build found something in the cache: stderr %q", errs)
	}
	if _, errs := build(writer); !strings.HasSuffix(errs, "1 action: 1 ran, 0 cached; 1 test: 1 passed\n") {
		t.Errorf("the writer's build: stderr %q", errs)
	}
	if out, errs := build(reader); !strings.Contains(out, "PASS   //:ok (remote cache)\n") || !strings.HasSuffix(errs, "1 action: 0 ran, 1 cached; 1 test: 1 passed; 2 remote\n") {
		t.Errorf("the reader's build after the writer's = %q, stderr %q", out, errs)
	}
	// A reader can't have its actions run there.
	fresh(t)
	_, errs, code = everything(t, "-C", ws, "test", "-remote-exec", url, "//...")
	if code != 1 || !strings.Contains(errs, "doesn't run actions") {
		t.Errorf("the reader's -remote-exec = %d, stderr %q", code, errs)
	}
	// bob's token works until his line goes.
	if _, errs := build(gone); !strings.HasSuffix(errs, "2 remote\n") {
		t.Errorf("bob's build: stderr %q", errs)
	}
	if err := os.WriteFile(file, []byte(want), 0o600); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1100 * time.Millisecond)
	if _, errs := build(gone); !strings.Contains(errs, "warning: the remote cache "+url) || !strings.Contains(errs, "UNAUTHENTICATED") {
		t.Errorf("bob's build once he's out of the file: stderr %q", errs)
	}
}

// TestRemoteToolchains runs, on a worker, an action with a toolchain
// its install puts together and one with the worker's own tools.
func TestRemoteToolchains(t *testing.T) {
	needSandbox(t)
	url := serveRemote(t, "")
	for _, v := range []string{"EVERYTHING_REMOTE_CACHE", "EVERYTHING_REMOTE_EXEC", "EVERYTHING_REMOTE_TOKEN", "EVERYTHING_REMOTE_TOKEN_FILE", "EVERYTHING_REMOTE_CA"} {
		t.Setenv(v, "")
	}
	host := t.TempDir()
	bin := filepath.Join(host, "sdk", "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "tool"), []byte("#!/bin/sh\necho tool 1.0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for name, body := range map[string]string{"parts/a/hello": "#!/bin/sh\necho hello\n", "parts/b/world": "#!/bin/sh\necho world\n"} {
		tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(body)), Typeflag: tar.TypeReg})
		tw.Write([]byte(body))
	}
	tw.Close()
	archive := filepath.Join(host, "parts.tar")
	if err := os.WriteFile(archive, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	start := func(o worker.Options) {
		t.Helper()
		client, err := remote.Dial(url, rpc.Options{})
		if err != nil {
			t.Fatal(err)
		}
		o.Dir, o.Jobs = t.TempDir(), 2
		w, err := worker.New(client, o)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { defer close(done); w.Run(ctx) }()
		t.Cleanup(func() { cancel(); <-done; client.Close(); fetch.RemoveAll(o.Dir) })
	}
	start(worker.Options{System: []string{filepath.Join(host, "sdk")}})

	ws := remoteWorkspace(t, fmt.Sprintf(`
toolchain "parts" {
  url     = "file://%s"
  sha256  = { %s = "%x" }
  strip   = "parts"
  install = "mkdir \"$OUT_DIR/bin\" && cp a/hello b/world \"$OUT_DIR/bin/\""
}

toolchain "sdk" {
  system = true
  path   = ["%s"]
  probe  = "tool --version"
}
`, archive, build.Platform(), sha256.Sum256(buf.Bytes()), bin))
	if err := os.WriteFile(filepath.Join(ws, "BUILD.hcl"), []byte(`
genrule "parts" {
  outs       = ["parts.txt"]
  toolchains = ["parts"]
  cmd        = "{ hello; world; } > $OUT"
}

genrule "sdk" {
  outs       = ["sdk.txt"]
  toolchains = ["sdk"]
  cmd        = "tool > $OUT"
}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	fresh(t)
	t.Cleanup(func() { fetch.RemoveAll(os.Getenv("EVERYTHING_CACHE")) })
	t.Setenv("EVERYTHING_REMOTE_EXEC", url)
	out, errs, code := everything(t, "-C", ws, "build", "//...")
	if code != 0 || !strings.HasSuffix(errs, "2 actions: 2 ran, 0 cached; 2 remote\n") {
		t.Fatalf("build on the server = %d %q, stderr %q", code, out, errs)
	}
	for name, want := range map[string]string{"parts.txt": "hello\nworld\n", "sdk.txt": "tool 1.0\n"} {
		if got, err := os.ReadFile(filepath.Join(ws, ".everything", "out", name)); err != nil || string(got) != want {
			t.Errorf("%s = %q, %v, want %q", name, got, err, want)
		}
	}
}
