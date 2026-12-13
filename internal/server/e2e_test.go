package server_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zoctl/everything/internal/build"
	"github.com/zoctl/everything/internal/cas"
	"github.com/zoctl/everything/internal/gc"
	"github.com/zoctl/everything/internal/graph"
	"github.com/zoctl/everything/internal/label"
	"github.com/zoctl/everything/internal/run"
	"github.com/zoctl/everything/internal/sandbox"
	"github.com/zoctl/everything/internal/server"
)

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// tarball writes a .tar.gz of files, executable when in bin/, and
// returns its sha256.
func tarball(t *testing.T, dst string, files map[string]string) string {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	for name, body := range files {
		mode := int64(0o644)
		if strings.Contains(name, "/bin/") {
			mode = 0o755
		}
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: mode, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		tw.Write([]byte(body))
	}
	tw.Close()
	zw.Close()
	if err := os.WriteFile(dst, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(buf.Bytes())
	return hex.EncodeToString(sum[:])
}

// workspace is a workspace with a toolchain, a directory output, a
// test, a failing action and one that stays on this machine.
func workspace(t *testing.T) string {
	dir := t.TempDir()
	t.Cleanup(func() { gc.RemoveAll(dir) }) // unpacked toolchains are read-only
	sum := tarball(t, filepath.Join(dir, "tc.tar.gz"), map[string]string{
		"tc/bin/shout": "#!/bin/sh\ntr a-z A-Z\n",
	})
	writeFiles(t, dir, map[string]string{
		"ws/everything.hcl": fmt.Sprintf(`toolchain "shout" {
  url    = "file://%s"
  sha256 = { %s = "%s" }
  strip  = "tc"
  env    = { GREETING = "hi" }
}
`, filepath.Join(dir, "tc.tar.gz"), build.Platform(), sum),
		"ws/a/in.txt": "hello\n",
		"ws/a/BUILD.hcl": `
genrule "loud" {
  srcs       = ["in.txt"]
  outs       = ["loud.txt"]
  toolchains = ["shout"]
  cmd        = "shout < $SRCS > $OUT && echo $GREETING >> $OUT"
}

genrule "tree" {
  srcs     = [":loud"]
  out_dirs = ["t"]
  cmd      = "mkdir -p $OUT_DIR/sub && cp loud.txt $OUT_DIR/sub/copy && : > $OUT_DIR/empty"
}

genrule "from_tree" {
  srcs = [":tree"]
  outs = ["joined"]
  cmd  = "cat t/sub/copy t/empty > $OUT"
}

genrule "here" {
  srcs = [":from_tree"]
  outs = ["here.txt"]
  tags = ["local"]
  cmd  = "cp joined $OUT"
}

genrule "broken" {
  outs = ["b"]
  cmd  = "echo to stdout; echo to stderr >&2; exit 4"
}

test "check" {
  srcs = [":from_tree"]
  cmd  = "grep -q HELLO joined"
}
`,
	})
	return dir
}

type built struct {
	outs   []string
	events map[string]run.Event
	err    error
}

// buildWith builds patterns of the workspace in dir with a cache of its
// own, named cache, and the rig's server.
func (r *rig) buildWith(dir, cache string, execute, boxed bool, patterns ...string) built {
	r.t.Helper()
	w, diags := build.Load(filepath.Join(dir, "ws"))
	if diags.HasErrors() {
		r.t.Fatal(diags)
	}
	g, diags := graph.New(w.Targets)
	if diags.HasErrors() {
		r.t.Fatal(diags)
	}
	var roots []label.Label
	for _, p := range patterns {
		l, err := label.Parse(p, label.Label{})
		if err != nil {
			r.t.Fatal(err)
		}
		roots = append(roots, l)
	}
	s, err := cas.Open(filepath.Join(dir, cache))
	if err != nil {
		r.t.Fatal(err)
	}
	out := filepath.Join(dir, "ws", ".everything", "out")
	os.RemoveAll(out)
	res := built{events: map[string]run.Event{}}
	res.outs, res.err = run.Run(context.Background(), w, g, roots, run.Options{
		Store:     s,
		Out:       out,
		Jobs:      4,
		KeepGoing: true,
		Test:      true,
		NoSandbox: !boxed,
		Remote:    r.client,
		Execute:   execute,
		Warn: func(format string, args ...any) {
			if r.warn != nil {
				r.warn(format, args...)
				return
			}
			r.t.Errorf("warning: "+format, args...)
		},
		Report: func(ev run.Event) { res.events[ev.Label.String()] = ev },
	})
	return res
}

func (b built) check(t *testing.T, want map[string]run.Status, remote map[string]bool) {
	t.Helper()
	if b.err != nil {
		t.Fatalf("Run: %v", b.err)
	}
	if len(b.events) != len(want) {
		t.Errorf("%d events, want %d: %v", len(b.events), len(want), b.events)
	}
	for l, s := range want {
		ev := b.events[l]
		if ev.Status != s || ev.Remote != remote[l] {
			t.Errorf("%s: status %v remote %v, want %v and %v (err %v, output %q)", l, ev.Status, ev.Remote, s, remote[l], ev.Err, ev.Output)
		}
	}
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

func read(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// A build shares its results through the server's cache: a second
// machine, with nothing of its own, runs nothing.
func TestRemoteCache(t *testing.T) {
	needSandbox(t)
	r := start(t, server.Options{}, "")
	dir := workspace(t)
	all := []string{"//a:here", "//a:check", "//a:broken"}
	first := r.buildWith(dir, "cache1", false, true, all...)
	first.check(t, map[string]run.Status{
		"//a:loud": run.Ran, "//a:tree": run.Ran, "//a:from_tree": run.Ran, "//a:here": run.Ran, "//a:check": run.Ran, "//a:broken": run.Failed,
	}, nil)
	second := r.buildWith(dir, "cache2", false, true, all...)
	remote := map[string]bool{"//a:loud": true, "//a:tree": true, "//a:from_tree": true, "//a:here": true, "//a:check": true}
	second.check(t, map[string]run.Status{
		"//a:loud": run.Cached, "//a:tree": run.Cached, "//a:from_tree": run.Cached, "//a:here": run.Cached, "//a:check": run.Cached, "//a:broken": run.Failed,
	}, remote)
	if got := read(t, filepath.Join(dir, "ws", ".everything", "out", "a", "here.txt")); got != "HELLO\nhi\n" {
		t.Errorf("here.txt = %q", got)
	}
	// And a third time, from the second machine's own cache.
	third := r.buildWith(dir, "cache2", false, true, "//a:here")
	third.check(t, map[string]run.Status{"//a:loud": run.Cached, "//a:tree": run.Cached, "//a:from_tree": run.Cached, "//a:here": run.Cached}, nil)

	// A machine the cache has everything for unpacks no toolchain; the
	// one that ran the actions did.
	fourth := r.buildWith(dir, "cache5", false, true, "//a:here")
	fourth.check(t, map[string]run.Status{"//a:loud": run.Cached, "//a:tree": run.Cached, "//a:from_tree": run.Cached, "//a:here": run.Cached},
		map[string]bool{"//a:loud": true, "//a:tree": true, "//a:from_tree": true, "//a:here": true})
	if entries, _ := os.ReadDir(filepath.Join(dir, "cache5", "toolchains")); len(entries) != 0 {
		t.Errorf("a build with nothing to run unpacked %d toolchains", len(entries))
	}
	if entries, _ := os.ReadDir(filepath.Join(dir, "cache1", "toolchains")); len(entries) == 0 {
		t.Error("the build that ran the actions unpacked no toolchain")
	}

	// What ran without a sandbox isn't shared.
	writeFiles(t, dir, map[string]string{"ws/a/in.txt": "other\n"})
	r.buildWith(dir, "cache3", false, false, "//a:loud").check(t, map[string]run.Status{"//a:loud": run.Ran}, nil)
	r.buildWith(dir, "cache4", false, true, "//a:loud").check(t, map[string]run.Status{"//a:loud": run.Ran}, nil)
}

// A build runs its actions on the server's worker: the toolchain goes
// there as its archive, and what's made comes back.
func TestRemoteExec(t *testing.T) {
	needSandbox(t)
	r := start(t, server.Options{}, "")
	r.worker(2, true, nil)
	dir := workspace(t)
	all := []string{"//a:here", "//a:check", "//a:broken"}
	first := r.buildWith(dir, "cache1", true, true, all...)
	remote := map[string]bool{"//a:loud": true, "//a:tree": true, "//a:from_tree": true, "//a:check": true, "//a:broken": true}
	first.check(t, map[string]run.Status{
		"//a:loud": run.Ran, "//a:tree": run.Ran, "//a:from_tree": run.Ran, "//a:here": run.Ran, "//a:check": run.Ran, "//a:broken": run.Failed,
	}, remote)
	if got := read(t, filepath.Join(dir, "ws", ".everything", "out", "a", "here.txt")); got != "HELLO\nhi\n" {
		t.Errorf("here.txt = %q", got)
	}
	ev := first.events["//a:broken"]
	if out := string(ev.Output); !strings.Contains(out, "to stdout") || !strings.Contains(out, "to stderr") || ev.Err == nil || !strings.Contains(ev.Err.Error(), "exit status 4") {
		t.Errorf("the failed action: %v, output %q", ev.Err, ev.Output)
	}
	// Another machine gets it all from the cache the worker filled.
	second := r.buildWith(dir, "cache2", true, true, "//a:from_tree", "//a:check")
	second.check(t, map[string]run.Status{"//a:loud": run.Cached, "//a:tree": run.Cached, "//a:from_tree": run.Cached, "//a:check": run.Cached},
		map[string]bool{"//a:loud": true, "//a:tree": true, "//a:from_tree": true, "//a:check": true})

	// A build with nothing to run here needs no sandbox and unpacks no
	// toolchain: the worker has both.
	writeFiles(t, dir, map[string]string{"ws/a/in.txt": "again\n"})
	third := r.buildWith(dir, "cache3", true, false, "//a:from_tree")
	third.check(t, map[string]run.Status{"//a:loud": run.Ran, "//a:tree": run.Ran, "//a:from_tree": run.Ran},
		map[string]bool{"//a:loud": true, "//a:tree": true, "//a:from_tree": true})
	if got := read(t, filepath.Join(dir, "ws", ".everything", "out", "a", "joined")); got != "AGAIN\nhi\n" {
		t.Errorf("joined = %q", got)
	}
	if entries, _ := os.ReadDir(filepath.Join(dir, "cache3", "toolchains")); len(entries) != 0 {
		t.Errorf("the client unpacked %d toolchains", len(entries))
	}
	// What a sandboxed worker made is as good as what a sandbox here
	// would have: it's in the local cache, whatever -sandbox said.
	fourth := r.buildWith(dir, "cache3", true, false, "//a:from_tree")
	fourth.check(t, map[string]run.Status{"//a:loud": run.Cached, "//a:tree": run.Cached, "//a:from_tree": run.Cached}, nil)
}
