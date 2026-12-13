package sandbox

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// xcrun finds the command line tools' SDK, whatever xcode-select says:
// Xcode's is out of reach, and a C toolchain asks for one to link.
func TestFindsTheSDK(t *testing.T) {
	env := Env()
	if env == nil {
		t.Skip("the command line tools aren't installed")
	}
	scratch := t.TempDir()
	if err := Check(scratch); err != nil {
		if os.Getenv("EVERYTHING_REQUIRE_SANDBOX") != "" {
			t.Fatalf("no sandbox: %v", err)
		}
		t.Skipf("no sandbox: %v", err)
	}
	c, err := Command(context.Background(), Spec{
		Args:     []string{"/usr/bin/xcrun", "--sdk", "macosx", "--show-sdk-path"},
		Dir:      scratch,
		Env:      append(env, "HOME="+scratch, "TMPDIR="+scratch),
		Writable: []string{scratch},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Its complaints about a cache it can't write go to stderr.
	out, err := c.Output()
	if err != nil {
		t.Fatalf("xcrun: %v: %s", err, out)
	}
	sdk := strings.TrimSpace(string(out))
	if !strings.HasPrefix(sdk, commandLineTools+"/SDKs/") {
		t.Fatalf("the SDK is %q, not one of %s", sdk, commandLineTools)
	}
	c, err = Command(context.Background(), Spec{
		Args:     []string{"/bin/ls", sdk + "/usr/lib"},
		Dir:      scratch,
		Writable: []string{scratch},
	})
	if err != nil {
		t.Fatal(err)
	}
	if out, err := c.CombinedOutput(); err != nil || !strings.Contains(string(out), "libresolv") {
		t.Fatalf("listing the SDK's libraries: %v: %s", err, out)
	}
}

// /tmp is shared on macOS: tests write there for short socket paths.
func TestSharedTmp(t *testing.T) {
	dir := shortDir(t, "sbx")
	if err := run(t, t.TempDir(), "write", filepath.Join(dir, "f")); err != nil {
		t.Fatalf("writing /tmp: %v", err)
	}
	if err := run(t, t.TempDir(), "socket", filepath.Join(dir, "s.sock")); err != nil {
		t.Fatalf("a socket in /tmp: %v", err)
	}
}

// But not the host's sockets there, launchd's and tmux's.
func TestNoHostSocketsInTmp(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "tmux-sbx")
	if err != nil {
		t.Skip(err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "s.sock")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Skip(err)
	}
	defer l.Close()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	if err := run(t, t.TempDir(), "dial", path); err == nil {
		t.Fatal("reached a host socket in /tmp")
	}
	if err := run(t, t.TempDir(), "write", filepath.Join(dir, "f")); err == nil {
		t.Fatal("wrote in a host socket directory")
	}
}

// Reads are refused unless they're of the system or what the sandbox
// is given, wherever the file is: not only in the places people's
// files usually are.
func TestReadsOnlyTheSystem(t *testing.T) {
	scratch := t.TempDir()
	for _, f := range []string{"/private/etc/hosts", "/bin/sh", "/usr/share/zoneinfo/UTC", "/System/Library/CoreServices/SystemVersion.plist"} {
		if _, err := os.ReadFile(f); err != nil {
			continue
		}
		if err := run(t, scratch, "read", f); err != nil {
			t.Errorf("reading %s: %v", f, err)
		}
	}
	denied := 0
	for _, f := range []string{
		"/Library/Preferences/.GlobalPreferences.plist",
		"/Library/Preferences/com.apple.loginwindow.plist",
		"/Library/Keychains/System.keychain",
		"/private/var/log/install.log",
	} {
		if _, err := os.ReadFile(f); err != nil {
			continue
		}
		denied++
		if err := run(t, scratch, "read", f); err == nil {
			t.Errorf("read %s, which isn't the system's to hand out", f)
		}
	}
	if denied == 0 {
		t.Skip("none of the files to refuse is readable here")
	}
}
