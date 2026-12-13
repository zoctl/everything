package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/zoctl/everything/internal/fetch"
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

func TestFmt(t *testing.T) {
	dir := t.TempDir()
	messy := "genrule \"a\" {\n    outs = [\"a\"]\n  cmd = \"true\"\n}\n"
	tidy := "genrule \"a\" {\n  outs = [\"a\"]\n  cmd  = \"true\"\n}\n"
	writeFiles(t, dir, map[string]string{
		"everything.hcl":         "ignore = [\"vendor\"]\n",
		"BUILD.hcl":              messy,
		"sub/BUILD.hcl":          tidy,
		"vendor/BUILD.hcl":       messy,
		"other/everything.hcl":   "",
		"other/BUILD.hcl":        messy,
		".hidden/BUILD.hcl":      messy,
		"sub/notes/BUILD.hcl.md": messy,
	})
	out, errb, code := everything(t, "-C", dir, "fmt", "-check")
	if code != 1 || out != "BUILD.hcl\n" {
		t.Fatalf("fmt -check = %d, %q, %q", code, out, errb)
	}
	if out, errb, code = everything(t, "-C", dir, "fmt"); code != 0 || out != "BUILD.hcl\n" {
		t.Fatalf("fmt = %d, %q, %q", code, out, errb)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "BUILD.hcl")); string(b) != tidy {
		t.Errorf("BUILD.hcl = %q", b)
	}
	for _, f := range []string{"vendor/BUILD.hcl", "other/BUILD.hcl", ".hidden/BUILD.hcl"} {
		if b, _ := os.ReadFile(filepath.Join(dir, f)); string(b) != messy {
			t.Errorf("%s was formatted", f)
		}
	}
	if out, errb, code = everything(t, "-C", dir, "fmt", "-check"); code != 0 || out != "" {
		t.Errorf("fmt -check again = %d, %q, %q", code, out, errb)
	}
	// A path: a file or a directory, whatever the workspace ignores.
	if out, errb, code = everything(t, "-C", dir, "fmt", "vendor", "other/BUILD.hcl"); code != 0 || out != "other/BUILD.hcl\nvendor/BUILD.hcl\n" && out != "vendor/BUILD.hcl\nother/BUILD.hcl\n" {
		t.Errorf("fmt paths = %d, %q, %q", code, out, errb)
	}
	writeFiles(t, dir, map[string]string{"sub/BUILD.hcl": "genrule \"a\" {\n"})
	if _, errb, code = everything(t, "-C", dir, "fmt"); code != 1 || !strings.Contains(errb, "sub/BUILD.hcl") {
		t.Errorf("fmt of a broken file = %d, %q", code, errb)
	}
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	c := exec.Command("git", args...)
	c.Dir = dir
	c.Env = append(os.Environ(),
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
	out, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestRepoAdd(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	dir := t.TempDir()
	t.Setenv("EVERYTHING_CACHE", filepath.Join(dir, "cache"))
	t.Cleanup(func() { fetch.RemoveAll(filepath.Join(dir, "cache")) }) // read-only checkouts
	writeFiles(t, dir, map[string]string{
		"ws/everything.hcl": "",
		"ws/BUILD.hcl": `group "data" {
  srcs = ["@lib//:data", "@near//:n"]
}
`,
		"near/BUILD.hcl": `group "n" {
  srcs = ["n.txt"]
}
`,
		"lib/BUILD.hcl": `group "data" {
  srcs = ["data.txt"]
}
`,
		"near/everything.hcl": "",
		"near/n.txt":          "n",
		"lib/everything.hcl":  "",
		"lib/data.txt":        "one\n",
	})
	lib := filepath.Join(dir, "lib")
	git(t, lib, "init", "-q", "-b", "main")
	git(t, lib, "add", ".")
	git(t, lib, "commit", "-q", "-m", "one")
	git(t, lib, "tag", "-a", "v1", "-m", "v1")
	first := git(t, lib, "rev-parse", "HEAD")
	url := "file://" + lib
	ws := filepath.Join(dir, "ws")

	if out, errb, code := everything(t, "-C", ws, "repo", "add", "near", "../near"); code != 0 {
		t.Fatalf("repo add near = %d, %q, %q", code, out, errb)
	}
	out, errb, code := everything(t, "-C", ws, "repo", "add", "lib", url, "-rev", "main")
	if code != 0 {
		t.Fatalf("repo add lib = %d, %q, %q", code, out, errb)
	}
	cfg, _ := os.ReadFile(filepath.Join(ws, "everything.hcl"))
	for _, w := range []string{`repo "near" {`, `path = "../near"`, `repo "lib" {`, `git = "` + url + `"`, `rev = "main"`} {
		if !strings.Contains(string(cfg), w) {
			t.Errorf("everything.hcl lacks %q:\n%s", w, cfg)
		}
	}
	lock, _ := os.ReadFile(filepath.Join(ws, "everything.hcl.lock"))
	if !strings.Contains(string(lock), `commit = "`+first+`"`) {
		t.Errorf("the lock lacks the commit %s:\n%s", first, lock)
	}
	if out, errb, code = everything(t, "-C", ws, "targets", "-o", "json", "//:data"); code != 0 || !strings.Contains(out, "@lib//:data") {
		t.Fatalf("targets = %d, %q, %q", code, out, errb)
	}
	checkout := filepath.Join(dir, "cache", "repos", first, "tree")
	if b, err := os.ReadFile(filepath.Join(checkout, "data.txt")); err != nil || string(b) != "one\n" {
		t.Errorf("checkout's data.txt = %q, %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(checkout, ".git")); !os.IsNotExist(err) {
		t.Errorf("the checkout kept its .git: %v", err)
	}

	// The branch moves; the lock holds until -upgrade.
	writeFiles(t, lib, map[string]string{"data.txt": "two\n"})
	git(t, lib, "commit", "-q", "-am", "two")
	second := git(t, lib, "rev-parse", "HEAD")
	if out, _, _ = everything(t, "-C", ws, "repo"); !strings.Contains(out, first[:12]) {
		t.Errorf("repo = %q, want the locked commit %s", out, first[:12])
	}
	if out, errb, code = everything(t, "-C", ws, "lock", "-upgrade"); code != 0 || !strings.Contains(out, "@lib "+second) {
		t.Fatalf("lock -upgrade = %d, %q, %q", code, out, errb)
	}
	lock, _ = os.ReadFile(filepath.Join(ws, "everything.hcl.lock"))
	if !strings.Contains(string(lock), second) || strings.Contains(string(lock), first) {
		t.Errorf("the lock after -upgrade:\n%s", lock)
	}

	// A tag is the commit it points to, and a commit is itself.
	if out, errb, code = everything(t, "-C", ws, "repo", "add", "tagged", url, "-rev", "v1"); code != 0 {
		t.Fatalf("repo add tagged = %d, %q, %q", code, out, errb)
	}
	writeFiles(t, lib, map[string]string{"data.txt": "three\n"})
	git(t, lib, "commit", "-q", "-am", "three")
	third := git(t, lib, "rev-parse", "HEAD")
	if out, errb, code = everything(t, "-C", ws, "repo", "add", "pinned", url, "-rev", third); code != 0 {
		t.Fatalf("repo add pinned = %d, %q, %q", code, out, errb)
	}
	out, _, _ = everything(t, "-C", ws, "repo")
	for _, w := range []string{filepath.Join("repos", first, "tree") + "  " + url + " v1 ", filepath.Join("repos", third, "tree") + "  " + url + " " + third[:12], "@near  "} {
		if !strings.Contains(out, w) {
			t.Errorf("repo lacks %q:\n%s", w, out)
		}
	}
	lock, _ = os.ReadFile(filepath.Join(ws, "everything.hcl.lock"))
	for _, w := range []string{`repo "pinned"`, `repo "tagged"`, `commit = "` + third + `"`, `sha256 = "`} {
		if !strings.Contains(string(lock), w) {
			t.Errorf("the lock lacks %q:\n%s", w, lock)
		}
	}

	// The lock's sha256 is checked against what a fetch brings.
	fetch.RemoveAll(filepath.Join(dir, "cache", "repos"))
	if out, errb, code = everything(t, "-C", ws, "repo"); code != 0 {
		t.Fatalf("repo after losing the cache = %d, %q, %q", code, out, errb)
	}
	sums := regexp.MustCompile(`sha256 = "[0-9a-f]{64}"`)
	bad := sums.ReplaceAll(lock, []byte(`sha256 = "`+strings.Repeat("0", 64)+`"`))
	writeFiles(t, ws, map[string]string{"everything.hcl.lock": string(bad)})
	if _, errb, code = everything(t, "-C", ws, "repo"); code != 1 || !strings.Contains(errb, "have the sha256") {
		t.Errorf("repo with a wrong sha256 = %d, %q", code, errb)
	}
	writeFiles(t, ws, map[string]string{"everything.hcl.lock": string(lock)})

	// What can't load is taken back out.
	before, _ := os.ReadFile(filepath.Join(ws, "everything.hcl"))
	for _, args := range [][]string{
		{"repo", "add", "lib", "../near"},
		{"repo", "add", "gone", "../nope"},
		{"repo", "add", "noref", url, "-rev", "nope"},
		{"repo", "add", "both", url, "-rev", "main", "-rev"},
		{"repo", "add", "twice", url, "-rev", second},
		{"repo", "add", "short", url, "-rev", "abc123"},
		{"repo", "add", "dir", "../near2", "-rev", "main"},
	} {
		if out, errb, code = everything(t, append([]string{"-C", ws}, args...)...); code == 0 {
			t.Errorf("%v = 0, %q, %q", args, out, errb)
		}
	}
	if after, _ := os.ReadFile(filepath.Join(ws, "everything.hcl")); string(after) != string(before) {
		t.Errorf("everything.hcl changed after failed adds:\n%s", after)
	}
}

// TestRepoCacheBlock fetches a git repo into the cache the workspace's
// cache block names, which loading has to know before it fetches.
func TestRepoCacheBlock(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	dir := t.TempDir()
	home := filepath.Join(dir, "home")
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))
	t.Setenv("EVERYTHING_CACHE", "")
	lib := filepath.Join(dir, "lib")
	writeFiles(t, dir, map[string]string{
		"ws/everything.hcl": "cache {\n  dir = \".cache\"\n}\n\nrepo \"lib\" {\n  git = \"file://" + lib + "\"\n}\n",
		"ws/BUILD.hcl": `group "data" {
  srcs = ["@lib//:data"]
}
`,
		"lib/BUILD.hcl": `group "data" {
  srcs = ["data.txt"]
}
`,
		"lib/everything.hcl": "",
		"lib/data.txt":       "one\n",
	})
	git(t, lib, "init", "-q", "-b", "main")
	git(t, lib, "add", ".")
	git(t, lib, "commit", "-q", "-m", "one")
	commit := git(t, lib, "rev-parse", "HEAD")
	cache := filepath.Join(dir, "ws", ".cache")
	t.Cleanup(func() { fetch.RemoveAll(cache) }) // read-only checkouts
	if out, errb, code := everything(t, "-C", filepath.Join(dir, "ws"), "targets", "-o", "json", "//:data"); code != 0 || !strings.Contains(out, "@lib//:data") {
		t.Fatalf("targets = %d, %q, %q", code, out, errb)
	}
	if b, err := os.ReadFile(filepath.Join(cache, "repos", commit, "tree", "data.txt")); err != nil || string(b) != "one\n" {
		t.Errorf("the checkout isn't in the block's dir: %q, %v", b, err)
	}
	if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Errorf("the load used the user cache directory too: %v", err)
	}
}
