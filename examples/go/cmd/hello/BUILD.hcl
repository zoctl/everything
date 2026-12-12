go_binary "hello" {
  srcs = ["main.go"]
  deps = [
    "//:go_mod",
    "//greet",
  ]
}
