# Atomos v3 RC3 release checklist

Record the full Git commit, Go version, test outputs and build checksums together. A tag and a production rollout are separate decisions. The fixtures use test identities, synthetic data and disposable services. Do not share them with an application cluster.

## Upgrade from RC2

1. Install a patched Go 1.26.12 or later, the [RC prerequisites](RELEASE_CANDIDATE.md) and etcdutl 3.6.18. The Make targets build a temporary etcdutl if absent. Keep the protoc generators pinned for reproducible code. Update application builders and the generator together. The Go toolchain and dependencies changed, including etcd 3.6.18 and gRPC 1.86.0. An application upgrade does not update an external etcd service.
2. Verify backups, per-actor fencing, shard count, membership compatibility and rollback binaries. Run `make beta-check` and `make test-transitions`. RC3 preserves the Beta API, wire and management baselines. The latter test uses a historical Beta peer and an isolated legacy cutover. For the old numeric error mappings follow the [dedicated migration procedure](MIXED_CLUSTER_ERROR_CODE_MIGRATION.md).
3. Follow [the rolling replacement and rollback sequence](RELEASE_CANDIDATE.md). Drain and replace one node at a time. Stop on an ambiguous owner, unexpected write, stale watch or unrecognized identity. Check new credentials on fresh connections. Keep the previous binary, backup manifest and fence history outside the rollback domain.
4. Run `make rc-check` on a clean Linux checkout. In addition to the RC2 tools, put PostgreSQL server and client binaries, pip-audit 2.10.1 and cargo-audit 0.22.1 on PATH. Run as a non-root user. Keep the output directory printed by the script. The full endurance check and actual guest or host executions are separate. Do not count package preparation as a host run.

## Endurance and retained results

Run the candidate on a dedicated worker that stays awake for at least 25 hours. Give each attempt a fresh path outside the repository. Preserve the original RC2 run independently. The two builds and the two time intervals cannot be combined.

~~~sh
export ENDURANCE_DIR="$HOME/atomos-evidence/$(git rev-parse HEAD)-$(date -u +%Y%m%dT%H%M%SZ)"
make test-endurance-recorded
python3 -B scripts/endurance.py --verify "$ENDURANCE_DIR/endurance.log"
~~~

The runner compiles once, records the Git revision, compiler and binary SHA-256 in `run.json`, then preserves the log and exit code. Only a full pass with at least 777,600 verified replies, continuous sample coverage and a clean final sample qualifies. The verifier also rejects nonzero exits, short runs, repeated starts, missing samples, persistent resource growth and gaps longer than 90 seconds. A started or interrupted job without a terminal result has no pass. See [RC2](RC2.md) for the traffic and memory limits.

The **Endurance** workflow uses a dedicated, isolated Linux x64 self-hosted runner with the label `atomos-endurance`. It needs Git, Python 3.9+, Go build tools and space for test caches. It cannot fit in a six-hour hosted job. Dispatch it on the trusted v3 branch, or set the repository variable `ATOMOS_ENDURANCE=enabled` for runtime pushes once the runner is provisioned. Use an ephemeral worker without production credentials. Completed jobs attempt to upload the evidence even on failure and request 60 days of retention. Preserve external copies for release signoff. A machine failure can prevent upload.

### Independent launch and recovery

On a Linux machine that stays online for the whole run, the recorder can supervise a test independently of the launching terminal. Give each build a new clean worktree, its matching Go toolchain on PATH and a unique evidence directory. The recorder and the tested checkout can have different revisions. Preserve the recorder alongside the evidence. Use the foreground Make target in CI so the worker waits for the result.

~~~sh
source_tree=/path/to/clean/checkout
evidence_dir="$HOME/atomos-evidence/$(git -C "$source_tree" rev-parse HEAD)-$(date -u +%Y%m%dT%H%M%SZ)"
python3 -B scripts/endurance.py --detach --source "$source_tree" "$evidence_dir"
python3 -B scripts/endurance.py --status "$evidence_dir"
# After the test exits
python3 -B scripts/endurance.py --verify "$evidence_dir/endurance.log"
~~~

Check the directory and the adjacent .launcher.log. A successful launch only confirms the recorder started. Inspect build.log, run.json and the first sample before leaving the machine. The recorder uses a separate session, closes its input and writes its own files. It records process IDs, hashes, progress, exit status and a heartbeat every ten seconds. Check status on the originating host. A defunct process, missing recorder or stale sample is an interruption. Verification also checks the final manifest and log hash for recorded attempts.

An independent session cannot protect against host suspension, an environment reset or forced termination. Use a dedicated always-on worker if the workspace may suspend. An abrupt stop may leave a partial directory without an exit file. Preserve it and start a new full attempt in another directory. Never splice the samples or resume a partial run.

## Database and recovery

~~~sh
export PATH="$(pg_config --bindir):$PATH"
make test-postgres
make test-resilience
~~~

The PostgreSQL fixture creates a clean cluster under a private temporary directory with no TCP listener. Local trust is for this isolated socket only. Tests exercise a real shard handoff, restore etcd and a PostgreSQL custom-format dump, re-establish a higher generation, reject both obsolete writers and check the new balance. The actor role can invoke a constrained conditional increment. It cannot change writer identity directly. A separate test races two database sessions with identical preconditions using full-width unsigned tokens.

The older-backup subtest restores a second copy with ingress closed. It compares the restored balance and generation with a later acknowledged state in a separate fixture database. It rejects a reused token, reconciles one known increment under a higher generation, forces PostgreSQL recovery from its write-ahead log and checks a reversible schema change. After reopening the database to the application role it rejects prior writers and duplicate increments. The two databases share one temporary server. Production needs a durable journal and generation record outside the failed storage domain.

The initial snapshot assumes quiescent backups. Before rollout, verify the actual database roles, stale-write rejection, idempotency, checkpoint reconciliation, restore retention and generation high-water mark in the target environment. Never revert the generation along with an older backup. See [storage boundaries](RC2.md#restore-and-storage-boundaries). PostgreSQL and etcd have independent commit boundaries.

### Generation integrity

The first successful claim stores 2 as the next generation. A stored 0 or 1, a record for another actor or shard, a successor at or below the last acknowledged fence, or a missing record for an active halt requires investigation. A new claim must leave room for its successor in the unsigned 64-bit counter. The final value is reserved to signal exhaustion. A failed claim leaves the existing ownership and counter in place. A shard transfer also checks each actor’s write generation independently of the shard’s routing fence.

On a rejected claim, keep traffic closed for the affected identity. Preserve the records, checkpoints and external writer history. Reconcile from a trusted generation record before retrying. Never clear or reset the counter. If no higher token exists, retire the identity through a controlled migration to a new storage namespace. A complete rollback of every copy of a counter cannot be detected from that counter alone.

## Concurrency and security

~~~sh
export ATOMOS_CONCURRENCY_REPORT="$HOME/atomos-concurrency.json"
make test-sustained
make test-security
pip-audit --disable-pip --no-deps -r worker/python/requirements.txt
cargo audit -f worker/rust/Cargo.lock
~~~

Three Go nodes share one process. Two clients alternate calls across 2,048 distinct ledgers over mTLS. Each of the 64 callers checks the returned identity. The test records two minutes after warming both connections, checks readiness once a second and verifies that no work remains. The p99 is an upper bound in 100-microsecond bins. The separate 5-second race smoke uses 64 actors and eight callers. Neither workload replaces the [single-caller targets](../conformance/v3/targets.json). Run all timed tests serially without competing builds. Choose deployment deadlines using the real request mix and concurrency.

The security gate verifies the Go module caches and checks reachable advisories for both modules, including tagged tests. Run the Python check on pinned packages and the Rust check on the lockfile. Recheck transitive packages in deployment images. Advisory results are time-dependent.

For client CA rotation, install a verified trust bundle with both issuers, roll the servers, switch client leaf credentials, reconnect clients and then remove the old issuer on every server. Verify old clients fail on fresh connections. For Manager rotation, generate separate viewer, editor and administrator credentials. Replace them through a secret manager and restart each node. Verify the old viewer gets HTTP 401 and old or wrong-role write credentials get 403 with a valid viewer. Valid write credentials without a revision must reach 428 without any mutation. Close existing sessions and confirm audit identity and access at every management endpoint. These checks exercise restart-based rotation. They do not imply live credential reload. Review [deployment security](SECURITY.md), etcd TLS and ACLs, network policy, profiling exposure and secret handling independently.

## Two isolated machines

Use `make test-hosts` for the private QEMU rehearsal described in [RC2](RC2.md#private-multi-host-test). Use `make prepare-physical-hosts` on a Linux x64 controller to check packaging locally. That command creates separate short-lived leaf keys and verifies both payloads without SSH. It deletes the temporary packages on exit.

For a real rehearsal, prepare two disposable Linux x64 hosts in distinct failure domains. Confirm physical placement in the infrastructure inventory. Different kernel boot IDs alone cannot prove separate hardware. Use non-root local accounts, known SSH host keys, GNU tar and timeout, synchronized clocks and a writable executable temporary directory. Use an isolated private IPv4 segment with no untrusted tenants. Restrict TCP 2379 on the owner to the peer and owner, and allow the two hosts to reach each other's dynamically selected actor ports. The temporary coordinator is plaintext on this private segment. Actor RPC uses mutual TLS. Never point this fixture at a shared network.

~~~sh
export ATOMOS_OWNER_SSH=owner-lab ATOMOS_PEER_SSH=peer-lab
export ATOMOS_OWNER_IP=10.44.0.1 ATOMOS_PEER_IP=10.44.0.2
make test-physical-hosts
~~~

Use configured SSH aliases and the hosts' assigned private addresses. The command uses strict host-key checking, transfers just the role's credentials and test binary, launches both processes and cleans up temporary paths. The owner starts a fresh embedded etcd. A per-run key separates discovery attempts. The peer checks transport readiness before resolving the ledger. It verifies 1,000 echoes and issues exactly one mutation. Both roles must report balance 41 and successful exits. Preserve both boot IDs and validate teardown. Destroy the lab hosts after the rehearsal.

## Stage and verify

Use `make test-published PUBLISHED_REVISION=<published-sha>` with an actual public revision. CI uses the pushed v3 SHA. Pull requests use the last known public fallback and exercise local changes through the separate consumer test. Test the exact tag again after publication.

Set `ATOMOS_RELEASE_DIR` to an empty path outside the checkout and run `make package-release`. Verify `sha256sum -c SHA256SUMS` inside the resulting directory. The Linux archive includes toolchain metadata, the Git revision and Go build information for each tool. Check third-party notices before redistribution. Keep the source, binaries, logs and release decision together. Hold stable publication until the exact candidate has passed endurance, recovery, compatibility, load and deployment review.

### Redistribution review

Packaging requires Python 3.9 or newer. It verifies the module cache for both Go modules and includes THIRD_PARTY_NOTICES.txt in the Linux archive. This file collects the Go runtime license and the license, patent, author and notice texts from the module versions linked into the four executables. Preserve the project MIT license and these notices when redistributing the binaries. Check new dependencies and assets again when a tool or version changes.

The 61476b5 Linux build linked 21 Go modules. The primary license files covered eight Apache 2.0, ten BSD three-clause and three MIT modules. The inventory also includes the YAML dependency’s libyaml license and the nested gRPC Gateway casing license. The Manager web assets ship from this repository. The optional Python and Rust workers and external databases are outside this binary package. Review any separately distributed images or worker packages on their own.
