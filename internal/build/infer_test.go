package build

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// fakeInfer infers the same targets for every repo that has dir a.
func fakeInfer(w *Workspace) (*Inference, error) {
	out := &Inference{Targets: map[*Repo]map[string][]Inferred{}, Warnings: map[*Repo][]string{}}
	for _, r := range w.Repos {
		out.Warnings[r] = []string{"odd " + r.Name, "odd " + r.Name}
		out.Targets[r] = map[string][]Inferred{
			"": {{Kind: KindGoModule, Name: "go_mod", Srcs: []string{"go.mod"}}},
			"a": {
				{Kind: KindGoLibrary, Name: "a", Srcs: []string{"a.go"}, Deps: []string{"//:go_mod"}},
				{Kind: KindGoTest, Name: "a_test", Srcs: []string{"a_test.go"}, Globs: []string{"testdata/**"}, Deps: []string{":a", "//:go_mod"}},
			},
		}
	}
	return out, nil
}

func TestInfer(t *testing.T) {
	dir := writeTree(t, map[string]string{
		"everything.hcl":     `repo "lib" { path = "lib" }`,
		"go.mod":             "",
		"a/a.go":             "",
		"a/a_test.go":        "",
		"a/testdata/in.txt":  "",
		"deploy/agent.yaml":  "",
		"lib/everything.hcl": "infer = false",
		"lib/go.mod":         "",
	})
	w, diags := LoadWith(dir, fakeInfer)
	if diags.HasErrors() {
		t.Fatal(diagText(w, diags))
	}
	var got []string
	for _, tg := range w.Targets {
		got = append(got, tg.Kind+" "+tg.Label.String())
	}
	if want := []string{"go_module //:go_mod", "go_library //a:a", "go_test //a:a_test"}; !reflect.DeepEqual(got, want) {
		t.Errorf("targets = %q, want %q (lib says infer = false)", got, want)
	}
	tg := target(t, w, "//a:a_test")
	if want := []string{"a/a_test.go", "a/testdata/in.txt"}; !reflect.DeepEqual(tg.Srcs, want) || tg.Cmd != "go test ." || !tg.Test {
		t.Errorf("a_test: srcs %q cmd %q test %v", tg.Srcs, tg.Cmd, tg.Test)
	}
	if !strings.HasSuffix(tg.Range.Filename, "a/a_test.go") {
		t.Errorf("a_test range %v", tg.Range)
	}
	if want := []string{"odd "}; !reflect.DeepEqual(w.Warnings, want) {
		t.Errorf("warnings = %q, want %q, once and not lib's", w.Warnings, want)
	}
}

// Inferred srcs can be anywhere below the package, as go:embed's are:
// in a subpackage or a dot directory.
func TestInferredSrcsCrossPackages(t *testing.T) {
	dir := writeTree(t, map[string]string{
		"everything.hcl": "",
		"x.go":           "",
		"sub/BUILD.hcl":  `group "g" {}`,
		"sub/data.txt":   "",
		"sub/more.txt":   "",
		".hidden/d.txt":  "",
	})
	infer := func(w *Workspace) (*Inference, error) {
		return &Inference{Targets: map[*Repo]map[string][]Inferred{w.Repos[0]: {
			"": {{Kind: KindGoLibrary, Name: "x", Srcs: []string{"x.go", "sub/data.txt", ".hidden/d.txt"}}},
		}}}, nil
	}
	w, diags := LoadWith(dir, infer)
	if diags.HasErrors() {
		t.Fatal(diagText(w, diags))
	}
	if x := target(t, w, "//:x"); !reflect.DeepEqual(x.Srcs, []string{"x.go", "sub/data.txt", ".hidden/d.txt"}) {
		t.Errorf("srcs %q", x.Srcs)
	}
	// Written in a BUILD.hcl, such a src is an error.
	os.WriteFile(filepath.Join(dir, BuildFile), []byte(`go_library "x" { srcs = ["sub/more.txt"] }`), 0o644)
	if _, diags := LoadWith(dir, infer); !strings.Contains(diags.Error(), "is in package //sub") {
		t.Errorf("diags = %v", diags)
	}
}

func TestFileSrcGlob(t *testing.T) {
	dir := writeTree(t, map[string]string{
		"everything.hcl": "",
		"spec/a.go":      "",
		"spec/b.go":      "",
		"spec/c.txt":     "",
		"spec/BUILD.hcl": `group "spec" {}`,
		"BUILD.hcl":      `group "g" { srcs = ["//spec:*.go", "//spec:*.none"] }`,
	})
	w := load(t, dir)
	g := target(t, w, "//:g")
	if want := []string{"spec/a.go", "spec/b.go"}; !reflect.DeepEqual(g.Srcs, want) {
		t.Errorf("srcs = %q, want %q", g.Srcs, want)
	}
	if len(g.Refs) != 1 || g.Refs[0].To.Name != "*.none" {
		t.Errorf("refs = %v, want *.none left for the graph to report", g.Refs)
	}
}

func TestInferWithBuildFile(t *testing.T) {
	dir := writeTree(t, map[string]string{
		"everything.hcl":    "",
		"go.mod":            "",
		"a/a.go":            "",
		"a/a_test.go":       "",
		"a/extra.txt":       "",
		"deploy/agent.yaml": "",
		// a_test gains a file elsewhere and its own cmd; a is a genrule.
		"a/BUILD.hcl": `
go_test "a_test" {
  srcs = ["extra.txt", "//deploy:agent.yaml"]
  cmd  = "go test -short ."
  env  = { A = "1" }
}

genrule "a" {
  outs = ["a.txt"]
  cmd  = "touch $OUT"
}
`,
	})
	w, diags := LoadWith(dir, fakeInfer)
	if diags.HasErrors() {
		t.Fatal(diagText(w, diags))
	}
	tg := target(t, w, "//a:a_test")
	if want := []string{"a/extra.txt", "a/a_test.go", "deploy/agent.yaml"}; !reflect.DeepEqual(tg.Srcs, want) {
		t.Errorf("a_test srcs = %q, want %q", tg.Srcs, want)
	}
	if tg.Cmd != "go test -short ." || tg.Env["A"] != "1" || !reflect.DeepEqual(tg.Toolchains, []string{"go"}) {
		t.Errorf("a_test cmd %q env %v toolchains %q", tg.Cmd, tg.Env, tg.Toolchains)
	}
	var deps []string
	for _, r := range tg.Refs {
		deps = append(deps, string(r.Kind)+" "+r.To.String())
	}
	if want := []string{"dep //a:a", "dep //:go_mod"}; !reflect.DeepEqual(deps, want) {
		t.Errorf("a_test refs = %q, want %q", deps, want)
	}
	if a := target(t, w, "//a:a"); a.Kind != KindGenrule || len(a.Srcs) != 0 {
		t.Errorf("//a:a = %s %q, want the BUILD.hcl genrule", a.Kind, a.Srcs)
	}
}

func TestFileSrcErrors(t *testing.T) {
	for name, src := range map[string]string{
		"missing":  `["//deploy:nope.yaml"]`,
		"ignored":  `["//skip:x"]`,
		"dir":      `["//:deploy"]`,
		"no label": `["//deploy"]`,
	} {
		dir := writeTree(t, map[string]string{
			"everything.hcl":    `ignore = ["skip"]`,
			"deploy/agent.yaml": "",
			"skip/x":            "",
			"BUILD.hcl":         `group "g" { srcs = ` + src + ` }`,
		})
		w := load(t, dir)
		if g := target(t, w, "//:g"); len(g.Refs) != 1 || len(g.Srcs) != 0 {
			t.Errorf("%s: srcs %q refs %v, want the label left for the graph to report", name, g.Srcs, g.Refs)
		}
	}
}
