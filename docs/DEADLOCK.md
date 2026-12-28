# Sync-Call Deadlock: Detection and Handling

This document explains how sync-call deadlocks form in go-atomos, the three
defense layers (compile time, runtime detection, runtime handling), and the
engineering practices that keep a production process off the deadlock path.

## Why sync calls deadlock

Every Atom processes one mail at a time on its single mailbox goroutine. A
sync call (`SyncMessagingByName` / generated `id.SayHello(...)`-style clients)
blocks the *calling* goroutine until the target Atom's mailbox goroutine runs
the handler and replies. A "who-waits-for-whom" cycle therefore deadlocks:
every mailbox on the cycle is busy running a handler that is blocked waiting
for another busy mailbox.

The canonical shapes:

| Pattern | Example |
|---|---|
| Self-call | handler sync-calls its own atom (`GetFooAtomID(cosmos, self.GetIDInfo().Atom)`) |
| Two-atom cycle | A's handler sync-calls B while B's handler sync-calls A |
| Longer cycle | A→B→C→A, including hops across nodes (A@node1→B@node2→A@node1) |

Two "invisible" variants produce the same symptom without being wait-graph
cycles: a handler blocked on **user locks or slow I/O** (callers time out
behind it), and cycles routed through **user-owned goroutines/condition
variables**. These are covered only by timeouts, not cycle detection.

## Layer 1 — compile time (`syncdeadlock` analyzer)

```sh
go vet -vettool=$(which atomos-vet) ./...
```

The analyzer is type-based, keyed off generated-code shapes:

- Handler interfaces: named interfaces ending in `Atom`/`Element` that embed
  `atomos.Atomos` (e.g. `GreeterAtom`). Implementing types are found via
  `types.Implements`, including interfaces imported from other packages.
- Sync-call edges: method calls on generated ID clients
  (`*XxxAtomID`/`*XxxElementID`), generated `SpawnXxxAtom(...)` factories,
  and `SyncMessagingByName` with a literal message name. Async variants
  (`AsyncXxx`, callback-taking signatures) and calls inside `go` statements
  are excluded.
- Nodes are `(service, method)` pairs, so same-named methods on different
  services cannot create false edges. A handler calling the *same* handler on
  a *different* atom is not reported — atom names are runtime values.

Reports:

- **Self-call** (always a deadlock): the handler resolves an ID to its own
  atom via the documented `self.GetIDInfo().Atom` idiom.
- **Handler cycle** (A.Svc.M→B.Svc.N→…→A.Svc.M): "potential sync deadlock
  cycle" at the edge that closes it.

- **Cross-package cycles** across implementations imported into a common
  main package. The analyzer combines package facts and reports at the entry point.
- **Blocking risks** including direct channel receives, calls named `Await`
  and synchronous calls while a mutex may be held.

These are static hints. Dynamic dispatch, helper functions, non-immediate
callbacks and runtime names can hide edges. The mutex check follows source
order, so verify control flow before treating a warning as a real deadlock.

### Prevent cycles with an explicit order

Configure the same ranks before starting each process.

```go
runnable.SetSyncRanks(map[string]int{"Checkout": 10, "Inventory": 20})
```

A ranked caller may make a tracked blocking call to a ranked target only
when the target has a higher rank. This includes calls between atoms of
the same ranked element, which have equal ranks and are rejected. Missing
ranks leave that pair unrestricted. The check returns
`ErrFrameworkIncorrectUsage` before the rejected call can enqueue work.
Start with a small set of well-understood dependencies.

### Release the mailbox while waiting for a reply

For a handler that needs another actor's result, return `Then` directly.
The target is the framework ID. The types below stand for generated messages.

```go
return atomos.Then(inventory, "Reserve", request, 500*time.Millisecond,
    func(reserved *ReserveReply, err error) (*CheckoutReply, error) {
        if err != nil {
            return nil, err
        }
        return &CheckoutReply{Reservation: reserved.Id}, nil
    })
```

The runtime sends an async request and defers the original reply. The
callback runs on a later turn of the same actor. Other messages can run in
between, so recheck invariants before committing. Return an ordinary result
from the callback. Wrapping the initial error or chaining another `Then`
inside the callback is unsupported. Expiry and caller shutdown retire the
callback. They cannot roll back target work. Size the outer timeout to
allow for dispatch, the callback and the reply.

## Layer 2 — runtime detection

### Local waits

The process identifies the executing mailbox and records its current
dependency under its activation ID. Calling with a captured actor ID from
an unrelated goroutine does not register an outgoing mailbox wait. Each
edge carries a token, turn, operation, method and start time. Legacy APIs
still use the goroutine ID to look up the executing mailbox.

A single critical section checks the path from target to caller and
registers the new edge. Self-calls and cycles return
**`ErrIDFirstSyncCallDeadlock` (4019)**. Completion removes only the matching
token, so delayed cleanup cannot remove a later dependency. The check covers
local synchronous messages, blocking wormholes, local activation startup
and synchronous halt requests. Enable `SetSyncDeadlockDebug(true)` to record
call sites for local wait diagnostics.

### Cross-node waits

Synchronous calls propagate `CosmosArgs.wait_chain` and a per-wait token in
gRPC metadata. A returning call can trigger an early probe. A queued message
also checks after 20 ms and retries at 100 ms intervals, covering simultaneous
independent calls where neither incoming chain shows a ring.

The caller of the probe follows one outgoing edge per activation using
the node gRPC service in [wait_probe.proto](../wait_probe.proto). Each node
answers from its local graph without waiting for any actor. The detector
requires a closed path to its token and reads the edges twice. When several
messages are queued in a ring, the largest queued token in lexical order
is the preferred victim. Removal checks ownership under the mailbox lock.
An already executing handler continues to run.

Probe work is bounded to 32 concurrent probes per process, 64 edges and
150 ms per attempt. Propagated chains are capped at 128 entries. Missing
peers, unsupported remote control paths, overload and longer cycles can
leave timeouts as the only way out. Upgrade all nodes together for this
alpha. Older peers lack the probe service. Cross-version detection is
incomplete even though the existing application messages keep their wire
numbers.

### Timeouts

Use `atomos.ArgBaseAtomosTimeout(d)` per call and
`CosmosRunnable.SetSyncCallDefaultTimeout(d)` for the process default
(10 seconds initially). Keep nested calls within the outer budget.

| Error | What the caller knows |
|---|---|
| `ErrAtomosPushTimeoutReject` (5007) | The queued mail was removed before execution. |
| `ErrAtomosPushTimeoutHandling` (5006) | The work may still complete. Check the result before retrying. |

## Layer 3 — runtime handling

### Watchdog and diagnosis

`runnable.SetHandlerWatchdog(2 * time.Second)` enables the watchdog.
The default is off. A long turn raises `DeadlockEventSlowHandler` and
temporarily quarantines the actor. New sync, async and wormhole calls
return `ErrHandlerBusy` (5012) until the turn finishes. Existing work
stays queued. The watchdog cannot interrupt Go code or start a second copy
of the actor. A permanently stuck handler may require a process restart.

Use the [runtime manager](RUNTIME_MANAGER.md) to compare live waits, busy
durations, queue depths and recent events. A busy actor without a tracked
wait can be stalled on a user lock, a channel, a goroutine or external I/O.
A timeout alone does not prove a cycle. Capture stacks for investigation
and protect them as sensitive data.

### `SetDeadlockHook` — ops and diagnostics outlet

```go
runnable.SetDeadlockHook(func(e *atomos.DeadlockEvent) {
    // e.Kind: Cycle | TimeoutReject | TimeoutHandling | SlowHandler
    // e.Caller/e.Target/e.Name/e.Chain/e.Err
    metrics.Inc(e.Kind)
    if e.Kind == atomos.DeadlockEventCycle {
        _ = os.WriteFile("deadlock-stacks.txt", []byte(atomos.DumpStacks()), 0600)
    }
})
```

The hook receives reported cycles, sync timeouts and watchdog events. It
runs synchronously on the reporting goroutine (often a mailbox): keep it
fast, panic-free, and free of sync calls into the framework. A panicking hook
is contained and logged, not propagated.

`atomos.DumpStacks()` returns all-goroutine stacks (panic-dump format) for
capture from the hook or an ops endpoint.

## Practices that prevent deadlocks

1. **Never sync-call your own atom** — it is the same goroutine; call the
   method directly.
2. **Keep the sync-call graph a DAG.** Organize services into layers and
   call downward; for anything upward or peer-level, use async messaging
   (`AsyncXxx` / `AsyncMessagingByName`) and reply via callback.
3. **Always carry a timeout on sync calls**, especially across nodes;
   nest budgets inner-smaller-than-outer.
4. **No blocking work in handlers**: no user mutexes that other handlers
   take, no long I/O — offload to tasks (`Task().AddToNamedQueue`) or make
   the call async.
5. **Run `atomos-vet` in CI** (`syncdeadlock` + `deferrelease`) so
   self-calls and in-package cycles never reach runtime.
6. **Enable `SetSyncDeadlockDebug` in staging** (or low-traffic production)
   to capture hop stacks, and wire `SetDeadlockHook` into metrics/alerting.

## Implementation map

| Component | Source |
|---|---|
| Static analysis | `cmd/atomos-vet/syncdeadlock/` |
| Local dependencies and probes | `wait_manager.go`, `wait_probe.proto`, `cosmos_process.go` |
| Enqueue, timeout, watchdog | `base_atomos.go`, `base_atomos_mails.go`, `mail.go` |
| Remote calls | `base_remote.go`, `atomos_remote_service.go` |
| Deferred replies | `continuation.go` |
| Monitoring | `runtime_manager.go`, `debug_server.go`, `cmd/atomosctl/` |
| Tests | `sync_deadlock*_test.go`, `wait_manager_test.go`, `runtime_manager_test.go` |
