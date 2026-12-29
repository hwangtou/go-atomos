# Changelog

All notable changes to go-atomos are documented here. The format loosely
follows [Keep a Changelog](https://keepachangelog.com/); versions follow the
framework's major-version lines (v2 = `master`/`preview`, v3 = the `v3`
branch).

## v3.0.0 (unreleased)

v3 changes both the public API and the numeric meaning of framework errors.
Existing protobuf field numbers keep their meaning. Plan a coordinated
upgrade of callers and servers. See [the migration guide](docs/MIXED_CLUSTER_ERROR_CODE_MIGRATION.md)
and [cluster security requirements](docs/SECURITY.md).

### Release candidate 3

- **Build requirement.** Use Go 1.26.12 or later. Updated Go dependencies
  include etcd 3.6.18, gRPC 1.86.0 and OpenTelemetry 1.48.0. Review the
  [upgrade and rollback checklist](docs/RC3.md) before rollout.
- Completed handlers disarm timeout tracers. Synchronous references share
  the original deadline. Queued and running timeouts retain distinct errors.
  Ownership checks allocate fewer temporary strings and identity copies.
- New checks cover PostgreSQL fencing and restore, concurrent mTLS calls
  across three nodes, credential rotation, and separate-host deployment.
  Endurance reports retain the exact build, log, exit status and checksums.
- The published-module check follows the actual v3 push. Linux packages
  include build information for each tool. These changes do not alter the
  Beta wire contract, error assignments or management schemas.

### Release candidate 2

- Runtime Manager rejects conflicting role credentials and ambiguous write
  headers. Assign separate viewer, editor and cluster administrator secrets
  before startup. Authenticated responses disable caching.
- Release checks now cover isolated Linux hosts, quorum loss, fenced SQLite
  backup and recovery, concurrent callers and long-running resource use.
  Load reports include individual slow-call timings.
- The [RC2 guide](docs/RC2.md) covers testing a published module without
  local replacements and staging source and Linux archives with checksums.
- Restored the original MIT license from commit `04440a9`.

### Breaking changes & migration

Cluster and debug security

- Cluster RPC now requires mutual TLS with a unique `atomos://cosmos/node`
  client-certificate identity. `CallerId` is checked against that identity.
  `allow-insecure: true` is an explicit local-test mode only: TCP is bound to
  loopback and remote management is disabled.
- `TryKilling` and `DrainNode` require an authenticated node listed in
  `admin-nodes`. Non-loopback debug listeners now require HTTPS certificate/
  key configuration in addition to the Bearer token.

Process entry & global state

- `Main` / `MainForWorkingPath` are deprecated wrappers; use
  `atomos.Run(runnable, opts...)` with `WithConfigFile` / `WithWorkingPath` /
  `WithStandalone` (and now `WithDebugServer`). `MainForConfigFile` is
  deleted. `MainForTest` moved to `atomostest.Run(t, runnable, ...)`.
- The `SharedCosmosProcess()` singleton and `InitCosmosProcess` are gone.
  Each `Run` creates its own `CosmosProcess` via `App.NewCosmosProcess`.
- Global setters (`SetMessageTimeoutTracer`, `MuteKeepaliveLog`,
  `SetIDTrackerDebug`) became `CosmosRunnable` builder methods applied at
  `Start`.

Error semantics

- Framework codes now use explicit `ErrCode*` constants grouped by domain.
  For example, the internal framework error moved from 1 to
  `ErrCodeFrameworkInternalError` (1001). Replace numeric comparisons,
  update stored mappings and dashboards, and keep v2 and v3 data separate.
- Match sentinels with `errors.Is(err, atomos.ErrAtomNotExists)` or compare
  `atomos.CodeOf(err)` with the corresponding v3 constant.
- Public APIs return `error` instead of `*atomos.Error` throughout (ID,
  CosmosNode, Element, spawners, handlers, scripts, task/messenger APIs).
  Success paths return a genuine untyped nil.
- `protoc-gen-go-atomos` generates `error`-returning interfaces; business
  code must be regenerated with the v3 plugin. Generated `Async*` methods also
  return the pre-execution `error`, so callers no longer depend solely on a
  callback that may never be registered.

Call signatures

- Optional parameters are now variadic markers `ext ...ArgsForBaseAtomos`
  (`atomos.ArgBaseAtomosTimeout(d)`, `ArgBaseAtomosFromLocalOnly()`), the
  `[]ArgsForBaseAtomos` slice form is removed. An explicit `nil` is invalid.
- `Element.GetAtomID/SpawnAtom` drop the `fromLocalOrRemote bool`; pass
  `ArgBaseAtomosFromLocalOnly()` / `ArgBaseAtomosFromRemoteOnly()` for
  user-originated tracked calls.
- `CosmosRunnable.AddElementImplementation(impl, setSpawn bool)` split into
  `AddElementImplementation(impl)` and `AddElementImplementationWithSpawn(impl)`.
- `NewArgBaseAtomosWithAny(v)` → `ArgBaseAtomosAny(v)`;
  `IDTracker.ToString()` removed (use `String()`); `SelfID.CosmosMain()`
  returns `CosmosNode` instead of `*CosmosLocal`.

Export-surface convergence

- Public interfaces now contain only exported methods and are externally
  implementable (mock-friendly). Kernel-only methods moved to unexported
  interfaces; a user-made ID reaching a kernel path fails with
  `ErrFrameworkInvalidID`.
- Unexported: framework `On*` mailbox callbacks, remote RPC adapter types,
  `BaseAtomos` constructors, internal constants and util helpers, `Path`.
- `MapGo`/`MapGoWithRefCount` no longer embed `sync.RWMutex` (value copies
  no longer duplicate the lock); both are used through the `Map` interface.
- `ForTest*` proto fixtures are compiled into the test binary only
  (`for_test_pb_test.go`), leaving the production export surface.

Cluster RPC & TLS

- Call-class RPCs (`SyncMessagingByName`, `AsyncMessagingByName`,
  `SpawnAtom`, `KillAtom`, `GetAtomID`, `GetIDState`, `GetIDIdleTime`)
  double-write failures as non-OK gRPC status (code mapped from the
  framework error; full `*Error` proto in status details; body unchanged
  for v2 readers). **Migration**: raw gRPC stub callers must recover errors
  from status details instead of reading the body of a failed call. A Sync
  response carrying both a partial reply and an error remains OK-status with a
  body error, because non-OK gRPC responses cannot deliver that reply.
  See `docs/DESIGN_V3_API.md` §3.4 for the current error domains.
- Mutual-TLS client certificates now load the **client** pair (previously
  every node presented the server certificate, making client auth
  meaningless). Half-written TLS material fails at startup with
  `ErrCodeCosmosEtcdClusterTLSInvalid` instead of silently degrading to
  plaintext. **Migration**: write TLS keys in complete pairs
  (`cluster_server_cert`+`cluster_server_key`, and for mutual TLS
  `cluster_client_cert`+`cluster_client_key`) or remove them entirely.
  Server-only TLS verifies CA/SAN by default; YAML certificate paths now feed
  the actual cluster listener/dialer, and `enable:false` stays standalone.

### Added

- Opt-in debug server: `Run(runnable, WithDebugServer("127.0.0.1:9099"))` or
  the `_debug_server` customize key serves `/elements` (element & atom
  inventory, mailbox depths, idle times, sync wait graph), `/metrics`
  (Prometheus text format, no client library), `/healthz`, `/debug/pprof/*`.
  Non-loopback listeners require `_debug_server_token`; whenever configured,
  that Bearer token is required on every endpoint. `atomosctl` reads
  `ATOMOS_DEBUG_TOKEN`.
- Runtime sync-deadlock detection: local wait-graph cycle detection returns
  `ErrIDFirstSyncCallDeadlock` before the timeout, plus cross-node wait
  chains (`CosmosArgs.wait_chain`, appended field 5) with
  `atomos.SetDeadlockHook` events. See `docs/DEADLOCK.md`.
- `atomos-vet` static analyzers: rewritten type-based `syncdeadlock`
  (self/cross-handler sync-call cycles) and `deferrelease` (IDTracker
  leaks), run via `go vet -vettool`.
- `atomostest` test doubles: `Run` (in-process runtime with `t.Log`
  routing, returning the `*CosmosProcess` and auto-stopping via
  `t.Cleanup`), `RunCluster` (real multi-node cluster: embedded etcd +
  loopback gRPC, default element-pinning router), `Probe` (five lifecycle
  hooks recorded and pollable), `Eventually`, `TakeGoroutines().AssertNoLeak`,
  `FakeID`, `FakeSelfID`, `FakeLogging`, `FakeTask`.
- Introspection round-out: `atomos_rpc_latency_seconds` histogram +
  `atomos_rpc_calls_total` + `atomos_remote_connections` metrics, `/schema`
  JSON endpoint (element message schema), `cmd/atomosctl` management CLI.
- `protoc-gen-go-atomos` emits a static `ElementConfig.Messages` fill
  (`atomos.AtomMessageConfigOf`); the framework fills it at runtime from
  decoders for hand-written implementations.
- Cluster nodes accept `_cluster_advertise_ip` in Customize (loopback
  advertisement for containers/single-host deployments);
  `CosmosRunnable.GetRouter()` read access.
- Supervisor: first test suite; `CreateFileIfNotExist` no longer overwrites
  existing configs on re-init.
- Snapshot tests cover v3 error codes and their registry. The generator has a
  golden-file test (`go test ./protoc-gen-go-atomos/`, `-update` to
  refresh).
- `ArgBaseAtomosAnyValue` reader; generated Messenger fields are keyed.
- Makefile gates: `test-race` (-count=2), `test-integration` and
  `test-integration-race` (embedded etcd), `bench`, `cover`, `cross-build`,
  `vet` (atomos-vet wired in); GitHub Actions CI running all of them.

### Fixed

- Every one-shot etcd RPC is deadline-bounded. Lost keepalive streams trigger
  bounded re-registration and watch reconciliation; watch rebuilds resume from
  an authoritative snapshot revision and cancellation exits cleanly.
- Version locks use ModRevision CAS with bounded retries, stale-version
  reclamation and safe concurrent unlock; first-dial failures can be retried.
- DeathWatch-related test clusters leaked mailbox/logging goroutines that
  intermittently tripped the race detector; the shared cluster fixture now
  registers cleanup.

### Compatibility notes

- Existing protobuf field numbers remain stable. The error-code snapshot
  protects the v3 assignments. Mixing v2 and v3 nodes is unsupported.
- A non-nil async return ends the call without a callback. After acceptance,
  retry exhaustion and shutdown still notify the registered callback.
  Read `atomos.AsyncMessageID(self)` in the handler to deduplicate deliveries.
- A strict per-shard takeover requires a new shard generation. To restart
  an atom on its current shard owner, halt it and then spawn it again.
  Fenced stores receive a per-atom write token that can advance while the
  shard's routing fence stays unchanged.
- **Generated code**: business code must be regenerated with the v3
  `protoc-gen-go-atomos`; v2-generated code will not compile against v3.

## v2 and earlier

No changelog was kept for v2 and earlier; see the git history on `master`
and the `preview/*` branches.
