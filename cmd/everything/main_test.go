package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zoctl/everything/internal/build"
	"github.com/zoctl/everything/internal/fetch"
)

// TestMain gives the tests that don't set EVERYTHING_CACHE one of their
// own, so loads keep their scan caches out of the user's.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "everything-cache")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Setenv("EVERYTHING_CACHE", dir)
	code := m.Run()
	fetch.RemoveAll(dir)
	os.Exit(code)
}

// workspace writes a main repo with a lib repo beside it.
func workspace(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range map[string]string{
		"ws/everything.hcl": `
repo "lib" {
  path = "../lib"
}

rule "go_binary" {
  cmd = "go build -o $OUT ."
}
`,
		"ws/app/BUILD.hcl": `
go_binary "app" {
  srcs = glob(["*.go"])
  deps = ["@lib//:lib", "//app/gen"]
  outs = ["app"]
}

test "app_test" {
  deps = [":app"]
  cmd  = "./app -selftest"
}
`,
		"ws/app/main.go": "",
		"ws/app/gen/BUILD.hcl": `
genrule "gen" {
  srcs  = ["schema.json"]
  outs  = ["gen.go"]
  cmd   = "gen $SRCS > $OUT"
  tools = ["@lib//tools:gen"]
}
`,
		"ws/app/gen/schema.json": "{}",
		"lib/everything.hcl":     "",
		"lib/BUILD.hcl":          `group "lib" { srcs = ["lib.go"] }`,
		"lib/lib.go":             "",
		"lib/tools/BUILD.hcl":    `group "gen" {}`,
	} {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func everything(t *testing.T, args ...string) (string, string, int) {
	t.Helper()
	t.Setenv("EVERYTHING_WORKSPACE", "")
	var out, errb bytes.Buffer
	code := run(args, &out, &errb)
	return out.String(), errb.String(), code
}

func TestCommands(t *testing.T) {
	dir := workspace(t)
	ws := filepath.Join(dir, "ws")
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"-C", ws, "targets"}, "//app:app\n//app:app_test\n//app/gen:gen\n@lib//:lib\n@lib//tools:gen\n"},
		{[]string{"-C", ws, "targets", "-kind", "test,genrule"}, "//app:app_test\n//app/gen:gen\n"},
		{[]string{"-C", ws, "targets", "-o", "kind", "//app/..."}, "go_binary //app:app\ntest //app:app_test\ngenrule //app/gen:gen\n"},
		{[]string{"-C", filepath.Join(ws, "app"), "targets", ":all"}, "//app:app\n//app:app_test\n"},
		{[]string{"-C", filepath.Join(ws, "app", "gen"), "deps", ":gen"}, "@lib//tools:gen\n"},
		{[]string{"-C", ws, "deps", "//app:app_test", "-depth", "1"}, "//app:app\n"},
		{[]string{"-C", ws, "deps", "//app"}, "//app/gen:gen\n@lib//:lib\n@lib//tools:gen\n"},
		{[]string{"-C", ws, "rdeps", "@lib//tools:gen"}, "//app:app\n//app:app_test\n//app/gen:gen\n"},
		{[]string{"-C", filepath.Join(dir, "lib"), "-w", ws, "rdeps", ":lib"}, "//app:app\n//app:app_test\n"},
		{[]string{"-C", ws, "path", "//app:app_test", "@lib//tools:gen"}, "//app:app_test\n//app:app\n//app/gen:gen\n@lib//tools:gen\n"},
		{[]string{"version"}, "everything dev\n"},
	} {
		out, errs, code := everything(t, tc.args...)
		if code != 0 || out != tc.want {
			t.Errorf("everything %s = %d %q, stderr %q, want %q", strings.Join(tc.args, " "), code, out, errs, tc.want)
		}
	}
}

func TestJSON(t *testing.T) {
	ws := filepath.Join(workspace(t), "ws")
	out, errs, code := everything(t, "-C", ws, "targets", "-o", "json", "//app:app")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errs)
	}
	var ts []struct {
		Label    string   `json:"label"`
		Srcs     []string `json:"srcs"`
		Deps     []string `json:"deps"`
		Outs     []string `json:"outs"`
		Cmd      string   `json:"cmd"`
		Location string   `json:"location"`
	}
	if err := json.Unmarshal([]byte(out), &ts); err != nil {
		t.Fatal(err)
	}
	if len(ts) != 1 || ts[0].Cmd != "go build -o $OUT ." || ts[0].Location != "app/BUILD.hcl:2" || ts[0].Outs[0] != "app/app" || ts[0].Srcs[0] != "app/main.go" {
		t.Errorf("json = %+v", ts)
	}

	out, _, code = everything(t, "-C", ws, "graph", "-o", "json", "//app/gen")
	var g struct {
		Nodes []struct{ Label string }
		Edges []struct{ From, To, Kind string }
	}
	if err := json.Unmarshal([]byte(out), &g); err != nil || code != 0 {
		t.Fatalf("graph json: %v %d", err, code)
	}
	if len(g.Nodes) != 2 || len(g.Edges) != 1 || g.Edges[0].Kind != "tool" {
		t.Errorf("graph = %+v", g)
	}

	out, _, _ = everything(t, "-C", ws, "graph")
	if !strings.HasPrefix(out, "digraph everything {") {
		t.Errorf("graph defaults to dot: %q", out)
	}
}

func TestFailures(t *testing.T) {
	dir := workspace(t)
	ws := filepath.Join(dir, "ws")
	for _, tc := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{"-C", ws, "targets", "//nope/..."}, 1, "//nope/... matches no targets"},
		{[]string{"-C", ws, "targets", "@nope//..."}, 1, "there's no repo nope"},
		{[]string{"-C", dir, "-w", ws, "targets", ":all"}, 1, "isn't in any repo"},
		{[]string{"-C", ws, "path", "//app:app", "//app:app_test"}, 1, "//app:app doesn't depend on //app:app_test"},
		{[]string{"-C", ws, "path", "//app:all", "//app:app"}, 1, "path takes one target at each end"},
		{[]string{"-C", ws, "deps"}, 2, "Usage: everything deps"},
		{[]string{"-C", ws, "targets", "-o", "yaml"}, 2, "-o takes label, kind or json"},
		{[]string{"-C", ws, "frobnicate"}, 2, `unknown command "frobnicate"`},
		{[]string{"-C", dir, "targets"}, 1, "no everything.hcl"},
	} {
		_, errs, code := everything(t, tc.args...)
		if code != tc.code || !strings.Contains(errs, tc.want) {
			t.Errorf("everything %s = %d %q, want %d %q", strings.Join(tc.args, " "), code, errs, tc.code, tc.want)
		}
	}

	if err := os.WriteFile(filepath.Join(ws, "app", "BUILD.hcl"), []byte(`group "app" { deps = ["//app:gone"] }`), 0o644); err != nil {
		t.Fatal(err)
	}
	_, errs, code := everything(t, "-C", ws, "targets")
	if code != 1 || !strings.Contains(errs, "//app:app refers to //app:gone") || !strings.Contains(errs, "on app/BUILD.hcl line 1") {
		t.Errorf("dangling dep: %d %s", code, errs)
	}
}

func TestGen(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"everything.hcl": "",
		"go.mod":         "module example.com/x\n",
		"a/a.go":         "package a\n",
		"cmd/x/main.go":  "package main\n\nimport _ \"example.com/x/a\"\n\nfunc main() {}\n",
	} {
		p := filepath.Join(dir, filepath.FromSlash(name))
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Without a BUILD.hcl, the targets are inferred.
	if out, errs, code := everything(t, "-C", dir, "targets", "-o", "kind"); code != 0 || out != "go_module //:go_mod\ngo_library //a:a\ngo_binary //cmd/x:x\n" {
		t.Errorf("targets = %d %q, stderr %q", code, out, errs)
	}
	if out, _, code := everything(t, "-C", dir, "deps", "//cmd/x"); code != 0 || out != "//:go_mod\n//a:a\n" {
		t.Errorf("deps //cmd/x = %d %q", code, out)
	}
	// So gen has nothing to write, and says why.
	if out, errs, code := everything(t, "-C", dir, "gen"); code != 0 || out != "" || !strings.Contains(errs, "this repo infers its Go targets") {
		t.Errorf("gen while inferring = %d %q, stderr %q", code, out, errs)
	}
	// With infer = false, gen writes them out.
	os.WriteFile(filepath.Join(dir, "everything.hcl"), []byte("infer = false\n"), 0o644)
	if out, errs, code := everything(t, "-C", dir, "gen", "-check"); code != 1 || out != "stale  BUILD.hcl\nstale  a/BUILD.hcl\nstale  cmd/x/BUILD.hcl\n" {
		t.Errorf("gen -check = %d %q, stderr %q", code, out, errs)
	}
	if out, errs, code := everything(t, "-C", dir, "gen"); code != 0 || out != "new    BUILD.hcl\nnew    a/BUILD.hcl\nnew    cmd/x/BUILD.hcl\n" {
		t.Errorf("gen = %d %q, stderr %q", code, out, errs)
	}
	os.Remove(filepath.Join(dir, "a", "BUILD.hcl"))
	os.Remove(filepath.Join(dir, "cmd", "x", "BUILD.hcl"))
	if out, errs, code := everything(t, "-C", filepath.Join(dir, "a"), "gen", "."); code != 0 || out != "new    a/BUILD.hcl\n" {
		t.Errorf("gen . = %d %q, stderr %q", code, out, errs)
	}
	if out, errs, code := everything(t, "-C", dir, "gen"); code != 0 || out != "new    cmd/x/BUILD.hcl\n" {
		t.Errorf("gen again = %d %q, stderr %q", code, out, errs)
	}
	if out, errs, code := everything(t, "-C", dir, "gen", "-check"); code != 0 || out != "" {
		t.Errorf("gen -check after gen = %d %q, stderr %q", code, out, errs)
	}
	for _, f := range []string{"BUILD.hcl", "a/BUILD.hcl", "cmd/x/BUILD.hcl"} {
		os.Remove(filepath.Join(dir, f))
	}
	os.WriteFile(filepath.Join(dir, "everything.hcl"), nil, 0o644)
	// What inference leaves out shows on every load, once.
	os.WriteFile(filepath.Join(dir, "a", "b.go"), []byte("package b\n"), 0o644)
	if out, errs, code := everything(t, "-C", dir, "targets"); code != 0 || out != "//:go_mod\n//cmd/x:x\n" || errs != "everything: warning: //cmd/x imports example.com/x/a: module example.com/x (//) has no such package\neverything: warning: a: more than one package: a (a.go), b (b.go)\n" {
		t.Errorf("targets with two packages in a = %d %q, stderr %q", code, out, errs)
	}
	os.Remove(filepath.Join(dir, "a", "b.go"))

	// The inferred targets build and test with the Go kinds' own cmds and a
	// go toolchain, here one running the host's go, which only works
	// outside the sandbox. make examples runs a real one in it.
	goTC := hostGo(t)
	if err := os.WriteFile(filepath.Join(dir, "everything.hcl"), []byte(goTC), 0o644); err != nil {
		t.Fatal(err)
	}
	cache := filepath.Join(t.TempDir(), "cache")
	t.Cleanup(func() { fetch.RemoveAll(cache) }) // toolchains are read-only
	t.Setenv("EVERYTHING_CACHE", cache)
	out, errs, code := everything(t, "-C", dir, "build", "-sandbox=false", "//...")
	if code != 0 || out != ".everything/out/cmd/x/x\n" || !strings.Contains(errs, "everything: 2 actions: 2 ran, 0 cached") {
		t.Fatalf("build //... = %d %q, stderr %q", code, out, errs)
	}
	if fi, err := os.Stat(filepath.Join(dir, ".everything", "out", "cmd", "x", "x")); err != nil || fi.Mode()&0o111 == 0 {
		t.Errorf("cmd/x/x: %v %v", fi, err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, ".everything", ".gitignore")); string(b) != "*\n" {
		t.Errorf(".everything/.gitignore = %q", b)
	}
	os.WriteFile(filepath.Join(dir, "a", "a_test.go"), []byte("package a\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) {}\n"), 0o644)
	out, errs, code = everything(t, "-C", dir, "test", "-sandbox=false", "//...")
	// Nothing is cached without the sandbox.
	if code != 0 || !strings.HasPrefix(out, "PASS   //a:a_test ") || !strings.Contains(errs, "0 cached; 1 test: 1 passed") {
		t.Errorf("test //... = %d %q, stderr %q", code, out, errs)
	}
}

// hostGo returns a toolchain "go" block whose archive has a go that
// runs the host's.
func hostGo(t *testing.T) string {
	t.Helper()
	goroot, err := exec.Command("go", "env", "GOROOT").Output()
	if err != nil {
		t.Skipf("no go: %v", err)
	}
	script := "#!/bin/sh\nexec '" + filepath.Join(strings.TrimSpace(string(goroot)), "bin", "go") + "' \"$@\"\n"
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	tw.WriteHeader(&tar.Header{Name: "go/bin/go", Mode: 0o755, Size: int64(len(script)), Typeflag: tar.TypeReg})
	tw.Write([]byte(script))
	tw.Close()
	zw.Close()
	archive := filepath.Join(t.TempDir(), "go.tar.gz")
	if err := os.WriteFile(archive, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(buf.Bytes())
	return fmt.Sprintf("toolchain \"go\" {\n  url = \"file://%s\"\n  sha256 = { %s = \"%x\" }\n}\n", archive, build.Platform(), sum)
}

func TestBuild(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("EVERYTHING_CACHE", filepath.Join(dir, "cache"))
	ws := filepath.Join(dir, "ws")
	for name, body := range map[string]string{
		"everything.hcl": "",
		"BUILD.hcl": `
genrule "hi" {
  outs = ["hi.txt"]
  cmd  = "echo hi > $OUT"
}

genrule "bad" {
  outs = ["bad.txt"]
  cmd  = "echo oops >&2; exit 2"
}

test "ok" {
  srcs = [":hi"]
  cmd  = "grep -q hi $SRCS"
}

test "late" {
  srcs = [":bad"]
  cmd  = "true"
}
`,
	} {
		p := filepath.Join(ws, name)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	out, errs, code := everything(t, "-C", ws, "build", ":hi")
	if code != 0 || out != ".everything/out/hi.txt\n" || !strings.HasPrefix(errs, "built  //:hi ") || !strings.HasSuffix(errs, "everything: 1 action: 1 ran, 0 cached\n") {
		t.Errorf("build :hi = %d %q, stderr %q", code, out, errs)
	}
	out, errs, code = everything(t, "-C", ws, "test", "-k", ":ok", ":late")
	wantOut := "PASS   //:ok (cached)\n"
	if code != 1 || !strings.Contains(out, "PASS   //:ok ") || !strings.Contains(out, "SKIP   //:late (not run: what it needs failed)\n") ||
		!strings.Contains(errs, "FAILED //:bad ") || !strings.Contains(errs, ": exit status 2\noops\n") ||
		!strings.HasSuffix(errs, "everything: 2 actions: 0 ran, 1 cached, 1 failed; 2 tests: 1 passed, 1 not run\n") {
		t.Errorf("test = %d %q, stderr %q", code, out, errs)
	}
	if out, _, _ = everything(t, "-C", ws, "test", ":ok"); out != wantOut {
		t.Errorf("test again = %q, want %q", out, wantOut)
	}
	if _, errs, code := everything(t, "-C", ws, "build"); code != 2 || !strings.Contains(errs, "Usage: everything build") {
		t.Errorf("build without patterns = %d %q", code, errs)
	}
	// The build ran gc once; what it just used stays at any limit.
	if _, err := os.Stat(filepath.Join(dir, "cache", "gc")); err != nil {
		t.Errorf("no gc after build: %v", err)
	}
	out, errs, code = everything(t, "gc", "-n", "-size", "0")
	if code != 0 || !strings.Contains(out, "limit 0 B, unused 30d; would remove 0 entries") || !strings.Contains(out, "used in the last hour") {
		t.Errorf("gc -n -size 0 = %d %q, stderr %q", code, out, errs)
	}
	t.Setenv("EVERYTHING_CACHE_SIZE", "lots")
	if _, errs, code := everything(t, "gc"); code != 1 || !strings.Contains(errs, "EVERYTHING_CACHE_SIZE") {
		t.Errorf("gc with a bad EVERYTHING_CACHE_SIZE = %d, stderr %q", code, errs)
	}
	t.Setenv("EVERYTHING_CACHE_SIZE", "")
	if _, errs, code := everything(t, "gc", "-age", "soon"); code != 1 || !strings.Contains(errs, "isn't an age") {
		t.Errorf("gc -age soon = %d, stderr %q", code, errs)
	}
	if _, _, code := everything(t, "-C", ws, "clean", "-cache"); code != 0 {
		t.Errorf("clean -cache = %d", code)
	}
	for _, d := range []string{filepath.Join(ws, ".everything"), filepath.Join(dir, "cache")} {
		if _, err := os.Stat(d); !os.IsNotExist(err) {
			t.Errorf("clean -cache left %s", d)
		}
	}
}

// TestCacheBlock has the cache where everything.hcl's cache block says
// and at its limits, and the environment over both.
func TestCacheBlock(t *testing.T) {
	dir := t.TempDir()
	// Without the block the cache would be the user's: keep that here.
	home := filepath.Join(dir, "home")
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))
	t.Setenv("EVERYTHING_CACHE", "")
	ws := filepath.Join(dir, "ws")
	write := func(name, body string) {
		t.Helper()
		p := filepath.Join(ws, name)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("everything.hcl", `cache {
  dir  = "../kept"
  size = "2G"
  age  = "7d"
}
`)
	write("BUILD.hcl", `genrule "hi" {
  outs = ["hi.txt"]
  cmd  = "echo hi > $OUT"
}
`)
	write("sub/x.txt", "")
	kept := filepath.Join(dir, "kept")
	if out, errs, code := everything(t, "-C", ws, "build", ":hi"); code != 0 {
		t.Fatalf("build = %d %q, stderr %q", code, out, errs)
	}
	if _, err := os.Stat(filepath.Join(kept, "gc")); err != nil {
		t.Errorf("the build's cache isn't the block's dir: %v", err)
	}
	if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Errorf("the build used the user cache directory too: %v", err)
	}
	// gc takes the block's from anywhere in the workspace.
	sub := filepath.Join(ws, "sub")
	out, errs, code := everything(t, "-C", sub, "gc", "-n")
	if code != 0 || !strings.Contains(out, "kept: ") || !strings.Contains(out, "limit 2.0 GiB, unused 7d;") {
		t.Errorf("gc -n = %d %q, stderr %q", code, out, errs)
	}
	// The environment wins over the block, and a flag over that.
	t.Setenv("EVERYTHING_CACHE_SIZE", "1G")
	t.Setenv("EVERYTHING_CACHE_AGE", "off")
	if out, errs, code := everything(t, "-C", sub, "gc", "-n"); code != 0 || !strings.Contains(out, "limit 1.0 GiB, unused no limit;") {
		t.Errorf("gc -n with the environment's limits = %d %q, stderr %q", code, out, errs)
	}
	if out, errs, code := everything(t, "-C", sub, "gc", "-n", "-size", "3G", "-age", "2d"); code != 0 || !strings.Contains(out, "limit 3.0 GiB, unused 2d;") {
		t.Errorf("gc -n -size 3G -age 2d = %d %q, stderr %q", code, out, errs)
	}
	t.Setenv("EVERYTHING_CACHE_SIZE", "")
	t.Setenv("EVERYTHING_CACHE_AGE", "")
	other := filepath.Join(dir, "other")
	t.Setenv("EVERYTHING_CACHE", other)
	if out, errs, code := everything(t, "-C", sub, "gc", "-n"); code != 0 || out != other+": no cache\n" {
		t.Errorf("gc -n with EVERYTHING_CACHE = %d %q, stderr %q", code, out, errs)
	}
	t.Setenv("EVERYTHING_CACHE", "")

	// A block that's wrong stops the commands that would go by it, with
	// its line, once.
	write("everything.hcl", "cache {\n  dir  = \"../kept\"\n  size = \"lots\"\n}\n")
	for _, args := range [][]string{{"gc", "-n"}, {"clean", "-cache"}, {"build", ":hi"}} {
		_, errs, code := everything(t, append([]string{"-C", ws}, args...)...)
		if code != 1 || strings.Count(errs, "on everything.hcl line 3") != 1 || !strings.Contains(errs, `size: "lots" isn't a size`) {
			t.Errorf("%v with a bad cache block = %d, stderr %q", args, code, errs)
		}
	}
	if _, err := os.Stat(kept); err != nil {
		t.Errorf("clean -cache with a bad cache block: %v", err)
	}
	write("everything.hcl", "cache {\n  dir = \"../kept\"\n}\n")
	if _, errs, code := everything(t, "-C", ws, "clean", "-cache"); code != 0 {
		t.Errorf("clean -cache = %d, stderr %q", code, errs)
	}
	if _, err := os.Stat(kept); !os.IsNotExist(err) {
		t.Errorf("clean -cache left %s", kept)
	}
}

func TestInit(t *testing.T) {
	dir := t.TempDir()
	var files []string
	for _, p := range append(fetch.LockPlatforms, build.Platform()) {
		goos, arch, _ := strings.Cut(p, "_")
		files = append(files, fmt.Sprintf(`{"os":%q,"arch":%q,"kind":"archive","sha256":"%x"}`, goos, arch, sha256.Sum256([]byte(p))))
	}
	index := filepath.Join(dir, "releases.json")
	os.WriteFile(index, []byte(`[{"version":"go1.27rc1","stable":false,"files":[]},
{"version":"go1.26.3","stable":true,"files":[`+strings.Join(files, ",")+`]},
{"version":"go1.26.10","stable":true,"files":[`+strings.Join(files, ",")+`]}]`), 0o644)
	defer func(s string) { goReleases = s }(goReleases)
	goReleases = "file://" + index

	// Outside a Git repository there's nowhere to write one.
	plain := filepath.Join(dir, "plain")
	os.MkdirAll(plain, 0o755)
	if _, errs, code := everything(t, "-C", plain, "targets"); code != 1 || !strings.Contains(errs, "everything init makes one") {
		t.Errorf("targets outside a repo = %d, stderr %q", code, errs)
	}

	// A Git repository gets one at its root, with go when there's Go.
	repo := filepath.Join(dir, "repo")
	for name, body := range map[string]string{
		".git/HEAD": "ref: refs/heads/main\n",
		"go.mod":    "module example.com/x\n\ngo 1.26\n",
		"a/a.go":    "package a\n",
	} {
		os.MkdirAll(filepath.Join(repo, filepath.Dir(name)), 0o755)
		os.WriteFile(filepath.Join(repo, name), []byte(body), 0o644)
	}
	out, errs, code := everything(t, "-C", filepath.Join(repo, "a"), "targets")
	if code != 0 || out != "//:go_mod\n//a:a\n" || !strings.Contains(errs, "wrote "+filepath.Join(repo, "everything.hcl")) {
		t.Fatalf("targets in a new repo = %d %q, stderr %q", code, out, errs)
	}
	cfg, _ := os.ReadFile(filepath.Join(repo, "everything.hcl"))
	if !strings.Contains(string(cfg), "cache {\n  size = \"10G\"\n  age  = \"30d\"\n}\n\ntoolchain \"go\" {\n  version = \"1.26.10\"\n}\n") {
		t.Errorf("everything.hcl:\n%s", cfg)
	}
	lock, _ := os.ReadFile(filepath.Join(repo, "everything.hcl.lock"))
	if !strings.Contains(string(lock), fmt.Sprintf("%x", sha256.Sum256([]byte(build.Platform())))) {
		t.Errorf("everything.hcl.lock:\n%s", lock)
	}
	if out, errs, code := everything(t, "-C", repo, "lock"); code != 0 || out != "go 1.26.10\n" {
		t.Errorf("lock = %d %q, stderr %q", code, out, errs)
	}
	if _, errs, code := everything(t, "-C", repo, "init"); code != 1 || !strings.Contains(errs, "already has an everything.hcl") {
		t.Errorf("init again = %d, stderr %q", code, errs)
	}

	// Without Go there's nothing to pick.
	if _, errs, code := everything(t, "init", plain); code != 0 || !strings.Contains(errs, "wrote") {
		t.Errorf("init plain = %d, stderr %q", code, errs)
	}
	if cfg, _ := os.ReadFile(filepath.Join(plain, "everything.hcl")); strings.Contains(string(cfg), "toolchain \"") || strings.Contains(string(cfg), "lock") ||
		!strings.Contains(string(cfg), "# and EVERYTHING_CACHE.\ncache {\n  size = \"10G\"\n  age  = \"30d\"\n}\n") {
		t.Errorf("plain everything.hcl:\n%s", cfg)
	}
}
