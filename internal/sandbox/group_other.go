//go:build !unix

package sandbox

import (
	"os/exec"
	"time"
)

// group has no process group to put c in here: stopping it kills the
// command alone, and what it started is given WaitDelay to let go of
// its output.
func group(c *exec.Cmd) {
	c.WaitDelay = 5 * time.Second
}

// Stop has no process group to kill here.
func Stop(c *exec.Cmd) {}
