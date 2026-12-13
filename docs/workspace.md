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
version, a `cache` block with the default limits, there to be changed
([cache.md](cache.md)), and, when there's Go code, `toolchain "go"` at
the newest Go release, with its sums in `everything.hcl.lock`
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

gen {
  proto = false                 # no proto_library targets worked out here
}

required_version = "~> 0.5"     # 0.5 or later, before 1.0

cache {
  size = "20G"                  # the cache's limits
  age  = "14d"
}

repo "shared" {
  path = "../shared"            # relative to this file, or absolute
}

repo "proto" {
  git = "https://example.com/acme/proto.git"
  rev = "v1.4.0"                # a tag, a branch or a commit; pinned in the lock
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

remote {
  cache = "grpcs://cache.example.com:443"   # results shared with others
}
```

`repo`, `toolchain`, `cache` and `remote` blocks only count in the
workspace root; `cache` is where the cache is and its limits
([cache.md](cache.md)), and `remote` names the server builds share
results with or run on ([remote.md](remote.md)). Each
repo's own `everything.hcl` holds its rules, ignores, `infer` and `gen`
block ([go.md](go.md)), so a repo
reads the same whether it's the workspace or a dependency of one. A
`rule` declares a kind of target: its `cmd`, `outs`, `out_dirs`,
`tools`, `toolchains`, `env`, `tags` and `platform` are defaults a
target can override, and `env` and `platform` merge, the target's keys
winning.

## The environment

What the environment can say, the `cache` and `remote` blocks say for
everyone who builds the repo. The environment wins, so a machine or one
run can differ, and a flag wins over both.

| Environment | `everything.hcl` |
| --- | --- |
| `EVERYTHING_CACHE` | `cache { dir }` |
| `EVERYTHING_CACHE_SIZE` | `cache { size }` |
| `EVERYTHING_CACHE_AGE` | `cache { age }` |
| `EVERYTHING_REMOTE_CACHE` | `remote { cache }` |
| `EVERYTHING_REMOTE_EXEC` | `remote { exec }` |
| `EVERYTHING_REMOTE_TOKEN_FILE` | `remote { token_file }` |
| `EVERYTHING_REMOTE_CA` | `remote { ca }` |
| `EVERYTHING_REMOTE_CERT`, `_KEY` | `remote { cert, key }` |

Two have no place in the file: `EVERYTHING_REMOTE_TOKEN`, as a token
doesn't belong in version control, and `EVERYTHING_WORKSPACE`, which
picks the file (`-w`).

## Repos from git

```hcl
repo "proto" {
  git = "https://example.com/acme/proto.git"
  rev = "v1.4.0"
}
```

A `repo` with `git` instead of `path` is fetched with the `git` command,
so whatever it can clone works, with the credentials it already has.
`rev` is a tag, a branch or a commit (all 40 hex digits), the default
branch without one. The first load resolves it and writes the commit,
and the sha256 of its files, in `everything.hcl.lock`:

```hcl
repo "proto" {
  git    = "https://example.com/acme/proto.git"
  rev    = "v1.4.0"
  commit = "4e8f52736b1438fd8f3a61f0cc7dca005df82e40"
  sha256 = "0d6a1c3f..."
}
```

Every load after uses the lock's commit, so a branch or a tag moving
changes nothing until `everything lock -upgrade` resolves it again, or
the block's `git` or `rev` changes. Files fetched for a commit that
don't match the lock's sha256 are refused.

The files go in the cache's `repos/`, one read-only directory per
commit and without the `.git`, fetched once. From there it's a repo
like any other: `@proto//pkg:name`, its own `everything.hcl` for its
rules, and Go targets inferred unless it says `infer = false`. `gen`
never writes into one.

```
everything repo                                  # name, directory, source
everything repo add shared ../shared             # a directory
everything repo add proto https://example.com/acme/proto.git -rev v1.4.0
```

`repo add` writes the block, loads the workspace, and takes the block
back out if that fails: a directory that isn't there, a rev the remote
doesn't have.

## required_version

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
