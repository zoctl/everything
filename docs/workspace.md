# A workspace

A workspace is a main repo plus any others it names, each with its own
labels. It works the same for one repo or several.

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

`examples/monorepo` and `examples/shared` are this one.

A Git repository without an `everything.hcl` gets one at its root the
first time any command runs in it (`everything init [dir]` writes one
anywhere): `required_version` for the running everything's minor
version and, when there's Go code, `toolchain "go"` at the newest Go
release, with its sums in `everything.hcl.lock`
([toolchains.md](toolchains.md)).

A directory with a `BUILD.hcl` ([build-files.md](build-files.md)) or Go
targets ([go.md](go.md)) is a package and owns the files under it down
to the next package. Directories starting with a dot, the ones in
`ignore`, any with an `everything.hcl` of their own, and caches (a
[`CACHEDIR.TAG`](https://bford.info/cachedir/), as everything's cache
and cargo's `target` have) are skipped.

## everything.hcl

```hcl
ignore = ["node_modules", "third_party/big"]
infer  = false                  # only BUILD.hcl targets in this repo

required_version = "~> 0.5"     # 0.5 or later, before 1.0

repo "shared" {
  path = "../shared"            # relative to this file, or absolute
}

toolchain "go" {
  version = "~> 1.27.0"        # the newest 1.27.x; sums in the lock
}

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
`rule` declares a kind of target: its `cmd`, `outs`, `out_dirs`,
`tools`, `toolchains`, `env`, `tags` and `platform` are defaults a
target can override, and `env` and `platform` merge, the target's keys
winning.

`required_version` is the versions of everything that load the repo,
constraints split by commas: `0.5.1` (or `= 0.5.1`), `!=`, `>`, `>=`,
`<`, `<=`, and `~>`, which lets only the last part given grow (`~> 0.5`
is `>= 0.5, < 1.0`, `~> 0.5.1` is `>= 0.5.1, < 0.6`). Any other version
stops with an error before anything loads. A build of everything
without a version, like `go install`'s, passes.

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
