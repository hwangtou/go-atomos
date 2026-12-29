//go:build integration

package atomos

import (
	"errors"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
)

func TestTakeoverReplaysCommittedResult(t *testing.T) {
	ee := newEmbeddedEtcd(t)
	pa := newStrictLifecycleProcess(t, ee, "reviewReplay", "nodeA")
	pb := newStrictLifecycleProcess(t, ee, "reviewReplay", "nodeB")
	id, tracker, err := pa.local.CosmosSpawnAtom(pa.local, ForTestAtomosName, "alpha", &ForTestSpawnArg{})
	if err != nil {
		t.Fatal(err)
	}
	defer tracker.Release()
	old := id.GetIDInfo()
	v := readVectors(t).Takeover
	var first *IDInfo
	for i := 1; i <= 2; i++ {
		got, next, err := pb.local.CosmosTakeoverAtom(pb.local, ForTestAtomosName, "alpha", old, &ForTestSpawnArg{}, ArgBaseAtomosOperationID(v.OperationID))
		if err != nil {
			t.Fatalf("attempt %d: %v", i, err)
		}
		defer next.Release()
		if got.GetIDInfo().Fence != old.Fence+v.FenceDelta {
			t.Fatalf("unexpected fence %d -> %d", old.Fence, got.GetIDInfo().Fence)
		}
		if e := pb.lifecycle.authorize(old); e == nil || e.Code != v.StaleWrite {
			t.Fatalf("obsolete authority: %v", e)
		}
		if first != nil && proto.Equal(first, got.GetIDInfo()) != v.ReplayedIdentity {
			t.Fatalf("replay changed identity: %v -> %v", first, got.GetIDInfo())
		}
		first = got.GetIDInfo()
	}
}

func TestSameShardTakeoverPreservesOwner(t *testing.T) {
	ee := newEmbeddedEtcd(t)
	p := newShardLifecycleProcess(t, ee, "reviewSame", "nodeA")
	id, tracker, err := p.local.CosmosSpawnAtom(p.local, ForTestAtomosName, "alpha", &ForTestSpawnArg{})
	if err != nil {
		t.Fatal(err)
	}
	defer tracker.Release()
	_, _, err = p.local.CosmosTakeoverAtom(p.local, ForTestAtomosName, "alpha", id.GetIDInfo(), &ForTestSpawnArg{}, ArgBaseAtomosOperationID("transfer"))
	lookup, lookupErr := p.local.CosmosLookupAtom(ForTestAtomosName, "alpha")
	if lookupErr != nil {
		t.Fatal(lookupErr)
	}
	if !errors.Is(err, ErrStaleFence) || id.State() == BaseAtomosHalt || lookup.State != AtomLifecycleState_AtomLifecycleStateRunning || !proto.Equal(lookup.Id, id.GetIDInfo()) {
		t.Fatalf("same-shard takeover: %v, local %v, lookup %v", err, id.State(), lookup)
	}
	if _, opErr := p.local.CosmosGetAtomOperation("transfer"); !errors.Is(opErr, ErrOperationNotFound) {
		t.Fatalf("rejected takeover reserved an operation: %v", opErr)
	}
}

func newDefaultShardProcess(t *testing.T, ee *embeddedEtcd, cosmos, node string) *CosmosProcess {
	t.Helper()
	p, err := newCosmosProcess(cosmos, node, &reproLogger{})
	if err != nil {
		t.Fatal(err)
	}
	runnable := newTestCosmosRunnable(&IDInfo{Type: IDType_Cosmos, Cosmos: cosmos, Node: node}).SetLifecycleMode(LifecycleModePerShardStrict)
	runnable.config.EnableCluster = &CosmosClusterConfig{Enable: true, EtcdEndpoints: []string{ee.endpoint}, OptionalPorts: []int32{int32(reserveLocalPort(t))}, AllowInsecure: true}
	runnable.config.Customize = map[string][]byte{configKeyClusterAdvertiseIP: []byte("127.0.0.1")}
	if err := p.Start(runnable); err != nil {
		t.Fatalf("shard Start(%s): %v", node, err)
	}
	t.Cleanup(func() { _ = p.Stop() })
	return p
}

func TestDefaultShardDeliversFirstMessage(t *testing.T) {
	p := newDefaultShardProcess(t, newEmbeddedEtcd(t), "reviewShards", "nodeA")
	id, tracker, err := p.local.CosmosSpawnAtom(p.local, ForTestAtomosName, "alpha", &ForTestSpawnArg{})
	if err != nil {
		t.Fatal(err)
	}
	defer tracker.Release()
	lookup, lookupErr := p.local.CosmosLookupAtom(ForTestAtomosName, "alpha")
	if lookupErr != nil {
		t.Fatal(lookupErr)
	}
	if lookup.Id.ShardId == 0 || lookup.Id.ShardId != id.GetIDInfo().ShardId {
		t.Fatalf("owner shard %d, local shard %d", lookup.Id.ShardId, id.GetIDInfo().ShardId)
	}
	if _, err := id.SyncMessagingByName(p.local, "Greeting", &ForTestGreetingI{Mode: 1}); err != nil {
		t.Fatal(err)
	}
}

func TestStrictRemoteCallbackAndRetryID(t *testing.T) {
	ee := newEmbeddedEtcd(t)
	pa := newStrictLifecycleProcess(t, ee, "reviewCallback", "nodeA")
	pb := newStrictLifecycleProcess(t, ee, "reviewCallback", "nodeB")
	waitForRemote(t, pa, "nodeB", 5*time.Second, remoteEnabled, "nodeB")
	waitForRemote(t, pb, "nodeA", 5*time.Second, remoteEnabled, "nodeA")
	caller, ta, err := pa.local.CosmosSpawnAtom(pa.local, ForTestAtomosName, "alpha", &ForTestSpawnArg{})
	if err != nil {
		t.Fatal(err)
	}
	defer ta.Release()
	deliveries := make(chan string, 2)
	elem, localErr := pb.local.getLocalElement(ForTestAtomosName)
	if localErr != nil {
		t.Fatal(localErr)
	}
	elem.elemImpl.AtomHandlers["Greeting"] = func(from ID, to Atomos, in proto.Message) (proto.Message, error) {
		deliveries <- AsyncMessageID(to.(*testRunnableAtom).self)
		return &ForTestGreetingO{}, nil
	}
	entered, release := make(chan struct{}), make(chan struct{})
	elem.elemImpl.AtomHandlers["Hold"] = func(ID, Atomos, proto.Message) (proto.Message, error) {
		close(entered)
		<-release
		return nil, nil
	}
	target, tb, err := pb.local.CosmosSpawnAtom(pb.local, ForTestAtomosName, "beta", &ForTestSpawnArg{})
	if err != nil {
		t.Fatal(err)
	}
	defer tb.Release()
	remote, tr, err := pa.local.CosmosGetAtomID(ForTestAtomosName, "beta")
	if err != nil {
		t.Fatal(err)
	}
	defer tr.Release()
	if err := remote.Kill(pa.local, ArgBaseAtomosWaitKilled(), ArgBaseAtomosWaitKilled()); !errors.Is(err, ErrAtomosInvalidArguments) {
		t.Fatalf("remote accepted conflicting kill options: %v", err)
	}
	for i, from := range []ID{caller, pa.local} {
		var args []ArgsForBaseAtomos
		var want string
		if i == 0 {
			want = "delivery-123"
			args = append(args, ArgBaseAtomosRetryable(want))
		}
		done := make(chan error, 1)
		err = remote.AsyncMessagingByName(from, "Greeting", &ForTestGreetingI{Mode: 1}, func(_ proto.Message, e error) { done <- e }, args...)
		if err != nil {
			t.Fatal(err)
		}
		select {
		case e := <-done:
			if e != nil {
				t.Fatal(e)
			}
			if got := <-deliveries; got != want {
				t.Fatalf("handler message ID = %q, want %q", got, want)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("missing callback from %v, pending=%d", from, caller.(*AtomLocal).AsyncCallbackPending())
		}
	}

	// Lose ownership between admission and execution. The error must
	// travel back to the remote caller's registered callback exactly once.
	lease, healthy := pb.lifecycle.currentLease()
	defer pb.lifecycle.publishLease(lease, healthy)
	done := make(chan error, 2)
	func() {
		defer close(release)
		if err := target.AsyncMessagingByName(pb.local, "Hold", nil, nil); err != nil {
			t.Fatal(err)
		}
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("target did not enter blocking handler")
		}
		if err := remote.AsyncMessagingByName(caller, "Greeting", &ForTestGreetingI{}, func(_ proto.Message, err error) { done <- err }); err != nil {
			t.Fatal(err)
		}
		pb.lifecycle.publishLease(0, false)
	}()
	select {
	case failure := <-done:
		if !errors.Is(failure, ErrOwnershipLost) || caller.(*AtomLocal).AsyncCallbackPending() != 0 {
			t.Fatalf("callback after ownership loss = %v", failure)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("queued remote message lost its rejection callback")
	}
}

type shardSavingDev struct{ *lifecycleDev }

func (*shardSavingDev) ElementConstructor() Atomos { return &testRunnableElement{} }
func (*shardSavingDev) AtomConstructor(name string) Atomos {
	release := make(chan struct{})
	close(release)
	return &lifecycleAtom{name: name, haltStarted: make(chan struct{}), haltRelease: release}
}

func TestShardPersistenceAcrossActivations(t *testing.T) {
	ee := newEmbeddedEtcd(t)
	const elem = "ReviewPersistence"
	dev := &shardSavingDev{&lifecycleDev{fencedStore: &fakeFencedAtomStore{}}}
	impl := NewImplementationFromDeveloper(dev)
	impl.Interface = NewInterfaceFromDeveloper(elem, dev)
	impl.Interface.ElementSpawner = func(ElementSelfID, Atomos, proto.Message, ...ArgsForBaseAtomos) error { return nil }
	impl.Interface.AtomSpawner = func(AtomSelfID, Atomos, proto.Message, proto.Message, ...ArgsForBaseAtomos) error { return nil }
	impl.ElementHandlers = map[string]MessageHandler{}
	impl.AtomHandlers = map[string]MessageHandler{}
	p, initErr := newCosmosProcess("reviewSave", "nodeA", &reproLogger{})
	if initErr != nil {
		t.Fatal(initErr)
	}
	r := newTestCosmosRunnable(&IDInfo{Type: IDType_Cosmos, Cosmos: "reviewSave", Node: "nodeA"}).SetLifecycleMode(LifecycleModePerShardStrict).SetLifecycleShardCount(1).AddElementImplementationWithSpawn(impl)
	r.config.EnableCluster = &CosmosClusterConfig{Enable: true, EtcdEndpoints: []string{ee.endpoint}, OptionalPorts: []int32{0}, AllowInsecure: true}
	r.config.Customize = map[string][]byte{configKeyClusterAdvertiseIP: []byte("127.0.0.1")}
	if err := p.Start(r); err != nil {
		t.Fatal(err)
	}
	defer p.Stop()
	for i := 1; i <= 2; i++ {
		id, tracker, err := p.local.CosmosSpawnAtom(p.local, elem, "persist", &Config{})
		if err != nil {
			t.Fatal(err)
		}
		info := id.GetIDInfo()
		if info.Fence != 1 {
			t.Fatalf("activation %d unexpectedly advanced the shared routing fence: %d", i, info.Fence)
		}
		err = id.Kill(p.local, ArgBaseAtomosWaitKilled())
		tracker.Release()
		if err != nil {
			t.Fatal(err)
		}
	}
}
