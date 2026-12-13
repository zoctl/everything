package build

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/hcl/v2"

	"github.com/zoctl/everything/internal/label"
)

// writeTree writes files (slash paths to contents) under a new temp dir.
func writeTree(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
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

func load(t *testing.T, dir string) *Workspace {
	t.Helper()
	w, diags := Load(dir)
	if diags.HasErrors() {
		t.Fatalf("Load: %s", diagText(w, diags))
	}
	return w
}

func diagText(w *Workspace, diags hcl.Diagnostics) string {
	var b strings.Builder
	hcl.NewDiagnosticTextWriter(&b, w.Files(), 0, false).WriteDiagnostics(diags)
	return b.String()
}

// loadErr loads dir and returns its diagnostics as text, failing when
// there are none.
func loadErr(t *testing.T, dir string) string {
	t.Helper()
	w, diags := Load(dir)
	if !diags.HasErrors() {
		t.Fatal("Load succeeded, want an error")
	}
	return diagText(w, diags)
}

func target(t *testing.T, w *Workspace, s string) *Target {
	t.Helper()
	l, err := label.Parse(s, label.Label{})
	if err != nil {
		t.Fatal(err)
	}
	for _, tg := range w.Targets {
		if tg.Label == l {
			return tg
		}
	}
	t.Fatalf("no target %s", s)
	return nil
}

func labels(ls []label.Label) []string {
	var out []string
	for _, l := range ls {
		out = append(out, l.String())
	}
	return out
}

func TestLoad(t *testing.T) {
	dir := writeTree(t, map[string]string{
		"everything.hcl": `
ignore = ["node_modules"]

repo "gomatter" {
  path = "vendor/gomatter"
}

rule "go_binary" {
  cmd   = "go build -o $OUT ."
  tools = ["//tools:go"]
  env   = { CGO_ENABLED = "0", GOOS = "linux" }
}
`,
		"tools/BUILD.hcl": `
group "go" {}
`,
		"server/BUILD.hcl": `
locals {
  base = "server"
  srcs = glob(["*.go"], ["*_test.go"])
  out  = "${local.base}.bin"
}

go_binary "server" {
  srcs = concat(local.srcs, [":api_pb", "api.pb.go"])
  deps = ["//lib", "@gomatter//device"]
  outs = [local.out]
  env  = { GOOS = "darwin" }
}

genrule "api_pb" {
  srcs = ["api.proto"]
  outs = ["api.pb.go"]
  cmd  = "protoc --go_out=. $SRCS"
}

test "server_test" {
  srcs = glob(["**/*_test.go"])
  deps = [":server"]
  cmd  = "go test ./..."
  tags = ["${name}-tag"]
}
`,
		"server/main.go":            "",
		"server/main_test.go":       "",
		"server/api.proto":          "",
		"server/internal/x_test.go": "",
		"lib/BUILD.hcl":             `group "lib" { srcs = glob(["**"]) }`,
		"lib/lib.go":                "",
		"lib/sub/sub.go":            "",
		"lib/inner/BUILD.hcl":       `group "inner" {}`,
		"lib/inner/hidden.go":       "",
		"node_modules/BUILD.hcl":    `this isn't even hcl {{{`,
		"cache/CACHEDIR.TAG":        "Signature: 8a477f597d28d172789f06886806bc55\n",
		"cache/BUILD.hcl":           `this isn't even hcl {{{`,
		"lib/cache/CACHEDIR.TAG":    "Signature: 8a477f597d28d172789f06886806bc55",
		"lib/cache/blob.go":         "",
		"lib/notcache/CACHEDIR.TAG": "no signature",
		"vendor/gomatter/everything.hcl": `
repo "ignored" { path = "nowhere" }
rule "device_kind" {}
`,
		"vendor/gomatter/device/BUILD.hcl": `device_kind "device" {}`,
	})
	w := load(t, dir)

	var all []string
	for _, tg := range w.Targets {
		all = append(all, tg.Label.String())
	}
	want := []string{"//lib:lib", "//lib/inner:inner", "//server:api_pb", "//server:server", "//server:server_test", "//tools:go", "@gomatter//device:device"}
	if !reflect.DeepEqual(all, want) {
		t.Fatalf("targets = %q, want %q", all, want)
	}

	srv := target(t, w, "//server:server")
	if srv.Kind != "go_binary" || srv.Cmd != "go build -o $OUT ." {
		t.Errorf("server kind %q cmd %q, want the rule's", srv.Kind, srv.Cmd)
	}
	if want := []string{"server/main.go"}; !reflect.DeepEqual(srv.Srcs, want) {
		t.Errorf("server srcs = %q, want %q", srv.Srcs, want)
	}
	if want := []string{"server/server.bin"}; !reflect.DeepEqual(srv.Outs, want) {
		t.Errorf("server outs = %q, want %q", srv.Outs, want)
	}
	if got, want := labels(srv.RefsOf(Src)), []string{"//server:api_pb"}; !reflect.DeepEqual(got, want) {
		t.Errorf("server src targets = %q, want %q (once, by label and by out)", got, want)
	}
	if got, want := labels(srv.RefsOf(Dep)), []string{"//lib:lib", "@gomatter//device:device"}; !reflect.DeepEqual(got, want) {
		t.Errorf("server deps = %q, want %q", got, want)
	}
	if got, want := labels(srv.RefsOf(Tool)), []string{"//tools:go"}; !reflect.DeepEqual(got, want) {
		t.Errorf("server tools = %q, want %q", got, want)
	}
	if want := map[string]string{"CGO_ENABLED": "0", "GOOS": "darwin"}; !reflect.DeepEqual(srv.Env, want) {
		t.Errorf("server env = %v, want %v", srv.Env, want)
	}

	st := target(t, w, "//server:server_test")
	if !st.Test || !reflect.DeepEqual(st.Tags, []string{"server_test-tag"}) {
		t.Errorf("server_test test=%v tags=%q", st.Test, st.Tags)
	}
	if want := []string{"server/internal/x_test.go", "server/main_test.go"}; !reflect.DeepEqual(st.Srcs, want) {
		t.Errorf("server_test srcs = %q, want %q", st.Srcs, want)
	}

	lib := target(t, w, "//lib:lib")
	if want := []string{"lib/lib.go", "lib/notcache/CACHEDIR.TAG", "lib/sub/sub.go"}; !reflect.DeepEqual(lib.Srcs, want) {
		t.Errorf("lib srcs = %q, want %q (no BUILD.hcl, nothing from //lib/inner or the cache)", lib.Srcs, want)
	}

	if r := w.Repo("gomatter"); r == nil || r.Rules["device_kind"] == nil {
		t.Error("gomatter's own rules weren't read")
	}
	if w.Repo("ignored") != nil {
		t.Error("a repo's own repo blocks only count in the workspace root")
	}
	dev := target(t, w, "@gomatter//device")
	if dev.Range.Filename != "vendor/gomatter/device/BUILD.hcl" {
		t.Errorf("device file %q", dev.Range.Filename)
	}
}

func TestRepoOutsideRoot(t *testing.T) {
	dir := writeTree(t, map[string]string{
		"ws/everything.hcl": `repo "other" { path = "../other" }`,
		"ws/BUILD.hcl":      `group "top" { deps = ["@other//:lib"] }`,
		"other/BUILD.hcl":   `group "lib" { deps = [":more", "//pkg"] }`,
		"other/pkg/BUILD.hcl": `
group "more" {}
group "pkg" {}
`,
	})
	w := load(t, filepath.Join(dir, "ws"))
	lib := target(t, w, "@other//:lib")
	if got, want := labels(lib.RefsOf(Dep)), []string{"@other//:more", "@other//pkg:pkg"}; !reflect.DeepEqual(got, want) {
		t.Errorf("lib deps = %q, want %q: // inside a repo means that repo", got, want)
	}
}

func TestNestedConfigIsABoundary(t *testing.T) {
	dir := writeTree(t, map[string]string{
		"everything.hcl":            ``,
		"BUILD.hcl":                 `group "all_files" { srcs = glob(["**"]) }`,
		"a.txt":                     "",
		"standalone/everything.hcl": ``,
		"standalone/BUILD.hcl":      `group "x" {}`,
		"standalone/b.txt":          "",
	})
	w := load(t, dir)
	if len(w.Targets) != 1 {
		t.Fatalf("got %d targets, want only the root's", len(w.Targets))
	}
	if want := []string{"a.txt"}; !reflect.DeepEqual(w.Targets[0].Srcs, want) {
		t.Errorf("srcs = %q, want %q", w.Targets[0].Srcs, want)
	}
}

func TestErrors(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files map[string]string
		want  []string
	}{
		{"unknown kind", map[string]string{"BUILD.hcl": `genrul "x" {}`}, []string{"Unknown kind", `Did you mean "genrule"?`}},
		{"undeclared kind", map[string]string{"BUILD.hcl": `rust_binary "x" {}`}, []string{"declare it with rule \"rust_binary\""}},
		{"fixed kind rule", map[string]string{"everything.hcl": `rule "genrule" {}`}, []string{`"genrule" is a built-in kind`}},
		{"duplicate target", map[string]string{"BUILD.hcl": "group \"x\" {}\ngroup \"x\" {}"}, []string{"Duplicate target", "//:x is already defined at BUILD.hcl:1"}},
		{"unsupported attr", map[string]string{"BUILD.hcl": `group "x" { visibility = ["//..."] }`}, []string{"Unsupported argument", "not visibility"}},
		{"top-level attr", map[string]string{"BUILD.hcl": `x = 1`}, []string{"takes only blocks"}},
		{"empty glob", map[string]string{"BUILD.hcl": `group "x" { srcs = glob(["*.go"]) }`}, []string{`glob(["*.go"]) matches no files in //`}},
		{"missing src", map[string]string{"BUILD.hcl": `group "x" { srcs = ["nope.go"] }`}, []string{"There's no file nope.go in //"}},
		{"src in subpackage", map[string]string{"BUILD.hcl": `group "x" { srcs = ["sub/a.go"] }`, "sub/BUILD.hcl": ``, "sub/a.go": ""}, []string{"sub/a.go is in package //sub"}},
		{"src leaves package", map[string]string{"BUILD.hcl": `group "x" { srcs = ["../a.go"] }`}, []string{"leaves the package"}},
		{"bad label", map[string]string{"BUILD.hcl": `group "x" { deps = ["lib"] }`}, []string{"a label starts with //, @ or :"}},
		{"genrule needs cmd", map[string]string{"BUILD.hcl": `genrule "x" { outs = ["a"] }`}, []string{"A genrule needs cmd, and outs or out_dirs"}},
		{"group takes no cmd", map[string]string{"BUILD.hcl": `group "x" { cmd = "true" }`}, []string{"A group takes only srcs, deps and tags, not cmd"}},
		{"duplicate out", map[string]string{"BUILD.hcl": "genrule \"a\" {\n  outs = [\"o\"]\n  cmd = \"x\"\n}\ngenrule \"b\" {\n  outs = [\"o\"]\n  cmd = \"x\"\n}"}, []string{"Duplicate out", "//:b makes o, which //:a already makes"}},
		{"circular locals", map[string]string{"BUILD.hcl": "locals {\n  a = local.b\n  b = local.a\n}"}, []string{"Circular locals", "local.a refers to itself"}},
		{"reserved name", map[string]string{"BUILD.hcl": `group "all" {}`}, []string{"kept for patterns"}},
		{"missing repo", map[string]string{"everything.hcl": `repo "x" { path = "nope" }`}, []string{"Missing repo", `repo "x"`}},
		{"rule shadows builtin", map[string]string{"everything.hcl": `rule "genrule" {}`}, []string{"is a built-in kind"}},
		{"unknown config block", map[string]string{"everything.hcl": `workspace {}`}, []string{"takes repo, rule, toolchain, gen, cache and remote blocks"}},
		{"cache with a label", map[string]string{"everything.hcl": `cache "x" {}`}, []string{"A cache block has no label"}},
		{"cache with an unknown argument", map[string]string{"everything.hcl": `cache { max = "1G" }`}, []string{"A cache block takes dir, size and age, not max"}},
		{"cache with a bad size", map[string]string{"everything.hcl": `cache { size = "lots" }`}, []string{"on everything.hcl line 1", `size: "lots" isn't a size like 10G, 500M or off.`}},
		{"cache with a bad age", map[string]string{"everything.hcl": `cache { age = "soon" }`}, []string{`age: "soon" isn't an age like 30d, 12h or off.`}},
		{"cache with a list", map[string]string{"everything.hcl": `cache { dir = ["a"] }`}, []string{"dir has to be a string"}},
		{"two cache blocks", map[string]string{"everything.hcl": "cache {}\ncache {}\n"}, []string{"Duplicate cache block", "already at everything.hcl:1"}},
		{"remote with a label", map[string]string{"everything.hcl": `remote "x" {}`}, []string{"A remote block has no label"}},
		{"remote with an http url", map[string]string{"everything.hcl": `remote { cache = "https://example.com" }`}, []string{"isn't grpc://host:port or grpcs://host:port"}},
		{"remote with two servers", map[string]string{"everything.hcl": `remote {
  cache = "grpc://a:1"
  exec  = "grpc://b:1"
}`}, []string{"cache and exec name two servers"}},
		{"remote with an unknown argument", map[string]string{"everything.hcl": `remote { token = "x" }`}, []string{"A remote block takes cache, exec, upload, ca, token_file, cert and key, not token"}},
		{"two remote blocks", map[string]string{"everything.hcl": "remote {}\nremote {}\n"}, []string{"Duplicate remote block"}},
		{"constraint on another toolchain", map[string]string{"everything.hcl": `toolchain "node" {
  version = "~> 22.0"
  url     = "https://example.com/node.tar.gz"
}`}, []string{`toolchain "node" needs an exact version`}},
		{"bad go constraint", map[string]string{"everything.hcl": `toolchain "go" { version = "~> 1" }`}, []string{`needs a minor version`}},
		{"bad lock", map[string]string{"everything.hcl": `toolchain "go" {}`, "everything.hcl.lock": `go "x" {}`}, []string{`toolchain "name" { version, sha256 } and repo "name" { git, rev, commit, sha256 } blocks only`}},
		{"toolchain without url", map[string]string{"everything.hcl": `toolchain "node" { sha256 = {} }`}, []string{`toolchain "node" needs a url`}},
		{"bad sha256", map[string]string{"everything.hcl": `toolchain "go" {
  version = "1"
  sha256 = { linux_amd64 = "abc" }
}`}, []string{`isn't 64 hex digits`}},
		{"unknown toolchain", map[string]string{"everything.hcl": "", "BUILD.hcl": `genrule "g" {
  outs       = ["g"]
  cmd        = "true"
  toolchains = ["rust"]
}`}, []string{`there's no toolchain "rust"`}},
		{"group with toolchains", map[string]string{"everything.hcl": `toolchain "t" {
  url    = "https://example.com/t.tar.gz"
  sha256 = {}
}`, "BUILD.hcl": `group "g" { toolchains = ["t"] }`}, []string{"not toolchains"}},
		{"env name", map[string]string{"BUILD.hcl": `genrule "x" {
  outs = ["a"]
  cmd  = "x"
  env  = { "1BAD" = "x" }
}`}, []string{`"1BAD" isn't a valid environment variable name`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := map[string]string{"everything.hcl": ""}
			for k, v := range tc.files {
				files[k] = v
			}
			got := loadErr(t, writeTree(t, files))
			for _, w := range tc.want {
				if !strings.Contains(got, w) {
					t.Errorf("errors don't mention %q:\n%s", w, got)
				}
			}
		})
	}
}

func TestCacheBlock(t *testing.T) {
	t.Setenv("HOME", "/home/me")
	dir := writeTree(t, map[string]string{
		"everything.hcl": `cache {
  dir  = "~/cache"
  size = "1.5G"
  age  = "12h"
}
repo "lib" {
  path = "lib"
}
`,
		// A repo's own cache block is for its use as a workspace.
		"lib/everything.hcl": `cache { size = "1" }`,
	})
	w := load(t, dir)
	want := Cache{Dir: filepath.Join("/home/me", "cache"), Size: 3 << 29, HasSize: true, Age: 12 * time.Hour, HasAge: true}
	if c := w.Cache; c == nil || c.Dir != want.Dir || c.Size != want.Size || c.HasSize != want.HasSize || c.Age != want.Age || c.HasAge != want.HasAge {
		t.Errorf("cache = %+v, want %+v", c, want)
	}
	if w := load(t, writeTree(t, map[string]string{"everything.hcl": ""})); w.Cache != nil {
		t.Errorf("a workspace without a cache block has %+v", w.Cache)
	}
	// A dir is relative to the repo, and off is no limit.
	w = load(t, writeTree(t, map[string]string{"everything.hcl": `cache {
  dir  = "var/cache"
  size = "off"
  age  = "off"
}`}))
	if c := w.Cache; c.Dir != filepath.Join(w.Root, "var", "cache") || !c.HasSize || c.Size >= 0 || !c.HasAge || c.Age != 0 {
		t.Errorf("cache = %+v", c)
	}
	// One with only a dir leaves the limits to their defaults.
	w = load(t, writeTree(t, map[string]string{"everything.hcl": `cache { dir = "/var/cache/everything" }`}))
	if c := w.Cache; c.Dir != "/var/cache/everything" || c.HasSize || c.HasAge {
		t.Errorf("cache = %+v", c)
	}
}

func TestLoadCache(t *testing.T) {
	// Only the cache block is read: the rest is for loading to refuse.
	dir := writeTree(t, map[string]string{"everything.hcl": `workspace {}

cache {
  dir = "c"
  age = "7d"
}

repo "gone" {
  path = "nope"
}
`})
	w, diags := LoadCache(dir)
	if diags.HasErrors() {
		t.Fatalf("LoadCache: %s", diagText(w, diags))
	}
	if c := w.Cache; c == nil || c.Dir != filepath.Join(w.Root, "c") || c.HasSize || c.Age != 7*24*time.Hour {
		t.Errorf("cache = %+v", c)
	}
	if got := loadErr(t, dir); !strings.Contains(got, "Unsupported block type") {
		t.Errorf("Load doesn't refuse the rest:\n%s", got)
	}
	if w, diags := LoadCache(writeTree(t, map[string]string{"everything.hcl": `ignore = ["x"]`})); diags.HasErrors() || w.Cache != nil {
		t.Errorf("LoadCache without a block = %+v, %v", w.Cache, diags)
	}
	for _, tc := range []struct{ name, file, want string }{
		{"a bad size", "cache {\n  size = \"lots\"\n}\n", "on everything.hcl line 2"},
		{"two blocks", "cache {}\ncache {}\n", "Duplicate cache block"},
		{"a file that doesn't parse", "cache {", "Unclosed configuration block"},
	} {
		w, diags := LoadCache(writeTree(t, map[string]string{"everything.hcl": tc.file}))
		if !diags.HasErrors() || !strings.Contains(diagText(w, diags), tc.want) {
			t.Errorf("LoadCache with %s = %s, want %q", tc.name, diagText(w, diags), tc.want)
		}
	}
	if _, diags := LoadCache(t.TempDir()); !diags.HasErrors() {
		t.Error("LoadCache without an everything.hcl succeeded")
	}
}

func TestFind(t *testing.T) {
	dir := writeTree(t, map[string]string{"everything.hcl": "", "a/b/c.txt": ""})
	got, err := Find(filepath.Join(dir, "a", "b"))
	if err != nil {
		t.Fatal(err)
	}
	if got != dir {
		t.Errorf("Find = %s, want %s", got, dir)
	}
	if _, err := Find(t.TempDir()); err == nil {
		t.Error("Find with no everything.hcl above succeeded")
	}
}

func TestRemoteBlock(t *testing.T) {
	dir := writeTree(t, map[string]string{
		"everything.hcl": `remote {
  exec       = "grpcs://build.example.com:8980/main"
  upload     = false
  ca         = "certs/ca.pem"
  token_file = "/run/secrets/token"
  cert       = "certs/me.pem"
  key        = "~/keys/me.key"
}
repo "lib" {
  path = "lib"
}
`,
		// A repo's own remote block is for its use as a workspace.
		"lib/everything.hcl": `remote { cache = "grpc://elsewhere:1" }`,
	})
	t.Setenv("HOME", "/home/me")
	w := load(t, dir)
	r := w.Remote
	if r == nil {
		t.Fatal("no remote")
	}
	if r.Exec != "grpcs://build.example.com:8980/main" || r.Cache != "" || !r.NoUpload ||
		r.CA != filepath.Join(w.Root, "certs", "ca.pem") || r.TokenFile != "/run/secrets/token" ||
		r.Cert != filepath.Join(w.Root, "certs", "me.pem") || r.Key != filepath.Join("/home/me", "keys", "me.key") {
		t.Errorf("remote = %+v", r)
	}
	if w := load(t, writeTree(t, map[string]string{"everything.hcl": ""})); w.Remote != nil {
		t.Errorf("a workspace without a remote block has %+v", w.Remote)
	}
}
