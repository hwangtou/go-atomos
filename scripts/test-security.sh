#!/bin/sh
# Audit the checked out module graphs. Use a temporary scanner without
# introducing tool dependencies into the runtime or supervisor module.
set -eu
cd "$(dirname "$0")/.."
export GOWORK=off
scanner=$(mktemp -d)
trap 'rm -rf "$scanner"' EXIT
GOBIN="$scanner" go install golang.org/x/vuln/cmd/govulncheck@v1.11.0
"$scanner/govulncheck" -version
go mod verify
"$scanner/govulncheck" -test -tags integration,release,rc2,rc3,performance,beta,browser,interop ./...
(cd supervisor && go mod verify && "$scanner/govulncheck" -test ./...)
go test -race -count=1 -timeout=3m -tags 'integration release rc3' -run '^Test(RC3ClientCARotation|RC3ManagerRotation|RuntimeManager|ClusterRPCRejects|DebugServer)' .
