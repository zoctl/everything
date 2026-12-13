//go:build !darwin && !linux

package sandbox

import (
	"context"
	"fmt"
	"os/exec"
	"runtime"
)

// Env is what a command here needs in its environment besides its own.
func Env() []string { return nil }

func command(ctx context.Context, s Spec) (*exec.Cmd, error) {
	return nil, fmt.Errorf("sandbox: none on %s", runtime.GOOS)
}
