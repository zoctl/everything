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
