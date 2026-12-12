//go:build !darwin && !linux

package sandbox

import (
	"context"
	"fmt"
	"os/exec"
	"runtime"
)

func command(ctx context.Context, s Spec) (*exec.Cmd, error) {
	return nil, fmt.Errorf("sandbox: none on %s", runtime.GOOS)
}
