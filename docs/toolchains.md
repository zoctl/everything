# Toolchains

A `toolchain` block in the workspace's `everything.hcl` is an archive
(`.tar.gz`, `.tar.xz`, `.tar.bz2`, `.tar` or `.zip`) actions run tools
from, or with `system = true` the machine's own tools ([below](#system)).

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

## install

Some archives aren't a toolchain yet: Rust's holds rustc, cargo, the
standard library and the rest in a directory each, for its `install.sh`
to put together. `install` is a command that does that, once:

```hcl
toolchain "rust" {
  version = "1.100.1"
  url     = "https://static.rust-lang.org/dist/rust-${version}-${replace(replace(arch, "amd64", "x86_64"), "arm64", "aarch64")}-${replace(replace(os, "darwin", "apple-darwin"), "linux", "unknown-linux-gnu")}.tar.xz"
  strip   = "rust-${version}-${replace(replace(arch, "amd64", "x86_64"), "arm64", "aarch64")}-${replace(replace(os, "darwin", "apple-darwin"), "linux", "unknown-linux-gnu")}"
  install = "sh install.sh --prefix=\"$OUT_DIR\" --disable-ldconfig --components=rustc,cargo,$(basename rust-std-*),clippy-preview,rustfmt-preview,llvm-tools-preview"
}
```

It runs with `sh -c` in the unpacked archive, under `strip`, and
`$OUT_DIR` is an empty directory for it to fill, which is then the
toolchain: read-only, with `path` under it. It runs in the sandbox as
an action does, with the system's tools on `PATH`, no network and
nothing to write but `$OUT_DIR`, `$HOME` and `$TMPDIR`. The command can
use `${version}`, `${os}` and `${arch}` and is part of the key, so
another command is another toolchain. It's also a way to keep part of
an archive: the one above leaves out Rust's docs, 900 MB of 1.7 GB.
The unpacked archive stays in the cache until gc finds it unused
([cache.md](cache.md)). A worker runs the same command on the archive
it's sent.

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

## system

Some tools come in no archive: Xcode, with Swift, XCTest and Apple's
SDKs, is the one that matters. `system = true` makes a toolchain of
what the machine has, so nothing is fetched:

```hcl
toolchain "xcode" {
  system    = true
  read      = ["/Applications/Xcode.app", "/Library/Preferences/com.apple.dt.Xcode.plist"]
  env       = { DEVELOPER_DIR = "/Applications/Xcode.app/Contents/Developer" }
  probe     = "xcodebuild -version && swift --version 2>&1"
  user_temp = true
}

rule "swift_test" {
  toolchains = ["xcode"]
  test       = true
  cmd        = "CLANG_MODULE_CACHE_PATH=$TMPDIR/clang swift test --disable-sandbox --cache-path $TMPDIR/cache --config-path $TMPDIR/config --security-path $TMPDIR/security"
}
```

- `path` are the host's directories to put on `PATH`, and `read` what
  else its actions may read, files or directories. Both are absolute,
  and all an action using it sees of the host beyond the system
  ([actions.md](actions.md)): the rest stays out of reach. The example
  has no `path`, as `/usr/bin/swift` goes by `DEVELOPER_DIR`.
- `probe` is required: a command whose output says which one is
  installed. It runs before the actions, with the toolchain's `path`
  and `env`, in the same sandbox, and what it prints is in the key of
  every action using the toolchain, so updating Xcode builds again. It
  runs once a build, results in the cache or not (a fifth of a second
  for the one above), and has to print the same every time: at most
  4096 bytes, and no dates or paths that change.
- `version`, when it's there, is what the probe has to print, and a
  machine that prints something else fails instead of building with
  another one. It's also how a build names a worker's tools for a
  platform that isn't its own, which it can't probe.
- `user_temp = true` lets its actions write the per-user temporary and
  cache directories macOS gives every process (`getconf
  DARWIN_USER_TEMP_DIR` and `DARWIN_USER_CACHE_DIR`). Apple's tools
  write there whatever `TMPDIR` says (`xcrun`'s cache, SwiftPM's
  manifests, clang's modules), and Swift doesn't build without. Those
  directories are shared with everything else the user runs, so what's
  left there by one action is there for the next: that much less
  hermetic. Elsewhere it does nothing.
- `env` and `caches` are as for any toolchain. `url`, `sha256`, `strip`
  and `install` aren't there, the lock has nothing for it, and `go`
  can't be one.

A system toolchain is as hermetic as the machine: the key holds what
the probe printed, not the files. Two machines that print the same
share results, so make the probe say enough. A worker gives its
actions only the paths it was started with (`-system`,
[remote.md](remote.md)).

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
