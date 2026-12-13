package sandbox

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// helperEnv makes the test binary run one helper op instead of the tests,
// so the sandbox runs something every machine has.
const helperEnv = "SANDBOX_TEST_HELPER"

func TestMain(m *testing.M) {
	if op, ok := os.LookupEnv(helperEnv); ok {
		if err := helper(op, os.Args[1:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func helper(op string, args []string) error {
	switch op {
	case "write":
		return os.WriteFile(args[0], []byte("x"), 0o644)
	case "read":
		_, err := os.ReadFile(args[0])
		return err
	case "socket":
		l, err := net.Listen("unix", args[0])
		if err != nil {
			return err
		}
		defer l.Close()
		c, err := net.Dial("unix", args[0])
		if err != nil {
			return err
		}
		return c.Close()
	case "dial":
		c, err := net.Dial("unix", args[0])
		if err != nil {
			return err
		}
		return c.Close()
	}
	return fmt.Errorf("no helper %q", op)
}

// shortDir is a directory in /tmp, short enough for a Unix socket's path.
func shortDir(t *testing.T, prefix string) string {
	t.Helper()
	d, err := os.MkdirTemp("/tmp", prefix)
	if err != nil {
		t.Skip(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

// run runs helper op in a sandbox that can write scratch, and returns
// what went wrong.
func run(t *testing.T, scratch, op string, args ...string) error {
	t.Helper()
	if err := Check(t.TempDir()); err != nil {
		if os.Getenv("EVERYTHING_REQUIRE_SANDBOX") != "" {
			t.Fatalf("no sandbox: %v", err)
		}
		t.Skipf("no sandbox: %v", err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	c, err := Command(context.Background(), Spec{
		Args:     append([]string{exe}, args...),
		Dir:      scratch,
		Env:      []string{helperEnv + "=" + op},
		Writable: []string{scratch},
		Readable: []string{exe}, // the file alone: it may be in /tmp
	})
	if err != nil {
		t.Fatal(err)
	}
	if out, err := c.CombinedOutput(); err != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func TestWritesOnlyWhatItsGiven(t *testing.T) {
	scratch, other := t.TempDir(), t.TempDir()
	if err := run(t, scratch, "write", filepath.Join(scratch, "f")); err != nil {
		t.Fatalf("writing scratch: %v", err)
	}
	if err := run(t, scratch, "write", filepath.Join(other, "f")); err == nil {
		t.Fatal("wrote outside its directories")
	}
	if _, err := os.Stat(filepath.Join(other, "f")); err == nil {
		t.Fatal("the file is there")
	}
}

func TestReadsNoOtherTemporaryFiles(t *testing.T) {
	other := t.TempDir()
	secret := filepath.Join(other, "secret")
	if err := os.WriteFile(secret, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := run(t, t.TempDir(), "read", secret); err == nil {
		t.Fatal("read another directory's file")
	}
}

// Tests make Unix sockets in their own directories, a test's agent or
// server, say.
func TestUnixSocketsInScratch(t *testing.T) {
	scratch := shortDir(t, "sbx")
	if err := run(t, scratch, "socket", filepath.Join(scratch, "s.sock")); err != nil {
		t.Fatal(err)
	}
}

// A socket the host serves outside the sandbox's directories is out of
// reach, as an ssh-agent's is.
func TestNoHostSockets(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.sock")
	if len(path) > 100 {
		t.Skipf("%s is too long for a socket", path)
	}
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
		t.Fatal("reached a host socket")
	}
}
