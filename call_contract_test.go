package atomos

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func callFixture(t *testing.T, remote bool, opts ...grpc.DialOption) (source, dest *CosmosProcess, node, back CosmosNode) {
	t.Helper()
	if !remote {
		p := newTestCosmosProcessAsClusterNode(t, "calls", "single")
		t.Cleanup(func() { _ = p.Stop() })
		return p, p, p.local, p.local
	}
	tc := newTestCosmosProcessSimulateCluster(t, "calls", "alpha", opts...)
	return tc.sourceProcess, tc.targetProcess, tc.sourceProcess.cluster.remoteCosmos["alpha_target"], tc.targetProcess.cluster.remoteCosmos["alpha_source"]
}

func callSpawn(t *testing.T, p *CosmosProcess, name string) *ForTestAtomosAtomID {
	t.Helper()
	id, err := SpawnForTestAtomosAtom(p.local, p.local, name, &ForTestSpawnArg{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(id.Release)
	return id
}

func callHandler(p *CosmosProcess, h MessageHandler) {
	p.local.runnable.implements[ForTestAtomosName].AtomHandlers["Greeting"] = h
}

func callResult[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(4 * time.Second):
		t.Fatal("call did not finish")
		var zero T
		return zero
	}
}

func TestCallContract(t *testing.T) {
	for _, mode := range []string{"local", "loopback"} {
		remote := mode == "loopback"
		t.Run(mode+"/isolation-and-replacement", func(t *testing.T) {
			src, dst, node, _ := callFixture(t, remote)
			old := callSpawn(t, dst, "one")
			started := make(chan struct{}, 1)
			gate := make(chan struct{})
			open := sync.OnceFunc(func() { close(gate) })
			defer open()
			shared := &ForTestGreetingO{Nested: &ForTestData{Name: "original"}}
			callHandler(dst, func(from ID, to Atomos, msg proto.Message) (proto.Message, error) {
				in := msg.(*ForTestGreetingI)
				if in.Nested != nil {
					started <- struct{}{}
					<-gate
					if in.Nested.Name != "submitted" {
						return nil, errors.New("mutated input")
					}
					in.Nested.Name = "inside"
				}
				return shared, nil
			})
			ctx := context.Background()
			ref := NewForTestAtomosRef(node, "one")
			pin, err := ref.Pin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer pin.Close()
			id := pin.GetIDInfo()
			id.Atom = "forged"
			old.GetIDInfo().Element = "forged"
			if pin.GetIDInfo().Atom != "one" || old.GetIDInfo().Element != ForTestAtomosName {
				t.Fatal("identity escaped")
			}
			input := &ForTestGreetingI{Nested: &ForTestData{Name: "submitted"}}
			done := make(chan error, 1)
			if err := pin.AsyncGreeting(ctx, src.local, input, func(out *ForTestGreetingO, e error) {
				if e == nil {
					out.Nested.Name = "caller"
				}
				done <- e
			}); err != nil {
				t.Fatal(err)
			}
			callResult(t, started)
			input.Nested.Name = "after send"
			open()
			if e := callResult(t, done); e != nil {
				t.Fatal(e)
			}
			if input.Nested.Name != "after send" || shared.Nested.Name != "original" {
				t.Fatal("payload or reply aliased")
			}
			out, e := ref.Greeting(ctx, src.local, &ForTestGreetingI{})
			if e != nil {
				t.Fatal(e)
			}
			out.Nested.Name = "sync caller"
			if shared.Nested.Name != "original" {
				t.Fatal("sync reply aliased")
			}
			if e = old.Kill(dst.local, ArgBaseAtomosWaitKilled()); e != nil {
				t.Fatal(e)
			}
			next := callSpawn(t, dst, "one")
			if next.GetIDInfo().InstanceId == pin.GetIDInfo().InstanceId {
				t.Fatal("activation was reused")
			}
			if _, err = pin.Greeting(ctx, src.local, &ForTestGreetingI{}); !errors.Is(err, ErrAtomInstanceMismatch) {
				t.Fatalf("stale handle: %v", err)
			}
			if _, err = ref.Greeting(ctx, src.local, &ForTestGreetingI{}); err != nil {
				t.Fatal(err)
			}
			_ = pin.Close()
			if _, err = pin.Greeting(ctx, src.local, &ForTestGreetingI{}); !errors.Is(err, ErrAtomInstanceMismatch) {
				t.Fatalf("closed handle: %v", err)
			}
		})
		t.Run(mode+"/lost-reply", func(t *testing.T) {
			var writes atomic.Int32
			drop := func(ctx context.Context, method string, req, rsp any, cc *grpc.ClientConn, invoke grpc.UnaryInvoker, opts ...grpc.CallOption) error {
				err := invoke(ctx, method, req, rsp, cc, opts...)
				if err == nil && method == AtomosRemoteService_SyncMessagingByName_FullMethodName {
					return status.Error(codes.Unavailable, "reply lost after write")
				}
				return err
			}
			src, dst, node, _ := callFixture(t, remote, grpc.WithUnaryInterceptor(drop))
			callSpawn(t, dst, "writer")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			release := make(chan struct{})
			defer close(release)
			callHandler(dst, func(_ ID, _ Atomos, _ proto.Message) (proto.Message, error) {
				writes.Add(1)
				if !remote {
					cancel()
					<-release
				}
				return &ForTestGreetingO{}, nil
			})
			_, err := NewForTestAtomosRef(node, "writer").Greeting(ctx, src.local, &ForTestGreetingI{})
			spec, ok := errorSpecOf(CodeOf(err))
			if !ok || spec.outcome != errorOutcomeUnknown || writes.Load() != 1 {
				t.Fatalf("ambiguous delivery: writes=%d, err=%v", writes.Load(), err)
			}
		})
		t.Run(mode+"/nested-budget", func(t *testing.T) {
			src, dst, node, back := callFixture(t, remote)
			callSpawn(t, dst, "parent")
			callSpawn(t, src, "child")
			type sample struct {
				info     Execution
				deadline time.Time
				ctx      context.Context
			}
			observations := make(chan sample, 2)
			ended := make(chan struct{})
			handler := func(from ID, to Atomos, _ proto.Message) (proto.Message, error) {
				ctx := CallContext(from)
				info, ok := ExecutionFrom(ctx)
				if !ok {
					return nil, errors.New("missing turn")
				}
				deadline, _ := ctx.Deadline()
				observations <- sample{info, deadline, ctx}
				if info.Actor.Atom == "child" {
					defer close(ended)
					select {
					case <-ctx.Done():
					case <-time.After(2 * time.Second):
					}
					return nil, ctx.Err()
				}
				time.Sleep(85 * time.Millisecond)
				return NewForTestAtomosRef(back, "child").Greeting(ctx, to.(*testRunnableAtom).self, &ForTestGreetingI{}, ArgBaseAtomosTimeout(3*time.Second))
			}
			callHandler(src, handler)
			if remote {
				callHandler(dst, handler)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 350*time.Millisecond)
			defer cancel()
			start := time.Now()
			_, err := NewForTestAtomosRef(node, "parent").Greeting(ctx, src.local, &ForTestGreetingI{})
			if err == nil || time.Since(start) > time.Second {
				t.Fatalf("nested timeout: %v", err)
			}
			a, b := callResult(t, observations), callResult(t, observations)
			callResult(t, ended)
			if b.info.TraceID == "" || a.info.TraceID != b.info.TraceID || b.info.ParentRequestID != a.info.RequestID || b.info.ParentTurn != a.info.Turn || b.info.WaitToken == "" || b.info.Caller.Atom != "parent" || b.info.Actor.Atom != "child" || b.info.Actor.InstanceId == 0 || a.deadline.IsZero() || b.deadline.After(a.deadline.Add(25*time.Millisecond)) || time.Since(start) > time.Second {
				t.Fatalf("turn chain: %+v -> %+v", a, b)
			}
		})
	}
}

func TestCallPressure(t *testing.T) {
	for _, mode := range []string{"local", "loopback"} {
		t.Run(mode, func(t *testing.T) {
			src, dst, node, _ := callFixture(t, mode == "loopback")
			l := ResourceLimits{ActorQueue: 2, ProcessQueue: 3, ActorCallbacks: 1, ProcessCallbacks: 2, CallbackTimeout: time.Second}.defaults()
			src.admission.limits = l
			dst.admission.limits = l
			stalled := callSpawn(t, dst, "stalled")
			callSpawn(t, dst, "healthy")
			entered, gate := make(chan struct{}), make(chan struct{})
			resume := sync.OnceFunc(func() { close(gate) })
			defer resume()
			var invocations atomic.Int32
			callHandler(dst, func(from ID, to Atomos, in proto.Message) (proto.Message, error) {
				if to.(*testRunnableAtom).self.GetIDInfo().Atom == "stalled" && invocations.Add(1) == 1 {
					close(entered)
					<-gate
				}
				return &ForTestGreetingO{}, nil
			})
			ctx := context.Background()
			ref := NewForTestAtomosRef(node, "stalled")
			pin, e := ref.Pin(ctx)
			if e != nil {
				t.Fatal(e)
			}
			defer pin.Close()
			input := &ForTestGreetingI{}
			callbacks := make(chan error, 3)
			var fired atomic.Int32
			cb := func(_ *ForTestGreetingO, e error) { fired.Add(1); callbacks <- e }
			first, cancel := context.WithCancel(ctx)
			defer cancel()
			if e = pin.AsyncGreeting(first, src.local, input, cb); e != nil {
				t.Fatal(e)
			}
			callResult(t, entered)
			if e = pin.AsyncGreeting(ctx, src.local, input, cb); !errors.Is(e, ErrHandlerBusy) {
				t.Fatalf("actor callback cap: %v", e)
			}
			if e = pin.AsyncGreeting(ctx, src.local, input, nil); e != nil {
				t.Fatal(e)
			}
			if e = pin.AsyncGreeting(ctx, src.local, input, nil, ArgBaseAtomosAppendToHead()); e != nil {
				t.Fatal(e)
			}
			for n := 0; n < 20; n++ {
				var args []ArgsForBaseAtomos
				if n%2 == 0 {
					args = append(args, ArgBaseAtomosAppendToHead())
				}
				if e = pin.AsyncGreeting(ctx, src.local, input, nil, args...); !errors.Is(e, ErrHandlerBusy) {
					t.Fatalf("overflow %d: %v", n, e)
				}
			}
			if dst.admission.queued.Load() != 2 {
				t.Fatalf("unexpected queue size %d", dst.admission.queued.Load())
			}
			if _, e = NewForTestAtomosRef(node, "healthy").Greeting(ctx, src.local, input); e != nil {
				t.Fatalf("healthy actor: %v", e)
			}
			cancel()
			if e = callResult(t, callbacks); CodeOf(e) != ErrCodeCosmosRemoteStatusCanceled {
				t.Fatalf("callback cancellation: %v", e)
			}
			if src.local.AsyncCallbackPending() != 0 || src.admission.callbacks.Load() != 0 {
				t.Fatal("pending callback leaked")
			}
			// Exit has a reserved slot even when priority and ordinary work are full.
			if e = stalled.Kill(dst.local, ArgBaseAtomosAppendToHead()); e != nil {
				t.Fatal(e)
			}
			if e = stalled.Kill(dst.local, ArgBaseAtomosAppendToHead()); !errors.Is(e, ErrHandlerBusy) {
				t.Fatalf("duplicate shutdown exceeded the reserved slot: %v", e)
			}
			resume()
			waitMailboxGoroutineExit(stalled.ID.(*AtomLocal).atomos.mailbox, 3*time.Second)
			if invocations.Load() != 1 || fired.Load() != 1 || dst.admission.queued.Load() != 0 || src.local.AsyncCallbackPending() != 0 {
				t.Fatalf("shutdown: executions=%d completions=%d queued=%d pending=%d", invocations.Load(), fired.Load(), dst.admission.queued.Load(), src.local.AsyncCallbackPending())
			}
		})
	}
}

func TestProcessBudgetsAndCompletion(t *testing.T) {
	p, err := newCosmosProcess("budgets", "node", &reproLogger{})
	if err != nil {
		t.Fatal(err)
	}
	r := newTestCosmosRunnable(&IDInfo{Cosmos: "budgets", Node: "node"}).SetResourceLimits(ResourceLimits{
		ActorQueue: 2, ProcessQueue: 2, ActorCallbacks: 2, ProcessCallbacks: 2, ActorRetries: 2, ProcessRetries: 2, CallbackTimeout: 100 * time.Millisecond,
	})
	if e := p.Start(r); e != nil {
		t.Fatal(e)
	}
	defer p.Stop()
	a := callSpawn(t, p, "a").ID.(*AtomLocal)
	b := callSpawn(t, p, "b").ID.(*AtomLocal)
	entered := make(chan struct{}, 2)
	gate := make(chan struct{})
	resume := sync.OnceFunc(func() { close(gate) })
	defer resume()
	callHandler(p, func(_ ID, _ Atomos, in proto.Message) (proto.Message, error) {
		if in.(*ForTestGreetingI).Nested != nil {
			entered <- struct{}{}
			<-gate
		}
		return &ForTestGreetingO{}, nil
	})
	for _, actor := range []*AtomLocal{a, b} {
		if e := actor.AsyncMessagingByName(p.local, "Greeting", &ForTestGreetingI{Nested: &ForTestData{}}, nil); e != nil {
			t.Fatal(e)
		}
		callResult(t, entered)
		if e := actor.AsyncMessagingByName(p.local, "Greeting", &ForTestGreetingI{}, nil); e != nil {
			t.Fatal(e)
		}
	}
	if e := a.AsyncMessagingByName(p.local, "Greeting", &ForTestGreetingI{}, nil, ArgBaseAtomosAppendToHead()); !errors.Is(e, ErrHandlerBusy) {
		t.Fatalf("process cap: %v", e)
	}
	events := make(chan error, 5)
	fn := func(_ proto.Message, err error) { events <- err }
	_, aID := a.asyncSet(fn)
	_, bID := b.asyncSet(fn)
	if _, extra := p.local.asyncSet(fn); extra != 0 {
		t.Fatal("exceeded aggregate callback budget")
	}
	a.atomos.PushAsyncMessageCallback(p.local, "one", p.startupID, aID, nil, nil)
	for i := 0; i < 10; i++ {
		a.atomos.PushAsyncMessageCallback(p.local, "duplicate", p.startupID, aID, nil, nil)
	}
	if a.atomos.mailbox.mailNum() != 2 {
		t.Fatal("completion did not reserve exactly one slot")
	}
	waitDSTLifecycle(t, func() bool { return b.atomos.mailbox.mailNum() == 2 }, "no timer completion on saturated process")
	b.atomos.PushAsyncMessageCallback(p.local, "late", p.startupID, bID, nil, nil)
	resume()
	first, second := callResult(t, events), callResult(t, events)
	if first == nil {
		first, second = second, first
	}
	if CodeOf(first) != ErrCodeAtomosPushTimeoutHandling || second != nil {
		t.Fatalf("completion outcomes: %v, %v", first, second)
	}
	if p.admission.callbacks.Load() != 0 || p.admission.queued.Load() != 0 || len(events) > 0 {
		t.Fatal("budget leak")
	}
	blocked := make(chan struct{})
	defer close(blocked)
	deliver := func(int) error { <-blocked; return nil }
	for _, key := range []string{"a", "b"} {
		if e := p.retry.submit(key, "request", deliver, nil); e != nil {
			t.Fatal(e)
		}
	}
	if e := p.retry.submit("c", "request", deliver, nil); CodeOf(e) != ErrCodeAsyncRetryQueueFull {
		t.Fatalf("aggregate retry budget: %v", e)
	}
}

func TestTurnCancellationAndAuthority(t *testing.T) {
	for _, mode := range []string{"local", "loopback"} {
		t.Run(mode, func(t *testing.T) {
			src, dst, node, _ := callFixture(t, mode == "loopback")
			actor := callSpawn(t, dst, "turn")
			entered := make(chan struct{})
			ended := make(chan error, 1)
			callback := make(chan error, 2)
			callHandler(dst, func(from ID, to Atomos, _ proto.Message) (proto.Message, error) {
				ctx := CallContext(from)
				self := to.(*testRunnableAtom).self
				// Identity comes from the runtime turn even with goroutine tracking disabled.
				dst.executors.Delete(actor.ID.(*AtomLocal).atomos.GetGoID())
				_, e := NewForTestAtomosRef(dst.local, "turn").Greeting(ctx, self, &ForTestGreetingI{})
				if !errors.Is(e, ErrIDFirstSyncCallDeadlock) {
					ended <- errors.New("self-call was not rejected")
					return nil, e
				}
				_, e = NewForTestAtomosRef(dst.local, "turn").Greeting(ctx, dst.local, &ForTestGreetingI{})
				if CodeOf(e) != ErrCodeFrameworkIncorrectUsage {
					ended <- errors.New("borrowed caller was accepted")
					return nil, e
				}
				close(entered)
				select {
				case <-ctx.Done():
					ended <- ctx.Err()
				case <-time.After(3 * time.Second):
					ended <- errors.New("cancellation did not reach handler")
				}
				return &ForTestGreetingO{}, nil
			})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			err := NewForTestAtomosRef(node, "turn").AsyncGreeting(ctx, src.local, &ForTestGreetingI{}, func(_ *ForTestGreetingO, e error) { callback <- e })
			if err != nil {
				t.Fatal(err)
			}
			callResult(t, entered)
			cancel()
			if e := callResult(t, ended); !errors.Is(e, context.Canceled) {
				t.Fatal(e)
			}
			if e := callResult(t, callback); CodeOf(e) != ErrCodeCosmosRemoteStatusCanceled {
				t.Fatalf("completion: %v", e)
			}
			waitDSTLifecycle(t, func() bool {
				empty := true
				dst.asyncTurns.Range(func(key, value any) bool { empty = false; return false })
				return empty && src.local.AsyncCallbackPending() == 0
			}, "async registration leaked")
			if len(callback) != 0 {
				t.Fatal("duplicate callback")
			}
		})
	}
}

func TestCancelDuringRemoteResolution(t *testing.T) {
	entered, stopped := make(chan struct{}), make(chan struct{})
	var dispatches atomic.Int32
	block := func(ctx context.Context, method string, req, rsp any, cc *grpc.ClientConn, invoke grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		switch method {
		case AtomosRemoteService_GetAtomID_FullMethodName:
			close(entered)
			<-ctx.Done()
			close(stopped)
			return ctx.Err()
		case AtomosRemoteService_SyncMessagingByName_FullMethodName:
			dispatches.Add(1)
		}
		return invoke(ctx, method, req, rsp, cc, opts...)
	}
	src, dst, node, _ := callFixture(t, true, grpc.WithUnaryInterceptor(block))
	callSpawn(t, dst, "lookup")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := NewForTestAtomosRef(node, "lookup").Greeting(ctx, src.local, &ForTestGreetingI{})
		done <- err
	}()
	callResult(t, entered)
	cancel()
	if err := callResult(t, done); CodeOf(err) != ErrCodeAtomosPushTimeoutReject {
		t.Fatalf("canceled lookup: %v", err)
	}
	callResult(t, stopped)
	waitDSTLifecycle(t, func() bool { return src.admission.resolving.Load() == 0 }, "lookup slot leaked")
	if dispatches.Load() != 0 {
		t.Fatal("message submitted after canceled resolution")
	}
}

func TestReferenceDeadlineDuringHandlingAndQueueing(t *testing.T) {
	p, _, node, _ := callFixture(t, false)
	callSpawn(t, p, "blocked")
	pin, err := NewForTestAtomosRef(node, "blocked").Pin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer pin.Close()
	events := make(chan *DeadlockEvent, 4)
	p.local.runnable.deadlockHook = func(e *DeadlockEvent) { events <- e }
	started, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	var calls atomic.Int32
	callHandler(p, func(_ ID, _ Atomos, _ proto.Message) (proto.Message, error) {
		if calls.Add(1) == 1 {
			close(started)
			<-release
		}
		return &ForTestGreetingO{}, nil
	})
	result := make(chan error, 1)
	go func() {
		_, err := pin.Greeting(t.Context(), p.local, &ForTestGreetingI{}, ArgBaseAtomosTimeout(500*time.Millisecond))
		result <- err
	}()
	callResult(t, started)
	// The caller's earlier deadline must win over the option. This request
	// must be unlinked from the mailbox before the blocked turn can finish.
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err = pin.Greeting(ctx, p.local, &ForTestGreetingI{}, ArgBaseAtomosTimeout(time.Second)); !errors.Is(err, ErrAtomosPushTimeoutReject) {
		t.Fatalf("queued call: %v", err)
	}
	if e := callResult(t, events); e.Kind != DeadlockEventTimeoutReject || !errors.Is(e.Err, ErrAtomosPushTimeoutReject) {
		t.Fatalf("queued timeout event: %+v", e)
	}
	if err = callResult(t, result); !errors.Is(err, ErrAtomosPushTimeoutHandling) {
		t.Fatalf("running call: %v", err)
	}
	if e := callResult(t, events); e.Kind != DeadlockEventTimeoutHandling || !errors.Is(e.Err, ErrAtomosPushTimeoutHandling) {
		t.Fatalf("handling timeout event: %+v", e)
	}
	unblock()
	if _, err = pin.Greeting(t.Context(), p.local, &ForTestGreetingI{}); err != nil || calls.Load() != 2 || len(events) != 0 {
		t.Fatalf("follow-up call: %v, invocations=%d extra events=%d", err, calls.Load(), len(events))
	}
}
