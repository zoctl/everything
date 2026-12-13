# BUILD.hcl

```hcl
locals {
  go = glob(["*.go"], ["*_test.go"])
}

go_binary "server" {
  srcs = concat(local.go, ["version.txt", "@shared//proto:api"])
  deps = ["//app/store"]
  outs = ["server"]
}

genrule "version" {
  outs = ["version.txt"]
  cmd  = "git describe --always > $OUT"
}

test "server_test" {
  srcs = glob(["*_test.go"])
  deps = [":server"]
  cmd  = "go test ."
}
```

Each block is a target: its kind, then its name. The built-in kinds are
`genrule` (needs `cmd`, and `outs` or `out_dirs`), `test` (needs `cmd`), `group`
(only `srcs`, `deps` and `tags`), and `go_module`, `go_library`,
`go_binary`, `go_test` and `proto_library`, which are usually inferred
([go.md](go.md)).
A `rule` block in `everything.hcl` ([workspace.md](workspace.md)) can
give the Go kinds defaults; every other kind comes from one.

A target takes `srcs`, `deps`, `outs`, `out_dirs`, `tools`,
`toolchains`, `cmd`, `env`, `tags` and `platform`. In `srcs`, a label is another target whose outs are
inputs, or a file elsewhere in the repo when no target has that name
(`//deploy:agent.yaml` is `deploy/agent.yaml`), or with `*`, `?` or `[`
in its name, the files there that match (`//spec:*.go`). A file another
target in the package makes refers to that target, and anything else has
to be a file in the package. `deps` are targets this one needs, `tools`
are targets whose outs run during `cmd`, `toolchains` names `toolchain`
blocks whose tools it runs ([toolchains.md](toolchains.md)).

`outs` are the files `cmd` makes. `out_dirs` are directories it makes,
for a tool that decides the file names itself (a site generator, a
code generator, `npm install`): whatever files it leaves there are the
target's, and a target using it gets the whole directory. Nothing else
can make a file inside one, and a `srcs` entry naming a file in one
refers to its target.

```hcl
genrule "site" {
  srcs     = glob(["content/**"])
  out_dirs = ["public"]
  cmd      = "hugo -d $OUT_DIR"
}
```

`platform` is what the action needs of the machine running it, as
Remote Execution API platform properties. `OSFamily` (`linux`, `macos`,
...) and `ISA` (`x86-64`, `arm-a64`, ...) default to this machine's, so
a target only names them to run somewhere else; any other property is
kept for a remote worker to match ([remote.md](remote.md)). A
`rule` block's `platform` is merged with the target's, the target's
properties winning.

```hcl
genrule "image" {
  srcs     = ["Dockerfile"]
  outs     = ["image.tar"]
  cmd      = "build-image > $OUT"
  platform = { OSFamily = "linux", ISA = "x86-64", pool = "docker" }
}
```

The Go kinds have a `cmd` of their own, run with the `go` toolchain:
`go_library` runs `go build .`, `go_binary` runs `go build -trimpath
-o "$OUT" .` with `outs` defaulting to its name, and `go_test` runs `go
test .`. A target or a `rule` block can set another.

## Expressions

Expressions can use `local.*`, `name` (the target's), `package`,
`repo`, `glob(include, exclude...)` and `concat`, `distinct`, `format`,
`join`, `length`, `lower`, `replace`, `sort`, `split` and `upper`.
`glob` stays inside the package, and one matching nothing is an error.
There are no user functions and nothing else reads files at load time.
