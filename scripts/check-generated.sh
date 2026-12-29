#!/bin/sh
# Regenerate in an isolated tree so a failing comparison never edits the checkout.
set -eu
cd "$(dirname "$0")/.."
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
git archive --format=tar -o "$tmp/src.tar" HEAD
tar -xf "$tmp/src.tar" -C "$tmp"
(cd "$tmp" && GOWORK=off GOFLAGS=-buildvcs=false make generate)
git ls-files '*.pb.go' '*pb_test.go' '*.golden' > "$tmp/paths"
while IFS= read -r path; do
  cmp "$tmp/$path" "$path"
done < "$tmp/paths"
go test ./protoc-gen-go-atomos -count=1 -run '^TestGolden$' -v > "$tmp/test"
cat "$tmp/test"
grep -q -- '--- PASS: TestGolden' "$tmp/test"
