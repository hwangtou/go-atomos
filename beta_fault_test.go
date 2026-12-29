package atomos

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hwangtou/go-atomos/v3/internal/testclock"
	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/protobuf/proto"
)

// Replay the order of expiry, duplicate replies, dropped messages and
// cancellation against real callback registrations using virtual time.
func TestBetaSchedules(t *testing.T) {
	seeds := []int64{1, 7, 42, 93017}
	if raw := os.Getenv("ATOMOS_SEED"); raw != "" {
		seed, e := strconv.ParseInt(raw, 10, 64)
		if e != nil {
			t.Fatal(e)
		}
		seeds = []int64{seed}
	}
	for _, seed := range seeds {
		t.Run(strconv.FormatInt(seed, 10), func(t *testing.T) {
			var trace strings.Builder
			t.Cleanup(func() {
				if !t.Failed() {
					return
				}
				dir := os.Getenv("ATOMOS_FAILURE_DIR")
				if dir == "" {
					dir = os.TempDir()
				}
				path := filepath.Join(dir, fmt.Sprintf("atomos-seed-%d.txt", seed))
				t.Logf("replay with ATOMOS_SEED=%d go test . -run '^TestBetaSchedules$' -count=1, trace %s", seed, path)
				if e := os.MkdirAll(dir, 0700); e != nil {
					t.Error(e)
					return
				}
				if e := os.WriteFile(path, []byte(trace.String()), 0600); e != nil {
					t.Error(e)
				}
			})
			v := readVectors(t).Callback
			timeout := time.Duration(v.TimeoutMillis) * time.Millisecond
			clock := testclock.NewVirtualClock()
			p, err := newCosmosProcess("schedule", "node", &reproLogger{})
			if err != nil {
				t.Fatal(err)
			}
			r := newTestCosmosRunnable(&IDInfo{Cosmos: "schedule", Node: "node"}).SetClock(clock).SetResourceLimits(ResourceLimits{CallbackTimeout: timeout})
			if e := p.Start(r); e != nil {
				t.Fatal(e)
			}
			t.Cleanup(func() { _ = p.Stop() })
			a := callSpawn(t, p, "actor").ID.(*AtomLocal)
			rng := rand.New(rand.NewSource(seed))
			for i := 0; i < 64; i++ {
				order := rng.Perm(4)
				fmt.Fprintf(&trace, "seed=%d step=%d order=%v\n", seed, i, order)
				results := make(chan int64, 5)
				ctx, cancel := context.WithCancel(context.Background())
				var count atomic.Int32
				startup, id := a.atomos.registerPending(func(_ proto.Message, e error) {
					count.Add(1)
					results <- CodeOf(e)
				}, 0, ctx)
				if id == 0 {
					cancel()
					t.Fatal("callback rejected")
				}
				clock.Advance(timeout - time.Nanosecond)
				select {
				case <-results:
					cancel()
					t.Fatal("premature expiry")
				default:
				}
				for j, event := range order {
					var want int64
					switch event {
					case 0:
						clock.Advance(time.Nanosecond)
						want = v.Expired
					case 1:
						cancel()
						want = ErrCodeCosmosRemoteStatusCanceled
					case 2, 3:
						a.atomos.PushAsyncMessageCallback(p.local, "reply", startup, id, nil, nil)
					}
					if j == 0 {
						if got := callResult(t, results); got != want {
							cancel()
							t.Fatalf("step %d: got %d, want %d", i, got, want)
						}
					}
				}
				cancel()
				// A synchronous mailbox barrier also drains any duplicate completions.
				if _, err := a.SyncMessagingByName(p.local, "Greeting", &ForTestGreetingI{Mode: 1}); err != nil {
					t.Fatal(err)
				}
				if int(count.Load()) != v.Completions || a.atomos.AsyncCallbackPending() != 0 {
					t.Fatalf("step %d: leaked or duplicated callback", i)
				}
			}
		})
	}
}

// Cut an established TCP socket after a committed effect and refuse every
// redial until heal. No fake gRPC status or interceptor supplies the failure.
func TestBetaTCPPartition(t *testing.T) {
	var mu sync.Mutex
	var blocked bool
	var sockets []net.Conn
	dial := func(ctx context.Context, addr string) (net.Conn, error) {
		mu.Lock()
		defer mu.Unlock()
		if blocked {
			return nil, errors.New("partition")
		}
		c, e := new(net.Dialer).DialContext(ctx, "tcp", addr)
		if e == nil {
			sockets = append(sockets, c)
		}
		return c, e
	}
	src, dst, node, _ := callFixture(t, true, grpc.WithContextDialer(dial), grpc.WithConnectParams(grpc.ConnectParams{Backoff: backoff.Config{BaseDelay: 10 * time.Millisecond, MaxDelay: 50 * time.Millisecond, Multiplier: 1.5}, MinConnectTimeout: time.Second}))
	callSpawn(t, dst, "partition")
	var writes atomic.Int32
	committed, release := make(chan struct{}), make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	defer finish()
	callHandler(dst, func(_ ID, _ Atomos, in proto.Message) (proto.Message, error) {
		if in.(*ForTestGreetingI).Nested != nil && writes.Add(1) == 1 {
			close(committed)
			<-release
		}
		return &ForTestGreetingO{}, nil
	})
	ref := NewForTestAtomosRef(node, "partition")
	call := func(write bool) error {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		in := &ForTestGreetingI{}
		if write {
			in.Nested = &ForTestData{}
		}
		_, err := ref.Greeting(ctx, src.local, in)
		return err
	}
	if e := call(false); e != nil {
		t.Fatal(e)
	}
	done := make(chan error, 1)
	go func() { done <- call(true) }()
	callResult(t, committed)
	mu.Lock()
	blocked = true
	for _, c := range sockets {
		_ = c.Close()
	}
	mu.Unlock()
	e := callResult(t, done)
	finish()
	if s, ok := errorSpecOf(CodeOf(e)); !ok || s.outcome != errorOutcomeUnknown {
		t.Fatalf("lost reply: %v", e)
	}
	if call(true) == nil {
		t.Fatal("write crossed partition")
	}
	mu.Lock()
	blocked = false
	mu.Unlock()
	until := time.Now().Add(5 * time.Second)
	for {
		if err := call(false); err == nil {
			break
		} else if time.Now().After(until) {
			t.Fatalf("reconnect: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got := writes.Load(); got != 1 {
		t.Fatalf("ambiguous write replayed %d times", got)
	}
}
