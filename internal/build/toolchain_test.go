package build

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestToolchains(t *testing.T) {
	dir := t.TempDir()
	sum := strings.Repeat("ab", 32)
	files := map[string]string{
		"everything.hcl": `
toolchain "go" {
  version = "1.26.0"
  sha256  = { ` + Platform() + ` = "` + sum + `" }
  env     = { GOFLAGS = "-mod=mod" }
}

toolchain "node" {
  version = "22.0.0"
  url     = "https://example.com/node-${version}-${os}-${arch}.tar.gz"
  sha256  = { plan9_386 = "` + sum + `" }
  strip   = "node-${version}"
  path    = ["bin", "."]
  caches  = ["NPM_CONFIG_CACHE"]
}

rule "js" { toolchains = ["node"] }
`,
		"BUILD.hcl": `
go_library "lib" {}
js "app" { cmd = "node app.js" }
genrule "plain" {
  outs = ["x"]
  cmd  = "true"
}
`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	w, diags := Load(dir)
	if diags.HasErrors() {
		t.Fatal(diags)
	}
	g := w.Toolchains["go"]
	if g.URL != "https://go.dev/dl/go1.26.0."+runtime.GOOS+"-"+runtime.GOARCH+".tar.gz" || g.SHA256 != sum || g.Strip != "go" ||
		strings.Join(g.Path, ",") != "bin" || strings.Join(g.Caches, ",") != "GOCACHE" ||
		g.Env["GOFLAGS"] != "-mod=mod" || g.Env["GOPROXY"] != "off" || g.Env["CGO_ENABLED"] != "0" {
		t.Errorf("go toolchain = %+v", g)
	}
	n := w.Toolchains["node"]
	if n.URL != "https://example.com/node-22.0.0-"+runtime.GOOS+"-"+runtime.GOARCH+".tar.gz" || n.SHA256 != "" || n.Strip != "node-22.0.0" ||
		strings.Join(n.Path, ",") != "bin,." || strings.Join(n.Caches, ",") != "NPM_CONFIG_CACHE" || len(n.Env) != 0 {
		t.Errorf("node toolchain = %+v", n)
	}
	got := map[string]string{}
	for _, tg := range w.Targets {
		got[tg.Label.Name] = strings.Join(tg.Toolchains, ",")
	}
	if got["lib"] != "go" || got["app"] != "node" || got["plain"] != "" {
		t.Errorf("toolchains %v", got)
	}
}

func TestSystemToolchains(t *testing.T) {
	load := func(config string) (*Workspace, string) {
		t.Helper()
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, ConfigFile), []byte(config), 0o644); err != nil {
			t.Fatal(err)
		}
		w, diags := Load(dir)
		return w, diags.Error()
	}
	w, errs := load(`
toolchain "xcode" {
  system    = true
  version   = "Xcode 26.1"
  path      = ["/Applications/Xcode.app/Contents/Developer/usr/bin"]
  read      = ["/Applications/Xcode.app", "/Library/Preferences/com.apple.dt.Xcode.plist"]
  env       = { DEVELOPER_DIR = "/Applications/Xcode.app/Contents/Developer" }
  caches    = ["CLANG_MODULE_CACHE_PATH"]
  probe     = "xcodebuild -version | head -1"
  user_temp = true
}

toolchain "rust" {
  version = "1.90.0"
  url     = "https://example.com/rust-${version}-${os}-${arch}.tar.xz"
  strip   = "rust-${version}"
  install = "./install.sh --prefix=$OUT_DIR --components=rustc,rust-std-${arch}"
}
`)
	if errs != "no diagnostics" {
		t.Fatal(errs)
	}
	x := w.Toolchains["xcode"]
	if !x.System || x.Version != "Xcode 26.1" || x.URL != "" || !x.UserTemp || x.Probe != "xcodebuild -version | head -1" ||
		strings.Join(x.Path, ",") != "/Applications/Xcode.app/Contents/Developer/usr/bin" || len(x.Read) != 2 ||
		x.Env["DEVELOPER_DIR"] == "" || strings.Join(x.Caches, ",") != "CLANG_MODULE_CACHE_PATH" || x.Picks() {
		t.Errorf("xcode toolchain = %+v", x)
	}
	r := w.Toolchains["rust"]
	if r.System || r.Install != "./install.sh --prefix=$OUT_DIR --components=rustc,rust-std-"+runtime.GOARCH || strings.Join(r.Path, ",") != "bin" {
		t.Errorf("rust toolchain = %+v", r)
	}
	other := "linux_amd64"
	if Platform() == other {
		other = "darwin_arm64"
	}
	if o, err := r.For(other); err != nil || !strings.HasSuffix(o.Install, "rust-std-"+strings.TrimPrefix(strings.TrimPrefix(other, "linux_"), "darwin_")) {
		t.Errorf("rust for %s = %+v, %v", other, o, err)
	}

	for _, tc := range []struct{ name, block, want string }{
		{"a url", `system = true
  probe = "cc --version"
  url = "https://example.com/x.tar.gz"`, "takes no url"},
		{"an install", `system = true
  probe = "cc --version"
  install = "true"`, "takes no install"},
		{"no probe", `system = true`, "needs a probe"},
		{"an empty probe", `system = true
  probe = ""`, "probe can't be empty"},
		{"a relative path", `system = true
  probe = "cc --version"
  path = ["bin"]`, "isn't an absolute path"},
		{"a path with ..", `system = true
  probe = "cc --version"
  read = ["/opt/x/../y"]`, "isn't an absolute path"},
		{"read without system", `url = "https://example.com/x.tar.gz"
  read = ["/opt"]`, "read is for a toolchain with system = true"},
		{"user_temp without system", `url = "https://example.com/x.tar.gz"
  user_temp = true`, "user_temp is for a toolchain with system = true"},
	} {
		if _, errs := load("toolchain \"x\" {\n  " + tc.block + "\n}\n"); !strings.Contains(errs, tc.want) {
			t.Errorf("%s: %s, want %q", tc.name, errs, tc.want)
		}
	}
	if _, errs := load("toolchain \"go\" {\n  system = true\n  probe = \"go version\"\n}\n"); !strings.Contains(errs, "can't be the system's") {
		t.Errorf("a system go: %s", errs)
	}
}
