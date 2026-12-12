package build

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestLock(t *testing.T) {
	a, b, c := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64)
	dir := writeTree(t, map[string]string{"everything.hcl": `
toolchain "go" { version = "~> 1.26" }

toolchain "node" {
  version = "22.0.0"
  url     = "https://example.com/node-${version}.tar.gz"
  strip   = "node-${version}"
}

toolchain "py" {
  url    = "https://example.com/py.tar.gz"
  sha256 = { ` + Platform() + ` = "` + c + `" }
}
`})
	w, diags := LoadConfig(dir)
	if diags.HasErrors() {
		t.Fatal(diags)
	}
	g, n, py := w.Toolchains["go"], w.Toolchains["node"], w.Toolchains["py"]
	if !g.Picks() || !g.DefaultURL() || g.Version != "" || g.URL != "" || g.SHA256 != "" {
		t.Errorf("go before the lock = %+v", g)
	}
	if n.Picks() || n.Version != "22.0.0" || n.URL != "https://example.com/node-22.0.0.tar.gz" || n.SHA256 != "" || n.Pinned {
		t.Errorf("node before the lock = %+v", n)
	}
	for v, ok := range map[string]bool{"1.26.3": true, "1.26": true, "1.27.0": true, "2.0.0": false, "1.25.9": false, "1.27rc1": false} {
		if g.Allows(v) != ok {
			t.Errorf("go Allows(%q) = %v", v, !ok)
		}
	}
	if err := g.Lock("1.25.0", nil); err == nil {
		t.Errorf("locked go ~> 1.26 at 1.25.0")
	}
	if err := py.Lock("", map[string]string{Platform(): a}); err == nil {
		t.Errorf("locked a toolchain with its own sha256")
	}
	if err := g.Lock("1.26.3", map[string]string{Platform(): a, "plan9_386": b}); err != nil {
		t.Fatal(err)
	}
	if err := n.Lock("22.0.0", map[string]string{Platform(): c}); err != nil {
		t.Fatal(err)
	}
	if changed, err := w.WriteLock(); !changed || err != nil {
		t.Fatalf("WriteLock = %v, %v", changed, err)
	}
	if changed, err := w.WriteLock(); changed || err != nil {
		t.Errorf("WriteLock again = %v, %v", changed, err)
	}
	src, _ := os.ReadFile(filepath.Join(dir, LockFile))
	sums := map[string]string{Platform(): a, "plan9_386": b}
	keys := []string{Platform(), "plan9_386"}
	if keys[0] > keys[1] {
		keys[0], keys[1] = keys[1], keys[0]
	}
	want := lockHeader + "toolchain \"go\" {\n  version = \"1.26.3\"\n  sha256 = {\n"
	for _, k := range keys {
		want += "    " + k + " = \"" + sums[k] + "\"\n"
	}
	want += "  }\n}\n\ntoolchain \"node\" {\n  version = \"22.0.0\"\n  sha256 = {\n    " + Platform() + " = \"" + c + "\"\n  }\n}\n"
	// Spaces aside: hclwrite aligns the = signs.
	if strings.Join(strings.Fields(string(src)), " ") != strings.Join(strings.Fields(want), " ") {
		t.Errorf("lock file:\n%s\nwant:\n%s", src, want)
	}

	// Loading takes what the lock has.
	w, diags = LoadConfig(dir)
	if diags.HasErrors() {
		t.Fatal(diags)
	}
	g, n = w.Toolchains["go"], w.Toolchains["node"]
	if g.Version != "1.26.3" || g.SHA256 != a || g.SHA256s["plan9_386"] != b ||
		g.URL != "https://go.dev/dl/go1.26.3."+runtime.GOOS+"-"+runtime.GOARCH+".tar.gz" {
		t.Errorf("go from the lock = %+v", g)
	}
	if n.SHA256 != c || n.Strip != "node-22.0.0" {
		t.Errorf("node from the lock = %+v", n)
	}
	g.Unlock()
	n.Unlock()
	if g.Version != "" || g.SHA256 != "" || n.Version != "22.0.0" || n.SHA256 != "" {
		t.Errorf("after Unlock: go %+v, node %+v", g, n)
	}

	// An entry the block no longer allows is picked again.
	os.WriteFile(filepath.Join(dir, ConfigFile), []byte("toolchain \"go\" { version = \">= 1.27\" }\n"), 0o644)
	w, diags = LoadConfig(dir)
	if diags.HasErrors() {
		t.Fatal(diags)
	}
	if g := w.Toolchains["go"]; g.Version != "" || g.SHA256 != "" {
		t.Errorf("go >= 1.27 took the lock's 1.26.3: %+v", g)
	}
	// Nothing left to lock removes the file.
	os.WriteFile(filepath.Join(dir, ConfigFile), nil, 0o644)
	w, _ = LoadConfig(dir)
	if changed, err := w.WriteLock(); !changed || err != nil {
		t.Errorf("WriteLock with nothing = %v, %v", changed, err)
	}
	if _, err := os.Stat(filepath.Join(dir, LockFile)); !os.IsNotExist(err) {
		t.Errorf("lock file still there: %v", err)
	}
}

func TestNewRequiredVersion(t *testing.T) {
	defer func(v string) { Version = v }(Version)
	for v, want := range map[string]string{"dev": "", "v0.5.0": "~> 0.5", "v1.2.3-4-gabc": "~> 1.2"} {
		Version = v
		if got := RequiredVersion(); got != want {
			t.Errorf("RequiredVersion for %s = %q, want %q", v, got, want)
		}
	}
}
