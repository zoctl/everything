package run

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zoctl/everything/internal/cas"
	"github.com/zoctl/everything/internal/reapi"
)

// TestSymlinkOuts builds outs that are symlinks and a directory with
// some: they're links in the actions using them, in the out tree, and
// when they come back from the cache.
func TestSymlinkOuts(t *testing.T) {
	needSandbox(t)
	dir := t.TempDir()
	write(t, dir, map[string]string{
		"ws/everything.hcl": "",
		"ws/lib/BUILD.hcl": `genrule "so" {
  outs     = ["lib.so.1", "lib.so"]
  out_dirs = ["inc"]
  cmd      = "echo one > lib.so.1 && ln -s lib.so.1 lib.so && mkdir -p inc/v1 && echo h > inc/v1/a.h && ln -s v1 inc/current && ln -s v1/a.h inc/a.h"
}

genrule "use" {
  srcs = [":so"]
  outs = ["use.txt"]
  cmd  = "test -L lib.so && test -L inc/current && cat lib.so inc/current/a.h inc/a.h > $OUT"
}

genrule "absolute" {
  outs = ["abs"]
  cmd  = "ln -s /etc/passwd abs"
}

genrule "escape" {
  out_dirs = ["esc"]
  cmd      = "mkdir esc && ln -s ../../../../x esc/l"
}
`,
	})
	out := filepath.Join(dir, "ws", ".everything", "out", "lib")
	check := func() {
		t.Helper()
		for name, want := range map[string]string{"lib.so": "lib.so.1", "inc/current": "v1", "inc/a.h": "v1/a.h"} {
			if got, err := os.Readlink(filepath.Join(out, filepath.FromSlash(name))); err != nil || got != want {
				t.Errorf("%s is a link to %q, %v; want %q", name, got, err, want)
			}
		}
		if b, err := os.ReadFile(filepath.Join(out, "use.txt")); err != nil || string(b) != "one\nh\nh\n" {
			t.Errorf("use.txt = %q, %v", b, err)
		}
	}
	r := build1(t, dir, false, true, "//lib:so", "//lib:use", "//lib:absolute", "//lib:escape")
	if r.err != nil {
		t.Fatal(r.err)
	}
	want(t, r, map[string]Status{"//lib:so": Ran, "//lib:use": Ran, "//lib:absolute": Failed, "//lib:escape": Failed})
	if err := r.events["//lib:absolute"].Err; err == nil || !strings.Contains(err.Error(), "relative") {
		t.Errorf("absolute: %v", err)
	}
	if err := r.events["//lib:escape"].Err; err == nil || !strings.Contains(err.Error(), "outside") {
		t.Errorf("escape: %v", err)
	}
	check()

	if err := os.RemoveAll(out); err != nil {
		t.Fatal(err)
	}
	r = build1(t, dir, false, true, "//lib:so", "//lib:use")
	if r.err != nil {
		t.Fatal(r.err)
	}
	want(t, r, map[string]Status{"//lib:so": Cached, "//lib:use": Cached})
	check()
}

func TestSymlinkTree(t *testing.T) {
	s, err := cas.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f, err := s.Put([]byte("f"))
	if err != nil {
		t.Fatal(err)
	}
	root, all, err := buildTree(s, []File{{Path: "a/f", Digest: f}, {Path: "a/l", Link: "f"}, {Path: "top", Link: "a/f"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 {
		t.Errorf("%d directories, want 2", len(all))
	}
	raw, err := s.Read(root)
	if err != nil {
		t.Fatal(err)
	}
	d, err := reapi.UnmarshalDirectory(raw)
	if err != nil || len(d.Symlinks) != 1 || d.Symlinks[0] != (reapi.SymlinkNode{Name: "top", Target: "a/f"}) || len(d.Files) != 0 {
		t.Errorf("the root = %+v, %v", d, err)
	}
	// A link is part of the key: another target is another root.
	other, _, err := buildTree(s, []File{{Path: "a/f", Digest: f}, {Path: "a/l", Link: "f"}, {Path: "top", Link: "a/l"}}, nil)
	if err != nil || other == root {
		t.Errorf("another target made the same root: %v", err)
	}
	for _, bad := range []File{{Path: "l", Link: "/abs"}, {Path: "a/l", Link: "../../x"}, {Path: "l", Link: ".."}} {
		if _, _, err := buildTree(s, []File{bad}, nil); err == nil {
			t.Errorf("a link from %s to %s made a root", bad.Path, bad.Link)
		}
	}
	if _, _, err := buildTree(s, []File{{Path: "l", Link: "x"}, {Path: "l/f", Digest: f}}, nil); err == nil {
		t.Error("a link that's also a directory made a root")
	}
	for p, target := range map[string]string{"a/l": "../b", "l": "a/../b", "a/b/l": "../../c"} {
		if err := CheckLink(p, target); err != nil {
			t.Errorf("a link from %s to %s: %v", p, target, err)
		}
	}
}

// An out reached through a link the action made isn't read: the file
// is one the sandbox kept from the action, and reading it here would
// hand it over, on a worker to whoever sent the action.
func TestOutThroughLink(t *testing.T) {
	noSandboxFor(t)
	dir := t.TempDir()
	write(t, dir, map[string]string{
		"ws/everything.hcl": "",
		"host/secret":       "not the action's\n",
		"host/tree/secret":  "nor this\n",
		"ws/lib/BUILD.hcl": `genrule "leak" {
  outs = ["d/secret"]
  cmd  = "rmdir d && ln -s ` + filepath.ToSlash(filepath.Join(dir, "host")) + ` d"
}

genrule "leak_dir" {
  out_dirs = ["e/tree"]
  cmd      = "rmdir e && ln -s ` + filepath.ToSlash(filepath.Join(dir, "host")) + ` e"
}

genrule "inside" {
  outs = ["l/o"]
  cmd  = "rmdir l && mkdir real && ln -s real l && echo fine > l/o"
}
`,
	})
	r := build1(t, dir, false, true, "//lib:leak", "//lib:leak_dir", "//lib:inside")
	want(t, r, map[string]Status{"//lib:leak": Failed, "//lib:leak_dir": Failed, "//lib:inside": Ran})
	for _, name := range []string{"//lib:leak", "//lib:leak_dir"} {
		if ev := r.events[name]; ev.Err == nil || !strings.Contains(ev.Err.Error(), "out of the input root") {
			t.Errorf("%s: %v", name, ev.Err)
		}
	}
	out := filepath.Join(dir, "ws", ".everything", "out", "lib")
	for _, name := range []string{"d/secret", "e/tree/secret"} {
		if b, err := os.ReadFile(filepath.Join(out, filepath.FromSlash(name))); err == nil {
			t.Errorf("%s came out of the build: %q", name, b)
		}
	}
	if b, err := os.ReadFile(filepath.Join(out, "l", "o")); err != nil || string(b) != "fine\n" {
		t.Errorf("l/o = %q, %v", b, err)
	}
}
