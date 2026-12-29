# Managed shards in v3 Alpha 3

Managed placement is opt-in. A new node adds capacity for new shards.
Existing actors stay where they are until an administrator approves a move.
A crash recovery needs authoritative lease loss and a new approval. It can
finish without contacting the failed process.

## Deployment

Follow [cluster admission](CLUSTER_ALPHA1.md) and [call migration](CALLS_ALPHA2.md)
first. Use the same runtime revision, shard count, and placement rules across
the deployment. The new capability and rule digest are part of the persistent
cluster manifest. Enable this feature on a fresh managed cluster or perform a
coordinated cutover with an empty actor inventory, backups and a new cluster
namespace. Existing Alpha 2 owner records have no durable recovery inventory.
Do not delete a live cluster manifest or reuse a writable application store
across two deployments.

Configure the runnable before starting it. The example assumes an existing
cluster configuration with TLS, credentials and element implementations.

```go
runnable.SetLifecycleMode(atomos.LifecycleModePerShardStrict).
    SetLifecycleShardCount(256).
    SetShardPlacement(atomos.ShardPlacement{
        Weight: 2,
        Capacity: 500,
        Labels: map[string]string{"region": "east"},
        Rules: map[string]atomos.PlacementRule{
            "Account": {RequiredLabels: map[string]string{"region": "east"}},
        },
    }).
    SetClusterAdministrator("on-call", os.Getenv("ATOMOS_ADMIN_TOKEN"))
```

Use the stable shard count chosen for your deployment. Keep configuration
maps immutable after startup. Weight defaults to one. Capacity counts
admitted actors on this node, including actors being restored. Zero capacity
means unlimited. A rule can also specify a single `PinnedNode`.

* The lease-backed membership entry names the node, startup, element support,
  weight, labels, capacity and placement readiness. Wait for the process to
  start before submitting initial managed spawns.
* For a new shard, the application router can choose a candidate. Otherwise
  the eligible node with the lowest weighted rendezvous score wins. The
  input is the decimal shard ID, a zero byte and the UTF-8 node name. The
  high 52 bits of SHA-256 yield a uniform midpoint in (0, 1). The score is
  the negative natural logarithm of that value divided by node weight.
* A live shard owner takes precedence. The actual claim rechecks eligibility,
  capacity and the directory revision. A draining node cannot receive new
  placements. If a lease disappears, durable entries prevent an ordinary
  spawn from silently recreating a lost actor. Use the recovery preview.
* Management and resolution consult etcd. Admitted messages continue to use
  direct delivery and the local ownership watch.

## Choose a recovery policy for every actor

Register `SetActorRecovery(element, atomos.ActorRecovery{...})` on every
eligible node. Use `ModeFor(name)` when names within one element differ.
Choose deterministic policies. The durable entry records the original mode.

| Mode | Requirements and failure behavior |
| --- | --- |
| `MemoryOnly` | Default. Preview blocks the whole shard and names the actor. Decide how to export or reconstruct its state, or intentionally halt it while still live. There is no automatic data-loss override. |
| `Disposable` | Supply `Prepare` to create fresh spawn arguments. The application explicitly accepts loss of transient state. |
| `Checkpointed` | Supply `Snapshot`, `Validate` and `Prepare`. A missing, corrupt or incompatible checkpoint blocks crash recovery. |

`Snapshot` executes in the actor's serial mailbox after admission closes.
Return a compact, versioned representation of durable state. Validate the
schema, identity and application invariants. Use
`process.SaveActorCheckpoint(ctx, self.GetIDInfo(), data)` during normal
operation to set the crash recovery point. An orderly move takes a final
snapshot. A crash can recover only the most recent successful checkpoint.
The runtime compares the exact actor and shard records in the write transaction.
An obsolete writer cannot change a replacement's checkpoint.

`Prepare(id, writeFence, data)` receives a new activation and a per-actor
monotonic storage generation. It returns typed spawn arguments. Use this
hook to install the external writer fence and decode or load state before
spawn. Recovery skips the usual AutoData read. Make both hooks safe to retry.
For external storage, atomically reject older generations and mismatched
incarnations on **every write**. The runtime cannot enforce a database
constraint outside its own stores. Managed halt persistence requires
`FencedAtomAutoData`. A retired source skips automatic halt persistence.
Application side effects in `Halt` still need their own guards.

## Operate the cluster

Configure the authenticated debug server on each node. Set the viewer
credential in `ATOMOS_DEBUG_TOKEN`. State editing separately requires
`SetRuntimeEditor` and `ATOMOS_EDITOR_TOKEN`. Cluster administration requires
`SetClusterAdministrator` and `ATOMOS_ADMIN_TOKEN`. Use distinct, randomly
generated secrets of at least 24 characters for each elevated role.
Keep each workstation's console session link private.

Save local trusted endpoints in a JSON file, for example `nodes.json`.

```json
[
  {"Cosmos":"payments","Node":"west","URL":"https://west.example.org:9099"},
  {"Cosmos":"payments","Node":"east","URL":"https://east.example.org:9099"},
  {"Cosmos":"payments","Node":"north","URL":"https://north.example.org:9099"}
]
```

Only configured origins receive credentials. The client verifies named
registry entries against the reported node and Cosmos. Never put untrusted
URLs in the registry. HTTP is limited to loopback, redirects are refused,
and discovered peers only produce topology information and missing-node
warnings. Comma-separated trusted origins are still accepted.

```sh
atomosctl cluster @nodes.json
atomosctl ui @nodes.json
atomosctl preview @nodes.json east 42 preview
atomosctl apply @nodes.json east 42 preview "$REVISION"
```

Use the exact `Revision` from the preview. Inspect all affected actors and
blockers before approval. A target with insufficient capacity, incompatible
policies or a new startup requires another preview. After a lost HTTP
response, inspect the durable operation ID and phase before taking action.
The console uses the same API. Open **Shards**, choose **Plan**, select the
destination, then **Preview**. Approval is shown only in an administrator
session with no blockers. **Directory** shows actor location and recovery
mode. **Nodes** shows capacity, readiness and peers. **Active waits** connects
observed edges within each Cosmos. **Audit** shows the latest 50 phase
records. Each approval attempt is also recorded in the node log.

### Resume or cancel

| Durable phase | Next action |
| --- | --- |
| planned | The source enqueues FIFO barriers. Pending callbacks delay the barrier. |
| quiesced | The source snapshots checkpointed actors while delivery is paused. |
| checkpointed | The target atomically acquires a higher shard fence, reserves writer generations and stages every actor as spawning. |
| transferred | The old source retires. The target validates and restores actors. Partial restoration is hidden from routing. |
| restored | The destination compares the lease and actor generations, then publishes all actors as running in one transaction. |
| ready | New logical calls resolve to the replacement. Prior pinned handles fail. |

The controller checks approved operations once a second and retries failed
phases. `ManualSteps: true` delegates this to an orchestrator calling
`AdvanceShardMove` on the appropriate process. This mode is also used for
fault tests. A source that still owns the shard can cancel before transfer.

```sh
atomosctl preview @nodes.json west 42 cancel
atomosctl apply @nodes.json west 42 cancel "$CANCEL_REVISION"
```

After transfer, finish on the destination or wait for authoritative lease
loss and approve recovery on another target. The next transfer advances the
fence again. Never resume an old writer manually. For planned maintenance,
move shards and verify readiness before allowing the drain deadline to
expire. Drain alone cannot preserve an actor's application state.

## Alpha limits and verification

A single move is limited to **20 actors per shard** and **32 KiB per
checkpoint** to bound the etcd transaction. Larger states should use a
validated pointer to externally fenced storage. A larger shard is reported
as blocked. Size shards before deployment. Protect etcd access and backups
as application data. Retain or archive audit records according to your policy.

Run `make test`, `make test-race`, `make test-integration` and
`make test-integration-race`. For a focused recovery run, use
`go test -race -tags integration -run '^TestManaged' .`. With Node,
Playwright and Chromium installed, run
`go test -tags 'integration browser' -run '^TestManagedBrowser$' -count=1 .`.
Set `CHROMIUM_PATH` if Chromium is installed outside `/usr/bin/chromium`.
