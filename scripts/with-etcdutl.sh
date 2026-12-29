#!/bin/sh
set -eu
export GOWORK=off
# Keep the etcd restore tool out of the runtime dependency graph.
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
if ! command -v etcdutl >/dev/null 2>&1; then
  (cd "$work"
   go mod init example.org/restore
   go mod edit -require=go.etcd.io/etcd/etcdutl/v3@v3.6.18
   go build -mod=mod -o etcdutl go.etcd.io/etcd/etcdutl/v3)
  export PATH="$work:$PATH"
fi
version=$(etcdutl version)
printf '%s\n' "$version"
printf '%s\n' "$version" | grep -qx 'etcdutl version: 3.6.18'
"$@"
