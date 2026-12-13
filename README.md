# everything

A monorepo build tool in the spirit of Bazel, with the parts most repos
use: every target and its dependencies as one graph you can query,
builds and tests cached by their inputs, and (next) a remote cache and
executor over Bazel's Remote Execution API. Build files are HCL, read as data. There's no
Starlark and no user code at load time.

It works the same for one repo or several: a workspace is a main repo
plus any others it names, each with its own labels.

Today it loads build files, works out Go targets from the code so Go
packages need none, checks the graph, answers queries, and builds and
tests on this machine with a local cache. Remote caching and execution
come next.

## Install

From a release (linux and darwin, amd64 and arm64), checked against its
`checksums.txt`, into `~/.local/bin` or `EVERYTHING_INSTALL_DIR`:

```
gh api repos/zoctl/everything/contents/install.sh -H 'Accept: application/vnd.github.raw' > install.sh
sh install.sh                          # the latest
EVERYTHING_VERSION=v0.1.0 sh install.sh
```

The repository is private for now, so the script downloads with `gh`
signed in to an account that can read it. From a checkout:

```
make install    # ~/.local/bin/everything, or BINDIR=...
```

## A workspace

```
monorepo/
  everything.hcl        the workspace root: other repos, rules, ignores
  app/BUILD.hcl         package //app
  app/store/BUILD.hcl   package //app/store
  tools/BUILD.hcl       package //tools
shared/
  everything.hcl        a repo of its own, @shared from monorepo
  proto/BUILD.hcl       package @shared//proto
```

A Git repository without an `everything.hcl` gets one at its root the
first time any command runs in it (`everything init [dir]` writes one
anywhere): `required_version` for the running everything's minor
version and, when there's Go code, `toolchain "go"` at the newest Go
release, with its sums in `everything.hcl.lock`.

`examples/` has this one. A directory with a `BUILD.hcl` or Go targets
(see [Inferred targets](#inferred-targets)) is a package and owns the
files under it down to the next package. Directories starting with a
dot, the ones in `ignore`, any with an `everything.hcl` of their own,
and caches (a [`CACHEDIR.TAG`](https://bford.info/cachedir/), as
everything's cache and cargo's `target` have) are skipped.

### everything.hcl

```hcl
ignore = ["node_modules", "third_party/big"]
infer  = false                  # only BUILD.hcl targets in this repo

required_version = "~> 0.5"     # 0.5 or later, before 1.0

repo "shared" {
  path = "../shared"            # relative to this file, or absolute
}

toolchain "go" {
  version = "~> 1.26.0"        # the newest 1.26.x; sums in the lock
}

toolchain "node" {
  version = "22.12.0"
  url     = "https://nodejs.org/dist/v${version}/node-v${version}-${os}-${replace(arch, "amd64", "x64")}.tar.gz"
  strip   = "node-v${version}-${os}-${replace(arch, "amd64", "x64")}"
}                               # sums in the lock

rule "go_binary" {
  cmd   = "go build -o $OUT ."
  tools = ["//tools:protoc"]
  env   = { GOEXPERIMENT = "jsonv2" }
}

rule "go_test" {
  test = true
  cmd  = "go test ."
}
```

`repo` and `toolchain` blocks only count in the workspace root. Each
repo's own `everything.hcl` holds its rules, ignores and `infer`, so a repo
reads the same whether it's the workspace or a dependency of one. A
`rule` declares a kind of target: its `cmd`, `outs`, `tools`,
`toolchains`, `env` and `tags` are defaults a target can override, and
`env` merges, the target's keys winning.

`required_version` is the versions of everything that load the repo,
constraints split by commas: `0.5.1` (or `= 0.5.1`), `!=`, `>`, `>=`,
`<`, `<=`, and `~>`, which lets only the last part given grow (`~> 0.5`
is `>= 0.5, < 1.0`, `~> 0.5.1` is `>= 0.5.1, < 0.6`). Any other version
stops with an error before anything loads. A build of everything
without a version, like `go install`'s, passes.

A `toolchain` is an archive (`.tar.gz`, `.tar` or `.zip`) actions run
tools from. `url` can use `${version}`, `${os}` and `${arch}` (Go's
names: `darwin`, `linux`, `amd64`, `arm64`). `sha256` maps `os_arch` to
the archive's sha256, and a platform without one can't build with it.
Without `sha256` the sums go in the lock instead (below). `strip` is
the directory in the archive its files are in, `path` the
directories under that to put on `PATH` (`["bin"]` by default), `env`
what its actions get, and `caches` variables naming a directory each,
shared by its actions and outside their key. The archive is fetched once
into the cache, checked and unpacked read-only.

One named `go` needs nothing else: its `url` is go.dev's, `strip` is
`go`, `caches` is `GOCACHE`, and its `env` turns off cgo, the network
(`GOPROXY=off`), toolchain switching, `go.work`, the Go env file and
VCS stamping (`GOFLAGS=-mod=readonly -buildvcs=false`). The modules in
each `go_module`'s `go.sum` are downloaded before any action runs, with the network and the host's
`GOPROXY`, into a module cache actions can only read; `go` checks them
against `go.sum`. Its `version` can be a constraint, as in
`required_version`, or left out for the newest: the newest stable
release it allows is picked from go.dev. Every other toolchain takes
one exact version.

### everything.hcl.lock

```hcl
toolchain "go" {
  version = "1.26.12"
  sha256 = {
    darwin_arm64 = "8b4ad658d0e26c675a8ea1577dd19720e0abaa71d1b74745fb780e271889674d"
    linux_amd64  = "625e6b3f7170876645a980a9c5813c1bba8b3182ba2d06f002b8dcbb599b9f1f"
  }
}
```

The lock, beside the workspace's `everything.hcl`, holds what was picked
for its toolchains without a `sha256` of their own: go's version and
go.dev's sums of its archives for macOS and Linux on arm64 and amd64,
and for any other toolchain the sums of its archives for the same four,
which `lock` downloads to sum (a platform whose `url` says 404 is left
out). `build`, `test` and `fetch` add the sum of this platform's archive
the first time they fetch it. All four write the lock when they pick
something; keep it in version control, so every machine builds with the
same archives. An entry the block no longer allows (its version
changed) is picked again. An archive that no longer matches its locked
sum is refused; `everything lock -upgrade` picks everything again: the
newest go versions allowed, other archives summed again. A sum taken
from a download is only as good as that download, so for an archive
whose publisher lists sums, `sha256` in the block checks it against
those instead.

### BUILD.hcl

```hcl
locals {
  go = glob(["*.go"], ["*_test.go"])
}

go_binary "server" {
  srcs = concat(local.go, ["version.txt", "@shared//proto:api"])
  deps = ["//app/store"]
  outs = ["server"]
}

genrule "version" {
  outs = ["version.txt"]
  cmd  = "git describe --always > $OUT"
}

test "server_test" {
  srcs = glob(["*_test.go"])
  deps = [":server"]
  cmd  = "go test ."
}
```

Each block is a target: its kind, then its name. The built-in kinds are
`genrule` (needs `cmd` and `outs`), `test` (needs `cmd`), `group`
(only `srcs`, `deps` and `tags`), and `go_module`, `go_library`,
`go_binary` and `go_test`, which are usually inferred. A `rule`
block can give the Go kinds defaults; every other kind comes from one.

A target takes `srcs`, `deps`, `outs`, `tools`, `toolchains`, `cmd`,
`env` and `tags`. In `srcs`, a label is another target whose outs are
inputs, or a file elsewhere in the repo when no target has that name
(`//deploy:agent.yaml` is `deploy/agent.yaml`), or with `*`, `?` or `[`
in its name, the files there that match (`//spec:*.go`). A file another target
in the package makes refers to that target, and anything else has to be
a file in the package. `deps` are
targets this one needs, `tools` are targets whose outs run during
`cmd`, `toolchains` names `toolchain` blocks whose tools it runs.

The Go kinds have a `cmd` of their own, run with the `go` toolchain:
`go_library` runs `go build .`, `go_binary` runs `go build -trimpath
-o "$OUT" .` with `outs` defaulting to its name, and `go_test` runs `go
test .`. A target or a `rule` block can set another.

Expressions can use `local.*`, `name` (the target's), `package`,
`repo`, `glob(include, exclude...)` and `concat`, `distinct`, `format`,
`join`, `length`, `lower`, `replace`, `sort`, `split` and `upper`.
`glob` stays inside the package, and one matching nothing is an error.

## Inferred targets

Go code needs no `BUILD.hcl`. Every time it loads, everything works out
the Go targets from `go.mod` and the Go files across every repo in the
workspace, the way Gazelle does for Bazel but without writing them
down. `examples/go` has no `BUILD.hcl` at all; `everything targets -o
kind` there shows what it sees:

```
go_module //:go_mod
go_binary //cmd/hello:hello
go_library //greet:greet
go_test //greet:greet_test
```

Each `go.mod` gets a `go_module "go_mod"` with `go.mod` and `go.sum`.
Each directory of Go files gets a `go_library` (a `go_binary` for
`package main`) named after its import path's last element, so
`//greet` means `//greet:greet`, and a `go_test` for its `_test.go`
files. `srcs` are the Go files and the files beside them that `go
build` compiles (`.s`, `.c`, `.h`, ...), plus what `//go:embed` takes,
even from below another package. A test also gets its `testdata/` and
the files its `_test.go` files name in a string, as in
`os.ReadFile("run.sh")` or `"fixtures/in.json"`, when they're in its
package: `go test` runs it in the package's directory.
Files behind a build constraint no build meets are left out, like
`//go:build ignore`, or `!go1.24` in a module whose `go` line is 1.24
or later; files for other platforms aren't.

`deps` are the module's `go_mod` and the packages the files import
that live in the workspace: `//pkg` in the same repo, `@repo//pkg` in
another, whichever repo's `go.mod` has the module. Everything else the
imports need (the standard library, modules from the proxy) comes
through `go_mod`. Like `go`, it skips `testdata`, `vendor` and
directories starting with `_`.

A `BUILD.hcl` then only says what the code can't. A target there with
the name and kind of an inferred one adds to it: its `srcs`, `deps` and
`tools` join the inferred ones, and its `cmd`, `outs`, `env`, `tags`
and `toolchains` replace the defaults. One of another kind takes the
name instead. A test that reads a file outside its package:

```hcl
# internal/agent/BUILD.hcl
go_test "agent_test" {
  srcs = ["//deploy:agent.yaml"]
}
```

What inference can't make sense of, like a directory with two packages,
it leaves out and prints as a warning, on every command.

It reads only the Go files that changed since the last load: what it
found in each is kept in the cache's `scan/`, with the file's size and
modification time. On Go's own source tree (6,500 Go files) that takes
a load from 0.3 s to 0.15 s.

What it costs: the graph depends on the code and on the version of
everything, and isn't in code review. `required_version` pins the
second. `infer = false` in a repo's `everything.hcl` turns inference off
there, and its targets are only those in its `BUILD.hcl` files.

### Writing them down

A repo that infers needs none of this: its Go targets are worked out
on every load and kept nowhere, so the only `BUILD.hcl` files in it are
the ones written by hand, and `gen` leaves it alone and says so.

`everything gen` is for a repo that wants its targets in the tree, to
review them or for Bazel to read: with `infer = false` in its
`everything.hcl`, it writes what inference would find into `BUILD.hcl`
files. Comments and every other target stay. gen owns the Go
targets' `srcs` and `deps`: running it again updates them, adds what's
new and drops Go targets whose packages are gone, and a `BUILD.hcl`
left empty goes too. A `# keep` comment above a target, or beside its
`srcs` or `deps`, keeps gen's hands off it, and a Go target with more
than `srcs` and `deps` (an `env`, say) is never removed: gen says so
instead. Like a load, gen prints what's odd about the Go code.

```
everything gen               # the whole workspace
everything gen ./internal    # only BUILD.hcl files at or below it
everything gen -check        # change nothing, exit 1 if anything is stale (for CI)
```

It prints each file it writes, then loads the workspace and reports any
error, like any other command.

## Building

```
everything build //...          # every target's action
everything build -k //app:server
everything test //...           # build, then run the tests
```

Each target with a `cmd` is one action: `sh -c cmd` in its package's
directory of a fresh sandbox holding only its inputs, so a file it
doesn't declare isn't there. The inputs are its `srcs`, and the files
its `srcs`, `deps` and `tools` provide: a target with `outs` provides
those (built first), and through `deps` what they're made from too, so
a test can depend on the binary it tests and get its sources. One
without `outs` provides its own `srcs` and what its `srcs` and `deps`
provide. Another repo's files sit under
`external/<repo>/`, the main repo's at the top, so a path in a `cmd`
is the same as in the source tree.

The `cmd` gets these variables, paths relative to its directory:

```
SRCS   its srcs' files, space-separated
OUTS   its outs
OUT    its out, when it has one
TMPDIR a directory of its own
HOME   another
PATH   its toolchains' directories, then /usr/bin:/bin:/usr/sbin:/sbin
```

plus its `env` and its toolchains', and their caches. Nothing comes
from the environment `everything` runs in.

Actions are hermetic: each runs in an OS sandbox, `sandbox-exec` on
macOS and user, mount, network and PID namespaces on Linux. It can't
reach the network (but loopback and Unix sockets in its own directories)
and can't write outside its own directory, its toolchains' caches and
`/tmp`. On Linux it sees only the system's `/usr`, `/bin`, `/lib` and
`/etc`, its inputs and its toolchains, and gets a `/tmp` of its own; on
macOS reads of `/Users`, `/Volumes`, `/opt`, `/usr/local`,
`/Applications` and the per-user temporary directories are refused too,
so Homebrew's tools and the workspace's other files aren't there.
`sandbox-exec` can't give an action a `/tmp` of its own, so there
actions share the host's, which tests use for socket paths short
enough for macOS, but not the sockets launchd and tmux keep in it
(`ssh-agent`'s among them). A target
tagged `requires-network` gets the network. Where there's no sandbox
(Linux with unprivileged user namespaces turned off, say), `-sandbox=false`
runs actions without it, and nothing they make is cached.

An action's key is its REAPI action digest: the input files' contents,
the command, its directory, `env`, its toolchains' `env`, `PATH`, and
its platform: the OS, the architecture and each toolchain's archive
sha256. A result with that key in
the cache is used instead of running it; the cache is
`$EVERYTHING_CACHE`, else `everything` in the user cache directory,
shared by every workspace. A failed action isn't cached. The roots'
`outs` are copied to `.everything/out/` in the workspace, laid out like
the sandbox, and printed; `.everything` ignores itself in Git.

`build` leaves tests alone. `test` runs the ones among the patterns'
targets and prints `PASS` or `FAIL` for each; a passed test stays
passed until its inputs change. After a failed action, actions not
started yet stop, unless `-k`; tests failing never stop the rest. `-j
n` runs `n` actions at once, one per CPU by default. Both exit 1 when
anything failed. `everything clean` removes `.everything`, and `clean
-cache` the cache too.

### The cache

The cache holds blobs (`cas/`), action results (`ac/`), unpacked
toolchains (`toolchains/`) and their caches (`caches/`, `GOCACHE` for
go), the Go module cache (`gomod/`) and each workspace's scan of its Go
files (`scan/`), and a `CACHEDIR.TAG`, so backup tools that know it
leave it out, and so does the loader when the cache is in a workspace.
Using any of them marks it used (an action marks its
toolchains, their caches and the module cache), and `build`, `test`,
`fetch` and `lock` trim the cache at most once an hour: first what
hasn't been used in its age limit, then the least recently used until
it fits its size limit, a blob, an action result, a scan, or a whole
toolchain, its caches or the module cache at a time. What was used in
the last hour stays at any limit, since a build running beside it may
still need it, and what dead builds left in `tmp/` and `sandbox/` goes
after a day. Nothing breaks when an entry goes: an action whose results
are gone runs again, and the rest is fetched or made again. go trims
its own `GOCACHE` of what it hasn't used in five days.

The size limit is `$EVERYTHING_CACHE_SIZE`, `10G` by default (`500M`,
`1.5GiB`, bytes, or `off`), counted in the blocks the files take on
disk. The age limit is `$EVERYTHING_CACHE_AGE`, `30d` by default
(`12h`, `90m`, or `off`), so the toolchains an upgrade left behind go
after a month. `everything gc` trims it now: `-size` and `-age` for
other limits (`-size 0` leaves only the last hour's), `-n` to print
what would go, `-v` to print what went. Outs hard-linked into a
workspace's `.everything/out` keep their blob's space until `clean`
removes them. The module cache goes whole, since what was downloaded
for a `go.sum` is all there or not at all.

## Labels and patterns

```
//app:server         target server in package app of this repo
//app/store          //app/store:store
:server              server in this package
@shared//proto:api   api in package proto of repo shared
@//app:server        the main repo's, from inside another repo
//app:all            every target in app
//app/...            every target in app and the packages below it
```

Inside a repo `//` means that repo, so `@shared`'s own files say
`//proto:api`. On the command line, a pattern without `//` or `@` is
relative to the package of the working directory.

## Commands

```
everything targets [-o label|kind|json] [-kind k,...] [patterns]
everything deps    [-o label|kind|json] [-depth n] patterns
everything rdeps   [-o label|kind|json] [-depth n] patterns
everything path    from to
everything graph   [-o dot|json] [patterns]
everything gen     [-check] [dirs]
everything fetch   patterns
everything build   [-j n] [-k] [-sandbox=false] patterns
everything test    [-j n] [-k] [-sandbox=false] patterns
everything clean   [-cache]
everything gc      [-size n] [-age d] [-n] [-v]
everything init    [dir]
everything lock    [-upgrade]
```

`deps` lists what the targets need, directly or not; `rdeps` what needs
them, across the workspace; `-depth 1` stops at direct ones. `path`
prints a shortest dependency chain. `graph` prints the targets and
everything they depend on, as Graphviz (`| dot -Tsvg`) or JSON with
each edge's kind (`dep`, `src` or `tool`). `targets -o json` prints
targets with their files, refs, command and the line that defines them.
`fetch` gets what the targets' actions need from the network, as
`build` would first, and prints each toolchain's directory. `init`
writes an `everything.hcl` as a new repo gets one. `lock` picks what
every toolchain needs into `everything.hcl.lock` and prints their
versions.

Every command loads the whole workspace first, and stops on any error:
an unknown kind, a missing file, a dangling label or a cycle, each
printed with its line.

`-w dir` picks the workspace (also `$EVERYTHING_WORKSPACE`), otherwise
it's the nearest `everything.hcl` at or above the working directory, or
without one the Git repository's root, which gets one.
`-C dir` runs as if started there.

## Development

```
make check    # gofmt, vet, race tests, cross builds, the examples
make dist     # dist/everything-<os>-<arch> and checksums.txt
```

A `v*` tag pushed to GitHub runs `make check`, then publishes `make
dist` as a release.

Go, with `github.com/hashicorp/hcl/v2` for the build files.
