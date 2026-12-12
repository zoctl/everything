# The workspace root: the main repo is this directory, and shared is
# another repo with its own labels, @shared//pkg:name.

ignore = ["node_modules"]

repo "shared" {
  path = "../shared"
}

# A kind of target. What a target leaves out comes from here.
rule "go_binary" {
  cmd   = "go build -o $OUT ."
  tools = ["//tools:go"]
  env   = { CGO_ENABLED = "0" }
}

rule "go_test" {
  test  = true
  cmd   = "go test ."
  tools = ["//tools:go"]
}
