package gen

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zoctl/everything/internal/build"
)

func target(t *testing.T, w *build.Workspace, name string) *build.Target {
	t.Helper()
	for _, tg := range w.Targets {
		if tg.Label.String() == name {
			return tg
		}
	}
	var all []string
	for _, tg := range w.Targets {
		all = append(all, tg.Label.String())
	}
	t.Fatalf("no target %s among %v", name, all)
	return nil
}

func refs(tg *build.Target, kind build.RefKind) []string {
	var out []string
	for _, l := range tg.RefsOf(kind) {
		out = append(out, l.String())
	}
	return out
}

func load(t *testing.T, root string) *build.Workspace {
	t.Helper()
	w, diags := build.LoadWith(root, Infer)
	if diags.HasErrors() {
		t.Fatal(diags)
	}
	return w
}

// A genrule's .go outs are part of the package they're made in, there
// yet or not.
func TestGeneratedGoSrcs(t *testing.T) {
	root := tempDir(t)
	write(t, root, map[string]string{
		"everything.hcl": "",
		"go.mod":         "module example.com/app\n\ngo 1.22\n",
		"api/api.go":     "package api\n",
		"api/BUILD.hcl": `locals {
  made = "api.pb.go"
}

genrule "pb" {
  srcs = ["api.proto"]
  outs = [local.made, "api_gen_test.go", "doc/readme.md"]
  cmd  = "false"
}
`,
		"api/api.proto": "syntax = \"proto3\";\n",
		// Only made files: still a package.
		"only/BUILD.hcl": `genrule "gen" {
  outs = ["only.go"]
  cmd  = "false"
}
`,
	})
	w := load(t, root)
	lib := target(t, w, "//api:api")
	if got := refs(lib, build.Src); !slices.Contains(got, "//api:pb") {
		t.Errorf("//api srcs refer to %v, want //api:pb", got)
	}
	if !slices.Contains(lib.Srcs, "api/api.go") {
		t.Errorf("//api srcs = %v", lib.Srcs)
	}
	if got := refs(target(t, w, "//api:api_test"), build.Src); !slices.Contains(got, "//api:pb") {
		t.Errorf("//api:api_test srcs refer to %v, want //api:pb", got)
	}
	only := target(t, w, "//only:only")
	if only.Kind != build.KindGoLibrary || !slices.Contains(refs(only, build.Src), "//only:gen") {
		t.Errorf("//only = %s with src refs %v", only.Kind, refs(only, build.Src))
	}
}

func TestProtoLibrary(t *testing.T) {
	dir := tempDir(t)
	write(t, dir, map[string]string{
		"main/everything.hcl":       "repo \"shared\" {\n  path = \"../shared\"\n}\n",
		"main/api/v1/a.proto":       "syntax = \"proto3\";\n// import \"nope.proto\";\nimport \"api/types/t.proto\";\nimport public 'common.proto';\nimport \"google/protobuf/any.proto\";\nimport \"shared/s.proto\";\nmessage A { string import = 1; }\n",
		"main/api/v1/b.proto":       "syntax = \"proto3\";\nimport \"b2.proto\";\n",
		"main/api/v1/b2.proto":      "syntax = \"proto3\";\n",
		"main/api/v1/common.proto":  "syntax = \"proto3\";\n",
		"main/api/types/t.proto":    "syntax = \"proto3\";\n",
		"main/root.proto":           "syntax = \"proto3\";\n",
		"main/pkg/testdata/x.proto": "syntax = \"proto3\";\n",
		"shared/everything.hcl":     "infer = false\n",
		"shared/shared/s.proto":     "syntax = \"proto3\";\n",
	})
	root := filepath.Join(dir, "main")
	write(t, dir, map[string]string{"shared/shared/BUILD.hcl": "proto_library \"shared_proto\" {\n  srcs = [\"s.proto\"]\n}\n"})
	w := load(t, root)
	v1 := target(t, w, "//api/v1:v1_proto")
	if v1.Kind != build.KindProtoLibrary {
		t.Errorf("kind = %s", v1.Kind)
	}
	if want := []string{"api/v1/a.proto", "api/v1/b.proto", "api/v1/b2.proto", "api/v1/common.proto"}; !slices.Equal(v1.Srcs, want) {
		t.Errorf("srcs = %v, want %v", v1.Srcs, want)
	}
	if got, want := refs(v1, build.Dep), []string{"//api/types:types_proto", "@shared//shared:shared_proto"}; !slices.Equal(got, want) {
		t.Errorf("deps = %v, want %v", got, want)
	}
	target(t, w, "//:proto")
	for _, tg := range w.Targets {
		if strings.Contains(tg.Label.Pkg, "testdata") {
			t.Errorf("%s: testdata isn't a package", tg.Label)
		}
	}

	// gen writes them down where the repo doesn't infer, and the gen
	// block turns a language off.
	write(t, root, map[string]string{"everything.hcl": "infer = false\n\nrepo \"shared\" {\n  path = \"../shared\"\n}\n"})
	gen(t, root)
	got := read(t, filepath.Join(root, "api", "v1", "BUILD.hcl"))
	for _, want := range []string{`proto_library "v1_proto" {`, `"a.proto",`, `"//api/types:types_proto",`, `"@shared//shared:shared_proto",`} {
		if !strings.Contains(got, want) {
			t.Errorf("BUILD.hcl lacks %s:\n%s", want, got)
		}
	}
	write(t, root, map[string]string{"everything.hcl": "infer = false\n\ngen {\n  proto = false\n}\n\nrepo \"shared\" {\n  path = \"../shared\"\n}\n"})
	res := gen(t, root)
	if len(res.Changes) != 0 {
		t.Errorf("gen with proto off changed %d files: its targets are the file's now", len(res.Changes))
	}
	write(t, root, map[string]string{"everything.hcl": "gen {\n  proto = false\n}\n\nrepo \"shared\" {\n  path = \"../shared\"\n}\n", "api/v1/BUILD.hcl": "", "api/types/BUILD.hcl": "", "BUILD.hcl": ""})
	for _, tg := range load(t, root).Targets {
		if tg.Kind == build.KindProtoLibrary && tg.Label.Repo == "" {
			t.Errorf("%s was inferred with proto off", tg.Label)
		}
	}
}

func TestGenBlock(t *testing.T) {
	root := tempDir(t)
	write(t, root, map[string]string{
		"everything.hcl": "gen {\n  go = false\n}\n",
		"go.mod":         "module example.com/app\n\ngo 1.22\n",
		"a/a.go":         "package a\n",
		"a/a.proto":      "syntax = \"proto3\";\n",
	})
	w := load(t, root)
	if len(w.Targets) != 1 || w.Targets[0].Label.String() != "//a:a_proto" {
		t.Errorf("targets = %v, want only //a:a_proto", w.Targets)
	}
	for _, bad := range []string{"gen {\n  rust = false\n}\n", "gen \"x\" {}\n", "gen {\n  go = \"maybe\"\n}\n"} {
		write(t, root, map[string]string{"everything.hcl": bad})
		if _, diags := build.LoadConfig(root); !diags.HasErrors() {
			t.Errorf("%q loaded", bad)
		}
	}
}

func TestKeepElements(t *testing.T) {
	old := `go_library "a" {
  srcs = [
    "a.go",
    "gone.go",
    "made.go", # keep
  ]
  deps = [
    # keep
    "//gen:pb",
    "//old",
  ]
}
`
	out, _, err := merge("BUILD.hcl", []byte(old), []Rule{{Kind: build.KindGoLibrary, Name: "a", Srcs: []string{"a.go", "b.go"}, Deps: []string{":go_mod", "//x"}}}, owned(&build.Repo{}))
	if err != nil {
		t.Fatal(err)
	}
	want := `go_library "a" {
  srcs = [
    "a.go",
    "b.go",
    "made.go", # keep
  ]
  deps = [
    ":go_mod",
    "//gen:pb", # keep
    "//x",
  ]
}
`
	if string(out) != want {
		t.Errorf("merge =\n%s\nwant\n%s", out, want)
	}
	// And again: the kept ones stay kept.
	again, _, err := merge("BUILD.hcl", out, []Rule{{Kind: build.KindGoLibrary, Name: "a", Srcs: []string{"a.go"}}}, owned(&build.Repo{}))
	if err != nil {
		t.Fatal(err)
	}
	want = `go_library "a" {
  srcs = [
    "a.go",
    "made.go", # keep
  ]
  deps = [
    "//gen:pb", # keep
  ]
}
`
	if string(again) != want {
		t.Errorf("merge again =\n%s\nwant\n%s", again, want)
	}
}

func TestCgo(t *testing.T) {
	root := tempDir(t)
	files := map[string]string{
		"everything.hcl":  "infer = true\n",
		"go.mod":          "module example.com/app\n\ngo 1.22\n",
		"c/c.go":          "package c\n\n// #include <stdlib.h>\nimport \"C\"\n\nimport \"fmt\"\n\nvar _ = fmt.Sprint\n",
		"uses/uses.go":    "package uses\n\nimport _ \"example.com/app/c\"\n",
		"uses/u_test.go":  "package uses\n",
		"cmd/app/main.go": "package main\n\nimport _ \"example.com/app/uses\"\n\nfunc main() {}\n",
		"plain/plain.go":  "package plain\n",
		"plain/p_test.go": "package plain_test\n\nimport _ \"example.com/app/c\"\n",
	}
	write(t, root, files)
	w := load(t, root)
	for _, tg := range w.Targets {
		if slices.Contains(tg.Toolchains, "cc") {
			t.Errorf("%s has cc with no cc toolchain declared", tg.Label)
		}
	}
	write(t, root, map[string]string{"everything.hcl": `toolchain "go" {
  version = "1.22.0"
}

toolchain "cc" {
  url = "https://example.com/cc.tar.gz"
}
`})
	w = load(t, root)
	for name, want := range map[string]bool{
		"//c:c":              true,
		"//uses:uses":        true,
		"//uses:uses_test":   true,
		"//cmd/app:app":      true,
		"//plain:plain":      false,
		"//plain:plain_test": true,
		"//:go_mod":          false,
	} {
		tg := target(t, w, name)
		if got := slices.Contains(tg.Toolchains, "cc"); got != want {
			t.Errorf("%s toolchains = %v, cc wanted: %v", name, tg.Toolchains, want)
		}
		if want && !slices.Equal(tg.Toolchains, []string{"go", "cc"}) {
			t.Errorf("%s toolchains = %v", name, tg.Toolchains)
		}
	}
	if slices.Contains(refs(target(t, w, "//c:c"), build.Dep), "//C:C") {
		t.Error("//c depends on C")
	}

	// Written down, the toolchains are too.
	write(t, root, map[string]string{"everything.hcl": `infer = false

toolchain "go" {
  version = "1.22.0"
}

toolchain "cc" {
  url = "https://example.com/cc.tar.gz"
}
`})
	gen(t, root)
	if got := read(t, filepath.Join(root, "c", "BUILD.hcl")); !strings.Contains(got, `toolchains = ["go", "cc"]`) && !strings.Contains(got, "\"cc\",") {
		t.Errorf("c/BUILD.hcl has no cc toolchain:\n%s", got)
	}
	if got := read(t, filepath.Join(root, "plain", "BUILD.hcl")); strings.Count(got, "cc") != 1 {
		t.Errorf("plain/BUILD.hcl wants cc on its test alone:\n%s", got)
	}
}
