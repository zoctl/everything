//go:build unix

package sandbox

import (
	"os/exec"
	"syscall"
	"time"
)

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

// Stop kills what c left running once it has exited: the rest of its
// process group. A process that left the group isn't found this way;
// on Linux the sandbox's PID namespace ends with the command and takes
// those too.
func Stop(c *exec.Cmd) {
	if c.Process != nil {
		syscall.Kill(-c.Process.Pid, syscall.SIGKILL)
	}
}
