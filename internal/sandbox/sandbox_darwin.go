package sandbox

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
)

// hidden are what macOS sandboxes can't read, besides what Spec allows:
// where people's files, other installed tools and temporary files are.
var hidden = []string{"/Users", "/Volumes", "/opt", "/usr/local", "/Applications", "/private/var/folders", "/Library/Caches"}

// sharedTmp is /tmp, which every sandbox can use: sandbox-exec can't give
// one its own, as Linux does, and tests write there for short Unix
// socket paths.
const sharedTmp = "/private/tmp"

// hostSockets are where the host's own sockets are in /tmp, out of reach
// even so: launchd's per-user ones (ssh-agent's among them) and tmux's.
const hostSockets = `^/private/tmp/(com[.]apple[.]launchd[.]|tmux-)`

// command runs s under sandbox-exec, with a profile that denies the
// network but loopback and Unix sockets in what it can write, writes
// outside s.Writable and /tmp, and reads of hidden outside s.Writable and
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
