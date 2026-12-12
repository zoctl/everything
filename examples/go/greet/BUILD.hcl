go_library "greet" {
  srcs = [
    "greet.go",
    "greeting.txt",
  ]
  deps = ["//:go_mod"]
}

go_test "greet_test" {
  srcs = concat(["greet_test.go"], glob(["testdata/**"]))
  deps = [
    ":greet",
    "//:go_mod",
  ]
}
