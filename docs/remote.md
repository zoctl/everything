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

A build whose actions all run on workers needs no sandbox on the machine
it starts on, and unpacks no toolchain but go, and that only to get Go
modules the server doesn't have yet (below). Two kinds of target stay
here: one tagged `local`, and one with no `cmd`, which runs nothing.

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
the server, not the other way round, so it can sit behind NAT.

Go modules come from the server too. Before the first action with a
`go.mod` goes to a worker, the build asks the server for the modules of
that `go.mod` and its `go.sum`. When it has none, the build downloads
them here, as a local build does, and leaves each module's `.info`,
`.mod` and `.zip` on the server. The worker runs `go mod download` from
those files, with no network and no checksum database, and `go` checks
them against `go.sum` as it checks what a proxy sends. So a worker needs
no way out, and a private module needs its credentials on the machine
that builds, not on every worker.

The modules are a result in the action cache that no action made, under
a key made of the `go.mod`, the `go.sum` and the go toolchain. Each
instance name has its own, and leaving them takes the `write` role, as
any result does. The build needs go for its own machine only when the
server doesn't have them, and when it can't get them (no network here,
say) it warns once and goes on. A worker that finds none, or finds
files that aren't what `go.sum` says, runs `go mod download` with its
own network and `GOPROXY` instead, and says so in its log.

A toolchain with an `install` is installed on the worker, from the
archive, the first time. A system toolchain is the worker's own tools,
and a build file a client sends doesn't get to pick which of the
worker's files those are: `-system` lists the paths, comma separated,
that a system toolchain's `path` and `read` may name (each, or anything
under it), and `-user-temp` allows `user_temp`. Without `-system` an
action using one is refused. The worker runs the toolchain's `probe`
(at most once a minute) and refuses an action whose key says another version than it printed,
so a build whose machine has another Xcode than the worker fails
rather than caching one's results as the other's: give the block a
`version` both have to match.

```
everything worker -system /Applications/Xcode.app,/Library/Preferences/com.apple.dt.Xcode.plist -user-temp grpc://server:8980
```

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
  cert       = "~/.config/everything/me.pem"     # for a server that wants one
  key        = "~/.config/everything/me.key"
}
```

`cache` or `exec` is `grpc://host:port` or, with TLS, `grpcs://host:port`.
The files are absolute, relative to the repo, or under the home
directory with `~/`. Only the main repo's block counts.

## Tokens and TLS

A build or a worker says who it is with a token, a certificate, or
both.

```
EVERYTHING_REMOTE_TOKEN        the token
EVERYTHING_REMOTE_TOKEN_FILE   a file holding it
EVERYTHING_REMOTE_CA           PEM certificates to trust for grpcs
EVERYTHING_REMOTE_CERT, _KEY   a certificate and its key, for a server
                               that wants one
```

`serve` and `worker` also take `-token-file`, and `worker` takes `-ca`,
`-cert` and `-key`. A flag beats the environment, which beats the
block.

`serve` listens on `127.0.0.1:8980` by default, and refuses another
address when it would ask callers for nothing, unless `-open` says the
network is trusted. `grpc://` sends tokens and everything else in the
clear: beyond one machine or a private network, serve TLS with
`-tls-cert` and `-tls-key` and use `grpcs://`. A certificate the system
doesn't trust goes in `ca`.

### One token

```
everything serve -listen :8980 -token-file /etc/everything/token \
  -tls-cert cert.pem -tls-key key.pem
```

Every build and every worker brings the same token, from
`$EVERYTHING_REMOTE_TOKEN` or `-token-file`. Whoever has it can fill the
cache with any result and run any command on the workers, as the user
each worker runs as. Changing it means handing the new one to everyone.

### Users

`-users` names a file with a line for each user: a name, roles, and what
proves it's them.

```
alice   write         sha256:8f0e...   # her laptop
ci      read          sha256:41c7...
worker1 worker        sha256:d2a9...
build1  write,worker  cert
```

| Role | What it may do |
| --- | --- |
| `read` | Fetch blobs and results. Every user has it. |
| `write` | Also send blobs, store results and run actions: a build. |
| `worker` | Take actions to run and send back what they made. |

A build with a `read` token gets what's cached and keeps what it runs to
itself, without a warning: the server tells it so. Give CI on pull
requests that one, so a branch can't put a result in everyone's cache.
A worker sees the inputs of every action it's handed, and nothing checks
what it sends back: `worker` is for machines you run.

`everything token` makes a token and its line:

```
$ everything token -users /etc/everything/users -role read ci
3c9a52...                       the token, for ci to keep
everything: added ci to /etc/everything/users
```

The file holds the SHA-256 of each token, not the token: reading it
lets nobody in. A token is 32 random bytes, which is why a plain hash is
enough; don't put the hash of a password there. Without `-users` the
line is printed instead, for whoever keeps the file. `serve` reads the
file again within a second of a change, so taking a line out locks its
token out and a new line works at once, with no restart. A name can have
two lines while its token changes. A file that stops parsing leaves the
users as they were and says so in the log.

`-token-file` beside `-users` still lets its token do everything.

### Client certificates

```
everything serve -listen :8980 -users /etc/everything/users \
  -tls-cert cert.pem -tls-key key.pem -tls-client-ca clients.pem
everything worker -cert build1.pem -key build1.key grpcs://build.example.com:8980
```

With `-tls-client-ca`, a connection has to bring a certificate one of
that file's authorities signed, or it's dropped before any call. What
the certificate then allows:

| Beside it | A certificate gets |
| --- | --- |
| nothing | Everything: the authority decides who's in. |
| `-token-file` | Nothing alone. The call brings the token too. |
| `-users` | The roles of the `cert` line whose name is its common name, or those of the token the call brings. |

A certificate that's no user's and brings no token is refused, so an
authority that signs other things doesn't let them all in.

## The server's store

`serve` keeps blobs and results in `-dir`, by default
`everything-server` in the user cache directory, laid out like a build's
cache and trimmed the same way ([cache.md](cache.md)): hourly, to
`-size` (10G by default) and `-age` (30d). A worker's `-dir`, by default
`everything-worker`, holds its copy of the inputs, its unpacked
toolchains and its module cache, with the same two limits. Neither is
the build cache, so one machine can be all three, and neither reads a
workspace's `cache` block: their limits are the flags, else
`$EVERYTHING_CACHE_SIZE` and `$EVERYTHING_CACHE_AGE`.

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
  `.everything/out`. Nothing goes under a link: an input, a working
  directory or an output below one of the root's symlinks fails the
  action, and so does an output the command left under a link of its
  own that leads out of the root. What a command left running is
  killed when it exits, before its outputs are read.
- Trees of 4,194,304 entries at most, with names that are one path
  element each and no name twice in a directory: an output directory
  no more than 1000 directories deep, an input root 200. A tree from a
  cache that's anything else is refused before a file of it is
  written.

Against another server, `-remote-cache` needs nothing beyond the API.
`-remote-exec` needs workers that understand how an action names its
toolchains, which are platform properties only `everything worker`
reads:

```
toolchains          go,protoc           the order they go on PATH
toolchain:go        the archive's sha256, strip, path, caches and install
toolchain:xcode     system: and what a system toolchain's block and probe say, as JSON
network             true for a target tagged requires-network
```

`serve` hands actions to its workers over a stream of its own,
`/everything.Workers/Work`, which isn't part of the API. A job on it
names the action's instance, which is where the worker looks for the Go
modules.

A call that isn't let in ends `UNAUTHENTICATED`, whatever it asked for,
and one whose user lacks the role `PERMISSION_DENIED`. `GetCapabilities`
answers for the caller: no `exec_enabled` and no action cache updates
for a user without `write`.
