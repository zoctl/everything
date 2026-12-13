# Security

Report a hole privately: on GitHub, this repository's Security tab, then
"Report a vulnerability". Not in a public issue.

You get an answer within a week, and a fix or the reason there won't be
one before anything is made public. Only the latest release is fixed.

## What isn't a hole

- A build file is code. `build` and `test` run each target's `cmd` as
  you: build only repos you trust. The sandbox keeps actions hermetic;
  it isn't there to hold a stranger's code. On macOS it's `sandbox-exec`
  refusing a list of paths, the host's `/tmp` is shared, a target tagged
  `requires-network` gets the network, and `-sandbox=false` turns it off
  ([docs/actions.md](docs/actions.md)). A system toolchain in the
  workspace's `everything.hcl` opens the host paths it names to its
  actions; on a worker only those under `-system`.
- Before actions run, everything downloads what the workspace names:
  toolchain archives, and Go modules with the host's `GOPROXY`. go checks
  the modules against `go.sum`. A toolchain sum the lock took from a
  download is only as good as that download; a `sha256` in the block
  checks it against the publisher's instead
  ([docs/toolchains.md](docs/toolchains.md)).
- The cache is trusted. Whoever can write to it decides what a build
  gets from it ([docs/cache.md](docs/cache.md)).
- A remote server is trusted the same way, and so is everyone who can
  write to it: the holder of its token, or a user with the `write`
  role. They can put any result in its cache and run any command on its
  workers. A `read` user can't, and a `worker` user sees every action's
  inputs and decides what it made. Without TLS tokens cross the network
  in the clear. `serve` that asks callers for nothing on an address
  other machines reach takes `-open` to start
  ([docs/remote.md](docs/remote.md)).
- A workspace's `remote` block is part of its build files: it names the
  server a build sends its sources, its results and your token to, and
  a `token_file` there is read and sent, a `cert` and `key` used. Build
  only repos you trust.
