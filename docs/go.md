# Go

Go code needs no `BUILD.hcl`. Every time it loads, everything works out
the Go targets from `go.mod` and the Go files across every repo in the
workspace, the way Gazelle does for Bazel but without writing them
down. `examples/go` has no `BUILD.hcl` at all; `everything targets -o
kind` there shows what it sees:

```
go_module //:go_mod
go_binary //cmd/hello:hello
go_library //greet:greet
go_test //greet:greet_test
```

Each `go.mod` gets a `go_module "go_mod"` with `go.mod` and `go.sum`.
Each directory of Go files gets a `go_library` (a `go_binary` for
`package main`) named after its import path's last element, so
`//greet` means `//greet:greet`, and a `go_test` for its `_test.go`
files. `srcs` are the Go files and the files beside them that `go
build` compiles (`.s`, `.c`, `.h`, ...), plus what `//go:embed` takes,
even from below another package, and the `.go` files a target in the
package's `BUILD.hcl` has in its `outs`, there yet or not: a genrule
that writes `api.pb.go` puts it in the package. What a made file
imports can't be read, so its `deps` go in the `BUILD.hcl` too. A test also gets its `testdata/` and
the files its `_test.go` files name in a string, as in
`os.ReadFile("run.sh")` or `"fixtures/in.json"`, when they're in its
package: `go test` runs it in the package's directory.
Files behind a build constraint no build meets are left out, like
`//go:build ignore`, or `!go1.24` in a module whose `go` line is 1.24
or later; files for other platforms aren't.

`deps` are the module's `go_mod` and the packages the files import
that live in the workspace: `//pkg` in the same repo, `@repo//pkg` in
another, whichever repo's `go.mod` has the module. Everything else the
imports need (the standard library, modules from the proxy) comes
through `go_mod`. Like `go`, it skips `testdata`, `vendor` and
directories starting with `_`.

A `BUILD.hcl` then only says what the code can't. A target there with
the name and kind of an inferred one adds to it: its `srcs`, `deps` and
`tools` join the inferred ones, and its `cmd`, `outs`, `env`, `tags`
and `toolchains` replace the defaults. One of another kind takes the
name instead. A test that reads a file outside its package:

```hcl
# internal/agent/BUILD.hcl
go_test "agent_test" {
  srcs = ["//deploy:agent.yaml"]
}
```

A package with `import "C"` gets the `cc` toolchain beside `go` when
the workspace declares one ([toolchains.md](toolchains.md)).

What inference can't make sense of, like a directory with two packages,
it leaves out and prints as a warning, on every command.

It reads only the Go files that changed since the last load: what it
found in each is kept in the cache's `scan/`, with the file's size and
modification time. On Go's own source tree (6,500 Go files) that takes
a load from 0.3 s to 0.15 s.

What it costs: the graph depends on the code and on the version of
everything, and isn't in code review. `required_version` pins the
second. `infer = false` in a repo's `everything.hcl` turns inference off
there, and its targets are only those in its `BUILD.hcl` files.

## Proto

Each directory with `.proto` files gets a `proto_library` named after
it with `_proto` on the end (`//api/v1:v1_proto`, `proto` at the
repo's root): its `srcs` are the files, its `deps` the `proto_library`
of every file they import that's in the workspace. An import is looked
for from the repo's root, the way `protoc -I .` reads it, then beside
the file, then from the other repos' roots; one found nowhere, like
`google/protobuf/any.proto`, is `protoc`'s own. A `proto_library` runs
nothing: a target with it in `deps` or `srcs` gets the files, its
imports included. A `rule "proto_library"` can give it a `cmd`.

## Turning a language off

```hcl
gen {
  proto = false
}
```

A `gen` block in a repo's `everything.hcl` turns inference off for a
language, `go` or `proto`, in that repo. `everything gen` then leaves
that language's targets alone too, so the ones in `BUILD.hcl` files are
the repo's to keep. `infer = false` turns off loading them all, and
leaves `gen` to write them.

## Writing them down

A repo that infers needs none of this: its Go targets are worked out
on every load and kept nowhere, so the only `BUILD.hcl` files in it are
the ones written by hand, and `gen` leaves it alone and says so.

`everything gen` is for a repo that wants its targets in the tree, to
review them or for Bazel to read: with `infer = false` in its
`everything.hcl`, it writes what inference would find into `BUILD.hcl`
files. Comments and every other target stay. gen owns the Go and proto
targets' `srcs` and `deps`: running it again updates them, adds what's
new and drops targets whose packages are gone, and a `BUILD.hcl`
left empty goes too. A `# keep` comment above a target, or beside its
`srcs` or `deps`, keeps gen's hands off it, and one on a line of
either list keeps that element whatever gen finds:

```hcl
go_library "api" {
  srcs = ["api.go"]
  deps = [
    ":go_mod",
    "//third_party/schema", # keep
  ]
}
```

A target with more than `srcs` and `deps` (an `env`, say) is never
removed: gen says so instead. A cgo target is written with its
`toolchains`. Like a load, gen prints what's odd about the Go code.

```
everything gen               # the whole workspace
everything gen ./internal    # only BUILD.hcl files at or below it
everything gen -check        # change nothing, exit 1 if anything is stale (for CI)
```

It prints each file it writes, then loads the workspace and reports any
error, like any other command.
