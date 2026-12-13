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
	"github.com/zoctl/everything/internal/sandbox"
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

// A toolchain whose archive comes in parts, put together by its install
// before any action runs.
func TestInstalledToolchain(t *testing.T) {
	needSandbox(t)
	dir := fixture(t)
	t.Cleanup(func() { fetch.RemoveAll(dir) })
	sum := tarball(t, filepath.Join(dir, "parts.tar.gz"), map[string]string{
		"parts/compiler/bin/hello": "#!/bin/sh\necho hello\n",
		"parts/std/bin/world":      "#!/bin/sh\necho world\n",
		"parts/install.sh":         "mkdir \"$1/bin\" && cp compiler/bin/* std/bin/* \"$1/bin/\"\n",
	})
	write(t, dir, map[string]string{
		"ws/everything.hcl": fmt.Sprintf(`repo "lib" { path = "../lib" }

toolchain "parts" {
  url     = "file://%s"
  sha256  = { %s = "%s" }
  strip   = "parts"
  install = "sh install.sh \"$OUT_DIR\""
}
`, filepath.Join(dir, "parts.tar.gz"), build.Platform(), sum),
		"ws/h/BUILD.hcl": `
genrule "both" {
  outs       = ["both.txt"]
  toolchains = ["parts"]
  cmd        = "{ hello; world; } > $OUT"
}
`,
	})
	r := build1(t, dir, false, false, "//h:both")
	if r.err != nil {
		t.Fatal(r.err)
	}
	want(t, r, map[string]Status{"//h:both": Ran})
	got, _ := os.ReadFile(filepath.Join(dir, "ws", ".everything", "out", "h", "both.txt"))
	if string(got) != "hello\nworld\n" {
		t.Errorf("both.txt = %q", got)
	}
	r = build1(t, dir, false, false, "//h:both")
	want(t, r, map[string]Status{"//h:both": Cached})
}

// A system toolchain: the machine's own tools, at the host paths it
// names and no others, with what its probe prints in the key.
func TestSystemToolchain(t *testing.T) {
	needSandbox(t)
	dir := fixture(t)
	t.Cleanup(func() { fetch.RemoveAll(dir) })
	sdk := filepath.Join(dir, "host", "sdk")
	tool := func(version string) {
		t.Helper()
		write(t, dir, map[string]string{"host/sdk/bin/tool": "#!/bin/sh\necho tool " + version + "\n"})
		if err := os.Chmod(filepath.Join(sdk, "bin", "tool"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	tool("1.0")
	write(t, dir, map[string]string{
		"host/sdk/share/data": "from the sdk\n",
		"host/settings":       "selected\n",
		"host/other":          "not the toolchain's\n",
	})
	// The per-user temporary directory is where this test's files are
	// too, so a toolchain of its own has it.
	userTemp, scratch := "", ""
	if dirs := sandbox.UserDirs(); len(dirs) > 0 {
		userTemp = "user_temp = true"
		scratch = filepath.Join(dirs[0], fmt.Sprintf("everything-test-%d", os.Getpid()))
		t.Cleanup(func() { os.Remove(scratch) })
	}
	write(t, dir, map[string]string{
		"ws/everything.hcl": fmt.Sprintf(`repo "lib" { path = "../lib" }

toolchain "sdk" {
  system = true
  path   = ["%[1]s/bin"]
  read   = ["%[1]s", "%[2]s/settings"]
  env    = { SDK_ROOT = "%[1]s" }
  caches = ["SDK_CACHE"]
  probe  = "tool --version"
}

toolchain "apple" {
  system = true
  probe  = "echo 1"
  %[3]s
}
`, sdk, filepath.Join(dir, "host"), userTemp),
		"ws/h/BUILD.hcl": fmt.Sprintf(`
genrule "use" {
  outs       = ["use.txt"]
  toolchains = ["sdk"]
  cmd        = <<-EOT
    tool > $OUT
    cat "$SDK_ROOT/share/data" %[1]s/settings >> $OUT
    touch "$SDK_CACHE/x" && echo cache >> $OUT
    touch "$SDK_ROOT/x" 2>/dev/null || echo read-only >> $OUT
    cat %[1]s/other 2>/dev/null || echo hidden >> $OUT
  EOT
}

genrule "temp" {
  outs       = ["temp.txt"]
  toolchains = ["apple"]
  cmd        = "touch '%[2]s' 2>/dev/null && echo wrote > $OUT || echo refused > $OUT"
}

genrule "bare" {
  outs = ["bare.txt"]
  cmd  = "cat %[3]s/share/data > $OUT"
}

genrule "scratch" {
  outs = ["scratch.txt"]
  cmd  = "touch '%[2]s.bare' 2>/dev/null && echo wrote > $OUT || echo refused > $OUT"
}
`, filepath.Join(dir, "host"), scratch, sdk),
	})

	r := build1(t, dir, false, true, "//h:use", "//h:bare", "//h:temp", "//h:scratch")
	if r.err != nil {
		t.Fatal(r.err)
	}
	want(t, r, map[string]Status{"//h:use": Ran, "//h:bare": Failed, "//h:temp": Ran, "//h:scratch": Ran})
	out := filepath.Join(dir, "ws", ".everything", "out", "h")
	const wantUse = "tool 1.0\nfrom the sdk\nselected\ncache\nread-only\nhidden\n"
	if got, _ := os.ReadFile(filepath.Join(out, "use.txt")); string(got) != wantUse {
		t.Errorf("use.txt = %q, want %q", got, wantUse)
	}
	if scratch != "" {
		t.Cleanup(func() { os.Remove(scratch + ".bare") })
		if got, _ := os.ReadFile(filepath.Join(out, "temp.txt")); string(got) != "wrote\n" {
			t.Errorf("an action with user_temp couldn't write the per-user temporary directory: %q", got)
		}
		if got, _ := os.ReadFile(filepath.Join(out, "scratch.txt")); string(got) != "refused\n" {
			t.Errorf("an action without it wrote the per-user temporary directory: %q", got)
		}
	}

	r = build1(t, dir, false, false, "//h:use")
	want(t, r, map[string]Status{"//h:use": Cached})
	// Another version of the tool is another action.
	tool("2.0")
	r = build1(t, dir, false, false, "//h:use")
	want(t, r, map[string]Status{"//h:use": Ran})
	if got, _ := os.ReadFile(filepath.Join(out, "use.txt")); !strings.HasPrefix(string(got), "tool 2.0\n") {
		t.Errorf("use.txt after an upgrade = %q", got)
	}
	tool("1.0")
	r = build1(t, dir, false, false, "//h:use")
	want(t, r, map[string]Status{"//h:use": Cached})
}
