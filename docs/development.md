# Development

```
make build    # bin/everything
make install  # ~/.local/bin/everything, or BINDIR=...
make check    # gofmt, vet, race tests, cross builds, the examples
make dist     # dist/everything-<os>-<arch> and checksums.txt
```

A `v*` tag pushed to GitHub runs `make check`, then publishes `make
dist` as a release. Published tags never move.

Go, with `github.com/hashicorp/hcl/v2` for the build files.

## Where the code is

```
cmd/everything     the CLI
internal/build     loads everything.hcl and BUILD.hcl files into targets
internal/graph     checks refs and cycles, answers queries
internal/gen       Go and proto targets from the code, and gen's BUILD.hcl files
internal/label     labels and patterns
internal/glob      glob()
internal/fetch     toolchains, git repos, the lock, go mod download
internal/xz        reads .xz, for toolchain archives
internal/run       actions and their keys
internal/cas       the local cache's blobs and action results
internal/gc        trimming the cache
internal/sandbox   sandbox-exec on macOS, namespaces on Linux
internal/reapi     the Remote Execution API's messages and digests
```

Build files are data: a new function goes in `internal/build/eval.go`'s
`funcs` and in [build-files.md](build-files.md).
