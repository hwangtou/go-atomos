#!/bin/sh
# Exercise only committed source. Start with an empty home, module and build
# caches, plus an empty binary directory. Keep the operator's toolchain intact.
set -eu
cd "$(dirname "$0")/.."
test -z "$(git status --porcelain --untracked-files=no)" || {
  echo "Commit tracked changes before testing the release archive" >&2
  exit 1
}
root=$(mktemp -d)
trap 'rm -rf "$root"' EXIT
git archive --format=tar -o "$root/src.tar" HEAD
git rev-parse HEAD
mkdir "$root/source" "$root/home" "$root/bin"
tar -xf "$root/src.tar" -C "$root/source"
cd "$root/source"
export HOME="$root/home" GOPATH="$root/go" GOMODCACHE="$root/modules"
export GOCACHE="$root/build" GOBIN="$root/bin" GOWORK=off GOENV=off
# Allow cleanup of the downloaded module tree without elevated privileges.
export GOFLAGS="-modcacherw -buildvcs=false"
export PATH="$GOBIN:$PATH"
go version
protoc --version
go install -mod=readonly ./cmd/atomosctl ./cmd/atomos-vet ./protoc-gen-go-atomos google.golang.org/protobuf/cmd/protoc-gen-go
go build -mod=readonly ./...
go mod verify
(cd supervisor && go build -mod=readonly -o "$GOBIN/atomos-supervisor" . && go mod verify)
for name in atomosctl atomos-vet protoc-gen-go-atomos protoc-gen-go atomos-supervisor; do
  test -x "$GOBIN/$name"
  go version "$GOBIN/$name"
done
# Generate a new consumer in another directory, build and exercise the API.
sh scripts/test-v3-client.sh
echo "PASS clean installation and external Greeter"
