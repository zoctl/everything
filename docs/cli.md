# Commands

```
everything targets [-o label|kind|json] [-kind k,...] [patterns]
everything deps    [-o label|kind|json] [-depth n] patterns
everything rdeps   [-o label|kind|json] [-depth n] patterns
everything path    from to
everything graph   [-o dot|json] [patterns]
everything gen     [-check] [dirs]
everything fmt     [-check] [paths]
everything repo    [add name path|url [-rev r]]
everything fetch   [-sandbox=false] patterns
everything build   [-j n] [-k] [-sandbox=false] [-remote-cache url] [-remote-exec url] patterns
everything test    [-j n] [-k] [-sandbox=false] [-remote-cache url] [-remote-exec url] patterns
everything clean   [-cache]
everything gc      [-size n] [-age d] [-n] [-v]
everything init    [dir]
everything lock    [-upgrade]
everything serve   [-listen addr] [-dir dir] [-token-file file] [-users file] [-tls-cert file -tls-key file [-tls-client-ca file]]
everything worker  [-j n] [-platform k=v,...] [-system paths] [-user-temp] [-token-file file] [-ca file] [-cert file -key file] grpc://host:port
everything token   [-role roles] [-users file] name
```

`deps` lists what the targets need, directly or not; `rdeps` what needs
them, across the workspace; `-depth 1` stops at direct ones. `path`
prints a shortest dependency chain. `graph` prints the targets and
everything they depend on, as Graphviz (`| dot -Tsvg`) or JSON with
each edge's kind (`dep`, `src` or `tool`). `targets -o json` prints
targets with their files, refs, command and the line that defines them.
`fetch` gets what the targets' actions need from the network, as
`build` would first, and prints each toolchain's directory, or what a
system one's probe printed. `init`
writes an `everything.hcl` as a new repo gets one. `lock` picks what
every toolchain needs into `everything.hcl.lock` and prints their
versions ([toolchains.md](toolchains.md)). `fmt` formats `everything.hcl` and `BUILD.hcl`
files as HCL's own formatter does, the main repo's without paths, and
prints the ones it changes; `-check` changes nothing and exits 1 if any
would. `repo` lists the workspace's repos and `repo add` adds one
([workspace.md](workspace.md)). `build`, `test` and `clean`
are in [actions.md](actions.md), `gen` in [go.md](go.md), `gc` in
[cache.md](cache.md). `serve` is a remote cache and hands actions to the
machines running `worker`, and `token` makes a user of one a token;
they, and the `-remote` flags, are in [remote.md](remote.md). Patterns are in [workspace.md](workspace.md).

Every command loads the whole workspace first, and stops on any error:
an unknown kind, a missing file, a dangling label or a cycle, each
printed with its line.

`-w dir` picks the workspace (also `$EVERYTHING_WORKSPACE`), otherwise
it's the nearest `everything.hcl` at or above the working directory, or
without one the Git repository's root, which gets one.
`-C dir` runs as if started there.

The cache and the remote server come from flags, else the environment,
else the workspace's `everything.hcl`: [workspace.md](workspace.md) has
which variable is which argument.
