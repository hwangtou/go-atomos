//go:build integration && release && rc3

package atomos

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"
)

// Per-caller histograms avoid retaining the sample stream or locking a shared
// counter. Durations above the last bucket use the actual maximum as a bound.
type rc3Latency struct {
	bins    [10001]uint64
	total   uint64
	maximum time.Duration
}

func (h *rc3Latency) add(d time.Duration) {
	const width = 100 * time.Microsecond
	h.bins[min((d+width-1)/width, 10000)]++
	h.total++
	h.maximum = max(h.maximum, d)
}

func (h *rc3Latency) p99() float64 {
	var seen uint64
	for i, n := range h.bins {
		seen += n
		if seen*100 >= h.total*99 {
			if i == 10000 {
				return float64(h.maximum) / 1e6
			}
			return float64(i) / 10
		}
	}
	panic("empty latency distribution")
}

// Two distinct authenticated clients keep one outstanding RPC per caller.
// Each response must identify its own ledger, even when handles are shared.
func TestRC3Sustained(t *testing.T) {
	actors, callers, duration := 2048, 64, 2*time.Minute
	if testing.Short() {
		actors, callers, duration = 64, 8, 5*time.Second
	}
	ee := newEmbeddedEtcd(t)
	ca := newSecurityTestCA(t)
	start := func(name string) *CosmosProcess {
		return rcNodeAt(t, rcConfig{name, ee.endpoint, rand.Text(), rand.Text(), rcCert(t, ca, name)}, "127.0.0.1", func(r *CosmosRunnable) {
			r.SetShardPlacement(ShardPlacement{Weight: 1, Capacity: 4096})
		})
	}
	owner := start("primary")
	peers := []*CosmosProcess{start("east"), start("west")}
	ctx, cancel := context.WithTimeout(t.Context(), duration+5*time.Minute)
	defer cancel()
	names := make([]string, actors)
	for i := range names {
		names[i] = strconv.Itoa(i)
		id, err := SpawnForTestAtomosAtom(owner.local, owner.local, "ledger"+names[i], &ForTestSpawnArg{Name: names[i]})
		if err != nil {
			t.Fatalf("spawn %d: %v", i, err)
		}
		defer id.Release()
	}
	var pins [2][]*ForTestAtomosHandle
	for j, peer := range peers {
		deadline := time.Now().Add(10 * time.Second)
		for peer.local.GetCosmosNode("primary") == nil && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
		dest := peer.local.GetCosmosNode("primary")
		if dest == nil {
			t.Fatal("owner undiscovered")
		}
		for _, name := range names {
			pin, e := NewForTestAtomosRef(dest, "ledger"+name).Pin(ctx)
			if e != nil {
				t.Fatal(e)
			}
			defer pin.Close()
			pins[j] = append(pins[j], pin)
			out, e := pin.Greeting(ctx, peer.local, rcMessage("read"))
			if e != nil || out.GetNested().GetName() != name {
				t.Fatalf("warmup %s: %v %v", name, out, e)
			}
		}
	}
	t.Logf("warmed %d ledgers on both mTLS connections", actors)
	stats := make([]rc3Latency, callers)
	started := make(chan struct{})
	done := make(chan struct{})
	failures := make(chan error, callers)
	var ready, finished sync.WaitGroup
	ready.Add(callers)
	finished.Add(callers)
	var until time.Time
	for c := range stats {
		go func() {
			defer finished.Done()
			msg := rcMessage("read")
			ready.Done()
			<-started
			for i := 0; time.Now().Before(until); i++ {
				if ctx.Err() != nil {
					return
				}
				// Rotate the sender on each full sweep of the population.
				j := (c + i/(actors/callers)) % 2
				idx := (i*callers + c) % actors
				at := time.Now()
				reply, err := pins[j][idx].Greeting(ctx, peers[j].local, msg)
				d := time.Since(at)
				if err != nil || reply.GetNested().GetName() != names[idx] {
					failures <- fmt.Errorf("caller %d ledger %d: %v %v", c, idx, reply, err)
					cancel()
					return
				}
				stats[c].add(d)
			}
		}()
	}
	ready.Wait()
	at := time.Now()
	until = at.Add(duration)
	close(started)
	go func() { finished.Wait(); close(done) }()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	checks := 0
	nodes := []*CosmosProcess{owner, peers[0], peers[1]}
loop:
	for {
		select {
		case <-done:
			break loop
		case <-ticker.C:
			checks++
			for _, node := range nodes {
				if !node.Readiness().Serving {
					t.Errorf("lost readiness on %s", node.local.GetNodeName())
					cancel()
					<-done
					break loop
				}
			}
		}
	}
	elapsed := time.Since(at)
	close(failures)
	for failure := range failures {
		t.Error(failure)
	}
	if ctx.Err() != nil {
		t.Fatal(ctx.Err())
	}
	var all rc3Latency
	for c := range stats {
		h := &stats[c]
		if h.total < uint64(2*actors/callers) {
			t.Fatalf("caller %d never covered both senders", c)
		}
		all.total += h.total
		all.maximum = max(all.maximum, h.maximum)
		for i, n := range h.bins {
			all.bins[i] += n
		}
	}
	if elapsed < duration || checks == 0 {
		t.Fatal("incomplete run")
	}
	for _, p := range nodes {
		s := p.debugServer.runtimeSnapshot()
		if !s.Readiness.Serving || s.ClusterError != "" {
			t.Fatal("unhealthy node", s.ClusterError)
		}
		for _, actor := range s.Actors {
			if actor.Queue != 0 || actor.Pending != 0 {
				t.Fatalf("unfinished work: %+v", actor)
			}
		}
	}
	report := map[string]any{"actors": actors, "callers": callers, "nodes": len(nodes), "seconds": elapsed.Seconds(),
		"verifiedCalls": all.total, "callsPerSecond": float64(all.total) / elapsed.Seconds(), "p99Millis": all.p99(),
		"maxMillis": float64(all.maximum) / 1e6, "readinessChecks": checks, "backlog": 0, "short": testing.Short()}
	b, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	t.Log(string(b))
	if path := os.Getenv("ATOMOS_CONCURRENCY_REPORT"); path != "" && !testing.Short() {
		if err := os.WriteFile(path, append(b, '\n'), 0600); err != nil {
			t.Fatal(err)
		}
	}
}
