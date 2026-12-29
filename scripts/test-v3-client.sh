#!/bin/sh
# Exercise the consumer module boundary without relying on an unpublished tag.
set -eu
cd "$(dirname "$0")/.."
root=$PWD
client=$(mktemp -d)
trap 'rm -rf "$client"' EXIT
export GOWORK=off
go build -o "$client/protoc-gen-go-atomos" ./protoc-gen-go-atomos
export PATH="$client:$PATH"
cd "$client"
# TMPDIR can live inside another checkout. The scratch consumer has no
# history of its own and must not inherit the enclosing workspace revision.
export GOFLAGS="${GOFLAGS:-} -buildvcs=false"
go mod init example.org/client
go mod edit -require=github.com/hwangtou/go-atomos/v3@v3.0.0-beta.0 \
  -replace=github.com/hwangtou/go-atomos/v3="$root"
mkdir api
example=$root/examples/hello_world
for src in api/hello.proto main.go greeter.go manager.go hello_test.go; do
  sed 's|github.com/hwangtou/go-atomos/v3/examples/hello_world/api|example.org/client/api|g' \
    "$example/$src" > "$src"
done
(cd api && protoc -I. -I"$root" --go_out=paths=source_relative:. \
  --go-atomos_out=paths=source_relative:. hello.proto)
go list -deps -test -mod=mod ./... >/dev/null
go build -mod=readonly ./...
go test -count=1 -mod=readonly ./...
