//go:build !darwin && !linux

package sandbox

import (
	"context"
	"fmt"
	"os/exec"
	"runtime"
)

// UserDirs is nothing here: only macOS has per-user directories tools
// write to whatever TMPDIR says.
func UserDirs() []string { return nil }

// Env is what a command here needs in its environment besides its own.
func Env() []string { return nil }

func command(ctx context.Context, s Spec) (*exec.Cmd, error) {
	return nil, fmt.Errorf("sandbox: none on %s", runtime.GOOS)
}
