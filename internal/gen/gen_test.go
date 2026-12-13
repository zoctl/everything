package gen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zoctl/everything/internal/build"
	"github.com/zoctl/everything/internal/graph"
	"github.com/zoctl/everything/internal/label"
)

// tempDir is t.TempDir with symlinks resolved, as Run's paths are.
func tempDir(t *testing.T) string {
	t.Helper()
	d, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func write(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, src := range files {
		p := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func read(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// gen runs Run and Apply, then checks the workspace loads.
func gen(t *testing.T, root string) *Result {
	t.Helper()
	_, res, diags := Run(root, Options{})
	if diags.HasErrors() {
		t.Fatal(diags)
	}
	if err := Apply(res.Changes); err != nil {
		t.Fatal(err)
	}
	w, diags := build.Load(root)
	if diags.HasErrors() {
		for _, d := range diags {
			t.Error(d.Summary, d.Detail)
		}
		t.FailNow()
	}
	if _, diags := graph.New(w.Targets); diags.HasErrors() {
		t.Fatal(diags)
	}
	return res
}

var workspace = map[string]string{
	"main/everything.hcl": "ignore = [\"node_modules\"]\ninfer  = false\n\nrepo \"lib\" {\n  path = \"../lib\"\n}\n",
	"lib/everything.hcl":  "infer = false\n",
	"main/go.mod":         "module example.com/app // the app\n\ngo 1.22\n",
	"main/go.sum":         "",
	"main/cmd/app/main.go": `package main

import (
	"fmt"

	"example.com/app/store"
	"example.com/lib/greet"
	"golang.org/x/text"
)

func main() { fmt.Println(store.Get(), greet.Hi, text.X) }
`,
	"main/store/store.go": `package store

import _ "embed"

//go:embed data/*.txt "q uoted.txt"
var data string

func Get() string { return data }
`,
	"main/store/data/a.txt":         "a",
	"main/store/data/b.txt":         "b",
	"main/store/q uoted.txt":        "q",
	"main/store/store_test.go":      "package store\n\nimport \"testing\"\n\nconst s = `\n//go:embed not/a/directive\n`\n\nfunc TestGet(t *testing.T) {}\n",
	"main/store/x_test.go":          "package store_test\n\nimport (\n\t\"testing\"\n\n\t\"example.com/app/store\"\n\t\"example.com/lib/greet\"\n)\n\nfunc TestX(t *testing.T) { _, _ = store.Get(), greet.Hi }\n",
	"main/store/testdata/in.json":   "{}",
	"main/store/gen.go":             "//go:build ignore\n\npackage main\n\nfunc main() {}\n",
	"main/store/asm_amd64.s":        "",
	"main/store/linux.go":           "//go:build linux && !cgo\n\npackage store\n",
	"main/node_modules/x/x.go":      "package x\n",
	"main/_old/old.go":              "package old\n",
	"main/store/testdata/fake/a.go": "package fake\n",
	"main/everything.hcl.orig":      "",
	"lib/go.mod":                    "module example.com/lib\n",
	"lib/greet/greet.go":            "package greet\n\nconst Hi = \"hi\"\n",
	"lib/greet/BUILD.hcl":           "# greet says hi.\n\ngenrule \"words\" {\n  outs = [\"words.txt\"]\n  cmd  = \"echo hi > $OUT\"\n}\n",
}

func TestGen(t *testing.T) {
	dir := tempDir(t)
	write(t, dir, workspace)
	root := filepath.Join(dir, "main")
	res := gen(t, root)
	if len(res.Warnings) > 0 {
		t.Errorf("warnings: %q", res.Warnings)
	}
	var paths []string
	for _, c := range res.Changes {
		rel, _ := filepath.Rel(dir, c.Path)
		paths = append(paths, filepath.ToSlash(rel))
	}
	if got, want := strings.Join(paths, " "), "main/BUILD.hcl main/cmd/app/BUILD.hcl main/store/BUILD.hcl lib/BUILD.hcl lib/greet/BUILD.hcl"; got != want {
		t.Errorf("changed %s, want %s", got, want)
	}

	if got, want := read(t, filepath.Join(root, "BUILD.hcl")), `go_module "go_mod" {
  srcs = [
    "go.mod",
    "go.sum",
  ]
}
`; got != want {
		t.Errorf("root BUILD.hcl:\n%s\nwant:\n%s", got, want)
	}
	if got, want := read(t, filepath.Join(root, "cmd/app/BUILD.hcl")), `go_binary "app" {
  srcs = ["main.go"]
  deps = [
    "//:go_mod",
    "//store",
    "@lib//greet",
  ]
}
`; got != want {
		t.Errorf("cmd/app BUILD.hcl:\n%s\nwant:\n%s", got, want)
	}
	if got, want := read(t, filepath.Join(root, "store/BUILD.hcl")), `go_library "store" {
  srcs = [
    "asm_amd64.s",
    "data/a.txt",
    "data/b.txt",
    "linux.go",
    "q uoted.txt",
    "store.go",
  ]
  deps = ["//:go_mod"]
}

go_test "store_test" {
  srcs = concat([
    "store_test.go",
    "x_test.go",
  ], glob(["testdata/**"]))
  deps = [
    ":store",
    "//:go_mod",
    "@lib//greet",
  ]
}
`; got != want {
		t.Errorf("store BUILD.hcl:\n%s\nwant:\n%s", got, want)
	}
	if got, want := read(t, filepath.Join(dir, "lib/greet/BUILD.hcl")), `# greet says hi.

genrule "words" {
  outs = ["words.txt"]
  cmd  = "echo hi > $OUT"
}

go_library "greet" {
  srcs = ["greet.go"]
  deps = ["//:go_mod"]
}
`; got != want {
		t.Errorf("greet BUILD.hcl:\n%s\nwant:\n%s", got, want)
	}

	// Again: nothing to do.
	if res := gen(t, root); len(res.Changes) > 0 {
		t.Errorf("second run changed %d files", len(res.Changes))
	}

	// The graph across repos.
	w, _ := build.Load(root)
	g, _ := graph.New(w.Targets)
	app := label.Label{Pkg: "cmd/app", Name: "app"}
	p := g.Path(app, label.Label{Repo: "lib", Pkg: "", Name: "go_mod"})
	if len(p) != 3 {
		t.Errorf("path from app to @lib//:go_mod: %v", p)
	}
}

func TestGenUpdates(t *testing.T) {
	dir := tempDir(t)
	write(t, dir, workspace)
	root := filepath.Join(dir, "main")
	gen(t, root)

	// A file goes, a package goes, a dep gets kept by hand, a target
	// with a cmd stays, and a library becomes a binary.
	os.Remove(filepath.Join(root, "store/linux.go"))
	os.RemoveAll(filepath.Join(dir, "lib/greet"))
	write(t, dir, map[string]string{
		"main/everything.hcl":  "infer = false\n\nrepo \"lib\" {\n  path = \"../lib\"\n}\n",
		"main/cmd/app/main.go": "package main\n\nfunc main() {}\n",
		"main/cmd/app/BUILD.hcl": `# The app.
go_binary "app" {
  srcs = ["main.go"]
  deps = ["//:go_mod", "//store"] # keep
}

go_library "old" {
  srcs = ["main.go"]
}

go_test "custom" {
  srcs = ["main.go"]
  env  = { A = "1" }
}
`,
		"main/tool/tool.go":    "package tool\n",
		"main/tool/BUILD.hcl":  "go_library \"tool\" {\n  srcs = [\"tool.go\"]\n}\n",
		"main/store/x_test.go": "package store_test\n",
		"main/store/BUILD.hcl": "# keep\ngo_test \"store_test\" {\n  srcs = [\"store_test.go\"]\n}\n",
	})
	_, res, diags := Run(root, Options{})
	if diags.HasErrors() {
		t.Fatal(diags)
	}
	if err := Apply(res.Changes); err != nil {
		t.Fatal(err)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], `gen no longer finds go_test "custom", but it has env`) {
		t.Errorf("warnings: %q", res.Warnings)
	}
	if got, want := read(t, filepath.Join(root, "cmd/app/BUILD.hcl")), `# The app.
go_binary "app" {
  srcs = ["main.go"]
  deps = ["//:go_mod", "//store"] # keep
}

go_test "custom" {
  srcs = ["main.go"]
  env  = { A = "1" }
}
`; got != want {
		t.Errorf("cmd/app BUILD.hcl:\n%s\nwant:\n%s", got, want)
	}
	if got := read(t, filepath.Join(root, "store/BUILD.hcl")); !strings.Contains(got, "# keep\ngo_test \"store_test\" {\n  srcs = [\"store_test.go\"]\n}\n\ngo_library \"store\"") || strings.Contains(got, "linux.go") {
		t.Errorf("store BUILD.hcl:\n%s", got)
	}
	if got := read(t, filepath.Join(root, "tool/BUILD.hcl")); !strings.Contains(got, `deps = ["//:go_mod"]`) {
		t.Errorf("tool BUILD.hcl:\n%s", got)
	}

	// The lib repo has no packages now: its go_mod stays, greet's
	// BUILD.hcl went with the directory.
	if got := read(t, filepath.Join(dir, "lib/BUILD.hcl")); !strings.Contains(got, `go_module "go_mod"`) {
		t.Errorf("lib BUILD.hcl:\n%s", got)
	}
}

// A repo that infers its targets needs none written down: gen leaves
// its BUILD.hcl files as they are, writes no others, and says why.
func TestGenLeavesInferringRepos(t *testing.T) {
	dir := tempDir(t)
	hand := "go_test \"a_test\" {\n  srcs = [\"//deploy:agent.yaml\"]\n}\n"
	write(t, dir, map[string]string{
		"everything.hcl":    "",
		"go.mod":            "module example.com/x\n",
		"a/a.go":            "package a\n",
		"a/a_test.go":       "package a\n",
		"deploy/agent.yaml": "",
		"a/BUILD.hcl":       hand,
		"b/b.go":            "package b\n",
	})
	res := gen(t, dir)
	if len(res.Changes) != 0 {
		t.Errorf("changes: %+v", res.Changes)
	}
	if len(res.Inferring) != 1 || res.Inferring[0].Dir != dir {
		t.Errorf("inferring: %+v", res.Inferring)
	}
	if got := read(t, filepath.Join(dir, "a/BUILD.hcl")); got != hand {
		t.Errorf("a/BUILD.hcl:\n%s", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "b/BUILD.hcl")); !os.IsNotExist(err) {
		t.Errorf("b/BUILD.hcl: %v", err)
	}
}

// A test gets the files beside it that its strings name, as go test
// finds them in the package's directory.
func TestTestNamesFiles(t *testing.T) {
	dir := tempDir(t)
	write(t, dir, map[string]string{
		"everything.hcl": "infer = false\n",
		"go.mod":         "module example.com/x\n",
		"a/a.go":         "package a\n",
		"a/a_test.go": "package a\n\nimport \"os\"\n\nvar _, _ = os.ReadFile(\"run.sh\")\n\n" +
			"var names = []string{`./fixtures/x.json`, \"testdata/in.json\", \"../up.txt\", \"missing.txt\", \"fixtures\", \".hidden\", \"b.go\", \"sub/y.txt\"}\n",
		"a/run.sh":           "",
		"a/README.md":        "",
		"a/b.go":             "package a\n",
		"a/.hidden":          "",
		"a/fixtures/x.json":  "{}",
		"a/testdata/in.json": "{}",
		"a/sub/sub.go":       "package sub\n",
		"a/sub/y.txt":        "",
		"up.txt":             "",
		"a/main_test.go":     "package a\n\nconst s = \"README.md is not\\nnamed\"\n",
	})
	gen(t, dir)
	got := read(t, filepath.Join(dir, "a/BUILD.hcl"))
	want := `go_test "a_test" {
  srcs = concat([
    "a_test.go",
    "fixtures/x.json",
    "main_test.go",
    "run.sh",
  ], glob(["testdata/**"]))
  deps = [
    ":a",
    "//:go_mod",
  ]
}`
	if !strings.Contains(got, want) {
		t.Errorf("a/BUILD.hcl:\n%s\nwant:\n%s", got, want)
	}
	// The inferred target is the same, from the cache too.
	cache := t.TempDir()
	for i := 0; i < 2; i++ {
		os.WriteFile(filepath.Join(dir, "everything.hcl"), nil, 0o644)
		w, diags := build.LoadWith(dir, CachedInfer(cache))
		if diags.HasErrors() {
			t.Fatal(diags)
		}
		var srcs []string
		for _, tg := range w.Targets {
			if tg.Label.String() == "//a:a_test" {
				srcs = tg.Srcs
			}
		}
		if s := strings.Join(srcs, " "); !strings.Contains(s, "a/run.sh") || !strings.Contains(s, "a/fixtures/x.json") || strings.Contains(s, "y.txt") || strings.Contains(s, "README") {
			t.Errorf("load %d: srcs %s", i, s)
		}
	}
}

func TestGenRemovesEmptyFile(t *testing.T) {
	dir := tempDir(t)
	write(t, dir, map[string]string{
		"everything.hcl": "infer = false\n",
		"go.mod":         "module example.com/x\n",
		"a/a.go":         "package a\n",
	})
	gen(t, dir)
	os.Remove(filepath.Join(dir, "a/a.go"))
	res := gen(t, dir)
	if len(res.Changes) != 1 || !res.Changes[0].Delete {
		t.Fatalf("changes: %+v", res.Changes)
	}
	if _, err := os.Stat(filepath.Join(dir, "a/BUILD.hcl")); !os.IsNotExist(err) {
		t.Errorf("a/BUILD.hcl is still there: %v", err)
	}
}

func TestGenDirs(t *testing.T) {
	dir := tempDir(t)
	write(t, dir, workspace)
	root := filepath.Join(dir, "main")
	_, res, diags := Run(root, Options{Dirs: []string{filepath.Join(root, "store")}})
	if diags.HasErrors() {
		t.Fatal(diags)
	}
	if len(res.Changes) != 1 || filepath.Base(filepath.Dir(res.Changes[0].Path)) != "store" {
		t.Errorf("changes: %+v", res.Changes)
	}
}

func TestGenWarnings(t *testing.T) {
	dir := tempDir(t)
	write(t, dir, map[string]string{
		"everything.hcl": "infer = false\n",
		"go.mod":         "module example.com/x\n",
		"a/a.go":         "package a\n\nimport \"example.com/x/missing\"\n",
		"b/b.go":         "package b\n",
		"b/c.go":         "package c\n",
		"d/d.go":         "package d\n\n//go:embed nothing\nvar x string\n",
		"e/BUILD.hcl":    "genrule \"e\" {\n  outs = [\"e\"]\n  cmd  = \"true\"\n}\n",
		"e/main.go":      "package main\n",
	})
	_, res, diags := Run(dir, Options{})
	if diags.HasErrors() {
		t.Fatal(diags)
	}
	all := strings.Join(res.Warnings, "\n")
	for _, want := range []string{
		"//a imports example.com/x/missing: module example.com/x (//) has no such package",
		"more than one package: b (b.go), c (c.go)",
		"go:embed nothing matches nothing",
		`go_binary "e" is already a genrule, so gen leaves it out`,
	} {
		if !strings.Contains(all, want) {
			t.Errorf("warnings miss %q:\n%s", want, all)
		}
	}
}

func TestRel(t *testing.T) {
	for _, c := range []struct {
		l, from label.Label
		want    string
	}{
		{label.Label{Pkg: "a", Name: "a"}, label.Label{Pkg: "a"}, ":a"},
		{label.Label{Pkg: "a/b", Name: "b"}, label.Label{Pkg: "c"}, "//a/b"},
		{label.Label{Pkg: "a/b", Name: "x"}, label.Label{Pkg: "c"}, "//a/b:x"},
		{label.Label{Name: "go_mod"}, label.Label{Pkg: "c"}, "//:go_mod"},
		{label.Label{Repo: "lib", Pkg: "g", Name: "g"}, label.Label{Pkg: "c"}, "@lib//g"},
		{label.Label{Pkg: "g", Name: "g"}, label.Label{Repo: "lib", Pkg: "c"}, "@//g"},
	} {
		if got := Rel(c.l, c.from); got != c.want {
			t.Errorf("Rel(%v, %v) = %s, want %s", c.l, c.from, got, c.want)
		}
	}
}

func TestSatisfiable(t *testing.T) {
	for src, want := range map[string]bool{
		"package x\n":                               true,
		"//go:build ignore\n\npackage x\n":          false,
		"//go:build linux && !linux\n\npackage x\n": false,
		"//go:build !windows\n\npackage x\n":        true,
		"//go:build ignore || linux\n\npackage x\n": true,
		// The module says go 1.24: every Go that builds it has go1.24.
		"//go:build !go1.24\n\npackage x\n":           false,
		"//go:build go1.21 && !go1.30\n\npackage x\n": true,
	} {
		p := filepath.Join(t.TempDir(), "x.go")
		os.WriteFile(p, []byte(src), 0o644)
		f, err := readGoFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if got := f.builds(24); got != want {
			t.Errorf("%q: builds %v", src, got)
		}
	}
}

func TestScanCache(t *testing.T) {
	dir, cache := t.TempDir(), t.TempDir()
	p := filepath.Join(dir, "x.go")
	longAgo := time.Now().Add(-time.Hour).Truncate(time.Second)
	write := func(src string, age time.Duration) {
		os.WriteFile(p, []byte(src), 0o644)
		if age > 0 {
			os.Chtimes(p, longAgo, longAgo)
		}
	}
	read := func() *goFile {
		c := openCache(cache, dir)
		f, err := c.read(p)
		if err != nil {
			t.Fatal(err)
		}
		c.save()
		return f
	}
	write("package x\n\nimport \"a\"\n", time.Hour)
	if f := read(); f.pkg != "x" || strings.Join(f.imports, " ") != "a" {
		t.Fatalf("first read: %+v", f)
	}
	if c := openCache(cache, dir); len(c.old) != 1 {
		t.Fatalf("cache has %d files", len(c.old))
	}
	// Another file of the same size and time is taken from the cache:
	// that's what the key is.
	write("package y\n\nimport \"b\"\n", time.Hour)
	if f := read(); f.pkg != "x" {
		t.Errorf("same stat: %+v", f)
	}
	write("package y\n\nimport \"bc\"\n", time.Hour)
	if f := read(); f.pkg != "y" || strings.Join(f.imports, " ") != "bc" {
		t.Errorf("changed size: %+v", f)
	}
	// A file changed just now isn't kept: it could change again within
	// the same time tick.
	write("package z\n\nimport \"bc\"\n", 0)
	if f := read(); f.pkg != "z" {
		t.Errorf("new file: %+v", f)
	}
	if c := openCache(cache, dir); len(c.old) != 0 {
		t.Errorf("a file changed just now was kept")
	}
	write("package x\n\nimport (\n", time.Hour)
	for i := 0; i < 2; i++ {
		c := openCache(cache, dir)
		if _, err := c.read(p); err == nil {
			t.Errorf("read %d: a syntax error read fine", i)
		}
		c.save()
	}
	os.WriteFile(filepath.Join(cache, "scan", filepath.Base(openCache(cache, dir).file)), []byte("junk"), 0o644)
	if c := openCache(cache, dir); len(c.old) != 0 {
		t.Errorf("junk cache read as %d files", len(c.old))
	}
}
