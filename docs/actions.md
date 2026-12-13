# Building and testing

```
everything build //...          # every target's action
everything build -k //app:server
everything test //...           # build, then run the tests
```

Each target with a `cmd` is one action: `sh -c cmd` in its package's
directory of a fresh sandbox holding only its inputs, so a file it
doesn't declare isn't there. The inputs are its `srcs`, and the files
its `srcs`, `deps` and `tools` provide: a target with `outs` or `out_dirs` provides
those (built first), and through `deps` what they're made from too, so
a test can depend on the binary it tests and get its sources. One
without either provides its own `srcs` and what its `srcs` and `deps`
provide. Another repo's files sit under
`external/<repo>/`, the main repo's at the top, so a path in a `cmd`
is the same as in the source tree.

The `cmd` gets these variables, paths relative to its directory:

```
SRCS     its srcs' files, space-separated
OUTS     its outs
OUT      its out, when it has one
OUT_DIRS its out_dirs
OUT_DIR  its out_dir, when it has one
TMPDIR   a directory of its own
HOME     another
PATH     its toolchains' directories, then /usr/bin:/bin:/usr/sbin:/sbin
```

plus its `env` and its toolchains', and their caches
([toolchains.md](toolchains.md)). Nothing comes from the environment
`everything` runs in.

## The sandbox

Actions are hermetic: each runs in an OS sandbox, `sandbox-exec` on
macOS and user, mount, network and PID namespaces on Linux. It can't
reach the network (but loopback and Unix sockets in its own directories)
and can't write outside its own directory, its toolchains' caches and
`/tmp`. On Linux it sees only the system's `/usr`, `/bin`, `/lib` and
`/etc`, its inputs and its toolchains, and gets a `/tmp` of its own. On
macOS it can read only the system (`/usr` without `/usr/local`, `/bin`,
`/sbin`, `/System`, `/etc`, the time zones and Apple's command line
tools in `/Library/Developer/CommandLineTools`), its inputs and its
toolchains: not `/Users`, `/Applications`, `/opt`, other volumes, the
rest of `/Library` or anything else on the disk, so Homebrew's tools,
Xcode and the workspace's other files aren't there. It can still stat
them: only reading a file or listing a directory is refused. With the
command line tools installed, `DEVELOPER_DIR` points at them, so the
system's compilers and `xcrun` use their SDK whatever `xcode-select`
says.
`sandbox-exec` can't give an action a `/tmp` of its own, so there
actions share the host's, which tests use for socket paths short
enough for macOS, but not the sockets launchd and tmux keep in it
(`ssh-agent`'s among them). A system toolchain adds the host paths it
names, and with `user_temp` the per-user temporary directories, for the
actions using it ([toolchains.md](toolchains.md)). A target
tagged `requires-network` gets the network. Where there's no sandbox
(Linux with unprivileged user namespaces turned off, say), `-sandbox=false`
runs actions without it, and nothing they make is cached.

## Keys and outputs

An action's key is its REAPI action digest: the input files' contents,
the command, its directory, `env`, its toolchains' `env`, `PATH`, and
its platform: the OS, the architecture, the target's own `platform`
properties and each toolchain's archive sha256. A result with that key in
the cache is used instead of running it; the cache is
`$EVERYTHING_CACHE`, else `everything` in the user cache directory,
shared by every workspace ([cache.md](cache.md)). A failed action isn't
cached. The roots' `outs` are copied to `.everything/out/` in the
workspace, laid out like the sandbox, and printed; `.everything` ignores
itself in Git. An `out_dirs` directory is replaced whole.

An action whose `platform` names another OS or architecture can't run
here; a remote worker of that platform can. A remote server shares
results between machines and runs actions on its workers: `-remote-cache`,
`-remote-exec` and the `local` tag are in [remote.md](remote.md).

`build` leaves tests alone. `test` runs the ones among the patterns'
targets and prints `PASS` or `FAIL` for each; a passed test stays
passed until its inputs change. After a failed action, actions not
started yet stop, unless `-k`; tests failing never stop the rest. `-j
n` runs `n` actions at once, one per CPU by default. Both exit 1 when
anything failed. `everything clean` removes `.everything`, and `clean
-cache` the cache too.
