#!/bin/sh
# Exercise the consumer module boundary without relying on an unpublished tag.
set -eu
cd "$(dirname "$0")/.."
root=$PWD
client=$(mktemp -d)
trap 'rm -rf "$client"' EXIT
export GOWORK=off
module=github.com/hwangtou/go-atomos/v3
export PATH="$client:$PATH"
# TMPDIR may be inside another repository. The client has no VCS metadata.
export GOFLAGS="${GOFLAGS:-} -buildvcs=false"
case "$#" in
  0)
    go build -o "$client/protoc-gen-go-atomos" ./protoc-gen-go-atomos
    cd "$client"
    go mod init example.org/client
    go mod edit -require="$module@v3.0.0-beta.0" -replace="$module=$root"
    ;;
  1)
    # Resolve the immutable published revision and use its own proto,
    # generator and consumer source. Never read from the source checkout.
    mkdir "$client/consumer"
    cd "$client/consumer"
    export GOMODCACHE="$client/modules" GOBIN="$client"
    export GOFLAGS="-buildvcs=false -modcacherw"
    go mod init example.org/client
    # An untagged push can take time to reach the public proxy.
    for delay in 2 5 10 20 0; do
      if version=$(go list -m -f '{{.Version}}' "$module@$1"); then break; fi
      test "$delay" -gt 0 || exit 1
      sleep "$delay"
    done
    go mod edit -require="$module@$version"
    go mod download "$module"
    root=$(go list -m -f '{{if not .Replace}}{{.Dir}}{{end}}' "$module")
    test -n "$root" && test -f "$root/atomos.proto" || exit 1
    go install -mod=mod "$module/protoc-gen-go-atomos"
    go install google.golang.org/protobuf/cmd/protoc-gen-go@v1.36.10
    echo "Published module $module@$version"
    ;;
  *) echo 'Usage: test-v3-client.sh [published-revision]' >&2; exit 2 ;;
esac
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
if [ "$#" -eq 1 ]; then
  test "$(go list -m -f '{{if not .Replace}}{{.Version}}{{end}}' "$module")" = "$version"
  go mod verify
fi
