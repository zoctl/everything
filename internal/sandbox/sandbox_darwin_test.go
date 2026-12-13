package sandbox

import (
	"net"
	"os"
	"path/filepath"
	"testing"
)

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
