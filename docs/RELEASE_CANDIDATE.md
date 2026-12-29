# Atomos v3 release-candidate runbook

Use this procedure for a **managed per-shard strict** deployment with compatible application state. The reference upgrade starts at Beta `bc19f897565e9571c1360973e51270a8d2d9f834`. The legacy exercise uses `908335fa30efb47cc799f47e380e7c305d87e3c5`, the shared ancestor immediately before the v3 redesign. These are immutable source revisions. A differently configured deployment, another starting version or an irreversible application migration needs its own compatibility rehearsal.

See the [RC3 checklist](RC3.md) for additional prerequisites and release evidence.

## Install and verify

Use Linux, Git with full v3 history, Go 1.26.12 or later, protoc, protoc-gen-go v1.36.10 and protoc-gen-go-grpc v1.4.0. Keep each installation under a new path and retain previous binaries. From an approved clean checkout run the following commands.

```sh
export GOWORK=off
export GOBIN="$HOME/atomos/$(git rev-parse HEAD)/bin"
mkdir -p "$GOBIN"
export PATH="$GOBIN:$PATH"
go install -mod=readonly ./cmd/atomosctl ./cmd/atomos-vet ./protoc-gen-go-atomos
go build -mod=readonly ./...
go mod verify
(cd supervisor && go build -mod=readonly -o "$GOBIN/atomos-supervisor" . && go mod verify)
make test-client
```

The application links the runtime as a Go module. Build the application and its generated clients from the same approved revision. The supervisor is Unix-only. The CLI includes the browser console.

For the full rehearsal, prepare the Python and Rust toolchains described in [Beta](BETA.md), plus Node, Playwright and Chromium for the browser check. Choose an empty parent directory outside this checkout for evidence. The test clusters use disposable data and credentials. Never provide production endpoints.

```sh
export ATOMOS_RC_OUTPUT="$HOME/atomos-evidence"
mkdir -p "$ATOMOS_RC_OUTPUT"
make rc-check
```

The script records the commit, logs, saved failure schedules when relevant and separate JSON results for recovery and sustained load. A nonzero exit stops the run. The same checks can run individually.

| Command | Rehearsal and required result |
| --- | --- |
| `make test-install` | Extract HEAD, install from empty Go module and build caches with a fresh HOME, verify both modules and run a newly generated external consumer. |
| `sh scripts/check-generated.sh` | Rebuild bindings and generator goldens in an archive. Compare with committed output. |
| `make beta-check` | Verify Go API, wire behavior, management schemas, access rules, portable vectors and fault replay. Compare the baseline files with published Beta too. |
| `make test-transitions` | Build historical binaries. Run the real CLI, mTLS nodes, independent stores, lease and checkpoint checks described below. |
| `make test-failures` | Exercise dropped replies, watch loss, restart, recovery, interrupted transfer and idempotent replay under the race detector. |
| `make test-performance`, `make test-load` | Run without competing builds or race tests. Set `ATOMOS_REPORT` and `ATOMOS_LOAD_REPORT` to distinct absolute JSON paths. |

The release script also builds and vets both modules, runs the Atomos analyzers, exercises ordinary and race tests, runs embedded integration tests with and without the race detector, builds for Windows, and tests workers and the three-node console. CI runs transitions and a short instrumentation check. Only the full-duration run counts for the performance gate.

## Decide whether a rollout can start

1. Record commit IDs, the rollback binary, application schema versions, client compatibility, cluster ID and epoch, shard count, hash algorithm, recovery policies, expected owners and generations. Match the exact manifest and per-node mTLS identities. Keep etcd access authenticated, encrypted and scoped. Preserve existing lifecycle records, ownership generations and audit history.
2. Back up etcd and application state at a consistent point. Validate the backup checksum, test restoration into an isolated environment and verify the application invariants. Store the backups with restricted access. Keep an application reconciliation procedure for writes made after backup.
3. Inspect `atomosctl cluster @nodes.json` using a trusted single-Cosmos registry. Check serving and placement readiness, watch freshness, capacity, directory state, in-flight operations and the latest durable checkpoints. See the [registry format and operator roles](CLUSTER_ALPHA3.md). Supply reader and separate cluster administrator credentials through a secret manager. A state editor is a different role.
4. Hold the rollout for any missing member, unhealthy ownership watch, unknown write outcome, incompatible reader, unverified backup, unfenced external writer, unresolved incident or data-loss risk. An actor that exists only in memory needs an application-specific decision. The current transaction limits are 20 actors per shard and 32 KiB per checkpoint. A planned restart can pause deliveries during transfer.

## Replace one node at a time

Start a new compatible node under a distinct name with spare capacity. Verify its readiness and perform a read from the new build against the existing owner. Keep the source running. Restrict new placements during maintenance so the retiring node cannot acquire new work. Inspect every shard and its recovery policy. The commands below illustrate shard 0 moving to a node named `canary`.

```sh
atomosctl cluster @nodes.json
atomosctl preview @nodes.json canary 0 preview > plan.json
jq -e '.Action == "move" and .Target == "canary" and (.Blockers | length) == 0' plan.json
jq '{Source,Target,Shard,Fence,Actors,Revision}' plan.json
```

Check the source, affected actors, target capacity and revision with the operator. After approval use that exact preview.

```sh
revision=$(jq -er '.Revision' plan.json)
atomosctl apply @nodes.json canary 0 preview "$revision" > approved.json
operation=$(jq -er '.ID' approved.json)
atomosctl wait-move @nodes.json canary 0 "$operation" 60s
```

`wait-move` only reads authenticated inventory. It requires agreement among the supplied members on the operation, ready phase, owner, fence and actor count. It checks the target's live activations against the directory and waits for source retirement. Use a registry containing the source, destination and all required live observers. For lease-confirmed recovery exclude the failed node only after independently confirming its loss. A timeout, nonzero status or missing result leaves completion unconfirmed. Inspect the operation and keep the source available. A successful logical read while the move is pending can still come from the previous owner.

After success check the higher generation, the application value and an authorized test write. Confirm that the old handle cannot deliver and the old storage generation cannot commit. Verify all remaining shards before draining and gracefully stopping an empty process. Repeat for other nodes. The test starts with two Beta processes, adds RC nodes, moves the ledger through a mixed cluster, reaches an all-RC pair, and reverses back to an all-Beta pair. Each step verifies the ledger and rejects a stale handle and checkpoint writer.

### Failed transfer or rollback

- For a lost approval response, query the operation ID and phase in the audit history. Avoid sending another mutation until the outcome is known.
- For a planned move in `planned`, `quiesced` or `checkpointed`, the current source can preview and approve cancellation using `cancel` and a fresh revision. Check that admission resumes on the original owner. A crash recovery cannot be cancelled this way.
- After transfer, finish restoration at the destination. If it fails permanently, confirm lease loss through etcd and approve recovery to an eligible node with a higher fence. Recover from the latest validated checkpoint. Never revive a former writer by deleting ownership keys.
- For binary rollback, stop further rollout, verify the older binary can read the current state and preserve the latest writes. Start a compatible Beta replacement. Repeat the preview, approval, verification and retirement sequence in reverse with a fresh operation. Never rewind fencing generations. If the older schema cannot represent new data, freeze writers and reconcile before any downgrade.

## Coordinated legacy cutover

Keep v2 and v3 separate. Use distinct etcd stores or independently secured deployments, credentials, certificate authorities and per-node identities. A namespace change alone provides insufficient isolation. Follow [cluster admission](CLUSTER_ALPHA1.md) and [v3 API migration](CALLS_ALPHA2.md).

1. Quiesce ingress and finish outstanding operations. Stop and positively fence every legacy writer. Export application state and revisions, back up etcd and verify the backups. Preserve the original environment in a stopped state.
2. Convert a copy using the application's schema rules. Validate identity, required fields, numeric bounds, counts and totals. Reject incompatible records. Initialize the new v3 deployment separately. Import application data only, never old leases, version locks, discovery entries, TLS material or a lower fence.
3. Verify readiness, routing, restored values, new checkpoints and application storage enforcement before reopening traffic. Save an audit of the last migrated revision and any subsequent writes.
4. To reverse, quiesce and stop v3 writers first. Export the latest state, translate it back and compare the legacy store revision against the original export. Abort on conflict. Restart the old writer only after reconciliation succeeds and validate a real request.

The test runs a legacy ledger, validates both snapshot streams and uses a revision-checked reverse migration. Its balance advances from 40 to 43 across three real writes. This is an executable example for a single ledger. Production schema conversion, restore testing and external database fencing remain application responsibilities.

## Evaluate the evidence

The frozen thresholds in [targets.json](../conformance/v3/targets.json) require at least 5,000 local calls/s with p99 at most 2 ms, 1,000 loopback calls/s with p99 at most 10 ms and approved recovery within 10 seconds. The recovery timer starts before approval and ends after a higher-fence call returns checkpointed data. Failure detection and operator time are excluded.

The sustained run uses one caller, one pinned ledger, one managed shard, two Go nodes, mutual TLS over loopback and one embedded etcd. It verifies each nested Protobuf echo and measures two minutes per path after 200 warm-ups. It records ten-second windows and evaluates the aggregate per path. P99 rounds up to microsecond bins. Queue residence runs from mailbox admission to dispatch. Once every 307 ms the test samples process heap and Linux RSS, ownership watch age and the gap from a linearizable etcd read to the confirmed watch revision. Report both watch values. Watch age includes the interval between progress confirmations. Neither value measures pure network latency.

The etcd KV count covers background work and the sampler's own reads. Subtract `SampleReads` to isolate other KV traffic. Committed proposals are a separate server counter. The workload requires zero additional lifecycle control reads on the pinned message path. Measurements include the application and embedded etcd in one process. They do not establish multi-host capacity.

**Release decision.** Review all failures, open issues, compatibility changes, audit entries, measured gates, backup checks and storage guarantees. Require zero known ownership or data-loss blockers. Record any unsupported configuration and stop on an ambiguous owner or unaccounted write. Passing this runbook does not publish a tag or deploy the application.
