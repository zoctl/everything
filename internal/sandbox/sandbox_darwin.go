package sandbox

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
)

// system is all of the host a macOS sandbox can read, besides what Spec
// allows: the system itself and the command line tools /usr/bin's
// programs hand over to. People's files, other installed tools, other
// volumes and the per-user temporary directories aren't in it.
var system = []string{
	"/usr", "/bin", "/sbin", "/System", "/dev",
	"/Library/Apple", commandLineTools,
	"/private/etc", "/private/var/select",
	"/private/var/db/timezone", "/private/var/db/xcode_select_link",
}

// commandLineTools is Apple's compilers and its SDK outside Xcode, the
// only ones in system.
const commandLineTools = "/Library/Developer/CommandLineTools"

// Env is what a command here needs in its environment to find the
// SDK: xcrun, and what asks it, looks where xcode-select points, which
// is Xcode on a machine with both, out of a sandbox's reach. Nothing
// without the command line tools.
func Env() []string {
	if fi, err := os.Stat(commandLineTools + "/SDKs"); err != nil || !fi.IsDir() {
		return nil
	}
	return []string{"DEVELOPER_DIR=" + commandLineTools}
}

var (
	userDirsOnce sync.Once
	userDirs     []string
)

// UserDirs are the per-user temporary and cache directories macOS
// gives every process, under /var/folders. Apple's tools find them
// with confstr and write there whatever TMPDIR says (xcrun's cache,
// SwiftPM's manifests, clang's modules), so an action running them
// needs them writable. They're shared by everything the user runs.
func UserDirs() []string {
	userDirsOnce.Do(func() {
		for _, name := range []string{"DARWIN_USER_TEMP_DIR", "DARWIN_USER_CACHE_DIR"} {
			out, err := exec.Command("/usr/bin/getconf", name).Output()
			dir := strings.TrimSpace(string(out))
			if err != nil || !filepath.IsAbs(dir) {
				continue
			}
			if real, err := filepath.EvalSymlinks(dir); err == nil {
				dir = real
			}
			userDirs = append(userDirs, filepath.Clean(dir))
		}
	})
	return append([]string(nil), userDirs...)
}

// hidden are the parts of system that aren't the system's.
var hidden = []string{"/usr/local"}

// sharedTmp is /tmp, which every sandbox can use: sandbox-exec can't give
// one its own, as Linux does, and tests write there for short Unix
// socket paths.
const sharedTmp = "/private/tmp"

// hostSockets are where the host's own sockets are in /tmp, out of reach
// even so: launchd's per-user ones (ssh-agent's among them) and tmux's.
const hostSockets = `^/private/tmp/(com[.]apple[.]launchd[.]|tmux-)`

// command runs s under sandbox-exec, with a profile that denies the
// network but loopback and Unix sockets in what it can write, writes
// outside s.Writable and /tmp, and reads outside system, s.Writable and
// s.Readable. Paths go in as parameters, so the profile never needs
// quoting.
func command(ctx context.Context, s Spec) (*exec.Cmd, error) {
	s.Writable = append(s.Writable, sharedTmp)
	var p strings.Builder
	var params []string
	param := func(v string) string {
		name := fmt.Sprintf("P%d", len(params))
		params = append(params, "-D", name+"="+v)
		return fmt.Sprintf("(param %q)", name)
	}
	p.WriteString("(version 1)\n(allow default)\n")
	if !s.Network {
		p.WriteString("(deny network*)\n")
		p.WriteString("(allow network* (local ip \"localhost:*\"))\n")
		p.WriteString("(allow network* (remote ip \"localhost:*\"))\n")
		for _, w := range s.Writable {
			fmt.Fprintf(&p, "(allow network* (local unix-socket (subpath %s)))\n", param(w))
			fmt.Fprintf(&p, "(allow network* (remote unix-socket (subpath %s)))\n", param(w))
		}
	}
	fmt.Fprintf(&p, "(deny network* (remote unix-socket (regex #%q)))\n", hostSockets)
	p.WriteString("(deny file-write*)\n(allow file-write*\n")
	p.WriteString("  (literal \"/dev/null\") (literal \"/dev/zero\") (literal \"/dev/dtracehelper\")\n")
	p.WriteString("  (regex #\"^/dev/tty\") (regex #\"^/dev/fd/\")\n")
	for _, w := range s.Writable {
		fmt.Fprintf(&p, "  (subpath %s)\n", param(w))
	}
	// Reads are refused unless listed. Only a file's data: its
	// metadata stays, as walking to a path stats every directory on
	// the way.
	p.WriteString(")\n(deny file-read-data)\n(allow file-read-data\n  (literal \"/\")\n")
	for _, d := range system {
		fmt.Fprintf(&p, "  (subpath %q)\n", d)
	}
	p.WriteString(")\n(deny file-read-data\n")
	for _, h := range hidden {
		fmt.Fprintf(&p, "  (subpath %q)\n", h)
	}
	p.WriteString(")\n(allow file-read-data\n")
	for _, d := range append(append([]string(nil), s.Writable...), s.Readable...) {
		fmt.Fprintf(&p, "  (subpath %s)\n", param(d))
	}
	p.WriteString(")\n")
	fmt.Fprintf(&p, "(deny file-read* file-write* (regex #%q))\n", hostSockets)

	args := append([]string{"-p", p.String()}, params...)
	args = append(args, s.Args...)
	c := exec.CommandContext(ctx, "/usr/bin/sandbox-exec", args...)
	c.Dir, c.Env = s.Dir, s.Env
	return c, nil
}
