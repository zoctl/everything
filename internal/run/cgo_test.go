package run

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/zoctl/everything/internal/build"
	"github.com/zoctl/everything/internal/fetch"
)

// go beside a declared C toolchain turns cgo on, and the compiler is on
// PATH; go alone keeps it off.
func TestCgoEnv(t *testing.T) {
	needSandbox(t)
	dir := fixture(t)
	t.Cleanup(func() { fetch.RemoveAll(dir) })
	goSum := tarball(t, filepath.Join(dir, "go.tar.gz"), map[string]string{"go/bin/go": "#!/bin/sh\necho go\n"})
	ccSum := tarball(t, filepath.Join(dir, "cc.tar.gz"), map[string]string{"cc/bin/mycc": "#!/bin/sh\necho mycc\n"})
	write(t, dir, map[string]string{
		"ws/everything.hcl": fmt.Sprintf(`repo "lib" { path = "../lib" }

toolchain "go" {
  version = "1.0.0"
  url     = "file://%[1]s"
  sha256  = { %[3]s = "%[4]s" }
}

toolchain "cc" {
  url    = "file://%[2]s"
  sha256 = { %[3]s = "%[5]s" }
  strip  = "cc"
  env    = { CC = "mycc" }
}
`, filepath.Join(dir, "go.tar.gz"), filepath.Join(dir, "cc.tar.gz"), build.Platform(), goSum, ccSum),
		"ws/c/BUILD.hcl": `
genrule "on" {
  outs       = ["on.txt"]
  toolchains = ["go", "cc"]
  cmd        = "echo \"$CGO_ENABLED $CC $($CC)\" > $OUT"
}

genrule "off" {
  outs       = ["off.txt"]
  toolchains = ["go"]
  cmd        = "echo \"$CGO_ENABLED $${CC:-none}\" > $OUT"
}

genrule "forced" {
  outs       = ["forced.txt"]
  toolchains = ["go", "cc"]
  env        = { CGO_ENABLED = "0" }
  cmd        = "echo \"$CGO_ENABLED\" > $OUT"
}
`,
	})
	r := build1(t, dir, false, true, "//c:on", "//c:off", "//c:forced")
	if r.err != nil {
		t.Fatal(r.err)
	}
	want(t, r, map[string]Status{"//c:on": Ran, "//c:off": Ran, "//c:forced": Ran})
	out := filepath.Join(dir, "ws", ".everything", "out", "c")
	for name, w := range map[string]string{"on.txt": "1 mycc mycc\n", "off.txt": "0 none\n", "forced.txt": "0\n"} {
		if b, _ := os.ReadFile(filepath.Join(out, name)); string(b) != w {
			t.Errorf("%s = %q, want %q", name, b, w)
		}
	}
}
