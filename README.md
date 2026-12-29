# go-atomos

A Go actor-model framework. An **Atomos** is an actor: a serial mailbox, a
lifecycle (spawn / messaging / halt), supervised concurrency, and built-in
task scheduling. Actors are organized as **Elements** (actor types) and
**Atoms** (named actor instances), running inside a **Cosmos** process that
can stand alone or join an etcd-backed multi-node cluster.

Start with the [RC3 release checklist](docs/RC3.md) for upgrades, PostgreSQL
restore, credential rotation, three-node load and 24-hour endurance evidence.

See the [RC2 checks](docs/RC2.md) for private Linux guests, etcd quorum loss,
SQLite restore, endurance tests, published module verification and release archives.

See the [release-candidate runbook](docs/RELEASE_CANDIDATE.md) for installation,
rolling upgrades, rollback, legacy cutover and sustained load checks.

Read the [v3 Beta guide](docs/BETA.md) for the compatibility baselines, fault replay,
performance gates and Go, Python and Rust worker examples.

## Features

- **Actor runtime** — every actor owns a serial mailbox; sync/async messaging
  with deadlock detection (local waits and live cross-node probes,
  `ErrIDFirstSyncCallDeadlock`), timeouts, and panic recovery hooks. See
  [docs/DEADLOCK.md](docs/DEADLOCK.md).
- **Code generation** — `protoc-gen-go-atomos` turns a `.proto` service into
  typed element/atom interfaces, ID clients, logical references, closable
  activation handles and message decoders.
- **Actor calls** — pass the current turn and deadline to nested calls, isolate
  protobuf payloads and limit mailbox, callback and retry work. See the
  [Alpha 2 call and migration guide](docs/CALLS_ALPHA2.md).
- **Multi-node clusters** — etcd service discovery, cross-node messaging over
  gRPC, version-based hot upgrade and gradual drain (`DESIGN_DRAIN_GRADUAL.md`).
  Production RPC requires mTLS certificates with per-node Atomos identities;
  remote node management uses a separate administrator allowlist. See
  [docs/SECURITY.md](docs/SECURITY.md). Clustered nodes must call
  `SetLifecycleMode` explicitly. Read the [v3 cutover and recovery guide](docs/CLUSTER_ALPHA1.md)
  before upgrading a cluster.
- **Managed shards** — opt into weighted placement, durable recovery policies,
  validated checkpoints and operator-approved moves. The CLI and web console
  share the shard directory, preview and audit trail. See the
  [Alpha 3 cluster guide](docs/CLUSTER_ALPHA3.md) for deployment requirements
  and transaction limits.
- **Lifecycle safety** — `IDTracker` reference counting with `Release` /
  `WithID` / `WithRebind`, enforced by the bundled `atomos-vet` analyzers.
- **Task scheduling** — deferred, timed and crontab tasks plus named serial
  and concurrent queues, all executed on the actor's mailbox goroutine.
- **Test kit** — `atomostest.Run` boots a real in-process runtime for tests
  (returning the `*CosmosProcess`, auto-stopped via `t.Cleanup`);
  `RunCluster` boots a real multi-node cluster over an embedded etcd and
  loopback gRPC; `Probe` records actor lifecycle events from the five
  runnable hooks; `Eventually` polls async actor state instead of sleeping;
  `TakeGoroutines().AssertNoLeak` catches leaked mailbox goroutines;
  `FakeID` / `FakeSelfID` / `FakeLogging` / `FakeTask` cover unit tests
  without a process.
- **Debug server** — an opt-in HTTP endpoint (`WithDebugServer("127.0.0.1:9099")`
  or the `_debug_server` customize key) serving `/elements` (element & atom
  inventory, mailbox depths, idle times, sync wait graph), `/metrics`
  (Prometheus text format), `/livez`, `/readyz`, `/placementz`, `/healthz`,
  and `/debug/pprof/*`. Listeners default
  to loopback-only operation; a non-loopback address requires HTTPS configured
  with `_debug_server_cert`/`_debug_server_key` plus `_debug_server_token`, or
  the server is logged and disabled. Whenever that token is set, every endpoint
  (including `/healthz`) requires `Authorization: Bearer <token>`. Set
  `ATOMOS_DEBUG_TOKEN` for `atomosctl`.
- **Runtime manager** — use `atomosctl watch` or the built-in browser console
  (`atomosctl ui`) to monitor multiple nodes, inspect live waits and safely
  edit actor-provided JSON views. See the
  [two-node walkthrough](docs/RUNTIME_MANAGER.md).

Requires Go 1.26.12+.

## Quickstart

Import `github.com/hwangtou/go-atomos/v3`. Build the plugin from the matching
runtime checkout with protoc 29.3. See the [local module setup](docs/CALLS_ALPHA2.md)
for development before a public tag is available.

```sh
go install google.golang.org/protobuf/cmd/protoc-gen-go@v1.36.10
go install ./protoc-gen-go-atomos
```

Describe your actors in a `.proto` file. The `atomos_method` option declares
each RPC's role — element/atom spawner or message handler:

```proto
syntax = "proto3";
package hello;
option go_package = "example.com/hello/api";

import "atomos.proto"; // from the go-atomos repository root

message HelloSpawnArg { string name = 1; }
message HelloRequest  { string name = 1; }
message HelloReply    { string message = 1; }

service Greeter {
  rpc Spawn (HelloSpawnArg) returns (atomos.Nil) {
    option (atomos.atomos_method) = AtomosAtomSpawn;
  }
  rpc SayHello (HelloRequest) returns (HelloReply) {
    option (atomos.atomos_method) = AtomosAtomMethod;
  }
}
```

Generate the bindings:

```sh
protoc -I. -I<go-atomos repo root> \
  --go_out=. --go_opt=paths=source_relative \
  --go-atomos_out=. --go-atomos_opt=paths=source_relative \
  hello.proto
```

Implement the generated interfaces and run:

```go
type greeterAtom struct{ self atomos.AtomSelfID }

func (a *greeterAtom) Spawn(self atomos.AtomSelfID, arg *api.HelloSpawnArg, data *atomos.Nil, args ...atomos.ArgsForBaseAtomos) error {
	a.self = self
	return nil
}
func (a *greeterAtom) SayHello(from atomos.ID, in *api.HelloRequest) (*api.HelloReply, error) {
	return &api.HelloReply{Message: "Hello, " + in.GetName() + "!"}, nil
}
func (a *greeterAtom) String() string { return "greeter" }
func (a *greeterAtom) Halt(from atomos.ID, cancelled []uint64) (bool, proto.Message) {
	return false, nil
}

func main() {
	runnable := (&atomos.CosmosRunnable{}).
		SetMainScript(&myScript{}).
		AddElementImplementationWithSpawn(api.GetGreeterImplement(&greeterDeveloper{}))
	atomos.Run(runnable) // --config config.yaml, or atomos.WithWorkingPath(...)
}
```

A complete, runnable version of this walkthrough lives in
[examples/hello_world](examples/hello_world/) — including how to test it
with `atomostest`.

## Testing

```go
func TestGreeter(t *testing.T) {
	atomostest.Run(t, runnable) // real runtime, logs go to t.Log
	// ...spawn atoms, call messages, assert replies
}
```

For plain unit tests, `atomostest.NewFakeID`, `NewFakeSelfID`,
`NewFakeLogging` and `NewFakeTask` provide in-memory fakes of the framework
interfaces. Note the fakes are stand-ins for testing *your* code; passing one
into framework kernel paths fails with `atomos.ErrFrameworkInvalidID`.

Run the analyzers to catch actor-specific mistakes at build time:

```sh
go install ./cmd/atomos-vet
go vet -vettool=$(which atomos-vet) ./...
```

- `syncdeadlock` — a sync message handler that sync-calls its own atom (or a
  typed handler call cycle) deadlocks its mailbox; the analyzer flags it at
  compile time using the generated `<Svc>Atom` interfaces and ID clients.
- `deferrelease` — every `IDTracker` from `CosmosGetAtomID` /
  `CosmosSpawnAtom` must be released via `defer tracker.Release()`,
  `atomos.WithID`, or `atomos.WithRebind`.

## Errors

All public APIs return `error`. Framework failures are `*atomos.Error` with a
stable v3 numeric code. Match them with `errors.Is` against the sentinels
(`atomos.ErrAtomNotExists`, `atomos.ErrFrameworkInvalidID`, ...) or read the
code with `atomos.CodeOf(err)`.

For retryable async messages, pass a stable, nonempty delivery ID with
`atomos.ArgBaseAtomosRetryable(id)`. Inside the receiving mailbox handler,
read `atomos.AsyncMessageID(self)` and deduplicate before applying side effects.
Ordinary messages return an empty ID. The framework does not store a history
of processed IDs.

## Repository layout

| Path | Contents |
|---|---|
| root package `atomos` | the framework runtime |
| `atomostest/` | test entry point and fakes |
| `protoc-gen-go-atomos/` | the protoc plugin |
| `cmd/atomos-vet/` | static analyzers (`syncdeadlock`, `deferrelease`) |
| `examples/hello_world/` | minimal runnable application |
| `supervisor/` | standalone process-supervisor utility |
| `docs/` | design documents |

## Documentation

- [docs/DESIGN_V3_API.md](docs/DESIGN_V3_API.md) — v3 API design and migration notes.
- [Upgrading from v2 to v3](docs/MIXED_CLUSTER_ERROR_CODE_MIGRATION.md) — error codes changed. Upgrade dependent clients and servers together.
- [docs/DEADLOCK.md](docs/DEADLOCK.md) — sync-call deadlock model, ranks, mailbox continuations, live wait probes, watchdog, and runtime handling (`SetDeadlockHook`, `DumpStacks`).
- [docs/DESIGN_BLOCKING_MITIGATION.md](docs/DESIGN_BLOCKING_MITIGATION.md) — design background and possible follow-ups, including actor rebuilds and routing pools.
- [docs/DESIGN_DISTRIBUTED_LIFECYCLE.md](docs/DESIGN_DISTRIBUTED_LIFECYCLE.md) — distributed lifecycle audit, ownership/fencing model, Spawn/Halt recovery protocol, and staged optimization plan.
- [docs/DESIGN_DRAIN_GRADUAL.md](docs/DESIGN_DRAIN_GRADUAL.md) — gradual drain design.
- [docs/PROTO_GEN_IMPROVEMENTS.md](docs/PROTO_GEN_IMPROVEMENTS.md) — generator improvement backlog.
- [docs/DESIGN_TESTKIT_DST.md](docs/DESIGN_TESTKIT_DST.md) — deterministic simulation testing design (clock / etcd / transport seams).

## License

The project uses the [MIT license](LICENSE).
