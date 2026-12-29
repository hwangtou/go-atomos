# Cluster admission and recovery in v3 Alpha 1

## Upgrading a deployment

**This is a coordinated cutover.** Before starting v3, stop writers on the old
deployment and back up the application store and etcd. Never run two clusters
against the same writable actor data. Keep the previous state and credentials
available for rollback. Rehearse any data migration on a copy first.

1. Configure a separate etcd identity and a dedicated v3 trust root. Issue a
   per-node client certificate with an `atomos://cosmos/node` URI SAN. Configure
   the server and client certificates as described in [SECURITY.md](SECURITY.md).
   Use separate keys and certificates for v2. An etcd prefix alone cannot
   distinguish deployments that share certificates or unrestricted credentials.
2. Choose a lifecycle mode explicitly on every clustered runnable. For stateful
   singletons start with per-atom strict ownership. A standalone process still
   starts without this setting.

   ```go
   runnable.SetLifecycleMode(atomos.LifecycleModePerAtomStrict).
       SetClusterIdentity("payments.prod", 1)
   ```

   The ID defaults to the Cosmos name and the configuration epoch defaults to
   1. Use letters, digits, dots and underscores in the ID. All nodes must use
   identical values. The epoch is a configuration generation, independent of
   process startup IDs and actor fencing generations.

3. For shared ownership choose `LifecycleModePerShardStrict` and call
   `SetLifecycleShardCount` with the same positive count on every node. The
   default count is 64. Keep the count stable across restarts. The hash takes
   the UTF-8 element name, one zero byte and the UTF-8 atom name in that order,
   computes FNV-1a 64 and reduces the unsigned value modulo the shard count.
   `LifecycleModeLegacyUnsafe` is an explicit compatibility choice for
   applications that implement their own placement and ownership.
4. Limit etcd access to the intended deployment. Discovery and version locks
   use `/atomos/v3/cosmos/<cosmos>/node/`. If you use etcd TLS provisioning,
   the four keys `cluster_server_cert`, `cluster_server_key`,
   `cluster_client_cert` and `cluster_client_key` are now under
   `/atomos/v3/tls/`. Prefer per-node certificate files. The runtime never
   falls back to the v2 discovery path or unversioned TLS keys. Existing v3
   lifecycle records stay under `/cosmos/<cosmos>/lifecycle/`. Preserve those
   records and their fencing generations.
5. Start one node and verify its manifest and readiness before admitting
   the rest. Check `/readyz` for traffic and `/placementz` for new actors.
   A configuration mismatch fails startup with `ErrCodeCosmosConfigInvalid`.
   To roll back, stop v3 writers first and reconcile writes before restoring
   the old deployment. Changing shard counts or ownership semantics requires
   a planned state migration. Never delete a manifest to force a live join.

## Contract on the wire

The first node creates a persistent JSON manifest using an etcd transaction at
`/atomos/v3/cosmos/<cosmos>/contract`. Competing starters compare against the
winner before acquiring version locks or listening. Alpha 1 requires identical
manifest bytes. The configuration epoch is never incremented automatically.
The following example is the complete manifest for a Cosmos named `payments`
using the example configuration and mTLS.

```json
{"cluster_id":"payments.prod","cosmos":"payments","configuration_epoch":1,"protocol_min":3,"protocol_max":3,"required_capabilities":["rpc-contract-v1","wait-probe-v1","fenced-activation-v1","ownership-progress-v1"],"lifecycle_mode":"per-atom-strict","shard_count":64,"shard_hash":"fnv1a64-element-nul-atom-mod","mutual_tls":true}
```

Hash exactly the compact UTF-8 JSON bytes stored in etcd, without a trailing
newline. Encode SHA-256 as lowercase hexadecimal. Use the following values
when implementing a peer in another language.

| Location | Required values |
| --- | --- |
| Discovery registration | `CosmosNodeVersionInfo.protocol_version` = 3, `cluster_contract` = digest, matching Cosmos and node identity |
| gRPC metadata | One `atomos-protocol` value of `3` and one `atomos-contract` value with the digest on every unary call |
| RPCs with `CosmosArgs` | Include the message and set `protocol_version` to 3 |

Updates, including drain and discovery snapshots after reconnect, invalidate
incompatible routes. Authentication and administrator checks precede the
contract check. The digest is public compatibility information. It grants no
authority. Missing or incompatible versions on authenticated calls return gRPC
`FailedPrecondition` before any handler runs. This includes asynchronous
callbacks, deadlock probes, direct calls and administration. Existing protobuf
service names, field numbers and numeric application errors are preserved.

## Recovering a sibling after a shard transfer

Moving one actor transfers its shard fence. Other actors on the shard may
still have individual ownership records on the old node. Lookup now reads
the atom and shard records at one etcd revision. If they disagree, lookup
returns an unknown state, the obsolete ID and `ErrTakeoverRequired` (6008).
Use that ID only as a recovery precondition. Ordinary Get, Spawn and replay of
a prior successful operation cannot make the old activation runnable.

Choose a destination under the application's recovery policy. Submit an
explicit `CosmosTakeoverAtom` with the expected old ID and a new operation ID.
Reuse that same operation ID and payload to resolve a lost response. If the
expected identity has changed, re-read ownership before making another
decision. Takeover does not reconstruct memory-only state automatically.
Use durable storage that atomically rejects stale write generations.
The shard fence, actor incarnation and persistence generation have different
lifetimes.

## Ownership uncertainty

Ordinary messages use the local ownership cache. Every second the runtime
samples a linearizable revision and asks the ownership stream to report
progress. Only an applied batch reaching that revision or a watch progress
notification proves catch-up. A newly established watch starting beyond the
current revision uses a leased marker to advance the stream. Custom etcd
adapters without `RequestProgress` use such a marker for each probe.

An initial consistent snapshot permits bounded startup. A failed probe,
watch closure, compaction or four seconds without proven progress closes
strict admission. Recovery rebuilds both caches at one revision and waits for
a stream confirmation. A silent lease expires locally at two thirds of the
last acknowledged TTL. The standard TTL is 20 seconds. These bounds limit the
uncertainty window. Storage fencing is still required for writes that overlap
a transfer. See the [manager guide](RUNTIME_MANAGER.md) for operator signals.
