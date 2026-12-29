#!/bin/sh
# Test separate processes against immutable source revisions. No remote writes.
set -eu
cd "$(dirname "$0")/.."
beta=bc19f897565e9571c1360973e51270a8d2d9f834
legacy=908335fa30efb47cc799f47e380e7c305d87e3c5
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
export GOWORK=off GOFLAGS=-buildvcs=false
for revision in "$beta" "$legacy"; do
  git cat-file -e "$revision^{commit}" || {
    echo "Missing $revision. Fetch the full v3 history." >&2
    exit 1
  }
  mkdir "$tmp/$revision"
  git archive --format=tar -o "$tmp/src.tar" "$revision"
  tar -xf "$tmp/src.tar" -C "$tmp/$revision"
done
cp rc_node_test.go "$tmp/$beta/"
cp testdata/release/legacy_test.go "$tmp/$legacy/"
(cd "$tmp/$legacy" && go test -mod=readonly -c -o "$tmp/legacy" .)
(cd "$tmp/$beta" && go test -mod=readonly -tags 'integration release' -c -o "$tmp/beta" .)
go build -mod=readonly -o "$tmp/atomosctl" ./cmd/atomosctl
echo "Beta $beta, legacy $legacy, candidate $(git rev-parse HEAD)"
ATOMOS_REHEARSAL="$tmp" go test -race -count=1 -tags 'integration release' -timeout 180s -v . -run '^TestRelease(Rolling|Cutover)$'
