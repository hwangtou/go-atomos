#!/bin/sh
# Linux release rehearsal. Only use the local checkout and temporary clusters.
set -eu
umask 077
cd "$(dirname "$0")/.."
export GOWORK=off
test -z "$(git status --porcelain)" || {
  echo "Commit or set aside local changes before checking a release" >&2
  exit 1
}
beta=bc19f897565e9571c1360973e51270a8d2d9f834
git diff --exit-code "$beta" HEAD -- conformance/v3
out=$(mktemp -d "${ATOMOS_RC_OUTPUT:-${TMPDIR:-/tmp}}/atomos-rc.XXXXXXXX")
out=$(cd "$out" && pwd)
echo "Writing evidence to $out"
git rev-parse HEAD > "$out/commit"
export ATOMOS_FAILURE_DIR="$out/seeds"
export ATOMOS_REPORT="$out/performance.json" ATOMOS_LOAD_REPORT="$out/load.json"
check() {
  name=$1
  shift
  echo "Checking $name"
  if ! "$@" > "$out/$name.log" 2>&1; then
    tail -n 40 "$out/$name.log" >&2
    exit 1
  fi
}

check install make test-install
check generate sh scripts/check-generated.sh
check build go build ./...
check vet go vet ./...
check vet-tags go vet -tags 'integration release performance rc2 rc3 beta interop browser' ./...
check analyzers make vet
check windows make cross-build
check supervisor sh -ec 'cd supervisor && go build ./... && go vet ./... && go test ./... -count=1'
check standard go test ./... -count=1 -timeout 900s
check race make test-race
check integration make test-integration
check integration-race make test-integration-race
check compatibility make beta-check
check workers make test-workers
check browser go test -tags 'integration browser' -run '^TestManagedBrowser$' -count=1 -v .
check transitions make test-transitions
check security make test-security
check python-advisories pip-audit --disable-pip --no-deps -r worker/python/requirements.txt
check rust-advisories cargo audit -f worker/rust/Cargo.lock
check postgres make test-postgres
check resilience make test-resilience
check hosts-package make prepare-physical-hosts
check evidence python3 -B scripts/test_endurance.py
check notices python3 -B scripts/test_release_notices.py
export ATOMOS_CONCURRENCY_REPORT="$out/concurrency.json"
check concurrency make test-sustained
test -s "$ATOMOS_CONCURRENCY_REPORT"
check performance make test-performance
check sustained make test-load
test -s "$ATOMOS_REPORT" && test -s "$ATOMOS_LOAD_REPORT" || exit 1
test "$(git rev-parse HEAD)" = "$(cat "$out/commit")"
test -z "$(git status --porcelain)"
echo "Automated checks passed. Review the evidence and ownership and data-loss blockers in docs/RC3.md. Endurance and independent host runs require separate evidence."
