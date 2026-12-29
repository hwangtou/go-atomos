//go:build integration && release && rc2

package atomos

import (
	"context"
	"fmt"
	"runtime"
	"sort"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
)

// Rotate callers across the same population. Every handle is shared and
// every reply identifies its activation, the caller and the request.
func TestRC2Concurrency(t *testing.T) {
	const actors, callers, rounds = 2048, 64, 1024
	p, _, node, _ := callFixture(t, false)
	callHandler(p, func(_ ID, to Atomos, in proto.Message) (proto.Message, error) {
		a := to.(*testRunnableAtom)
		return &ForTestGreetingO{Nested: &ForTestData{Name: a.self.GetIDInfo().Atom + "/" + in.(*ForTestGreetingI).Nested.Name}}, nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Second)
	defer cancel()
	var pins [actors]*ForTestAtomosHandle
	for i := range pins {
		name := fmt.Sprintf("actor%d", i)
		callSpawn(t, p, name)
		pin, e := NewForTestAtomosRef(node, name).Pin(ctx)
		if e != nil {
			t.Fatal(e)
		}
		pins[i] = pin
		defer pin.Close()
	}
	var ready, done sync.WaitGroup
	ready.Add(callers)
	done.Add(callers)
	start := make(chan struct{})
	durations := make([]time.Duration, callers*rounds)
	for c := 0; c < callers; c++ {
		go func() {
			defer done.Done()
			ready.Done()
			<-start
			for j := 0; j < rounds; j++ {
				// Periodic contention on actor zero plus full coverage on each sweep.
				target := (j*callers + c + j/(actors/callers)) % actors
				if j%101 == 100 {
					target = 0
				}
				msg := fmt.Sprintf("%d/%d", c, j)
				before := time.Now()
				out, e := pins[target].Greeting(ctx, p.local, rcMessage(msg))
				durations[c*rounds+j] = time.Since(before)
				if e != nil || out.GetNested().GetName() != fmt.Sprintf("actor%d/%s", target, msg) {
					t.Errorf("bad reply %d/%d %v %v", c, j, out, e)
					return
				}
			}
		}()
	}
	ready.Wait()
	before := time.Now()
	close(start)
	done.Wait()
	elapsed := time.Since(before)
	if t.Failed() {
		return
	}
	sort.Slice(durations, func(i, j int) bool { return durations[i] < durations[j] })
	for _, pin := range pins {
		local, e := p.local.getLocalElement(ForTestAtomosName)
		if e != nil {
			t.Fatal(e)
		}
		actor, err := local.getAtomFromRemote(pin.GetIDInfo().Atom, pin.GetIDInfo().InstanceId)
		if err != nil {
			t.Fatal(err)
		}
		box := actor.atomos.mailbox
		box.mutex.Lock()
		queued := box.num
		box.mutex.Unlock()
		if queued != 0 || actor.atomos.AsyncCallbackPending() != 0 {
			t.Fatal("backlog", pin.GetIDInfo())
		}
	}
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	t.Logf("actors=%d callers=%d calls=%d rate=%.1f/s p99=%s max=%s heap=%d backlog=0", actors, callers, len(durations), float64(len(durations))/elapsed.Seconds(), durations[(len(durations)*99-1)/100], durations[len(durations)-1], mem.HeapAlloc)
}
