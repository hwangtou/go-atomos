#!/bin/sh
# Generate with the plugin built from this exact runtime checkout.
set -eu
cd "$(dirname "$0")"
out=$(mktemp -d)
trap 'rm -rf "$out"' EXIT
test "$(protoc-gen-go --version)" = "protoc-gen-go v1.36.10" || {
  echo 'Install google.golang.org/protobuf/cmd/protoc-gen-go@v1.36.10' >&2
  exit 1
}
test "$(protoc-gen-go-grpc --version)" = "protoc-gen-go-grpc 1.4.0" || {
  echo 'Install google.golang.org/grpc/cmd/protoc-gen-go-grpc@v1.4.0' >&2
  exit 1
}
protoc -I. --go_out=. --go_opt=paths=source_relative atomos.proto wait_probe.proto call_control.proto worker/v1/worker.proto
protoc -I. --go-grpc_out=paths=source_relative:. call_control.proto worker/v1/worker.proto
go build -o "$out/protoc-gen-go-atomos" ./protoc-gen-go-atomos
export PATH="$out:$PATH"
fixture='Mfor_test.proto=github.com/hwangtou/go-atomos/v3;atomos'
protoc -I. --go_out="$out" --go_opt=paths=source_relative --go_opt="$fixture" \
  --go-atomos_out="$out" --go-atomos_opt=paths=source_relative --go-atomos_opt="$fixture" for_test.proto
cp "$out/for_test.pb.go" for_test_pb_test.go
cp "$out/for_test_atomos.pb.go" for_test_atomos_pb_test.go
sh examples/hello_world/api/gen.sh
go test ./protoc-gen-go-atomos -run TestGolden -update
