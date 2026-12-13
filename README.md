# everything

A monorepo build tool in the spirit of Bazel, with the parts most repos
use: every target and its dependencies as one graph you can query, and
builds and tests cached by their inputs. Build files are HCL, read as
data: no Starlark and no user code at load time. A workspace is one repo
or several, each with its own labels.

Go code needs no build files: everything works out its targets from
`go.mod` and the Go files. Actions run in an OS sandbox with only their
inputs and declared toolchains. `everything serve` is a cache machines
share and hands actions to workers, over Bazel's Remote Execution API.

## Install

From a release (linux and darwin, amd64 and arm64), checked against its
`checksums.txt`, into `~/.local/bin` or `EVERYTHING_INSTALL_DIR`:

```
gh api repos/zoctl/everything/contents/install.sh -H 'Accept: application/vnd.github.raw' > install.sh
sh install.sh                          # the latest
EVERYTHING_VERSION=v0.1.0 sh install.sh
```

The repository is private for now, so the script downloads with `gh`
signed in to an account that can read it. From a checkout, `make
install`.

## A first build

```
cd repo
everything targets    # what it found
everything test //...
```

The first command in a Git repository writes an `everything.hcl` at its
root, with the newest Go when there's Go code and its sums in
`everything.hcl.lock`. Keep both in version control. Outputs go to
`.everything/out/`, which ignores itself in Git.

## Docs

| Doc | What's in it |
| --- | --- |
| [docs/workspace.md](docs/workspace.md) | repos and packages, `everything.hcl`, `required_version`, the environment, labels and patterns |
| [docs/build-files.md](docs/build-files.md) | `BUILD.hcl`: kinds, attributes, `srcs` labels, functions |
| [docs/go.md](docs/go.md) | Go and proto targets worked out from the code, the `gen` block, and `gen` to write them down |
| [docs/toolchains.md](docs/toolchains.md) | `toolchain` blocks, Go from go.dev, cgo with a C toolchain, `everything.hcl.lock` |
| [docs/actions.md](docs/actions.md) | `build` and `test`: what an action sees, the sandbox, keys and outputs |
| [docs/cache.md](docs/cache.md) | what the cache holds, its limits and `gc` |
| [docs/remote.md](docs/remote.md) | a cache shared between machines and actions run on workers: `serve`, `worker`, `-remote-cache`, `-remote-exec` |
| [docs/cli.md](docs/cli.md) | every command and flag |
| [docs/development.md](docs/development.md) | building, checking and releasing everything, and where the code is |

`examples/` has a workspace of two repos (`monorepo` and `shared`) and a
Go module with no `BUILD.hcl` (`go`).

## Security

Report a hole privately, as `SECURITY.md` says. A build file is code:
build only repos you trust.

## License

Apache License 2.0 (`LICENSE`), Copyright 2026 Zoxobit LLC. `NOTICE` lists
what's included from others. Contributions are welcome, under the same
license (its section 5).
