# Development

```
make build    # bin/everything
make install  # ~/.local/bin/everything, or BINDIR=...
make check    # the Go pins, gofmt, vet, race tests, cross builds, the examples
make dist     # dist/everything-<os>-<arch> and checksums.txt
make interop  # the remote side against grpc-go and the API's stubs
```

A `v*` tag pushed to GitHub runs `make check`, then publishes `make
dist` as a release. Published tags never move.

Go, with `github.com/hashicorp/hcl/v2` for the build files. The remote
side is gRPC and protobuf written by hand on `net/http`, with no module
for either.

go.mod's `toolchain` line is the Go that CI and a release build with,
and `examples/go/everything.hcl` pins the one its actions fetch. A new
Go release moves both, and `make check` fails while they differ:

```
go get toolchain@go1.27.6
# version = "1.27.6" in examples/go/everything.hcl, then:
bin/everything -w examples/go lock -upgrade
```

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
internal/rpc       gRPC over net/http: framing, status, TLS
internal/auth      who may call a server: its token, users, certificates
internal/zstd      zstd, for compressed blobs: Go's decoder and an encoder
internal/remote    the client of a remote server
internal/server    serve: the store, the action cache, the queue of actions
internal/worker    worker: runs the actions a server hands out
interop            its own module: the check against grpc-go
```

The server tests start a server, a client and a worker in one process,
and skip where the sandbox or a listening socket isn't allowed.
`EVERYTHING_REQUIRE_SANDBOX=1 make check` fails instead of skipping.
`make interop` checks the wire against grpc-go and the stubs generated
from the API's `.proto` files: their client against `serve` with a
worker, `build` against their server, both over TLS, and with users and
client certificates. `interop/` is a
module of its own, so neither becomes a dependency, and it isn't part of
`make check`: run it after a change to `internal/rpc`, `internal/reapi`
or what the server and the client say to each other.

Build files are data: a new function goes in `internal/build/eval.go`'s
`funcs` and in [build-files.md](build-files.md).
