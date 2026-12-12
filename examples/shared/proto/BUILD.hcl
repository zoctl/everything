genrule "api" {
  srcs = ["api.proto"]
  outs = ["api.pb.go"]
  cmd  = "protoc --go_out=. $SRCS"
}
