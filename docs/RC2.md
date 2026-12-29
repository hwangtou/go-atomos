# Atomos v3 RC2 · Production readiness checks

This procedure uses disposable Linux processes, private guests and synthetic ledger data. Never aim the fixtures at a live deployment. Follow the [RC1 runbook](RELEASE_CANDIDATE.md) for a rolling upgrade, rollback, cutover and the original performance criteria. Run from a full Git checkout with the Go, protobuf, worker and browser tools listed there.

## Check the candidate

| Check | Reproduction | What to inspect |
| --- | --- | --- |
| Long calls | Set an absolute `ATOMOS_LOAD_REPORT` and run `make test-load` | Two minutes per transport. Inspect the slowest eight calls over 2 ms local or 10 ms loopback, the count of slow calls and p99. |
| Two hosts | `make test-hosts` | Two distinct Linux boot IDs and addresses, 1,000 mTLS echoes and a confirmed ledger mutation. See setup below. |
| Partition and quorum | `make test-resilience` | An established gRPC connection is severed. A separate three-voter etcd loses two voters while the surviving follower still answers serializable reads. Admission and writes must close and the saved value must survive quorum restoration. |
| External storage | `TestRC2DisasterRecovery` in the same target | SQLite rejects old tokens, wrong activation IDs and stale updates. Only the new generation can advance the ledger. |
| Disaster recovery | Same test, after teardown | Restore a checksummed etcd snapshot and SQLite backup into fresh paths, recover a new writer, verify 42 and advance to 43. |
| Endurance | `make test-endurance` | A continuous 24-hour run and a successful exit. The short CI run checks instrumentation only. |
| Concurrency | `TestRC2Concurrency` in the resilience target | 2,048 live actors, 64 callers and 65,536 verified replies, including contention. Check each mailbox and callback count at the end. |
| Management and transport | `make test-race`, `make test-integration-race`, `make beta-check`, browser check | Review role separation, stale revisions, mTLS and unauthorized operations. |
| Published installation | `make test-published` | A new module cache, the remote generator, new bindings and a working external consumer. No local replacement. |
| Release artifacts | `make package-release` | Test the exact archives and verify SHA-256 before distribution. This target only stages files. |

`make test-resilience` needs Python 3 with sqlite3 and etcdutl 3.6.18. When the tool is absent, the script builds the pinned version in a temporary module. It runs the load smoke test separately to keep embedded etcd metrics isolated. Run the full load tests without competing builds.

### Interpreting pauses

The single-outstanding-call workload records the time from call start to mailbox admission, queue residence, and dequeue through reply for the same request. The last interval includes handler, scheduling and response costs. For the retained outliers, the report intersects the call window with stop-the-world pauses recorded by Go.

Compare runs with the same workload, duration, Go version and CPU limits. Divide `SlowCalls` by `Calls` and multiply by one million to compare slow-call rates at different throughputs. Divide `AllocatedBytes` and `Allocations` by `Calls` to estimate allocation pressure. These totals, `GCCycles` and `GCPauseMS` cover the entire process, including the sampler and embedded etcd.

On Linux, `ThrottlePeriods` counts CPU quota throttling in the cgroup. `StealTicks` reports hypervisor steal time summed across the guest’s virtual CPUs in clock ticks. Run `getconf CLK_TCK` to obtain ticks per second. Each retained call also reports changes in both counters since the preceding sample, normally up to 307 ms earlier. A value of -1 means a counter was missing or reset. Both counters include work outside the measured call. Use a trace to investigate scheduling delays before attributing a particular spike to CPU contention.

Investigate runs with high maxima alongside per-window p99. Repeat on idle hardware and under the expected CPU quota. For a short diagnostic trace use `go test -short -tags 'integration release performance' -run '^TestReleaseLoad$' -trace /path/to/trace.out .` and inspect with `go tool trace`. Keep traces private. Race instrumentation and traces affect service times. Use the independent full-duration run for the agreed single-caller thresholds.

### Private multi-host test

The Linux script expects x86-64 QEMU with TCG, SeaBIOS, GNU cpio, xz, static BusyBox and a Debian cloud-amd64 kernel with matching xz-compressed failover, net_failover and virtio_net modules. It uses the Debian 13 package layout. Set `QEMU_ROOT` to an absolute extracted package root or leave it empty for installed packages. Set `GUEST_KERNEL` to the absolute vmlinuz path. Override `GUEST_MODULES` if the modules are outside the usual versioned directory.

The host builds a static guest test binary and issues a distinct server and client identity per guest. Only public CA material and that guest’s leaf keys enter each image. A private Unix socket connects the two Ethernet devices. There is no second network interface. Each guest has an independent kernel and clock. The owner guest runs one temporary etcd that listens only on the private segment. That fixture assumes an isolated network. Use authenticated TLS for production etcd. The machines share a physical host, so the test cannot establish physical failure-domain isolation or production throughput.

### Restore and storage boundaries

The fixture in [ledger.py](../testdata/release/ledger.py) separates the privileged claim from ordinary writes. The trusted restore hook uses the runtime-provided per-actor write fence and incarnation. A conditional SQL update changes the writer only at a higher generation or for the same activation retry, and only if the checkpoint matches. Fixed-width text represents unsigned IDs without signed overflow. Ordinary writes require exact writer identity and prior balance. Never grant an untrusted caller the ability to claim a generation.

1. Freeze ingress, finish writes and reconcile pending outcomes. Capture both stores at the same application revision. Record hashes, shard assignments, writer generations, cluster identity and backup times in a separately protected manifest.
2. Fence every previous writer before restoring. Verify backup integrity and restore into isolated storage. Compare record counts, balances and application revisions. On a mismatch hold ingress and reconcile from the application journal.
3. Confirm the old cluster is stopped. The fixture revokes recovered leases only inside its exclusive test copy. Never run a blanket revoke on a shared service. Re-establish ownership through normal approvals. Require a generation higher than any acknowledged writer, including writes after the backup.
4. Verify that a stale write fails at the storage boundary, that the recovered account has the expected value and that a newly authorized write succeeds. Only then reopen traffic.

The fixture demonstrates a quiescent backup. SQLite and etcd do not share a transaction. Applications need idempotency or reconciliation for a crash between commits, and a durable generation high-water mark outside a rollback domain for restoring older backups. Reject uncertain writes until reconciled.

### Endurance

Use an uninterrupted worker with a 25-hour timeout. The workload sends 10 mTLS calls per second with a three-second call budget. It checks the reply, admission, managed inventory, memory after GC, goroutines, queued work and pending callbacks. It requires at least 9 calls/s on average. Three consecutive minute samples with backlog, more than 64 additional goroutines or more than 64 MiB of additional heap fail the test. The last sample must also be clean. These are rehearsal limits. Tune production alarms to the application's measured baseline.

```sh
make test-endurance > endurance.log 2>&1
```

Keep the exit status and the final PASS line. An interrupted run has to start over. A suspended environment, partial log, smoke run or sum of shorter runs cannot satisfy the 24-hour check.

## Security review

The transport checks cover node identities, client and server authentication, rejected spoofed calls and restrictions on insecure development nodes. Runtime Manager tests cover bearer authentication, distinct viewer, editor and cluster administrator credentials, stale revisions and opt-in edits. The CLI rejects conflicting editor credentials. Startup rejects role collisions. Authenticated HTTP responses carry no-store and repeated credentials or preconditions fail before dispatch. Retain the negative tests and review [security guidance](SECURITY.md).

Operate from an explicit registry of trusted endpoints. Use a secret manager, protect profiling and logs, rotate credentials, configure etcd access control and verify tenant separation at the deployment boundary. This source and test review covers the framework controls. It does not certify the deployment or its dependencies.

## Verify the published client and stage a release

The default public reference is the post-RC2 runtime at `bc8ddabc662b7a1273d39c403227e9f52d8138ea`. After a new commit is published, run `make test-published PUBLISHED_REVISION=<full-commit-or-tag>` against that exact revision. Go may fail to resolve an untagged v3 module when installing a standalone generator through an implicit latest query. The fixture selects the published pseudo-version in the consumer go.mod first, then installs the matching generator from that module graph. Verify the actual public tag again when it exists.

```sh
export ATOMOS_RELEASE_DIR="$HOME/atomos-archives"
make package-release
```

Use a clean checkout. The default label includes the commit. An explicit `ATOMOS_VERSION` must name an existing v3 tag at HEAD. The Linux archive contains the CLI with embedded GUI, analyzer, generator, supervisor, documentation, conformance cases, protocol, original MIT license and a revision manifest. The source archive is the Git tree. Verify with `sha256sum -c SHA256SUMS` in the output directory. The manual GitHub workflow stages the same files with read-only repository permissions. Neither workflow creates a tag or publishes a release. Review third-party notices and the separate Unix supervisor module before redistribution.
