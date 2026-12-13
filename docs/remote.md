# Remote cache and execution

One machine's results can serve the rest, and actions can run somewhere
other than where the build was started. Both go through a server
speaking Bazel's Remote Execution API v2, which `everything serve` is.

```
everything serve                                  # on the server
everything worker grpc://server:8980              # on each machine that runs actions
everything build -remote-cache grpc://server:8980 //...
everything build -remote-exec  grpc://server:8980 //...
```

## A shared cache

With a remote cache, an action whose result isn't in the local cache is
looked up on the server before it runs. A hit brings its outs down and
into the local cache; a miss runs the action here and adds what it made
to the server, for the next machine. The key is the same one the local
cache uses ([actions.md](actions.md)), so two machines share a result
only when their inputs, command, env, platform and toolchain archives
are the same.

```
PASS   //greet:greet_test (remote cache)
everything: 2 actions: 0 ran, 2 cached; 1 test: 1 passed; 3 remote
```

The count after the last `;` is how many actions the server ran or had
the result of.

With a server, toolchains are unpacked and Go modules downloaded when
the first action runs here, not before. A build the cache has all of
fetches nothing, which is most of what a clean CI machine saves.

Results made without the sandbox aren't added, as they aren't cached
here. `-remote-upload=false`, or `upload = false` in the block, reads
the cache and adds nothing: for a laptop reading what CI writes. A cache
that can't be reached, or refuses the token, is a warning and the build
goes on without it.

## Running actions on workers

With `-remote-exec` the actions run on the server's workers. For each
one the build uploads the inputs the server lacks and the archives of
its toolchains, asks the server to run it, and downloads what it made.
A failed action's output comes back as it would from here. The server is
the cache too, so `-remote-cache` isn't needed with it, and naming two
different servers is an error.

A build whose actions all run on workers unpacks no toolchain and needs
no sandbox on the machine it starts on. Two kinds of target stay here:
one tagged `local`, and one with no `cmd`, which runs nothing.

```hcl
genrule "sign" {
  srcs = [":app"]
  outs = ["app.sig"]
  cmd  = "sign $SRCS > $OUT"
  tags = ["local"]   # the key is on this machine
}
```

A worker says what it is, `OSFamily` and `ISA` of its machine plus
whatever `-platform` adds, and an action runs only on a worker that has
every property its target's `platform` asks for
([build-files.md](build-files.md)). So a Mac can build a Linux target on
a Linux worker, and `-platform pool=big` keeps a worker for the targets
that ask for `pool = "big"`. An action no connected worker fits fails
after 30 seconds, naming the platform it wanted.

```
everything worker -j 8 -platform pool=big grpc://server:8980
```

A worker needs nothing installed but `everything`. It fetches inputs and
toolchain archives from the server, unpacks the toolchains once, and
runs each action in the same sandbox a local build uses. It connects to
the server, not the other way round, so it can sit behind NAT. Go
modules are the one thing it gets from the network itself: `go mod
download` for each `go.mod` among an action's inputs, with the worker's
`GOPROXY`, checked against `go.sum`.

`-j` is how many actions it runs at once, one per CPU by default.
`-timeout` caps how long any action runs. `-sandbox=false` runs them
without the sandbox, for a machine that has none; the server caches
nothing such a worker makes, so those actions run again every build.

When a worker goes away mid-action the server gives the action to
another, and fails it after losing three. A build that loses its
connection picks the same action up again instead of starting it over.

## Naming the server

Three places, the first that says anything wins:

```
-remote-cache url, -remote-exec url      a flag
EVERYTHING_REMOTE_CACHE, _EXEC           the environment
remote { ... }                           the main repo's everything.hcl
```

`off` in a flag or the environment means none, whatever the block says.

```hcl
remote {
  cache      = "grpcs://cache.example.com:443"
  exec       = "grpcs://cache.example.com:443"   # run actions there too
  upload     = false                             # read only
  ca         = "certs/cache.pem"
  token_file = "~/.config/everything/token"
}
```

`cache` or `exec` is `grpc://host:port` or, with TLS, `grpcs://host:port`.
`ca` and `token_file` are absolute, relative to the repo, or under the
home directory with `~/`. Only the main repo's block counts.

## Tokens and TLS

A server takes one token, and every call from a build or a worker has to
bring it.

```
EVERYTHING_REMOTE_TOKEN        the token
EVERYTHING_REMOTE_TOKEN_FILE   a file holding it
EVERYTHING_REMOTE_CA           PEM certificates to trust for grpcs
```

`serve` and `worker` also take `-token-file`, and `worker` takes `-ca`.
A flag beats the environment, which beats the block's `token_file` and
`ca`.

Whoever has the token can fill the cache with any result and run any
command on the workers, as the user each worker runs as. `serve` listens
on `127.0.0.1:8980` by default, and refuses another address without a
token unless `-open` says the network is trusted. `grpc://` sends the
token and everything else in the clear: beyond one machine or a private
network, serve TLS with `-tls-cert` and `-tls-key` and use `grpcs://`. A
certificate the system doesn't trust goes in `ca`.

```
everything serve -listen :8980 -token-file /etc/everything/token \
  -tls-cert cert.pem -tls-key key.pem
```

## The server's store

`serve` keeps blobs and results in `-dir`, by default
`everything-server` in the user cache directory, laid out like a build's
cache and trimmed the same way ([cache.md](cache.md)): hourly, to
`-size` (10G by default) and `-age` (30d). A worker's `-dir`, by default
`everything-worker`, holds its copy of the inputs, its unpacked
toolchains and its module cache, with the same two limits. Neither is
the build cache, so one machine can be all three.

A result whose outs the server has trimmed isn't returned, and the
action runs again.

## Other clients and servers

The wire is gRPC over HTTP/2 with the API's protobuf messages, written
by hand on `net/http`. `make interop` checks it both ways against
grpc-go and the stubs generated from the API's `.proto` files: their
client against `serve` with a worker, and `build -remote-cache` and
`-remote-exec` against their server. It isn't checked against Bazel,
Buildbarn or BuildBuddy.

What `serve` has of the API:

```
Capabilities            GetCapabilities
ContentAddressableStorage  FindMissingBlobs, BatchUpdateBlobs, BatchReadBlobs, GetTree
ByteStream              Read, Write, QueryWriteStatus
ActionCache             GetActionResult, UpdateActionResult
Execution               Execute, WaitExecution
```

What it takes that a build here never sends:

- Digests by SHA-256, SHA-384 or SHA-512, told apart by the request's
  digest function or the length of the hash. A blob is its bytes under
  one function: the same bytes under another are another upload. SHA-1
  and MD5 are refused, since two blobs can be made with one digest.
  Actions run with SHA-256 alone.
- Instance names. Each has an action cache of its own, so one team's
  results aren't another's, over one store of blobs. A build names its
  instance after the address: `grpcs://host:8980/team/a`.
- zstd blobs, in `compressed-blobs/zstd/` resource names and in batches.
  The store keeps blobs as they are. What goes out is compressed by
  matches alone, with no entropy coding: quick, and it saves less than
  `zstd -1`. Other compressors are refused.
- Symlinks in an input root and in what an action makes, with relative
  targets that stay inside the root. A worker makes them as links and
  reports the ones it finds as `output_symlinks` and in a directory's
  `Tree`; one to an absolute path or out of the root fails the action.
  An out that's a symlink is a link in the actions using it and in
  `.everything/out`.

Against another server, `-remote-cache` needs nothing beyond the API.
`-remote-exec` needs workers that understand how an action names its
toolchains, which are platform properties only `everything worker`
reads:

```
toolchains          go,protoc           the order they go on PATH
toolchain:go        the archive's sha256, strip, path and caches
network             true for a target tagged requires-network
```

`serve` hands actions to its workers over a stream of its own,
`/everything.Workers/Work`, which isn't part of the API.
