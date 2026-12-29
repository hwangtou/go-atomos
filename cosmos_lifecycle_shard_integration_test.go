//go:build integration

package atomos

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/protobuf/proto"
)

func TestShardLifecycleIntegrationOwnershipRebalanceAndDrain(t *testing.T) {
	ee := newEmbeddedEtcd(t)
	const cosmos = "shardLifecycle"
	lost := &loseRecoveryResponse{EtcdClient: ee.client}
	pa := newShardProcessWithClient(t, ee, cosmos, "nodeA", lost)
	pb := newShardProcessWithClient(t, ee, cosmos, "nodeB", lost)
	var constructors atomic.Int32
	oldHook := testAtomConstructorHook
	testAtomConstructorHook = func(name string) *testRunnableAtom {
		constructors.Add(1)
		return &testRunnableAtom{}
	}
	t.Cleanup(func() { testAtomConstructorHook = oldHook })

	processes := []*CosmosProcess{pa, pb}
	start := make(chan struct{})
	type spawnResult struct {
		id  ID
		p   *CosmosProcess
		err error
	}
	results := make(chan spawnResult, 2)
	var wg sync.WaitGroup
	for i, p := range processes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			name := []string{"first", "competitor"}[i]
			id, _, err := p.local.CosmosSpawnAtom(p.local, ForTestAtomosName, name, &ForTestSpawnArg{Name: name})
			results <- spawnResult{id: id, p: p, err: err}
		}()
	}
	close(start)
	wg.Wait()
	close(results)
	var winner ID
	var owner, other *CosmosProcess
	for result := range results {
		if result.err == nil {
			if winner != nil {
				t.Fatal("both shard claims spawned")
			}
			winner, owner = result.id, result.p
		} else if !errors.Is(result.err, ErrTakeoverRequired) {
			t.Fatalf("competing shard Spawn = %v", result.err)
		}
	}
	if winner == nil || constructors.Load() != 1 {
		t.Fatalf("winner=%v constructors=%d", winner, constructors.Load())
	}
	if owner == pa {
		other = pb
	} else {
		other = pa
	}
	firstID := winner.GetIDInfo()
	secondID, _, err := owner.local.CosmosSpawnAtom(owner.local, ForTestAtomosName, "second", &ForTestSpawnArg{}, ArgBaseAtomosOperationID("second-original"))
	if err != nil {
		t.Fatalf("second atom on owned shard: %v", err)
	}
	if secondID.GetIDInfo().Fence != firstID.Fence || secondID.GetIDInfo().ShardId != firstID.ShardId {
		t.Fatalf("same-lease atom changed shard fence: first=%v second=%v", firstID, secondID.GetIDInfo())
	}
	record, _, recordErr := owner.lifecycle.loadShardRecord(firstID.ShardId)
	if recordErr != nil || record.NextFence != firstID.Fence+1 {
		t.Fatalf("shard fence advanced during atom activation: record=%v err=%v", record, recordErr)
	}

	reads := owner.lifecycle.controlReads.Load()
	for _, id := range []ID{winner, secondID} {
		if _, err := id.SyncMessagingByName(owner.local, "Greeting", &ForTestGreetingI{Mode: 1}); err != nil {
			t.Fatalf("owned shard message: %v", err)
		}
	}
	if got := owner.lifecycle.controlReads.Load(); got != reads {
		t.Fatalf("shard messages accessed etcd: %d -> %d", reads, got)
	}
	leaseID, _ := owner.lifecycle.currentLease()
	owner.lifecycle.publishLease(0, false)
	for _, id := range []ID{winner, secondID} {
		if _, err := id.SyncMessagingByName(owner.local, "Greeting", &ForTestGreetingI{Mode: 1}); !errors.Is(err, ErrOwnershipLost) {
			t.Fatalf("message after shard lease loss = %v", err)
		}
	}
	owner.lifecycle.publishLease(leaseID, true)

	fingerprint := lifecycleFingerprint(AtomOperationKind_AtomOperationKindSpawn, ForTestAtomosName, "accepted_old", nil, nil)
	claim, claimErr := owner.lifecycle.claimSpawn(context.Background(), "shard-old-writeback", fingerprint, AtomOperationKind_AtomOperationKindSpawn, ForTestAtomosName, "accepted_old", nil, false)
	if claimErr != nil {
		t.Fatal(claimErr)
	}
	newID, _, err := other.local.CosmosTakeoverAtom(other.local, ForTestAtomosName, firstID.Atom, firstID, &ForTestSpawnArg{})
	if err != nil {
		t.Fatalf("cross-node shard Takeover: %v", err)
	}
	if newID.GetIDInfo().Fence <= firstID.Fence || newID.GetIDInfo().Incarnation == firstID.Incarnation {
		t.Fatalf("invalid shard Takeover identity: old=%v new=%v", firstID, newID.GetIDInfo())
	}
	if _, finishErr := owner.lifecycle.finishSpawn("shard-old-writeback", claim, nil); !errors.Is(finishErr, ErrOwnershipLost) {
		t.Fatalf("old shard writeback = %v", finishErr)
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		shard := owner.lifecycle.cachedShard(firstID.ShardId)
		if shard == nil || shard.Fence != firstID.Fence {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("old shard snapshot did not observe takeover")
		}
		time.Sleep(10 * time.Millisecond)
	}
	reads = owner.lifecycle.controlReads.Load()
	if _, err := secondID.SyncMessagingByName(owner.local, "Greeting", &ForTestGreetingI{Mode: 1}); !errors.Is(err, ErrOwnershipLost) && !errors.Is(err, ErrStaleFence) {
		t.Fatalf("other atom survived shard takeover: %v", err)
	}
	if got := owner.lifecycle.controlReads.Load(); got != reads {
		t.Fatalf("stale shard message accessed etcd: %d -> %d", reads, got)
	}

	for _, node := range processes {
		view, err := node.local.CosmosLookupAtom(ForTestAtomosName, "second")
		if !errors.Is(err, ErrTakeoverRequired) || view.GetState() != AtomLifecycleState_AtomLifecycleStateUnknown || !proto.Equal(view.GetId(), secondID.GetIDInfo()) {
			t.Fatalf("stale lookup on %s: %v %v", node.local.GetNodeName(), view, err)
		}
		if _, _, err := node.local.CosmosGetAtomID(ForTestAtomosName, "second"); !errors.Is(err, ErrTakeoverRequired) {
			t.Fatalf("stale Get: %v", err)
		}
		if _, _, err := node.local.CosmosSpawnAtom(node.local, ForTestAtomosName, "second", &ForTestSpawnArg{}); !errors.Is(err, ErrTakeoverRequired) {
			t.Fatalf("ordinary spawn: %v", err)
		}
	}
	if _, _, err := owner.local.CosmosSpawnAtom(owner.local, ForTestAtomosName, "second", &ForTestSpawnArg{}, ArgBaseAtomosOperationID("second-original")); !errors.Is(err, ErrTakeoverRequired) {
		t.Fatalf("historical replay: %v", err)
	}

	// The owner commits the new generation, but the first reply is lost.
	// Two callers reuse the same operation ID and get the same replacement.
	before := constructors.Load()
	recovered := make(chan spawnResult, 2)
	release := make(chan struct{})
	for range 2 {
		go func() {
			<-release
			id, tr, err := other.local.CosmosTakeoverAtom(other.local, ForTestAtomosName, "second", secondID.GetIDInfo(), &ForTestSpawnArg{}, ArgBaseAtomosOperationID("sibling-recovery"))
			if tr != nil {
				defer tr.Release()
			}
			recovered <- spawnResult{id: id, err: err}
		}()
	}
	close(release)
	var replacement ID
	for range 2 {
		got := <-recovered
		if got.err != nil {
			t.Fatal(got.err)
		}
		if replacement != nil && !proto.Equal(replacement.GetIDInfo(), got.id.GetIDInfo()) {
			t.Fatal("replay produced a second identity")
		}
		replacement = got.id
	}
	if !lost.dropped.Load() || constructors.Load() != before+1 {
		t.Fatal("expected one committed recovery with a lost reply")
	}
	if _, err := replacement.SyncMessagingByName(other.local, "Greeting", &ForTestGreetingI{Mode: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := secondID.SyncMessagingByName(owner.local, "Greeting", &ForTestGreetingI{Mode: 1}); !errors.Is(err, ErrOwnershipLost) && !errors.Is(err, ErrStaleFence) {
		t.Fatalf("stale handle: %v", err)
	}
	if _, _, err := other.local.CosmosTakeoverAtom(other.local, ForTestAtomosName, "second", secondID.GetIDInfo(), &ForTestSpawnArg{}, ArgBaseAtomosOperationID("stale-recovery")); !errors.Is(err, ErrStaleFence) {
		t.Fatalf("obsolete takeover: %v", err)
	}
	store := &fakeFencedAtomStore{}
	write := func(id ID) error {
		return store.write("second", nil, id.GetIDInfo().Incarnation, id.(*AtomLocal).writeFence)
	}
	if err := write(replacement); err != nil {
		t.Fatal(err)
	}
	if err := write(secondID); !errors.Is(err, ErrStaleFence) {
		t.Fatalf("obsolete persistence write: %v", err)
	}
	if err := replacement.Kill(other.local, ArgBaseAtomosWaitKilled()); err != nil {
		t.Fatal(err)
	}
	if err := other.Drain(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	if r := other.Readiness(); !r.Live || !r.Serving || r.Placement || len(r.Reasons) != 1 || r.Reasons[0] != "draining" {
		t.Fatalf("drain readiness: %+v", r)
	}
	if _, _, err := other.local.CosmosSpawnAtom(other.local, ForTestAtomosName, "drain_claim", &ForTestSpawnArg{}); !errors.Is(err, ErrCosmosNodeDraining) {
		t.Fatalf("new shard claim during Drain = %v", err)
	}
	if err := newID.Kill(other.local, ArgBaseAtomosWaitKilled()); err != nil {
		t.Fatalf("Halt during shard Drain = %v", err)
	}
}

type loseRecoveryResponse struct {
	EtcdClient
	dropped atomic.Bool
}
type recoveryTxn struct {
	EtcdTxn
	client   *loseRecoveryResponse
	recovery bool
}

func (c *loseRecoveryResponse) Txn(ctx context.Context) EtcdTxn {
	return &recoveryTxn{EtcdTxn: c.EtcdClient.Txn(ctx), client: c}
}
func (t *recoveryTxn) If(cmps ...clientv3.Cmp) EtcdTxn { t.EtcdTxn = t.EtcdTxn.If(cmps...); return t }
func (t *recoveryTxn) Then(ops ...EtcdOp) EtcdTxn {
	for _, op := range ops {
		if op.Op.IsPut() && strings.HasSuffix(string(op.Op.KeyBytes()), "/operation/sibling-recovery") {
			t.recovery = true
		}
	}
	t.EtcdTxn = t.EtcdTxn.Then(ops...)
	return t
}
func (t *recoveryTxn) Commit() (*clientv3.TxnResponse, error) {
	rsp, err := t.EtcdTxn.Commit()
	if err == nil && rsp.Succeeded && t.recovery && t.client.dropped.CompareAndSwap(false, true) {
		return nil, errors.New("lost recovery commit response")
	}
	return rsp, err
}
