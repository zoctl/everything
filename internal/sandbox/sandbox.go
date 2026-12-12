// Package sandbox runs a command so it can't use the network or touch
// files outside what it's given: sandbox-exec on macOS, user, mount,
// network and PID namespaces on Linux.
package sandbox

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

// A Spec is what runs and what it may use.
type Spec struct {
	Args []string // Args[0] is an absolute path
	Dir  string   // the working directory
	Env  []string
	// Writable are the directories it can write, and read. Writable[0]
	// is its own scratch directory, which the Linux sandbox also uses
	// for its root's mount point.
	Writable []string
	// Readable are the directories it can read besides the system's:
	// /usr, /bin, /sbin, /lib* and /etc on Linux; on macOS everything
	// but the home, /Volumes, /opt, /usr/local, /Applications and the
	// temporary directories.
	Readable []string
	// Network lets it reach the network. Without it, only loopback.
	Network bool
}

// Command returns a Cmd running s in a sandbox. Stopping ctx kills it and
// everything it started.
func Command(ctx context.Context, s Spec) (*exec.Cmd, error) {
	if len(s.Args) == 0 || !filepath.IsAbs(s.Args[0]) {
		return nil, fmt.Errorf("sandbox: %q isn't an absolute path", s.Args)
	}
	if len(s.Writable) == 0 {
		return nil, fmt.Errorf("sandbox: no scratch directory")
	}
	var err error
	if s.Writable, err = realPaths(s.Writable); err != nil {
		return nil, err
	}
	if s.Readable, err = realPaths(s.Readable); err != nil {
		return nil, err
	}
	c, err := command(ctx, s)
	if err != nil {
		return nil, err
	}
	group(c)
	return c, nil
}

// Direct returns a Cmd running s without a sandbox: the same command,
// directory and environment, nothing kept from it.
func Direct(ctx context.Context, s Spec) *exec.Cmd {
	c := exec.CommandContext(ctx, s.Args[0], s.Args[1:]...)
	c.Dir, c.Env = s.Dir, s.Env
	group(c)
	return c
}

// group puts c in its own process group, killed whole when it's
// stopped.
func group(c *exec.Cmd) {
	if c.SysProcAttr == nil {
		c.SysProcAttr = &syscall.SysProcAttr{}
	}
	c.SysProcAttr.Setpgid = true
	c.Cancel = func() error { return syscall.Kill(-c.Process.Pid, syscall.SIGKILL) }
	c.WaitDelay = 5 * time.Second
}

func realPaths(ps []string) ([]string, error) {
	out := make([]string, 0, len(ps))
	for _, p := range ps {
		abs, err := filepath.Abs(p)
		if err != nil {
			return nil, err
		}
		if r, err := filepath.EvalSymlinks(abs); err == nil {
			abs = r
		} else if !os.IsNotExist(err) {
			return nil, err
		}
		out = append(out, abs)
	}
	return out, nil
}

var (
	checkOnce sync.Once
	checkErr  error
)

// Check reports whether this machine can run sandboxes, trying one in
// scratch, a directory it can use. It tries once per process.
func Check(scratch string) error {
	checkOnce.Do(func() {
		dir, err := os.MkdirTemp(scratch, "check")
		if err != nil {
			checkErr = err
			return
		}
		defer os.RemoveAll(dir)
		c, err := Command(context.Background(), Spec{
			Args:     []string{"/bin/sh", "-c", "exit 0"},
			Dir:      dir,
			Writable: []string{dir},
		})
		if err != nil {
			checkErr = err
			return
		}
		if out, err := c.CombinedOutput(); err != nil {
			checkErr = fmt.Errorf("%v: %s", err, trim(out))
		}
	})
	return checkErr
}

func trim(b []byte) string {
	const max = 500
	if len(b) > max {
		b = b[:max]
	}
	for len(b) > 0 && (b[len(b)-1] == '\n' || b[len(b)-1] == ' ') {
		b = b[:len(b)-1]
	}
	return string(b)
}
