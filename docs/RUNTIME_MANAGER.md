# Atomos runtime manager

Build the CLI and its embedded browser console with Go 1.24 or later.
There is no separate web build. Run the manager on the operator's workstation.

## Try two nodes locally

From the repository root, run the following commands in one shell.
The demo starts two independent processes with separate working directories.
The console can also monitor nodes in a real cluster.

```sh
go build -o /tmp/atomosctl ./cmd/atomosctl
go build -o /tmp/greeter ./examples/hello_world
export ATOMOS_DEBUG_TOKEN="$(openssl rand -hex 32)"
export ATOMOS_EDITOR_TOKEN="$(openssl rand -hex 32)"
HELLO_NODE=north HELLO_DEBUG_ADDR=127.0.0.1:9099 /tmp/greeter &
north=$!
HELLO_NODE=south HELLO_DEBUG_ADDR=127.0.0.1:9100 /tmp/greeter &
south=$!
nodes=127.0.0.1:9099,127.0.0.1:9100
/tmp/atomosctl list "$nodes"
/tmp/atomosctl ui "$nodes"
```

Open the full URL printed by the last command on the same machine. Select
**north → Greeter → world → Inspect**. Change the greeting, review the current
and proposed JSON and apply the change. The editor reloads the result from
the actor. Press Ctrl+C to stop the console. Check the result in the shell.

```sh
node=127.0.0.1:9099
/tmp/atomosctl inspect "$node" Greeter world
# With jq installed, get a fresh revision immediately before the edit.
rev=$(/tmp/atomosctl inspect "$node" Greeter world | jq -er .Revision)
echo '{"greeting":"Welcome"}' | /tmp/atomosctl edit "$node" Greeter world "$rev" -
/tmp/atomosctl snapshot "$nodes"
/tmp/atomosctl watch "$nodes"
# After stopping watch with Ctrl+C
kill "$north" "$south"
unset ATOMOS_DEBUG_TOKEN ATOMOS_EDITOR_TOKEN
```

Use `-` in the atom position for an element. The last argument to `edit`
accepts a JSON file or `-` for standard input. Omit the editor token from
the manager's environment to start a read-only session.

## Connect your application

1. Enable the existing debug server on each node using the `_debug_server`
   customization key. Set `_debug_server_token` to a strong secret. A
   non-loopback listener also requires `_debug_server_cert` and
   `_debug_server_key`. Restrict network access to operators. The bearer
   grants access to the whole debug server, including pprof.
2. To allow writes, register each operator on the runnable before startup.
   For example, call `r.SetRuntimeEditor("oncall", os.Getenv("ONCALL_SECRET"))`.
   Use a distinct random secret for each operator. Blank names and secrets
   shorter than 24 bytes after trimming are ignored. The reader credential
   cannot double as an editor credential.
3. On the operator's workstation set `ATOMOS_DEBUG_TOKEN` and, for writes,
   `ATOMOS_EDITOR_TOKEN` to the corresponding secrets. These environment
   names configure the CLI. The hello_world example also reads them on the
   server. Other apps must explicitly configure their own runnable.
4. Run `atomosctl ui https://node-a:9099,https://node-b:9099` or use the
   same addresses with `list`, `watch` and `snapshot`. Use trusted origins
   sharing the same credentials. Run separate sessions for separate trust
   domains. The client checks server certificates and refuses redirects.
   HTTP is restricted to loopback. The UI flags discovered peer names missing
   from the live inventory. Supply their management addresses explicitly so
   discovery cannot redirect credentials.

The browser connects to a loopback port with a random session key. Treat
the printed link as a credential for the lifetime of the process. The
browser receives the key in a URL fragment and stores it in session storage.
Node credentials stay in the CLI process. Keep terminal output private.
Stop the manager to revoke the session.

## Decide what operators can see and change

Inventory works without application hooks. For application state, implement
one or both methods on each element or atom type. See the
[working example](../examples/hello_world/manager.go).

```go
func (a *greeterAtom) InspectRuntime() (json.RawMessage, error) {
    return json.Marshal(map[string]string{"greeting": a.greeting})
}

func (a *greeterAtom) UpdateRuntime(data json.RawMessage) error {
    var v map[string]string
    if json.Unmarshal(data, &v) != nil || len(v) != 1 ||
        strings.TrimSpace(v["greeting"]) == "" || len(v["greeting"]) > 80 {
        return errors.New("invalid greeting")
    }
    a.greeting = v["greeting"]
    return nil
}
```

Both methods run on the actor mailbox. Return deterministic, redacted JSON
and validate the complete replacement before changing anything. Keep the
hooks short and avoid blocking calls. The runtime cannot undo partial
mutations or persist changes on your behalf. The demo edits in-memory data.
Each registered operator can edit **all** enabled actors on that node.
Executed edits log the operator, actor, instance and status without the JSON.

An inspection returns `Data`, `Revision` and `Editable`. An edit checks the
revision again on the mailbox, including process startup, instance, turn
and a digest of the data. Even a business turn that leaves the data unchanged
can invalidate a revision. After an HTTP 412, reload and reconcile the new
state. After a timeout or disconnect, inspect before retrying. A queued
request can be removed, but an executing change may have taken effect.

## Reading node readiness

Use `atomosctl list`, `watch` or the **Nodes** tab for liveness, serving and
placement. A draining node can serve existing actors while refusing new
placements. A strict node with a stalled ownership watch stays live and
closes both serving and placement. Check the reason codes before restarting
or transferring an actor.

| Reason | Operator check |
|---|---|
| `not_running` | Check process startup or shutdown. |
| `draining` | Let existing work finish and place new actors elsewhere. |
| `membership_unhealthy` | Verify etcd registration and discovery connectivity. |
| `lease_unconfirmed` | Confirm lease renewal or re-registration. |
| `ownership_watch_stale` | Check stream progress and wait for resynchronization. |

The node's `Readiness.WatchRevision` is a decimal string. `WatchAgeMS` measures
the age of the last verified ownership sample. A quiet cluster can confirm the
same revision repeatedly. Standalone and legacy nodes have no ownership
watch. See [cluster recovery](CLUSTER_ALPHA1.md) for the admission bounds.

## Manage shards

For a managed strict-shard cluster, configure trusted endpoints in a local
JSON registry. Run `atomosctl cluster @nodes.json` to see the actor directory,
peer topology, observed wait paths, shard generations and recovery phases.
The console adds **Shards**, **Directory** and **Audit** tabs. Discovered peers
are informational. The client contacts only origins in the supplied list.

A viewer can preview affected actors and blockers. Approval requires a
separate administrator credential and the exact preview revision. The
state editor credential grants no move permissions. See the
[managed shard guide](CLUSTER_ALPHA3.md) for the registry format, full
commands, limits and recovery procedures.

## HTTP and monitoring reference

| Endpoint | Result |
|---|---|
| GET /livez | Running process |
| GET /readyz | Readiness for current actors |
| GET /placementz | Readiness to accept new actors |
| GET /healthz | Plain text compatibility check for serving health |
| GET /runtime | Node health, uptime, heap, goroutines, peers, actors, queues, pending callbacks, waits and recent events |
| GET /debug/atomos/waits | Active tracked dependencies |
| GET /debug/atomos/deadlocks | Last 64 cycle, timeout and watchdog events on this process |
| GET /debug/atomos/slow-handlers | Actors busy for at least one second |
| GET /actor?element=Greeter&atom=world | Opt-in JSON view and quoted ETag |
| PUT /actor?element=Greeter&atom=world | Replace the view and return a fresh snapshot |

Each readiness probe returns the same JSON readiness object with status 200
or 503 for the requested dimension. The legacy `/healthz` follows `IsHealthy()`.

Send `Authorization: Bearer <debug token>`. Actor state requires a configured
token even on loopback. PUT also requires `X-Atomos-Editor`, a quoted
`If-Match` ETag and `Content-Type: application/json`. Views and writes are
limited to 1 MiB. A state request has a three-second budget. Missing
preconditions return 428, validation failures return 422, and busy management
slots return 429.

The browser and watch command refresh approximately every two seconds.
Snapshots are per node and can reflect different instants. The inventory
enumerates all local elements and atoms. Browser pagination is client-side.
For large installations account for polling cost and the CLI's 32 MiB
per-node response limit. Use `snapshot` for automation. Both `list` and
`snapshot` return a nonzero status if a node fails and retain reachable
nodes in the output. See [deadlock guidance](DEADLOCK.md) for diagnosis.
