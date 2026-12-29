//go:build integration && release && rc2

package atomos

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"
	"go.etcd.io/etcd/server/v3/embed"
	"google.golang.org/protobuf/proto"
)

type ledgerWriter struct{ generation, incarnation uint64 }

// Both engines exercise the same activation, checkpoint and recovery sequence.
type ledgerDatabase interface {
	apply(ledgerWriter, string, string) (string, error)
}

type sqliteLedger string

var errLedgerRefused = errors.New("ledger rejected writer or stale balance")

func (db sqliteLedger) apply(w ledgerWriter, op, value string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "python3", "testdata/release/ledger.py", string(db), op,
		strconv.FormatUint(w.generation, 10), strconv.FormatUint(w.incarnation, 10), value).CombinedOutput()
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 3 {
		return "", errLedgerRefused
	}
	return strings.TrimSpace(string(out)), err
}
func (w ledgerWriter) assert(t *testing.T, db ledgerDatabase, op, value, want string) {
	t.Helper()
	got, err := db.apply(w, op, value)
	if want == "refused" {
		if errors.Is(err, errLedgerRefused) {
			return
		}
	} else if err == nil && got == want {
		return
	}
	t.Fatalf("%s got %q (%v), expected %s", op, got, err, want)
}

func copyLedger(t *testing.T, from, to string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "python3", "testdata/release/ledger.py", from, "copy", to)
	if out, e := cmd.CombinedOutput(); e != nil {
		t.Fatalf("SQLite backup: %s %v", out, e)
	}
}

// Take the write token from Prepare, never from an untrusted caller or
// from a shard's shared fence. Do not admit the actor until storage agrees.
func ledgerNode(t *testing.T, ee *embeddedEtcd, name string, db ledgerDatabase) *CosmosProcess {
	return movementNode(t, ee, name, true, nil, func(r *CosmosRunnable) {
		policy, _ := r.recoveryFor(ForTestAtomosName, "ledger")
		policy.Prepare = func(id *IDInfo, w uint64, b []byte) (proto.Message, error) {
			value, err := db.apply(ledgerWriter{w, id.Incarnation}, "claim", string(b))
			if err != nil {
				return nil, err
			}
			return &ForTestSpawnArg{Name: value}, nil
		}
		r.SetActorRecovery(ForTestAtomosName, policy)
		r.implements[ForTestAtomosName].AtomHandlers["Greeting"] = func(from ID, to Atomos, in proto.Message) (proto.Message, error) {
			a := to.(*testRunnableAtom)
			if in.(*ForTestGreetingI).GetNested().GetName() == "add" {
				id := a.self.GetIDInfo()
				local, err := a.self.(*AtomLocal).atomos.process.lifecycle.localActor(id)
				if err != nil {
					return nil, err
				}
				value, err := db.apply(ledgerWriter{local.writeFence, id.Incarnation}, "increment", a.recoveryValue)
				if err != nil {
					return nil, err
				}
				a.recoveryValue = value
				if err = local.atomos.process.SaveActorCheckpoint(CallContext(from), id, []byte(value)); err != nil {
					return nil, err
				}
			}
			return &ForTestGreetingO{Nested: &ForTestData{Name: a.recoveryValue}}, nil
		}
	})
}

func ledgerCall(t *testing.T, p *CosmosProcess, op, want string) ledgerWriter {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	pin, err := NewForTestAtomosRef(p.local, "ledger").Pin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer pin.Close()
	out, err := pin.Greeting(ctx, p.local, rcMessage(op))
	if err != nil || out.GetNested().GetName() != want {
		t.Fatalf("%s %v %v", op, out, err)
	}
	actor, err := p.lifecycle.localActor(pin.GetIDInfo())
	if err != nil {
		t.Fatal(err)
	}
	return ledgerWriter{actor.writeFence, pin.GetIDInfo().Incarnation}
}

func restoreCoordination(t *testing.T, snapshot string) *embeddedEtcd {
	t.Helper()
	cfg := embed.NewConfig()
	cfg.Dir = filepath.Join(t.TempDir(), "restored")
	cfg.ListenPeerUrls = []url.URL{{Scheme: "http", Host: fmt.Sprintf("127.0.0.1:%d", reserveLocalPort(t))}}
	cfg.AdvertisePeerUrls = cfg.ListenPeerUrls
	cfg.InitialCluster = cfg.InitialClusterFromName(cfg.Name)
	cfg.ListenClientUrls = []url.URL{{Scheme: "http", Host: "127.0.0.1:0"}}
	cfg.LogLevel = "error"
	cmd := exec.CommandContext(t.Context(), "etcdutl", "snapshot", "restore", snapshot, "--data-dir", cfg.Dir, "--name", cfg.Name,
		"--initial-cluster", cfg.InitialCluster, "--initial-advertise-peer-urls", cfg.ListenPeerUrls[0].String())
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("restore: %s %v", out, err)
	}
	srv, err := embed.StartEtcd(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	select {
	case <-srv.Server.ReadyNotify():
	case <-time.After(15 * time.Second):
		t.Fatal("restore timeout")
	}
	endpoint := srv.Clients[0].Addr().String()
	cli, err := clientv3.New(clientv3.Config{Endpoints: []string{endpoint}, DialTimeout: 3 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	// This is exclusively a fresh, isolated restore. The original test
	// cluster and its writers have exited before any recovered lease is revoked.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	leases, err := cli.Leases(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, lease := range leases.Leases {
		if _, err = cli.Revoke(ctx, lease.ID); err != nil {
			t.Fatal(err)
		}
	}
	return &embeddedEtcd{server: srv, client: NewEtcdClientV3(cli), endpoint: endpoint}
}

func TestRC2DisasterRecovery(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "live.sqlite")
	backup := filepath.Join(dir, "backup.sqlite")
	testLedgerRecovery(t, sqliteLedger(db), func(t *testing.T) {
		copyLedger(t, db, backup)
	}, func(t *testing.T) ledgerDatabase {
		restored := filepath.Join(dir, "restored.sqlite")
		copyLedger(t, backup, restored)
		return sqliteLedger(restored)
	})
}

func testLedgerRecovery(t *testing.T, db ledgerDatabase, save func(*testing.T), restore func(*testing.T) ledgerDatabase) {
	snapshot := filepath.Join(t.TempDir(), "etcd.db")
	var old, current ledgerWriter
	// The subtest boundary ensures cleanup, including both writers and the
	// original etcd server, is complete before the restore begins.
	if !t.Run("backup", func(t *testing.T) {
		ee := newEmbeddedEtcd(t)
		a := ledgerNode(t, ee, "blue", db)
		id, err := SpawnForTestAtomosAtom(a.local, a.local, "ledger", &ForTestSpawnArg{Name: "40"})
		if err != nil {
			t.Fatal(err)
		}
		id.Release()
		old = ledgerCall(t, a, "read", "40")
		old.assert(t, db, "create", "40", "40")
		ledgerCall(t, a, "add", "41")
		b := ledgerNode(t, ee, "green", db)
		op := approveTestMove(t, b, false)
		for _, phase := range []string{"quiesced", "checkpointed"} {
			advanceTestMove(t, a, op.ID, phase)
		}
		for _, phase := range []string{"transferred", "restored", "ready"} {
			advanceTestMove(t, b, op.ID, phase)
		}
		current = ledgerCall(t, b, "read", "41")
		if old.generation >= current.generation {
			t.Fatal("write fence not advanced")
		}
		old.assert(t, db, "increment", "41", "refused")
		old.assert(t, db, "claim", "41", "refused")
		ledgerWriter{current.generation, old.incarnation}.assert(t, db, "increment", "41", "refused")
		current.assert(t, db, "claim", "41", "41")
		current.assert(t, db, "increment", "40", "refused")
		ledgerWriter{current.generation + 1, current.incarnation}.assert(t, db, "claim", "40", "refused")
		ledgerCall(t, b, "add", "42")
		// No ingress from this point. Both snapshots represent the same balance.
		save(t)
		if err := os.Rename(rcBackup(t, ee.endpoint), snapshot); err != nil {
			t.Fatal(err)
		}
		t.Logf("handoff %d to %d, old writer and wrong incarnation rejected, backup balance 42", old.generation, current.generation)
	}) {
		return
	}
	restored := restore(t)
	ee := restoreCoordination(t, snapshot)
	c := ledgerNode(t, ee, "restored", restored)
	op := approveTestMove(t, c, false)
	for _, phase := range []string{"transferred", "restored", "ready"} {
		advanceTestMove(t, c, op.ID, phase)
	}
	next := ledgerCall(t, c, "read", "42")
	if next.generation <= current.generation {
		t.Fatal("rollback of storage fence")
	}
	current.assert(t, restored, "increment", "42", "refused")
	old.assert(t, restored, "increment", "42", "refused")
	ledgerCall(t, c, "add", "43")
	next.assert(t, restored, "claim", "43", "43")
	t.Logf("restored etcd and ledger, write fence %d, both earlier writers rejected, new balance 43", next.generation)
}
