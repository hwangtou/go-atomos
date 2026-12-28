package atomos

import (
	"testing"
	"time"
)

func ringRemote(e *elementRemoteFromSource, name string, mode ForTestGreetingI_TestMode, limit time.Duration) func(AtomSelfID) *Error {
	return func(self AtomSelfID) *Error {
		id, tracker, err := e.GetAtomID(name, nil)
		if err != nil {
			return asError(err)
		}
		defer tracker.Release()
		_, err = id.SyncMessagingByName(self, "Greeting", &ForTestGreetingI{Mode: mode}, ArgBaseAtomosTimeout(limit))
		if err != nil {
			return asError(err)
		}
		return nil
	}
}

func ringStart(t *testing.T, p *CosmosProcess) error {
	t.Helper()
	id, err := GetForTestAtomosAtomID(p.local, "a")
	if err != nil {
		t.Fatal(err)
	}
	defer id.Release()
	_, err = id.Greeting(p.local, &ForTestGreetingI{Mode: 5}, ArgBaseAtomosTimeout(5*time.Second))
	return err
}

func TestDeadlock_RingPlacement(t *testing.T) {
	for _, where := range []string{"middle", "first", "last"} {
		t.Run(where, func(t *testing.T) {
			cl := newTestCosmosProcessSimulateCluster(t, "cycle", "review")
			defer cl.close()
			s, err := cl.sourceProcess.local.getLocalElement(ForTestAtomosName)
			if err != nil {
				t.Fatal(err)
			}
			d, err := cl.targetProcess.local.getLocalElement(ForTestAtomosName)
			if err != nil {
				t.Fatal(err)
			}
			forward := cl.sourceProcess.cluster.remoteCosmos["review_target"].elements[ForTestAtomosName]
			back := cl.targetProcess.cluster.remoteCosmos["review_source"].elements[ForTestAtomosName]
			a := spawnTestAtom(t, s, "a")
			const outer = 3 * time.Second
			const closing = 400 * time.Millisecond
			switch where {
			case "middle":
				b, c := spawnTestAtom(t, d, "b"), spawnTestAtom(t, d, "c")
				a.remoteHook = ringRemote(forward, "b", 5, outer)
				b.remoteHook = matrixCallAtom(t, "c", 5, outer)
				c.remoteHook = ringRemote(back, "a", 1, closing)
			case "first":
				b, c := spawnTestAtom(t, s, "b"), spawnTestAtom(t, d, "c")
				a.remoteHook = matrixCallAtom(t, "b", 5, outer)
				b.remoteHook = ringRemote(forward, "c", 5, outer)
				c.remoteHook = ringRemote(back, "a", 1, closing)
			case "last":
				b, c := spawnTestAtom(t, d, "b"), spawnTestAtom(t, s, "c")
				a.remoteHook = ringRemote(forward, "b", 5, outer)
				b.remoteHook = ringRemote(back, "c", 5, outer)
				c.remoteHook = matrixCallAtom(t, "a", 1, closing)
			}
			start := time.Now()
			result := ringStart(t, cl.sourceProcess)
			t.Logf("observation local=%s code=%d time=%v", where, CodeOf(result), time.Since(start))
			if CodeOf(result) != ErrCodeIDFirstSyncCallDeadlock {
				t.Errorf("expected cycle rejection, got code %d", CodeOf(result))
			}
		})
	}
}

// B outlives the A->B wait. A then calls C, whose work finishes independently.
// B's late call back into A can safely queue and run after C finishes.
func TestDeadlock_StaleWaitDuringNextCall(t *testing.T) {
	cl := newTestCosmosProcessSimulateCluster(t, "late", "review")
	defer cl.close()
	s, err := cl.sourceProcess.local.getLocalElement(ForTestAtomosName)
	if err != nil {
		t.Fatal(err)
	}
	d, err := cl.targetProcess.local.getLocalElement(ForTestAtomosName)
	if err != nil {
		t.Fatal(err)
	}
	forward := cl.sourceProcess.cluster.remoteCosmos["review_target"].elements[ForTestAtomosName]
	back := cl.targetProcess.cluster.remoteCosmos["review_source"].elements[ForTestAtomosName]
	a, b, c := spawnTestAtom(t, s, "a"), spawnTestAtom(t, d, "b"), spawnTestAtom(t, s, "c")
	ready := make(chan struct{})
	result := make(chan error, 1)
	first := make(chan error, 1)
	a.remoteHook = func(self AtomSelfID) *Error {
		e := ringRemote(forward, "b", 5, 300*time.Millisecond)(self)
		first <- errOrNil(e)
		return matrixCallAtom(t, "c", 5, 2*time.Second)(self)
	}
	b.remoteHook = func(self AtomSelfID) *Error {
		select {
		case <-ready:
			e := ringRemote(back, "a", 1, 2*time.Second)(self)
			result <- errOrNil(e)
		case <-time.After(4 * time.Second):
			t.Error("C did not start")
		}
		return nil
	}
	c.remoteHook = func(self AtomSelfID) *Error {
		close(ready)
		time.Sleep(450 * time.Millisecond) // independent work, no dependency on B
		return nil
	}
	if e := ringStart(t, cl.sourceProcess); e != nil {
		t.Fatal(e)
	}
	if e := <-first; CodeOf(e) != ErrCodeAtomosPushTimeoutHandling {
		t.Fatalf("expected initial handling timeout, got %v", e)
	}
	select {
	case e := <-result:
		t.Logf("observation late call code=%d", CodeOf(e))
		if e != nil {
			t.Errorf("B can wait for C to finish, got code %d", CodeOf(e))
		}
	case <-time.After(4 * time.Second):
		t.Fatal("missing B result")
	}
}
