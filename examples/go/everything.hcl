# A Go module with no BUILD.hcl: its targets are inferred from go.mod
# and the Go files.

# The Go its actions build with, from go.dev, whatever the machine has.
# Its sums are in everything.hcl.lock.
toolchain "go" {
  version = "1.26.12"
}
