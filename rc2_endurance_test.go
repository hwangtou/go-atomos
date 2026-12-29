//go:build integration && release && rc2

package atomos

import (
	"context"
	"crypto/rand"
	"fmt"
	"runtime"
	"testing"
	"time"
)

// QPS is deliberately bounded. This test looks for retained work and state
// over time. Throughput is measured in the separate performance suite.
func TestRC2Endurance(t *testing.T) {
	duration, interval := 24*time.Hour, time.Minute
	if testing.Short() {
		duration, interval = 20*time.Second, 5*time.Second
	}
	ee := newEmbeddedEtcd(t)
	ca := testCAFor(t, duration+time.Hour)
	start := func(name string) *CosmosProcess {
		return rcNode(t, rcConfig{name, ee.endpoint, rand.Text(), rand.Text(), rcCert(t, ca, name)})
	}
	a, b := start("primary"), start("peer")
	id, e := SpawnForTestAtomosAtom(a.local, a.local, "ledger", &ForTestSpawnArg{Name: "40"})
	if e != nil {
		t.Fatal(e)
	}
	defer id.Release()
	limit := time.Now().Add(20 * time.Second)
	for b.local.GetCosmosNode("primary") == nil {
		if time.Now().After(limit) {
			t.Fatal("missing owner")
		}
		time.Sleep(25 * time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(t.Context(), duration+time.Minute)
	defer cancel()
	pin, e := NewForTestAtomosRef(b.local.GetCosmosNode("primary"), "ledger").Pin(ctx)
	if e != nil {
		t.Fatal(e)
	}
	defer pin.Close()
	total := 0
	call := func() {
		req, done := context.WithTimeout(ctx, 3*time.Second)
		defer done()
		out, err := pin.Greeting(req, b.local, rcMessage("echo"))
		if err != nil || out.GetNested().GetName() != "echo" {
			t.Fatalf("echo %d: %v %v", total, out, err)
		}
		total++
	}
	for i := 0; i < 50; i++ {
		call()
	}
	total = 0
	startAt := time.Now()
	fmt.Printf("start=%s duration=%s short=%t\n", startAt.UTC().Format(time.RFC3339), duration, testing.Short())
	var baseHeap uint64
	var baseG, bad int
	sample := func() {
		runtime.GC()
		queue, pending := uint32(0), 0
		for _, p := range []*CosmosProcess{a, b} {
			s := p.debugServer.runtimeSnapshot()
			if !s.Readiness.Serving || s.ClusterError != "" {
				t.Fatalf("lost membership %v %s", s.Readiness, s.ClusterError)
			}
			for _, actor := range s.Actors {
				queue += actor.Queue
				pending += actor.Pending
			}
		}
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		g := runtime.NumGoroutine()
		if baseG == 0 {
			baseG, baseHeap = g, m.HeapAlloc
		}
		fmt.Printf("elapsed=%s calls=%d heap=%d goroutines=%d queued=%d pending=%d\n", time.Since(startAt).Round(time.Millisecond), total, m.HeapAlloc, g, queue, pending)
		if m.HeapAlloc > baseHeap+64<<20 || g > baseG+64 || queue > 0 || pending > 0 {
			bad++
		} else {
			bad = 0
		}
		if bad >= 3 {
			t.Fatal("persistent backlog or resource growth across three samples")
		}
	}
	sample()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	next := startAt.Add(interval)
	for time.Since(startAt) < duration {
		select {
		case <-tick.C:
			call()
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		if !time.Now().Before(next) {
			sample()
			next = next.Add(interval)
		}
	}
	if total < int(duration/time.Second)*9 {
		t.Fatal("sustained rate below 9 calls/s")
	}
	if bad != 0 {
		t.Fatal("unresolved growth at end of run")
	}
}
