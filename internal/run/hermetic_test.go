package run

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zoctl/everything/internal/build"
	"github.com/zoctl/everything/internal/fetch"
)

// tarball writes a .tar.gz of files, executable when the name is in
// bin/, and returns its sha256.
func tarball(t *testing.T, dst string, files map[string]string) string {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	for name, body := range files {
		mode := int64(0o644)
		if strings.Contains(name, "/bin/") {
			mode = 0o755
		}
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: mode, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		tw.Write([]byte(body))
	}
	tw.Close()
	zw.Close()
	if err := os.WriteFile(dst, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(buf.Bytes())
	return hex.EncodeToString(sum[:])
}

// TestHermetic checks what an action can't reach: files outside its
// inputs, the host's environment, writes outside its sandbox, and that
// its toolchain is there, read-only, with a cache it can write.
func TestHermetic(t *testing.T) {
	needSandbox(t)
	t.Setenv("EVERYTHING_LEAK", "1")
	dir := fixture(t)
	t.Cleanup(func() { fetch.RemoveAll(dir) })
	secret := filepath.Join(dir, "secret.txt")
	write(t, dir, map[string]string{"secret.txt": "s3cret\n"})
	sum := tarball(t, filepath.Join(dir, "tc.tar.gz"), map[string]string{
		"tc/bin/hello":  "#!/bin/sh\necho hello from the toolchain\n",
		"tc/share/note": "x\n",
	})
	write(t, dir, map[string]string{
		"ws/everything.hcl": fmt.Sprintf(`repo "lib" { path = "../lib" }

toolchain "hello" {
  url    = "file://%s"
  sha256 = { %s = "%s" }
  strip  = "tc"
  env    = { GREETING = "hi" }
  caches = ["HELLO_CACHE"]
}
`, filepath.Join(dir, "tc.tar.gz"), build.Platform(), sum),
		"ws/h/BUILD.hcl": fmt.Sprintf(`
genrule "env" {
  outs = ["env.txt"]
  cmd  = "env | sort > $OUT"
}

genrule "read" {
  outs = ["r"]
  cmd  = "cat %[1]s > $OUT"
}

genrule "write" {
  outs = ["w"]
  cmd  = "touch %[2]s; touch $OUT"
}

genrule "tool" {
  outs       = ["tool.txt"]
  toolchains = ["hello"]
  cmd        = <<-EOT
    hello > $OUT
    echo "$GREETING" >> $OUT
    touch "$HELLO_CACHE/x" && echo cache >> $OUT
    touch "$(dirname "$(command -v hello)")/x" 2>/dev/null || echo read-only >> $OUT
  EOT
}
`, secret, filepath.Join(dir, "escaped")),
	})

	r := build1(t, dir, false, true, "//h:env", "//h:read", "//h:write", "//h:tool")
	if r.err != nil {
		t.Fatal(r.err)
	}
	want(t, r, map[string]Status{"//h:env": Ran, "//h:read": Failed, "//h:write": Ran, "//h:tool": Ran})
	out := filepath.Join(dir, "ws", ".everything", "out", "h")

	env, _ := os.ReadFile(filepath.Join(out, "env.txt"))
	for _, line := range strings.Split(strings.TrimSpace(string(env)), "\n") {
		k, v, _ := strings.Cut(line, "=")
		switch k {
		case "PATH":
			if v != SystemPath {
				t.Errorf("PATH=%s, want %s", v, SystemPath)
			}
		case "HOME", "TMPDIR":
			if !strings.HasPrefix(v, filepath.Join(dir, "cache", "sandbox")) && !strings.Contains(v, "/sandbox/a") {
				t.Errorf("%s=%s, outside the sandbox", k, v)
			}
		case "OUT", "OUTS", "SRCS", "PWD", "SHLVL", "_", "OLDPWD":
		case "DEVELOPER_DIR":
			// macOS: where the system's own SDK is, not Xcode's.
			if v != "/Library/Developer/CommandLineTools" {
				t.Errorf("%s=%s, not the command line tools", k, v)
			}
		default:
			t.Errorf("unexpected variable %s", line)
		}
	}
	if strings.Contains(string(r.events["//h:read"].Output), "s3cret") {
		t.Errorf("read the secret: %q", r.events["//h:read"].Output)
	}
	if _, err := os.Stat(filepath.Join(dir, "escaped")); err == nil {
		t.Errorf("wrote outside the sandbox")
	}
	tool, _ := os.ReadFile(filepath.Join(out, "tool.txt"))
	if string(tool) != "hello from the toolchain\nhi\ncache\nread-only\n" {
		t.Errorf("tool.txt = %q (%s)", tool, r.events["//h:tool"].Output)
	}

	// The toolchain is part of the key: a different archive runs again.
	r = build1(t, dir, false, true, "//h:tool")
	want(t, r, map[string]Status{"//h:tool": Cached})
	sum2 := tarball(t, filepath.Join(dir, "tc.tar.gz"), map[string]string{"tc/bin/hello": "#!/bin/sh\necho two\n"})
	hcl, _ := os.ReadFile(filepath.Join(dir, "ws", "everything.hcl"))
	write(t, dir, map[string]string{"ws/everything.hcl": strings.Replace(string(hcl), sum, sum2, 1)})
	r = build1(t, dir, false, true, "//h:tool")
	want(t, r, map[string]Status{"//h:tool": Ran})
	if tool, _ := os.ReadFile(filepath.Join(out, "tool.txt")); !strings.HasPrefix(string(tool), "two\n") {
		t.Errorf("tool.txt after the new toolchain = %q", tool)
	}

	// A wrong sha256 stops the build before anything runs.
	write(t, dir, map[string]string{"ws/everything.hcl": strings.Replace(string(hcl), sum, strings.Repeat("0", 64), 1)})
	r = build1(t, dir, false, true, "//h:tool")
	if r.err == nil || !strings.Contains(r.err.Error(), "not the "+strings.Repeat("0", 64)) {
		t.Errorf("wrong sha256: %v", r.err)
	}
}

// TestNoSandbox checks that without the sandbox, results aren't cached.
func TestNoSandbox(t *testing.T) {
	noSandboxFor(t)
	dir := fixture(t)
	r := build1(t, dir, false, false, "//app:env")
	want(t, r, map[string]Status{"//app:env": Ran})
	r = build1(t, dir, false, false, "//app:env")
	want(t, r, map[string]Status{"//app:env": Ran})
}
