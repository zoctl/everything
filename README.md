# everything

A monorepo build tool in the spirit of Bazel, with the parts most repos
use: every target and its dependencies as one graph you can query,
builds and tests cached by their inputs, and (next) a remote cache and
executor over Bazel's Remote Execution API. Build files are HCL, read as data. There's no
Starlark and no user code at load time.

It works the same for one repo or several: a workspace is a main repo
plus any others it names, each with its own labels.

Today it loads build files, checks the graph, answers queries, writes
the build files for Go code (`everything gen`), and builds and tests
on this machine with a local cache. Remote caching and execution come
next.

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

`examples/` has this one. A directory with a `BUILD.hcl` is a package and
owns the files under it down to the next package. Directories starting
with a dot, the ones in `ignore`, and any with an `everything.hcl` of
their own are skipped.

### everything.hcl

```hcl
ignore = ["node_modules", "third_party/big"]

repo "shared" {
  path = "../shared"            # relative to this file, or absolute
}

rule "go_binary" {
  cmd   = "go build -o $OUT ."
  tools = ["//tools:go"]
  env   = { CGO_ENABLED = "0" }
}

rule "go_test" {
  test = true
  cmd  = "go test ."
}
```

`repo` blocks only count in the workspace root. Each repo's own
`everything.hcl` holds its rules and ignores, so a repo reads the same
whether it's the workspace or a dependency of one. A `rule` declares a
kind of target: its `cmd`, `outs`, `tools`, `env` and `tags` are
defaults a target can override, and `env` merges, the target's keys
winning.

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
`go_binary` and `go_test`, which `everything gen` writes. A `rule`
block can give the Go kinds defaults; every other kind comes from one.

A target takes `srcs`, `deps`, `outs`, `tools`, `cmd`, `env` and
`tags`. In `srcs`, a label is another target whose outs are inputs, a
file another target in the package makes refers to that target, and
anything else has to be a file in the package. `deps` are targets this
one needs, `tools` are targets whose outs run during `cmd`.

The Go kinds have a `cmd` of their own, run with `go` from `PATH`:
`go_library` runs `go build .`, `go_binary` runs `go build -trimpath
-o "$OUT" .` with `outs` defaulting to its name, and `go_test` runs `go
test .`. A target or a `rule` block can set another.

Expressions can use `local.*`, `name` (the target's), `package`,
`repo`, `glob(include, exclude...)` and `concat`, `distinct`, `format`,
`join`, `length`, `lower`, `replace`, `sort`, `split` and `upper`.
`glob` stays inside the package, and one matching nothing is an error.

## Generating BUILD.hcl

`everything gen` writes the targets for Go code, the way Gazelle does
for Bazel, across every repo in the workspace:

```hcl
# greet/BUILD.hcl, from examples/go
go_library "greet" {
  srcs = [
    "greet.go",
    "greeting.txt",
  ]
  deps = ["//:go_mod"]
}

go_test "greet_test" {
  srcs = concat(["greet_test.go"], glob(["testdata/**"]))
  deps = [
    ":greet",
    "//:go_mod",
  ]
}
```

Each `go.mod` gets a `go_module "go_mod"` with `go.mod` and `go.sum`.
Each directory of Go files gets a `go_library` (a `go_binary` for
`package main`) named after its import path's last element, so
`//greet` means `//greet:greet`, and a `go_test` for its `_test.go`
files. `srcs` are the Go files and the files beside them that `go
build` compiles (`.s`, `.c`, `.h`, ...), plus what `//go:embed` takes;
a test also gets its `testdata/`. Files behind a build constraint no
build meets, like `//go:build ignore`, are left out; files for other
platforms aren't.

`deps` are the module's `go_mod` and the packages the files import
that live in the workspace: `//pkg` in the same repo, `@repo//pkg` in
another, whichever repo's `go.mod` has the module. Everything else the
imports need (the standard library, modules from the proxy) comes
through `go_mod`. Like `go`, it skips `testdata`, `vendor` and
directories starting with `_`.

Running it again updates `srcs` and `deps`, adds what's new and drops
Go targets whose packages are gone; a `BUILD.hcl` left empty goes
too. Comments and every other target stay. A `# keep` comment above a
target, or beside its `srcs` or `deps`, keeps gen's hands off it, and
a Go target with more than `srcs` and `deps` (an `env`, say) is never
removed: gen says so instead.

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
```

plus its `env`, `PATH`, and `HOME`, `USER`, `LANG`, `GOCACHE`,
`GOMODCACHE`, `GOPATH`, `GOPROXY` and the like from the environment.

An action's key is its REAPI action digest: the input files' contents,
the command, its directory, `env` and `PATH`. A result with that key in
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
everything build   [-j n] [-k] patterns
everything test    [-j n] [-k] patterns
everything clean   [-cache]
```

`deps` lists what the targets need, directly or not; `rdeps` what needs
them, across the workspace; `-depth 1` stops at direct ones. `path`
prints a shortest dependency chain. `graph` prints the targets and
everything they depend on, as Graphviz (`| dot -Tsvg`) or JSON with
each edge's kind (`dep`, `src` or `tool`). `targets -o json` prints
targets with their files, refs, command and the line that defines them.

Every command loads the whole workspace first, and stops on any error:
an unknown kind, a missing file, a dangling label or a cycle, each
printed with its line.

`-w dir` picks the workspace (also `$EVERYTHING_WORKSPACE`), otherwise
it's the nearest `everything.hcl` at or above the working directory.
`-C dir` runs as if started there.

## Development

```
make check    # gofmt, vet, race tests, cross builds, the examples
make dist     # dist/everything-<os>-<arch> and checksums.txt
```

A `v*` tag pushed to GitHub runs `make check`, then publishes `make
dist` as a release.

Go, with `github.com/hashicorp/hcl/v2` for the build files.
