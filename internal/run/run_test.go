package run

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zoctl/everything/internal/build"
	"github.com/zoctl/everything/internal/cas"
	"github.com/zoctl/everything/internal/graph"
	"github.com/zoctl/everything/internal/label"
	"github.com/zoctl/everything/internal/sandbox"
)

func write(t *testing.T, dir string, files map[string]string) {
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

// fixture is a main repo using a lib repo's tool and files.
func fixture(t *testing.T) string {
	dir := t.TempDir()
	write(t, dir, map[string]string{
		"ws/everything.hcl": `repo "lib" { path = "../lib" }`,
		"ws/gen/BUILD.hcl": `
genrule "upper" {
  srcs  = ["in.txt", "@lib//words"]
  outs  = ["upper.txt"]
  tools = ["@lib//:tool"]
  cmd   = "../external/lib/tool $SRCS > $OUT"
}

genrule "peek" {
  outs = ["p"]
  cmd  = "cat in.txt > $OUT"
}
`,
		"ws/gen/in.txt": "hello\n",
		"ws/app/BUILD.hcl": `
genrule "both" {
  srcs = ["//gen:upper"]
  outs = ["out/both.txt"]
  cmd  = "echo $SRCS > $OUT && cat $SRCS >> $OUT"
}

genrule "env" {
  outs = ["env.txt"]
  env  = { X = "y" }
  cmd  = "echo \"$X $OUT $OUTS\" > $OUT"
}

test "check" {
  srcs = ["out/both.txt"]
  cmd  = "grep -q WORLD out/both.txt"
}

test "through_deps" {
  deps = ["//gen:upper"]
  cmd  = "test -f ../gen/upper.txt && test -f ../gen/in.txt && test -f ../external/lib/words/a.txt && ! test -e ../external/lib/tool.sh"
}

test "broken" {
  cmd = "echo nope; exit 3"
}

genrule "fail" {
  outs = ["f"]
  cmd  = "exit 1"
}

genrule "after" {
  srcs = [":fail"]
  outs = ["a"]
  cmd  = "cp $SRCS $OUT"
}

genrule "lazy" {
  outs = ["l"]
  cmd  = "true"
}
`,
		"lib/everything.hcl": "",
		"lib/BUILD.hcl": `
genrule "tool" {
  srcs = ["tool.sh"]
  outs = ["tool"]
  cmd  = "cp $SRCS $OUT && chmod +x $OUT"
}
`,
		"lib/tool.sh":           "#!/bin/sh\ncat \"$@\" | tr a-z A-Z\n",
		"lib/words/BUILD.hcl":   `group "words" { srcs = ["a.txt"] }`,
		"lib/words/a.txt":       "world\n",
		"cache/.keep":           "",
		"ws/.everything/.empty": "",
	})
	return dir
}

// noSandbox runs actions without the OS sandbox, for the tests that
// don't need one.
var noSandbox bool

// needSandbox skips t where there's no sandbox, unless
// EVERYTHING_REQUIRE_SANDBOX is set, as CI does.
func needSandbox(t *testing.T) {
	t.Helper()
	if err := sandbox.Check(t.TempDir()); err != nil {
		if os.Getenv("EVERYTHING_REQUIRE_SANDBOX") != "" {
			t.Fatalf("no sandbox: %v", err)
		}
		t.Skipf("no sandbox here: %v", err)
	}
}

// noSandboxFor runs t's actions without the sandbox.
func noSandboxFor(t *testing.T) {
	noSandbox = true
	t.Cleanup(func() { noSandbox = false })
}

type result struct {
	outs   []string
	events map[string]Event
	err    error
}

func build1(t *testing.T, dir string, test, keepGoing bool, patterns ...string) result {
	t.Helper()
	w, diags := build.Load(filepath.Join(dir, "ws"))
	if diags.HasErrors() {
		t.Fatal(diags)
	}
	g, diags := graph.New(w.Targets)
	if diags.HasErrors() {
		t.Fatal(diags)
	}
	var roots []label.Label
	for _, p := range patterns {
		l, err := label.Parse(p, label.Label{})
		if err != nil {
			t.Fatal(err)
		}
		roots = append(roots, l)
	}
	s, err := cas.Open(filepath.Join(dir, "cache"))
	if err != nil {
		t.Fatal(err)
	}
	res := result{events: map[string]Event{}}
	res.outs, res.err = Run(context.Background(), w, g, roots, Options{
		NoSandbox: noSandbox,
		Store:     s,
		Out:       filepath.Join(dir, "ws", ".everything", "out"),
		Jobs:      4,
		KeepGoing: keepGoing,
		Test:      test,
		Report:    func(ev Event) { res.events[ev.Label.String()] = ev },
	})
	return res
}

func statuses(r result) map[string]Status {
	out := map[string]Status{}
	for l, ev := range r.events {
		out[l] = ev.Status
	}
	return out
}

func want(t *testing.T, r result, w map[string]Status) {
	t.Helper()
	got := statuses(r)
	if len(got) != len(w) {
		t.Errorf("events %v, want %v", got, w)
	}
	for l, s := range w {
		if got[l] != s {
			t.Errorf("%s: status %v, want %v (err %v, output %q)", l, got[l], s, r.events[l].Err, r.events[l].Output)
		}
	}
}

func TestBuild(t *testing.T) {
	needSandbox(t)
	dir := fixture(t)
	r := build1(t, dir, false, false, "//app:both")
	if r.err != nil {
		t.Fatal(r.err)
	}
	want(t, r, map[string]Status{"@lib//:tool": Ran, "//gen:upper": Ran, "//app:both": Ran})
	out := filepath.Join(dir, "ws", ".everything", "out", "app", "out", "both.txt")
	if len(r.outs) != 1 || r.outs[0] != out {
		t.Fatalf("outs %v, want %s", r.outs, out)
	}
	if b, _ := os.ReadFile(out); string(b) != "../gen/upper.txt\nHELLO\nWORLD\n" {
		t.Errorf("both.txt = %q", b)
	}

	r = build1(t, dir, false, false, "//app:both")
	want(t, r, map[string]Status{"@lib//:tool": Cached, "//gen:upper": Cached, "//app:both": Cached})

	write(t, dir, map[string]string{"lib/words/a.txt": "there\n"})
	r = build1(t, dir, false, false, "//app:both")
	want(t, r, map[string]Status{"@lib//:tool": Cached, "//gen:upper": Ran, "//app:both": Ran})
	if b, _ := os.ReadFile(out); !strings.HasSuffix(string(b), "HELLO\nTHERE\n") {
		t.Errorf("both.txt after the change = %q", b)
	}

	r = build1(t, dir, false, false, "//app:env")
	if b, _ := os.ReadFile(filepath.Join(dir, "ws", ".everything", "out", "app", "env.txt")); string(b) != "y env.txt env.txt\n" {
		t.Errorf("env.txt = %q", b)
	}
}

// An out that's the same as last time is left as it is, with nothing
// beside it.
func TestOutsAgain(t *testing.T) {
	noSandboxFor(t)
	dir := fixture(t)
	for i := 0; i < 2; i++ {
		if r := build1(t, dir, false, false, "//app:env"); r.err != nil {
			t.Fatal(r.err)
		}
		entries, err := os.ReadDir(filepath.Join(dir, "ws", ".everything", "out", "app"))
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 || entries[0].Name() != "env.txt" {
			t.Errorf("build %d left %v in out/app", i, entries)
		}
	}
}

func TestTest(t *testing.T) {
	needSandbox(t)
	dir := fixture(t)
	r := build1(t, dir, true, false, "//app:check", "//app:broken", "//app:through_deps")
	want(t, r, map[string]Status{"@lib//:tool": Ran, "//gen:upper": Ran, "//app:both": Ran, "//app:check": Ran, "//app:broken": Failed, "//app:through_deps": Ran})
	if ev := r.events["//app:broken"]; string(ev.Output) != "nope\n" || ev.Err == nil || ev.Err.Error() != "exit status 3" {
		t.Errorf("broken: %q, %v", ev.Output, ev.Err)
	}
	r = build1(t, dir, true, false, "//app:check", "//app:broken")
	want(t, r, map[string]Status{"@lib//:tool": Cached, "//gen:upper": Cached, "//app:both": Cached, "//app:check": Cached, "//app:broken": Failed})

	// Without Test, tests don't run.
	r = build1(t, dir, false, false, "//app:check")
	want(t, r, map[string]Status{"@lib//:tool": Cached, "//gen:upper": Cached, "//app:both": Cached})
}

func TestFailures(t *testing.T) {
	needSandbox(t)
	dir := fixture(t)
	r := build1(t, dir, false, true, "//app:after", "//app:lazy", "//gen:peek")
	want(t, r, map[string]Status{"//app:fail": Failed, "//app:after": Skipped, "//app:lazy": Failed, "//gen:peek": Failed})
	if err := r.events["//app:lazy"].Err; err == nil || err.Error() != "it didn't make l" {
		t.Errorf("lazy: %v", err)
	}
	if len(r.outs) != 0 {
		t.Errorf("outs %v", r.outs)
	}
}

func TestPlanErrors(t *testing.T) {
	noSandboxFor(t)
	dir := fixture(t)
	write(t, dir, map[string]string{
		"ws/everything.hcl":         "repo \"lib\" { path = \"../lib\" }\nrule \"made\" {}\nrule \"check\" { test = true }\n",
		"ws/external/lib/BUILD.hcl": `group "clash" { srcs = ["x"] }`,
		"ws/external/lib/x":         "",
		"ws/odd/BUILD.hcl": `
made "m" { outs = ["m"] }

genrule "g" {
  srcs = [":m"]
  outs = ["g"]
  cmd  = "true"
}

check "c" {}

genrule "h" {
  srcs = ["//external/lib:clash"]
  outs = ["h"]
  cmd  = "true"
}
`,
	})
	for pattern, msg := range map[string]string{
		"//odd:g": "//odd:m has outs but no cmd to make them",
		"//odd:c": "//odd:c is a test with no cmd",
		"//odd:h": "//external/lib:clash: external/lib/x is where repo lib goes in an action's inputs; move it or rename the repo",
	} {
		r := build1(t, dir, true, false, pattern)
		if r.err == nil || r.err.Error() != msg {
			t.Errorf("%s: %v, want %s", pattern, r.err, msg)
		}
	}
}

func TestRel(t *testing.T) {
	for _, tt := range []struct{ dir, target, want string }{
		{"", "a/b", "a/b"},
		{"a", "a/b", "b"},
		{"a/b", "c", "../../c"},
		{"external/lib/x", "app/y", "../../../app/y"},
	} {
		if got := rel(tt.dir, tt.target); got != tt.want {
			t.Errorf("rel(%q, %q) = %q, want %q", tt.dir, tt.target, got, tt.want)
		}
	}
}
