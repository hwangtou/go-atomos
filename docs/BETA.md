# Atomos v3 Beta verification

The Go runtime is the reference implementation. Beta records the public API, message definitions and management responses alongside executable examples. The [conformance directory](../conformance/v3/) is part of the source distribution. The local worker examples exercise interoperability. Independent Rust cluster membership, distributed worker authentication, production Python and Rust SDKs and autonomous rebalancing remain future work.

## Reproduce the checks

Use Go 1.24.x on Linux for the compatibility baseline, plus protoc and protoc-gen-go v1.36.10. Regeneration also uses protoc-gen-go-grpc v1.4.0. Run from the root of the checkout.

| Check | What it exercises |
| --- | --- |
| `make beta-check` | Temporary external Go client, reflected API, protocol descriptors, management schemas, worker session permissions, actor access, cluster handshake, deterministic schedules and TCP reconnection |
| `make test-failures` | Focused race run against real sockets and embedded etcd, including server loss, lease expiry, reconnect, operation replay and interrupted moves |
| `make test-workers` | Shared business messages, generated Rust and Python clients, Go reference worker, nested calls, cycles, cancellation and live edits |
| `ATOMOS_REPORT=/tmp/beta.json make test-performance` | Measured workload and hard pass or fail against the [agreed thresholds](../conformance/v3/targets.json) |
| `make test`, `make test-race` | Standard suites in both modules and two passes under the race detector |
| `make test-integration`, `make test-integration-race` | Full embedded etcd and transport coverage |
| `make vet`, `make cross-build` | Atomos analyzers and the Windows build for the main module |

Run standard Go vet in both modules as well. The [cluster guide](CLUSTER_ALPHA3.md) explains the additional three-node Chromium test. CI checks compatibility on Linux. Run the timing gate separately on an otherwise idle machine.

### Compatibility policy

- [go-api.txt](../conformance/v3/go-api.txt) lists typed declarations, exported fields and tags, constant values, methods and aliases for the runtime, atomostest, worker and worker/v1 packages. The signatures are deliberately strict. A declaration change needs review even when a Go compiler might accept existing callers. Examples and Unix supervisor executables have no public library API.
- [wire.json](../conformance/v3/wire.json) captures file descriptors for actor messages, probes, call control and local workers. Keep field numbers, service paths, meanings and error codes stable. The tests compare the sources with the Go bindings. The [cluster manifest](../conformance/v3/cluster.json) records an example strict 4,096-shard cluster with mutual TLS. Membership still requires matching manifests and authenticated node identities.
- [management.schema.json](../conformance/v3/management.schema.json) uses JSON Schema 2020-12. Select the method and path in `x-responses` and resolve local references against the document's `$defs`. It describes successful node responses and the structured readiness response on HTTP 503. State data is application-defined. A handler can opt in to `RuntimeDescriber` and return a schema, visibility, allowed edits, constraints, persistence mode and worker status inside an authorized inspection. Runtime inventory includes the Go version. The schema grants no additional authority.
- `make test-client` initializes a separate module with no copied sums and no workspace inheritance. It builds the checkout's generator, rewrites the sample's import path, generates bindings from the example proto and resolves the consumer's own dependencies. It builds and tests in read-only module mode. A local replace selects this checkout before a public release exists.
- To review an intentional contract change, regenerate bindings with `make generate` if necessary. Run `make beta-update` only for a reviewed baseline change and inspect the diff. It leaves performance thresholds untouched. The normal CI checks never update the baseline. Retain the previous contract for migration planning if a breaking change is required.

### Portable fixtures

The [vectors](../conformance/v3/vectors.json) contain Protobuf JSON, deterministic identity bytes in hex, shard inputs, named error metadata, deadline and callback outcomes, takeover invariants and a Unicode Greeter reply. Preserve unsigned 64-bit values using decimal strings at JSON boundaries defined that way. Use raw UTF-8 bytes without normalization. Compute FNV-1a over element, one zero byte and atom, wrapping at 64 bits, then take the remainder modulo the configured shard count.

| Behavior | Executable evidence |
| --- | --- |
| Actor identity, shard mapping, errors, deadline classification | `TestBetaVectors`, Rust conformance test and Python startup checks |
| Message order, payload isolation, stale references, unknown write outcomes | `TestAsyncRetryBackoffFIFOAndIndependentTargets`, `TestCallContract`, `TestBetaTCPPartition` |
| Cancellation, expiry and at most one completion | `TestTurnCancellationAndAuthority`, `TestBetaSchedules`, `TestHostedGreeter` |
| Blocking, resumption and confirmed cycles | `TestDeadlock_Continuation`, `TestDeadlock_Cycle`, `TestHostedGreeter` |
| Activation, ownership, writer fencing and recovery | `TestTakeoverReplaysCommittedResult`, `TestManagedCrashRecovery`, `TestManagedInterruptedPhases` |

A deadline before admission rejects execution. After admission a timeout or cancellation can leave the outcome unknown. Query a supported operation ID before retrying. A repeated takeover with the same operation ID returns the same activation and advances the fence only once. Application storage must reject obsolete writer generations. External effects require their own deduplication.

### Replay a failure

```sh
ATOMOS_FAILURE_DIR=/tmp/atomos-failures make test-failures
ATOMOS_SEED=42 go test . -race -run '^TestBetaSchedules$' -count=1
```

A failing schedule writes its seed and event order to the requested directory, defaulting to the system temporary directory. CI retains traces from the Beta job. Each seed drives 64 registrations. The virtual clock stops one nanosecond before expiry. Events 0 and 1 expire or cancel the callback. Events 2 and 3 deliver replies for the same ID. The first completion must win and the registration must be released. The TCP test severs a real gRPC socket after a write, blocks all redials, heals the link and checks that a subsequent read succeeds with one committed write. Real socket and etcd faults have their own named tests and wall-clock bounds. A seed reproduces the virtual schedule only.

### Workload definition

Each sample is one synchronous call through a generated pinned handle to a serial echo handler with a nested Protobuf payload. One caller waits for each reply and verifies it. After 200 warm-up calls, the gate measures five seconds each for local and gRPC over loopback TCP. The p99 uses the nearest rank of end-to-end durations. Any error, an incorrect response or any missed threshold fails the run.

| Path | Minimum calls per second | Maximum p99 |
| --- | ---: | ---: |
| Local | 5,000 | 2 ms |
| Loopback | 1,000 | 10 ms |

The recovery gate checkpoints one actor, revokes the source lease and previews the recovery. The **10 second** limit begins just before approval and ends after automatic advancement, higher-fence authorization and the first successful call returning the saved value. It excludes failure detection and human decision time. The short run uses one machine, two in-process Go nodes and an embedded etcd server. Sustained load, multi-host fault tests, upgrade and rollback rehearsals belong to release-candidate validation.

## Local workers

Use Python 3.12 or 3.13 in a virtual environment, a Rust 1.88 toolchain with Cargo, and protoc on PATH.

```sh
python3 -m venv /tmp/atomos-workers
. /tmp/atomos-workers/bin/activate
python3 -m pip install -r worker/python/requirements.txt
make test-workers
```

The [Greeter test](../examples/hello_world/interop_test.go) starts a Go reference service, a Python asyncio handler and a Rust Tokio mailbox with a bounded queue of 16. All use the [Greeter messages](../examples/hello_world/api/hello.proto) and the [worker protocol](../worker/v1/worker.proto). In this demonstration, each leading `>` in the request name asks the host for one configured next hop. Worker code cannot select an arbitrary destination.

1. Go owns the activation, lifecycle, scheduling, mailbox, routing, wait graph, admission, lease, storage coordination, recovery and manager. Dispatch carries a read-only state snapshot, activation and caller IDs, turn, parent turn, request lineage, trace, wait token and remaining budget. The RPC propagates cancellation. The host authorizes a single nested invocation with a random, single-use capability bound to the original Go turn.
2. Waiting on an RPC occupies the mailbox. A worker await holds the turn too. The host restores the original execution context for a nested call. A Go → Python → Rust → Go cycle rejects the closing call with code 4019. To release a mailbox use Go's explicit `Then` continuation, which resumes on the mailbox in a later turn. Worker v1 implements synchronous dispatch only.
3. Inspection and editing operate on host-owned state. Reader authentication, separate editor credentials, validation and a matching revision remain mandatory. Only an application-approved snapshot goes to the next turn. The CLI and console show the optional profile. Health describes the latest dispatch. Go reports heap allocation, Python reports Linux peak RSS and Rust reports Linux current RSS when available. These samples have different accounting rules.
4. Sessions use fresh credentials, loopback-only listeners and plaintext local gRPC between trusted processes. Never expose these endpoints on a network. A capability expires at dispatch completion. Worker processes must honor cancellation and avoid independent state changes after cancellation. The host test starts and stops the workers. Production process supervision, resource isolation and independent Rust ownership require further work.
