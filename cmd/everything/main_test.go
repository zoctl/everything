package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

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
	if out, errs, code := everything(t, "-C", dir, "gen", "-check"); code != 1 || out != "stale  BUILD.hcl\nstale  a/BUILD.hcl\nstale  cmd/x/BUILD.hcl\n" {
		t.Errorf("gen -check = %d %q, stderr %q", code, out, errs)
	}
	// Only a: its go_mod dep dangles until the root's BUILD.hcl is written.
	if out, errs, code := everything(t, "-C", filepath.Join(dir, "a"), "gen", "."); code != 1 || out != "new    a/BUILD.hcl\n" || !strings.Contains(errs, "//a:a refers to //:go_mod, but // has no targets") {
		t.Errorf("gen . = %d %q, stderr %q", code, out, errs)
	}
	if out, errs, code := everything(t, "-C", dir, "gen"); code != 0 || out != "new    BUILD.hcl\nnew    cmd/x/BUILD.hcl\n" {
		t.Errorf("gen = %d %q, stderr %q", code, out, errs)
	}
	if out, _, code := everything(t, "-C", dir, "deps", "//cmd/x"); code != 0 || out != "//:go_mod\n//a:a\n" {
		t.Errorf("deps //cmd/x = %d %q", code, out)
	}
	if out, errs, code := everything(t, "-C", dir, "gen", "-check"); code != 0 || out != "" {
		t.Errorf("gen -check after gen = %d %q, stderr %q", code, out, errs)
	}
}
