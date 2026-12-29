#!/bin/sh
set -eu
cd "$(dirname "$0")/.."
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
python3 -c 'import sqlite3'
go test -race -short -count=1 -timeout=6m -tags 'integration release performance rc2' \
  -run '^Test(RC2QuorumLoss|RC2DisasterRecovery|RC2Concurrency|RC2Endurance|RC2GCOverlap|RC2CPUAccounting|BetaTCPPartition)$' -v .
# Embedded etcd exposes process-global metrics. Always measure a fresh
# server in its own process after the multi-voter and restore fixtures.
go test -race -short -count=1 -timeout=90s -tags 'integration release performance rc2' \
  -run '^TestReleaseLoad$' -v .
