locals {
  go = glob(["*.go"], ["*_test.go"])
}

go_binary "server" {
  srcs = concat(local.go, ["version.txt"])
  deps = ["//app/store", "@shared//proto:api"]
  outs = ["server"]
}

go_test "server_test" {
  srcs = glob(["*_test.go"])
  deps = [":server"]
}

genrule "version" {
  outs = ["version.txt"]
  cmd  = "git describe --always > $OUT"
}
