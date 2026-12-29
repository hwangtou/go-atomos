#!/bin/sh
set -eu
cd "$(dirname "$0")/.."
export GOWORK=off
python3 -c 'import sqlite3'
go test -race -short -count=1 -timeout=6m -tags 'integration release performance rc2' \
  -run '^Test(RC2QuorumLoss|RC2DisasterRecovery|RC2Concurrency|RC2Endurance|RC2GCOverlap|RC2CPUAccounting|BetaTCPPartition)$' -v .
# Embedded etcd exposes process-global metrics. Always measure a fresh
# server in its own process after the multi-voter and restore fixtures.
go test -race -short -count=1 -timeout=90s -tags 'integration release performance rc2' \
  -run '^TestReleaseLoad$' -v .
