package atomos

import (
	"errors"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
)

func TestTakeoverConflictPreservesLiveOwner(t *testing.T) {
	f := newDSTLifecycleFixture(t, "reviewConflict")
	id := f.spawn(t, "alpha", "initial")
	p := f.process
	_, _, err := p.local.CosmosTakeoverAtom(p.local, ForTestAtomosName, "alpha", id.GetIDInfo(), &ForTestSpawnArg{}, ArgBaseAtomosOperationID("initial"))
	if !errors.Is(err, ErrOperationConflict) {
		t.Fatalf("expected conflict, got %v", err)
	}
	lookup, lookupErr := p.local.CosmosLookupAtom(ForTestAtomosName, "alpha")
	if lookupErr != nil {
		t.Fatal(lookupErr)
	}
	if lookup.State != AtomLifecycleState_AtomLifecycleStateRunning || !proto.Equal(id.GetIDInfo(), lookup.Id) {
		t.Fatalf("conflict changed owner: %v", lookup)
	}
	if _, err := id.Greeting(p.local, &ForTestGreetingI{Mode: 1}); err != nil {
		t.Fatalf("original now unavailable: %v", err)
	}
}

func TestStrictSelfHaltAllowsRespawn(t *testing.T) {
	f := newDSTLifecycleFixture(t, "reviewSelf")
	p := f.process
	id, tracker, err := p.local.CosmosSpawnAtom(p.local, ForTestAtomosName, "alpha", &ForTestSpawnArg{})
	if err != nil {
		t.Fatal(err)
	}
	defer tracker.Release()
	id.(*AtomLocal).KillSelf()
	waitDSTLifecycle(t, func() bool { return id.State() == BaseAtomosHalt }, "halt")
	lookup, lookupErr := p.local.CosmosLookupAtom(ForTestAtomosName, "alpha")
	if lookupErr != nil {
		t.Fatal(lookupErr)
	}
	if lookup.State != AtomLifecycleState_AtomLifecycleStateAbsent {
		t.Fatalf("halt left owner: %v", lookup)
	}
	_, next, err := p.local.CosmosSpawnAtom(p.local, ForTestAtomosName, "alpha", &ForTestSpawnArg{})
	if err != nil {
		t.Fatal(err)
	}
	next.Release()
}

func TestBroadcastEnqueuesBeforeReturning(t *testing.T) {
	p, initErr := newCosmosProcess("reviewBroadcast", "nodeA", &reproLogger{})
	if initErr != nil {
		t.Fatal(initErr)
	}
	r := newTestCosmosRunnable(&IDInfo{Type: IDType_Cosmos, Cosmos: "reviewBroadcast", Node: "nodeA"})
	delivered := make(chan string, 2)
	r.implements[ForTestAtomosName].ElementHandlers[ElementBroadcastName] = func(from ID, to Atomos, in proto.Message) (proto.Message, error) {
		delivered <- in.(*ElementBroadcastI).Key
		return nil, nil
	}
	if err := p.Start(r); err != nil {
		t.Fatal(err)
	}
	defer p.Stop()
	if err := p.local.ElementBroadcast(p.local, "expected", "text", nil); err != nil {
		t.Fatal(err)
	}
	elem, err := p.local.getLocalElement(ForTestAtomosName)
	if err != nil {
		t.Fatal(err)
	}
	if err := elem.AsyncMessagingByName(p.local, ElementBroadcastName, &ElementBroadcastI{Key: "barrier"}, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case k := <-delivered:
		if k != "expected" {
			t.Fatalf("ElementBroadcast returned success but the next delivery was %q", k)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("delivery timeout")
	}
}

func TestRejectedHaltPreservesOwner(t *testing.T) {
	f := newDSTLifecycleFixture(t, "reviewRejectedHalt")
	id := f.spawn(t, "alpha", "initial")
	p := f.process
	err := id.Kill(p.local, ArgBaseAtomosWaitKilled(), ArgBaseAtomosWaitKilled())
	if !errors.Is(err, ErrAtomosInvalidArguments) {
		t.Fatalf("expected argument error, got %v", err)
	}
	lookup, lookupErr := p.local.CosmosLookupAtom(ForTestAtomosName, "alpha")
	if lookupErr != nil {
		t.Fatal(lookupErr)
	}
	if lookup.State != AtomLifecycleState_AtomLifecycleStateRunning {
		t.Fatalf("invalid Kill changed ownership: local %v, lookup %v", id.State(), lookup.State)
	}
}

type spawnArgsRecorder struct {
	testRunnableAtom
	got any
}

func (a *spawnArgsRecorder) Spawn(_ AtomSelfID, _ *ForTestSpawnArg, _ *ForTestData, args ...ArgsForBaseAtomos) error {
	for _, arg := range args {
		if x, ok := ArgBaseAtomosAnyValue(arg); ok {
			a.got = x
		}
	}
	return nil
}

type elementSpawnRecorder struct {
	testRunnableElement
	got any
}

func (e *elementSpawnRecorder) Spawn(_ ElementSelfID, _ *ForTestData, args ...ArgsForBaseAtomos) error {
	for _, arg := range args {
		if value, ok := ArgBaseAtomosAnyValue(arg); ok {
			e.got = value
		}
	}
	return nil
}

func TestGeneratedSpawnerForwardsArguments(t *testing.T) {
	recorder := new(spawnArgsRecorder)
	api := GetForTestAtomosInterface(&testRunnableDev{})
	element := new(elementSpawnRecorder)
	if err := api.ElementSpawner(nil, element, nil, ArgBaseAtomosAny("context")); err != nil || element.got != "context" {
		t.Fatalf("generated element spawner delivered %v, err %v", element.got, err)
	}
	if err := api.AtomSpawner(nil, recorder, &ForTestSpawnArg{}, nil, ArgBaseAtomosAny("context")); err != nil {
		t.Fatal(err)
	}
	if recorder.got != "context" {
		t.Fatalf("generated spawner delivered %v", recorder.got)
	}
}

func TestAsyncValidationReturnsWithoutCallback(t *testing.T) {
	remote := &BaseRemote{}
	called := false
	err := remote.PushAsyncMessage(nil, "Ping", nil, func(proto.Message, error) { called = true }, ArgBaseAtomosRetryable(""))
	if err == nil {
		t.Fatal("invalid retry ID was accepted")
	}
	if called {
		t.Fatalf("callback ran despite non-nil pre-execution error: %v", err)
	}
}

// Pause the submitter during argument parsing, while the previous
// submission finishes and its mailbox is removed.
type serialSubmissionGate struct {
	argTaskAppendToHead
	pause func()
}

func (g serialSubmissionGate) getArgType() ArgType {
	g.pause()
	return ArgTypeTaskAppendToHead
}

func TestSerialQueueRegistrationDuringIdleCleanup(t *testing.T) {
	testElementLocalAtomSpawnHelper(t, func(p *CosmosProcess) {
		e, err := p.local.getLocalElement(ForTestAtomosName)
		if err != nil {
			t.Fatal(err)
		}
		m := e.Task().(*atomosTaskManager)
		first := make(chan struct{})
		release := make(chan struct{})
		m.AddToSerialQueue("work", func(uint64) func() {
			close(first)
			<-release
			return nil
		})
		<-first
		done := make(chan string, 1)
		gate := serialSubmissionGate{pause: func() {
			close(release)
			deadline := time.Now().Add(500 * time.Millisecond)
			for time.Now().Before(deadline) {
				m.mutex.Lock()
				closed := len(m.queueMap) == 0
				m.mutex.Unlock()
				if closed {
					return
				}
				time.Sleep(time.Millisecond)
			}
		}}
		m.AddToSerialQueue("work", func(uint64) func() {
			done <- "executed"
			return nil
		}, gate, ArgTaskCancelCallback(func(reason string) { done <- reason }))
		select {
		case outcome := <-done:
			if outcome != "executed" {
				t.Fatalf("valid task lost: %s", outcome)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("second task timed out")
		}
	})
}

func TestOwnerWatchProbeFailureCancelsOldWatch(t *testing.T) {
	f := newDSTLifecycleFixture(t, "reviewWatch")
	m := f.process.lifecycle
	key := m.ownerPrefix()
	waitDSTLifecycle(t, func() bool { return f.client.WatcherCount(key) == 1 }, "initial watch")
	f.client.InjectNextError("get", errors.New("temporary probe failure"))
	f.advanceUntil(t, 100*time.Millisecond, func() bool { return !m.watchHealthy.Load() }, "probe failure")
	f.advanceUntil(t, 50*time.Millisecond, func() bool { return m.watchHealthy.Load() }, "snapshot recovery")
	waitDSTLifecycle(t, func() bool { return f.client.WatcherCount(key) == 1 }, "old owner watch survived reconnect")
}

func TestStrictHaltQueueTimeoutRestoresOwner(t *testing.T) {
	f := newDSTLifecycleFixture(t, "queuedHalt")
	id := f.spawn(t, "alpha", "initial")
	local := id.ID.(*AtomLocal)
	worker := local.atomos.instance.(*testRunnableAtom)
	worker.greetingNotify = make(chan struct{}, 1)
	worker.greetingGate = make(chan struct{})
	defer close(worker.greetingGate)
	if err := id.AsyncGreeting(f.process.local, &ForTestGreetingI{Mode: 1}, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case <-worker.greetingNotify:
	case <-time.After(2 * time.Second):
		t.Fatal("handler did not start")
	}
	done := make(chan error, 1)
	go func() {
		done <- id.Kill(f.process.local, ArgBaseAtomosTimeout(100*time.Millisecond), ArgBaseAtomosOperationID("halt"))
	}()
	var rejection error
	f.advanceUntil(t, 10*time.Millisecond, func() bool {
		select {
		case rejection = <-done:
			return true
		default:
			return false
		}
	}, "kill did not time out behind blocked handler")
	if CodeOf(rejection) != ErrCodeAtomosPushTimeoutReject {
		t.Fatalf("kill returned %v", rejection)
	}
	if err := f.process.lifecycle.authorize(local.GetIDInfo()); err != nil {
		t.Fatalf("original owner lost after rejected kill: %v", err)
	}
}

func TestSameNodeAtomTakeoverReplaysWithoutStoppingReplacement(t *testing.T) {
	f := newDSTLifecycleFixture(t, "localTakeover")
	old := f.spawn(t, "alpha", "initial")
	p := f.process.local
	for i := 0; i < 2; i++ {
		id, tracker, err := p.CosmosTakeoverAtom(p, ForTestAtomosName, "alpha", old.GetIDInfo(), &ForTestSpawnArg{}, ArgBaseAtomosOperationID("transfer"))
		if err != nil {
			t.Fatal(err)
		}
		defer tracker.Release()
		if id.GetIDInfo().Fence <= old.GetIDInfo().Fence || id.State() == BaseAtomosHalt || f.constructors.Load() != 2 {
			t.Fatalf("takeover %d produced %v, constructors %d", i, id.GetIDInfo(), f.constructors.Load())
		}
	}
}
