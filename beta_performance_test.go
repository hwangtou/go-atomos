//go:build integration && performance

package atomos

import (
	"context"
	"encoding/json"
	"os"
	"runtime"
	"sort"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
)

type callTarget struct {
	MinCallsPerSecond float64
	MaxP99Millis      float64
}

func TestBetaPerformance(t *testing.T) {
	var targets struct {
		Local, Loopback   callTarget
		MaxRecoveryMillis float64
	}
	data, err := os.ReadFile("conformance/v3/targets.json")
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(data, &targets); err != nil {
		t.Fatal(err)
	}
	if targets.Local.MinCallsPerSecond <= 0 || targets.Loopback.MinCallsPerSecond <= 0 ||
		targets.Local.MaxP99Millis <= 0 || targets.Loopback.MaxP99Millis <= 0 || targets.MaxRecoveryMillis <= 0 {
		t.Fatal("all five thresholds must be positive")
	}
	report := map[string]any{"go": runtime.Version(), "arch": runtime.GOARCH, "gomaxprocs": runtime.GOMAXPROCS(0), "targets": json.RawMessage(data)}
	for _, tc := range []struct {
		name string
		goal callTarget
	}{{"local", targets.Local}, {"loopback", targets.Loopback}} {
		name, goal := tc.name, tc.goal
		t.Run(name, func(t *testing.T) {
			src, dst, node, _ := callFixture(t, name == "loopback")
			callSpawn(t, dst, "echo")
			callHandler(dst, func(_ ID, _ Atomos, in proto.Message) (proto.Message, error) {
				return &ForTestGreetingO{Nested: in.(*ForTestGreetingI).Nested}, nil
			})
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			pin, e := NewForTestAtomosRef(node, "echo").Pin(ctx)
			if e != nil {
				t.Fatal(e)
			}
			defer pin.Close()
			in := &ForTestGreetingI{Nested: &ForTestData{Name: "v3-beta-echo"}}
			call := func() {
				reply, err := pin.Greeting(ctx, src.local, in)
				if err != nil || reply.GetNested().GetName() != in.Nested.Name {
					t.Fatalf("echo %v %v", reply, err)
				}
			}
			for i := 0; i < 200; i++ {
				call()
			}
			samples := make([]time.Duration, 0, 200000)
			start := time.Now()
			for time.Since(start) < 5*time.Second {
				before := time.Now()
				call()
				samples = append(samples, time.Since(before))
			}
			elapsed := time.Since(start)
			sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
			p99 := float64(samples[(len(samples)*99-1)/100]) / float64(time.Millisecond)
			rate := float64(len(samples)) / elapsed.Seconds()
			report[name] = map[string]any{"samples": len(samples), "seconds": elapsed.Seconds(), "callsPerSecond": rate, "p99Millis": p99}
			if rate < goal.MinCallsPerSecond || p99 > goal.MaxP99Millis {
				t.Errorf("missed target %+v: %.1f calls/s p99 %.3f ms", goal, rate, p99)
			}
		})
	}
	t.Run("recovery", func(t *testing.T) {
		ee := newEmbeddedEtcd(t)
		a := movementNode(t, ee, "primary", true, nil)
		old := movementSpawn(t, a, "ledger")
		b := movementNode(t, ee, "replacement", false, nil)
		callHandler(b, func(_ ID, to Atomos, _ proto.Message) (proto.Message, error) {
			return &ForTestGreetingO{Nested: &ForTestData{Name: to.(*testRunnableAtom).recoveryValue}}, nil
		})
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if e := a.SaveActorCheckpoint(ctx, old, []byte("saved-value")); e != nil {
			t.Fatal(e)
		}
		lease, ok := a.lifecycle.currentLease()
		if !ok {
			t.Fatal("missing lease")
		}
		if _, e := ee.client.Revoke(ctx, lease); e != nil {
			t.Fatal(e)
		}
		plan, err := b.PreviewShardMove(ctx, 0, "replacement", false)
		if err != nil || len(plan.Blockers) != 0 {
			t.Fatalf("preview %+v %v", plan, err)
		}
		start := time.Now()
		if _, e := b.ApproveShardMove(ctx, plan, "operator"); e != nil {
			t.Fatal(e)
		}
		for {
			got, e := b.local.CosmosLookupAtom(ForTestAtomosName, "ledger")
			if e == nil && got.Id != nil && got.Id.Node == "replacement" && got.Id.Fence > old.Fence && b.lifecycle.authorize(got.Id) == nil {
				out, err := NewForTestAtomosRef(b.local, "ledger").Greeting(ctx, b.local, &ForTestGreetingI{})
				if err != nil || out.GetNested().GetName() != "saved-value" {
					t.Fatalf("restored call %v %v", out, err)
				}
				break
			}
			if ctx.Err() != nil {
				t.Fatalf("recovery timed out: %v %v", got, e)
			}
			time.Sleep(10 * time.Millisecond)
		}
		ms := float64(time.Since(start)) / float64(time.Millisecond)
		report["recoveryMillis"] = ms
		if ms > targets.MaxRecoveryMillis {
			t.Errorf("recovery %.3f ms exceeds %.3f ms", ms, targets.MaxRecoveryMillis)
		}
	})
	report["passed"] = !t.Failed()
	raw, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	t.Log(string(raw))
	if path := os.Getenv("ATOMOS_REPORT"); path != "" {
		if err := os.WriteFile(path, append(raw, '\n'), 0644); err != nil {
			t.Fatal(err)
		}
	}
}
