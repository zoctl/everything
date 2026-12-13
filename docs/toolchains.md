# Toolchains

A `toolchain` block in the workspace's `everything.hcl` is an archive
(`.tar.gz`, `.tar.xz`, `.tar.bz2`, `.tar` or `.zip`) actions run tools
from.

```hcl
toolchain "go" {
  version = "~> 1.27.0"        # the newest 1.27.x; sums in the lock
}

toolchain "node" {
  version = "22.12.0"
  url     = "https://nodejs.org/dist/v${version}/node-v${version}-${os}-${replace(arch, "amd64", "x64")}.tar.gz"
  strip   = "node-v${version}-${os}-${replace(arch, "amd64", "x64")}"
}                               # sums in the lock
```

`url` can use `${version}`, `${os}` and `${arch}` (Go's names:
`darwin`, `linux`, `amd64`, `arm64`). `sha256` maps `os_arch` to the
archive's sha256, and a platform without one can't build with it.
Without `sha256` the sums go in the lock instead (below). `strip` is
the directory in the archive its files are in, `path` the
directories under that to put on `PATH` (`["bin"]` by default), `env`
what its actions get, and `caches` variables naming a directory each,
shared by its actions and outside their key. The archive is fetched once
into the cache, checked and unpacked read-only. A target or `rule` names
the ones it runs in `toolchains`.

## go

One named `go` needs nothing else: its `url` is go.dev's, `strip` is
`go`, `caches` is `GOCACHE`, and its `env` turns off cgo, the network
(`GOPROXY=off`), toolchain switching, `go.work`, the Go env file and
VCS stamping (`GOFLAGS=-mod=readonly -buildvcs=false`). The modules in
each `go_module`'s `go.sum` are downloaded before any action runs, with
the network and the host's `GOPROXY`, into a module cache actions can
only read; `go` checks them against `go.sum`. A worker gets them from
the server instead ([remote.md](remote.md)). Its `version` can be a
constraint, as in `required_version`, or left out for the newest: the
newest stable release it allows is picked from go.dev. Every other
toolchain takes one exact version.

## cc

Go's toolchain turns cgo off, as the C compiler would be the host's.
Declaring one named `cc` turns it back on: a target with both `go` and
`cc` in its `toolchains` runs with `CGO_ENABLED=1`, unless its own
`env` says otherwise. Inferred Go targets get both on their own when
one of their files has `import "C"`, or when a package of the
workspace they import does, as `go build` compiles those too. Zig is a
C compiler in one archive:

```hcl
toolchain "cc" {
  version = "0.17.1"
  url     = "https://ziglang.org/download/${version}/zig-${replace(replace(arch, "amd64", "x86_64"), "arm64", "aarch64")}-${replace(os, "darwin", "macos")}-${version}.tar.xz"
  strip   = "zig-${replace(replace(arch, "amd64", "x86_64"), "arm64", "aarch64")}-${replace(os, "darwin", "macos")}-${version}"
  path    = ["."]
  env     = { CC = "zig cc", CXX = "zig c++" }
  caches  = ["ZIG_GLOBAL_CACHE_DIR", "ZIG_LOCAL_CACHE_DIR"]
}
```

On Linux that builds and tests cgo packages with nothing from the
host. On macOS, linking a binary or a test needs libraries from Apple's
SDK (`-lresolv` for a start), which no archive can carry. Actions there
get the one in Apple's command line tools (`xcode-select --install`),
which is part of the system a sandbox can read: every action runs with
`DEVELOPER_DIR=/Library/Developer/CommandLineTools` when they're
installed, so `xcrun` and what asks it find that SDK and not Xcode's,
which is out of reach. Without them cgo packages build as libraries
only. The SDK is the host's, so a link there is as hermetic as the
system is. Zig before 0.16 can't read the libraries of the macOS 26
SDK and later.

A module outside the workspace that uses cgo needs `cc` on the targets
that import it: inference reads only the workspace's own files, so a
`BUILD.hcl` says it, `toolchains = ["go", "cc"]`.

## everything.hcl.lock

```hcl
toolchain "go" {
  version = "1.27.5"
  sha256 = {
    darwin_arm64 = "fc3e42ad253316ca380b8c79650e5949a2070035240bcba14020400eef19d2b0"
    linux_amd64  = "174b28eaedab04ef98bf14ee72d24122d14f66fcde618c76028b61d9f88fff91"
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
newest go versions allowed, other archives summed again. It also holds
the commit and files' sha256 of each repo fetched from git
([workspace.md](workspace.md)).
A sum taken
from a download is only as good as that download, so for an archive
whose publisher lists sums, `sha256` in the block checks it against
those instead.
