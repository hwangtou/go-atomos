GOPATH ?= $(shell go env GOPATH)

.PHONY: vet build-vet test test-root test-race test-integration test-integration-race bench cover cross-build

# build-vet builds the combined go-atomos vet analyzer (multichecker: defer-release + sync-deadlock).
build-vet:
	go build -o cmd/atomos-vet/atomos-vet ./cmd/atomos-vet/

# vet runs all go-atomos analyzers over the whole module in a single pass.
# It skips test files (which deliberately use bare non-deferred Release).
vet: build-vet
	go vet -vettool=$(CURDIR)/cmd/atomos-vet/atomos-vet ./...

# test runs the standard Go test suite (root + subpackages + supervisor module).
test:
	go test ./...
	cd supervisor && go test ./...

# test-race runs every package in both modules under the race detector, twice:
# the second run catches state leaked across tests that only manifests on reuse
# (mailbox goroutines, package-level vars).
test-race:
	go test ./... -race -count=2 -timeout 900s
	cd supervisor && go test ./... -race -count=2 -timeout 900s

# test-integration runs the tests behind the "integration" build tag, against
# an embedded etcd (real lease/watch/txn semantics): version lock lifecycle
# and CAS races, drain broadcast, watch fault injection (server restart, lease
# expiry, dirty data), TLS handshake matrix, keepalive outage recovery, and the
# shared memory/real etcd contract. Needs no external etcd; everything runs
# in-process on ephemeral ports. The
# gRPC-level chaos tests live in the default suite (chaos_test.go).
test-integration:
	go test . ./atomostest -tags integration -count=1 -timeout 900s

test-integration-race:
	go test . ./atomostest -tags integration -race -count=1 -timeout 900s

# bench runs the root package benchmarks.
bench:
	go test . -run '^$$' -bench . -benchtime 1s

# cover writes root-package statement coverage to cover.out and prints a summary.
cover:
	go test . -count=1 -timeout 300s -coverprofile=cover.out
	go tool cover -func=cover.out | tail -1

# cross-build gates Windows support for the root module. Supervisor is Unix-only.
cross-build:
	GOOS=windows go build ./...
	@echo "Skipping supervisor Windows build: supervisor is Unix-only"

.PHONY: generate
generate:
	sh generate.sh

.PHONY: test-client
test-client:
	sh scripts/test-v3-client.sh

.PHONY: beta-check beta-update test-failures test-workers test-performance

# Only beta-update may replace reviewed baselines. Keep the candidate under test
# separate from the performance profile chosen before evaluation.
beta-check: test-client
	ATOMOS_UPDATE_CONTRACT=0 go test -tags beta . ./worker/... -count=1 -run '^Test(Beta|RuntimeManager|ClusterContract|SessionAndTurnScope|ReferenceBudget)'

beta-update:
	ATOMOS_UPDATE_CONTRACT=1 go test -tags beta . -count=1 -run '^TestBeta(API|Wire|Management|ContractDeterministic|Vectors)$$'

test-failures:
	go test -tags integration -race . -count=1 -timeout 300s -run '^Test(BetaSchedules|BetaTCPPartition|DST_.*Replay|TakeoverReplays|Managed|LifecycleIntegrationOwnerWatchReconnects|_etcdWatch_ServerRestart|_etcdKeepalive|EtcdInfoPublishRetries)'

test-workers:
	sh scripts/test-workers.sh

test-performance:
	go test -tags 'integration performance' . -count=1 -timeout 120s -run '^TestBetaPerformance$$' -v

.PHONY: test-install test-transitions test-load rc-check

test-install:
	sh scripts/test-install.sh

test-transitions:
	sh scripts/test-transitions.sh

test-load:
	go test -tags 'integration release performance' . -run '^TestReleaseLoad$$' -count=1 -timeout 8m -v

rc-check:
	sh scripts/check-release.sh

.PHONY: test-resilience test-hosts test-endurance test-published package-release

test-resilience:
	sh scripts/with-etcdutl.sh sh scripts/test-resilience.sh

test-hosts:
	bash scripts/test-hosts.sh

# Full duration is fixed. The short smoke check cannot qualify as endurance.
test-endurance:
	go test -tags 'integration release rc2' -count=1 -run '^TestRC2Endurance$$' -timeout=25h -v .

PUBLISHED_REVISION ?= bc8ddabc662b7a1273d39c403227e9f52d8138ea
test-published:
	sh scripts/test-v3-client.sh "$(PUBLISHED_REVISION)"

package-release:
	bash scripts/package-release.sh

.PHONY: test-endurance-recorded
test-endurance-recorded:
	python3 -B scripts/test_endurance.py
	python3 -B scripts/endurance.py "$(ENDURANCE_DIR)"

.PHONY: test-postgres
test-postgres:
	ATOMOS_POSTGRES_FIXTURE=1 sh scripts/with-etcdutl.sh go test -tags 'integration release rc2' -race -count=1 -timeout=3m -run '^TestRC3Postgres$$' -v .

.PHONY: test-sustained
test-sustained:
	go test -tags 'integration release rc3' -count=1 -timeout=10m -run '^TestRC3Sustained$$' -v .

.PHONY: test-security
test-security:
	sh scripts/test-security.sh

.PHONY: prepare-physical-hosts test-physical-hosts
prepare-physical-hosts:
	bash scripts/test-physical-hosts.sh --prepare

test-physical-hosts:
	bash scripts/test-physical-hosts.sh --run
