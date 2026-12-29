# Atomos v3 Alpha 2 call guide

## Upgrade a Go application

Use Go 1.24 or later. Import `atomos "github.com/hwangtou/go-atomos/v3"`
and insert `/v3` before subpackage paths. Keep your application's own
`go_package` path. Regenerate clients and rebuild all nodes from the same
revision. Generated code checks for `GeneratedCodeV3Alpha2` at compile time.
Older nodes lack the new cancellation RPC.

In the runtime checkout, use protoc 29.3 and install the pinned plugins.

```sh
go install google.golang.org/protobuf/cmd/protoc-gen-go@v1.36.10
go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@v1.4.0
go install ./protoc-gen-go-atomos
make generate
make test-client
```

`make test-client` builds the generator from this checkout and generates and
tests Greeter in a temporary module with the Go workspace disabled. To develop
against a checkout before publication, run these commands inside your
application module with the path to your clone.

```sh
runtime=/absolute/path/to/go-atomos
go mod edit -replace=github.com/hwangtou/go-atomos/v3="$runtime"
go mod edit -require=github.com/hwangtou/go-atomos/v3@v3.0.0-alpha.2
protoc -I. -I"$runtime" --go_out=paths=source_relative:. \
  --go-atomos_out=paths=source_relative:. api/hello.proto
go mod tidy
go test ./...
```

This version is a local placeholder resolved by `replace`. After publication,
remove the replacement and select the same released version for the library
and plugin. Existing wire identifiers and error codes are preserved. The
test-only `for_test.proto` descriptor retains its historical package option.
Generation maps it to the v3 module.

## Choose the target

A generated logical reference resolves by name for each new call using the
selected node's routing and lifecycle rules. A later call can reach a
replacement. For a running Greeter named world, use the generated API.

```go
func greet(ctx context.Context, node atomos.CosmosNode, self atomos.SelfID) (*api.HelloReply, error) {
    ref := api.NewGreeterRef(node, "world")
    return ref.SayHello(ctx, self, &api.HelloRequest{Name: "Ada"})
}
```

When several operations must target one activation, pin it once.

```go
ref := api.NewGreeterRef(node, "world")
handle, err := ref.Pin(ctx)
if err != nil {
    return nil, err
}
defer handle.Close()
identity := handle.GetIDInfo()
log.Printf("calling activation %d", identity.InstanceId)
return handle.SayHello(ctx, self, &api.HelloRequest{Name: "Ada"})
```

`Close` is idempotent. It releases the tracker and prevents new calls through
the handle. It leaves the actor and any shared transport running. Editing an
identity snapshot cannot change the target. A stale handle fails on
replacement, lost ownership or loss of its pinned connection.

## Preserve the caller and deadline

Start a root call with a Go context. In a handler, take
`ctx := atomos.CallContext(from)` and pass it with the current actor's own
`SelfID` to nested reference calls. For existing ID methods, pass
`atomos.WithCallContext(ctx)` as a call option. Legacy calls without this
option retain their existing wait tracking.

`atomos.ExecutionFrom(ctx)` returns a copy of the actor and caller identities,
turn, parent turn, request and parent request IDs, trace ID and wait token.
The runtime validates nested calls against the active turn. A new background
context starts a separate root and loses that ancestry. Do not reuse the
handler context after return or lend it to another actor. The wait graph
covers blocking actor calls. It cannot see application locks or arbitrary I/O.

The budget covers lookup, queueing and execution. Sync calls default to ten
seconds, configurable with `SetSyncCallDefaultTimeout`. A shorter context
deadline always wins. Check `ctx.Done()` in long handlers. Remote async
cancellation after admission is best effort over the original connection.
The propagated deadline still applies if that signal is lost. Legacy
persistence or routing hooks may continue after the caller leaves. Lookup
slots bound outstanding resolutions and the runtime releases late trackers.

## Decide what can be retried

Each reference call submits at most once. Generated references reject the
explicit retry option. A rejection before execution means the message handler
did not run. A lost reply, cancellation or timeout after admission can leave
the result unknown. A write may already have committed. Reconcile with
storage or use an application idempotency key before trying again.

Inputs and replies are protobuf snapshots. Finish editing an input before
calling. After submission you may reuse it. Async calls with a callback
return an immediate error on rejection. An accepted callback has one local
terminal result across replies, expiry, cancellation and shutdown. A busy
caller's mailbox can delay callback execution. Shutdown can cancel a queued
completion. A nil callback requests one-way delivery.

## Size the limits

Set limits on the runnable before process startup. Zero selects the default
for that field. Negative values are invalid.

| Resource | Per actor | Per process |
| --- | ---: | ---: |
| Waiting mailbox work | 4,096 | 65,536 |
| Pending callbacks on the caller | 4,096 | 65,536 |
| Outstanding retry work by destination | 1,024 | 8,192 |

```go
runnable.SetResourceLimits(atomos.ResourceLimits{
    ActorQueue: 256, ProcessQueue: 8192,
    ActorCallbacks: 128, ProcessCallbacks: 4096,
    ActorRetries: 32, ProcessRetries: 512,
    CallbackTimeout: 5 * time.Second,
})
```

Pending callbacks default to 30 seconds. Continuations keep their own
deadline. Priority work consumes normal queue capacity. The active handler
is excluded. Lookup slots have a separate process counter capped at
`ProcessQueue`. Each pending callback reserves one completion slot and each
mailbox reserves one exit slot. Duplicate replies cannot fill the mailbox.

Check `errors.Is(err, atomos.ErrHandlerBusy)` for admission pressure or
quarantine. Retry queue exhaustion reports `ErrCodeAsyncRetryQueueFull`.
The manager returns HTTP 429 if actor admission is full. Reduce concurrency
and inspect mailbox depth and callback counts before raising the limits.

## Verify

Run `make test`, `make test-race`, `make test-integration` and
`make test-integration-race`. The focused cases in `call_contract_test.go`
cover local and loopback delivery, payload isolation, a reply dropped after
a write, activation changes, deadlines, cancellation during lookup and after
acknowledgement, overload, duplicate replies and shutdown.
