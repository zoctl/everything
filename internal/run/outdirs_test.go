package run

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOutDirs(t *testing.T) {
	needSandbox(t)
	dir := t.TempDir()
	write(t, dir, map[string]string{
		"ws/everything.hcl": "",
		"ws/site/BUILD.hcl": `genrule "pages" {
  srcs     = ["a.txt"]
  out_dirs = ["html"]
  cmd      = "mkdir -p $OUT_DIR/sub && tr a-z A-Z < a.txt > $OUT_DIR/a.html && echo deep > $OUT_DIR/sub/b.html && chmod +x $OUT_DIR/sub/b.html"
}

genrule "list" {
  srcs = [":pages"]
  outs = ["list.txt"]
  cmd  = "echo $SRCS > $OUT && cat html/a.html html/sub/b.html >> $OUT"
}

genrule "one" {
  srcs = ["html/a.html"]
  outs = ["one.txt"]
  cmd  = "cat html/a.html html/sub/b.html > $OUT"
}

genrule "nothing" {
  out_dirs = ["empty"]
  cmd      = "true"
}

genrule "wrong" {
  outs = ["dir"]
  cmd  = "mkdir dir"
}
`,
		"ws/site/a.txt": "hello\n",
	})
	r := build1(t, dir, false, true, "//site:list", "//site:one", "//site:pages", "//site:nothing", "//site:wrong")
	if r.err != nil {
		t.Fatal(r.err)
	}
	want(t, r, map[string]Status{"//site:pages": Ran, "//site:list": Ran, "//site:one": Ran, "//site:nothing": Failed, "//site:wrong": Failed})
	if err := r.events["//site:nothing"].Err; err == nil || !strings.Contains(err.Error(), "didn't make the directory empty") {
		t.Errorf("nothing: %v", err)
	}
	if err := r.events["//site:wrong"].Err; err == nil || !strings.Contains(err.Error(), "name it in out_dirs") {
		t.Errorf("wrong: %v", err)
	}
	out := filepath.Join(dir, "ws", ".everything", "out", "site")
	for name, want := range map[string]string{
		"list.txt":        "html\nHELLO\ndeep\n",
		"one.txt":         "HELLO\ndeep\n",
		"html/a.html":     "HELLO\n",
		"html/sub/b.html": "deep\n",
	} {
		b, err := os.ReadFile(filepath.Join(out, filepath.FromSlash(name)))
		if err != nil || string(b) != want {
			t.Errorf("%s = %q, %v; want %q", name, b, err, want)
		}
	}
	if fi, err := os.Stat(filepath.Join(out, "html", "sub", "b.html")); err != nil || fi.Mode()&0o111 == 0 {
		t.Errorf("html/sub/b.html isn't executable: %v", err)
	}

	// Again: all from the cache, and the directory is put back whole.
	if err := os.WriteFile(filepath.Join(out, "html", "stray"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	r = build1(t, dir, false, false, "//site:list", "//site:pages")
	if r.err != nil {
		t.Fatal(r.err)
	}
	want(t, r, map[string]Status{"//site:pages": Cached, "//site:list": Cached})
	if _, err := os.Stat(filepath.Join(out, "html", "stray")); !os.IsNotExist(err) {
		t.Errorf("a stray file survived in the out directory: %v", err)
	}
}

func TestForeignPlatform(t *testing.T) {
	noSandboxFor(t)
	dir := t.TempDir()
	write(t, dir, map[string]string{
		"ws/everything.hcl": "",
		"ws/BUILD.hcl": `genrule "x" {
  outs     = ["x"]
  cmd      = "touch $OUT"
  platform = { OSFamily = "plan9" }
}`,
	})
	r := build1(t, dir, false, false, "//:x")
	if r.err != nil {
		t.Fatal(r.err)
	}
	want(t, r, map[string]Status{"//:x": Failed})
	if err := r.events["//:x"].Err; err == nil || !strings.Contains(err.Error(), "its platform is plan9_") {
		t.Errorf("err = %v", err)
	}
}
