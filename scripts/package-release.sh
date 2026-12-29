#!/bin/bash
# Build from exactly the committed tree. This never tags or uploads anything.
set -euo pipefail
umask 022
cd "$(dirname "$0")/.."
test -z "$(git status --porcelain)" || { echo "Expected a clean tree" >&2; exit 1; }
dest=${ATOMOS_RELEASE_DIR:?set ATOMOS_RELEASE_DIR to an output directory outside the checkout}
mkdir -p "$dest"
dest=$(cd "$dest" && pwd -P)
case "$dest/" in "$(pwd -P)/"*) echo "Choose an external directory" >&2; exit 1;; esac
sha=$(git rev-parse HEAD)
version=${ATOMOS_VERSION:-v3-dev-${sha:0:12}}
if [[ "$version" != "v3-dev-${sha:0:12}" ]]; then
  [[ "$version" =~ ^v3\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]] || exit 1
  test "$(git rev-parse --verify "refs/tags/$version^{commit}")" = "$sha"
fi
name=go-atomos-$version
out=$dest/$name
test ! -e "$out" || { echo "Output already exists" >&2; exit 1; }
work=$(mktemp -d "$dest/.build.XXXXXXXX")
trap 'rm -rf "$work"' EXIT
mkdir -p "$work/out" "$work/src" "$work/$name/bin"
git archive --prefix="$name/" "$sha" | gzip -n > "$work/out/$name-source.tar.gz"
tar -xzf "$work/out/$name-source.tar.gz" --strip-components=1 -C "$work/src"
epoch=$(git show -s --format=%ct "$sha")
(
 cd "$work/src"
 export GOOS=linux GOARCH=amd64 CGO_ENABLED=0 GOWORK=off GOFLAGS="-trimpath -buildvcs=false -mod=readonly"
 pkg=$work/$name
 go build -o "$pkg/bin/" ./cmd/atomosctl ./cmd/atomos-vet ./protoc-gen-go-atomos
 (cd supervisor && go build -o "$pkg/bin/atomos-supervisor" .)
 go mod verify
 (cd supervisor && go mod verify)
 cp -R LICENSE README.md CHANGELOG.md docs conformance atomos.proto "$pkg/"
 printf '%s\n%s\n' "$version" "$sha" > "$pkg/VERSION"
 go version > "$pkg/TOOLCHAIN"
 for file in atomosctl atomos-vet protoc-gen-go-atomos atomos-supervisor; do
   test -x "$pkg/bin/$file"
   (cd "$pkg" && go version -m "bin/$file") >> "$pkg/BUILDINFO.txt"
 done
 python3 -B scripts/release_notices.py "$pkg"
)
(
 cd "$work"
 tar --sort=name --owner=0 --group=0 --numeric-owner --mtime="@$epoch" -cf - "$name" | gzip -n > "out/$name-linux-amd64.tar.gz"
 cd out
 sha256sum -- *.tar.gz > SHA256SUMS
 sha256sum --check SHA256SUMS
)
test "$(git rev-parse HEAD)" = "$sha"
mv -T "$work/out" "$out"
echo "$out"
