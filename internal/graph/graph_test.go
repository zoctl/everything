package graph

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/zoctl/everything/internal/build"
	"github.com/zoctl/everything/internal/label"
)

func lbl(t *testing.T, s string) label.Label {
	t.Helper()
	l, err := label.Parse(s, label.Label{})
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// targets makes group targets from "label -> dep dep" lines; a dep
// written tool:label or src:label is that kind of ref.
func targets(t *testing.T, spec string) []*build.Target {
	t.Helper()
	var out []*build.Target
	for line := range strings.Lines(strings.TrimSpace(spec)) {
		from, deps, _ := strings.Cut(line, "->")
		tg := &build.Target{Label: lbl(t, strings.TrimSpace(from)), Kind: "group"}
		for _, d := range strings.Fields(deps) {
			kind := build.Dep
			if k, l, ok := strings.Cut(d, ":/"); ok && (k == "tool" || k == "src") {
				kind, d = build.RefKind(k), "/"+l
			}
			tg.Refs = append(tg.Refs, build.Ref{To: lbl(t, d), Kind: kind})
		}
		out = append(out, tg)
	}
	return out
}

func mustNew(t *testing.T, spec string) *Graph {
	t.Helper()
	g, diags := New(targets(t, spec))
	if diags.HasErrors() {
		t.Fatal(diags.Error())
	}
	return g
}

func strs2(ls []label.Label) string {
	var out []string
	for _, l := range ls {
		out = append(out, l.String())
	}
	return strings.Join(out, " ")
}

const app = `
//app:bin -> //lib:a //lib:b tool://tools:gen
//lib:a -> //lib:c
//lib:b -> //lib:c src://gen:x
//lib:c
//tools:gen
//gen:x -> tool://tools:gen
//other:z -> //lib:b
`

func TestDeps(t *testing.T) {
	g := mustNew(t, app)
	bin := lbl(t, "//app:bin")
	for _, tc := range []struct {
		got, want string
	}{
		{strs2(g.Deps([]label.Label{bin}, -1)), "//gen:x //lib:a //lib:b //lib:c //tools:gen"},
		{strs2(g.Deps([]label.Label{bin}, 1)), "//lib:a //lib:b //tools:gen"},
		{strs2(g.RDeps([]label.Label{lbl(t, "//lib:c")}, -1)), "//app:bin //lib:a //lib:b //other:z"},
		{strs2(g.RDeps([]label.Label{lbl(t, "//tools:gen")}, 1)), "//app:bin //gen:x"},
		{strs2(g.Deps([]label.Label{bin, lbl(t, "//lib:a")}, -1)), "//gen:x //lib:a //lib:b //lib:c //tools:gen"},
		{strs2(g.Deps([]label.Label{lbl(t, "//lib:c")}, -1)), ""},
		{strs2(g.Closure([]label.Label{lbl(t, "//lib:a")})), "//lib:a //lib:c"},
		{strs2(g.Path(bin, lbl(t, "//gen:x"))), "//app:bin //lib:b //gen:x"},
		{strs2(g.Path(lbl(t, "//lib:c"), bin)), ""},
		{strs2(g.Path(bin, bin)), "//app:bin"},
	} {
		if tc.got != tc.want {
			t.Errorf("got %q, want %q", tc.got, tc.want)
		}
	}
}

func TestUnknownTarget(t *testing.T) {
	_, diags := New(targets(t, `
//a:x -> //a:missing //b:y
`))
	var got string
	for _, d := range diags {
		got += d.Detail + "\n"
	}
	for _, want := range []string{"//a:x refers to //a:missing, but there's no target missing in //a", "//b has no targets"} {
		if !strings.Contains(got, want) {
			t.Errorf("errors don't mention %q: %s", want, got)
		}
	}
}

func TestCycle(t *testing.T) {
	ts := targets(t, `
//a:x -> //a:y
//a:y -> //a:z
//a:z -> //a:x
//a:w -> //a:x
`)
	_, diags := New(ts)
	if len(diags) != 1 {
		t.Fatalf("got %d diagnostics, want 1: %s", len(diags), diags.Error())
	}
	d := diags[0]
	if d.Summary != "Dependency cycle" || !strings.Contains(d.Detail, "//a:x -> //a:y -> //a:z -> //a:x") {
		t.Errorf("cycle diagnostic %q: %q", d.Summary, d.Detail)
	}
	_, diags = New(targets(t, "//a:x -> //a:x"))
	if !diags.HasErrors() {
		t.Error("a target depending on itself isn't a cycle")
	}
}

func TestOutput(t *testing.T) {
	g := mustNew(t, `
//a:x -> //b:y tool://t:gen
//b:y
//t:gen
`)
	ls := g.Closure([]label.Label{lbl(t, "//a:x")})

	var b bytes.Buffer
	if err := WriteDot(&b, g, ls); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"//a:x" -> "//b:y";`, `"//a:x" -> "//t:gen" [style=dashed];`, `"//b:y" [label="//b:y\ngroup"];`} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("dot output lacks %s:\n%s", want, b.String())
		}
	}

	b.Reset()
	if err := WriteGraphJSON(&b, g, ls); err != nil {
		t.Fatal(err)
	}
	var gj GraphJSON
	if err := json.Unmarshal(b.Bytes(), &gj); err != nil {
		t.Fatal(err)
	}
	if len(gj.Nodes) != 3 || len(gj.Edges) != 2 || gj.Edges[1].Kind != "tool" {
		t.Errorf("graph json = %+v", gj)
	}

	b.Reset()
	if err := WriteTargetsJSON(&b, g, ls[:1]); err != nil {
		t.Fatal(err)
	}
	var tj []TargetJSON
	if err := json.Unmarshal(b.Bytes(), &tj); err != nil {
		t.Fatal(err)
	}
	if len(tj) != 1 || tj[0].Label != "//a:x" || len(tj[0].Deps) != 1 || tj[0].Tools[0] != "//t:gen" {
		t.Errorf("targets json = %+v", tj)
	}

	b.Reset()
	if err := WriteKinds(&b, g, ls); err != nil {
		t.Fatal(err)
	}
	if want := "group //a:x\ngroup //b:y\ngroup //t:gen\n"; b.String() != want {
		t.Errorf("kinds = %q, want %q", b.String(), want)
	}
}
