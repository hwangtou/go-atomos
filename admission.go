package atomos

import (
	"context"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/proto"
)

// ResourceLimits bounds outstanding work. Zero fields use the defaults.
// Actor queue limits count waiting work, excluding the executing handler.
// Callback limits apply to the caller. Retry limits apply to the destination.
type ResourceLimits struct {
	ActorQueue, ProcessQueue         int
	ActorCallbacks, ProcessCallbacks int
	ActorRetries, ProcessRetries     int
	CallbackTimeout                  time.Duration
}

// SetResourceLimits configures per-activation and aggregate admission limits.
func (r *CosmosRunnable) SetResourceLimits(l ResourceLimits) *CosmosRunnable {
	r.limits = l
	return r
}

func (l ResourceLimits) defaults() ResourceLimits {
	if l.ActorQueue == 0 {
		l.ActorQueue = 4096
	}
	if l.ProcessQueue == 0 {
		l.ProcessQueue = 65536
	}
	if l.ActorCallbacks == 0 {
		l.ActorCallbacks = 4096
	}
	if l.ProcessCallbacks == 0 {
		l.ProcessCallbacks = 65536
	}
	if l.ActorRetries == 0 {
		l.ActorRetries = 1024
	}
	if l.ProcessRetries == 0 {
		l.ProcessRetries = 8192
	}
	if l.CallbackTimeout == 0 {
		l.CallbackTimeout = 30 * time.Second
	}
	return l
}

func (l ResourceLimits) valid() bool {
	return min(l.ActorQueue, l.ProcessQueue, l.ActorCallbacks, l.ProcessCallbacks, l.ActorRetries, l.ProcessRetries) >= 0 && l.CallbackTimeout >= 0
}

type admission struct {
	limits                       ResourceLimits
	queued, callbacks, resolving atomic.Int64
}

func reserve(counter *atomic.Int64, max int) bool {
	for {
		n := counter.Load()
		if n >= int64(max) {
			return false
		}
		if counter.CompareAndSwap(n, n+1) {
			return true
		}
	}
}

// Both insertion orders take the same reservation with the mailbox locked.
// A registered callback owns a separate, single-use completion slot. Exit
// commands stay admissible even when every user slot is occupied.
func (mb *mailBox) admit(m *mail) bool {
	data := m.data
	if exit, ok := data.(*mailExitCommand); ok && exit != nil {
		// One reserved exit is sufficient. Charge subsequent kill requests
		// normally so a stalled actor cannot accumulate unbounded exits.
		if mb.exitReserved == nil {
			mb.exitReserved = m
			return true
		}
		data = exit.data
	}
	am, ok := data.(*baseAtomosMail)
	if !ok || am.mailType == BaseAtomosMailOnAsyncCallback {
		return true
	}
	a, ok := mb.handler.(*BaseAtomos)
	if !ok || a.process == nil {
		return true
	}
	q := &a.process.admission
	limits := q.limits.defaults()
	if mb.userQueued >= limits.ActorQueue || !reserve(&q.queued, limits.ProcessQueue) {
		am.overloaded = true
		return false
	}
	mb.userQueued++
	m.reservation = q
	return true
}
func (mb *mailBox) uncharge(m *mail) {
	if m == mb.exitReserved {
		mb.exitReserved = nil
	}
	if m != nil && m.reservation != nil {
		mb.userQueued--
		m.reservation.queued.Add(-1)
		m.reservation = nil
	}
}

// The sender owns callback registration. Inbound RPC IDs already refer to
// a registration in the sending process and must pass through unchanged.
func callbackOwner(id ID) *BaseAtomos {
	switch v := id.(type) {
	case *CosmosLocal:
		return v.atomos
	case *ElementLocal:
		return v.atomos
	case *AtomLocal:
		return v.atomos
	case *continuationCaller:
		return v.owner
	}
	return nil
}

func registerPending(caller idInternal, callback func(proto.Message, error), ctx context.Context) (uint64, uint64) {
	if a := callbackOwner(caller); a != nil {
		if _, ok := caller.(*continuationCaller); !ok {
			return a.registerPending(callback, 0, ctx)
		}
	}
	return caller.asyncSet(callback)
}

func (a *BaseAtomos) registerPending(callback func(proto.Message, error), flag uint64, ctx context.Context) (uint64, uint64) {
	a.asyncCallMutex.Lock()
	if a.asyncCleared {
		a.asyncCallMutex.Unlock()
		a.Log().Warn("BaseAtomos: asyncSet on halted atom, cancelling callback. instance=(%d),name=(%s)", a.instanceID, a.id.Info())
		a.asyncTerminateSync(callback)
		return a.process.startupID, 0
	}
	q := &a.process.admission
	limits := q.limits.defaults()
	if len(a.asyncCallbackMap) >= limits.ActorCallbacks || !reserve(&q.callbacks, limits.ProcessCallbacks) {
		a.asyncCallMutex.Unlock()
		return 0, 0
	}
	a.asyncCallbackID++
	id := a.asyncCallbackID | flag
	clock := a.process.getClock()
	entry := asyncCallbackWrap{ctx: ctx, fn: callback, now: clock.Now(), budget: q}
	// Continuations already own a deadline for their suspended response.
	if flag != continuationBit {
		timeout := limits.CallbackTimeout
		expire := func() {
			code := ErrCodeAtomosPushTimeoutHandling
			if ctx != nil && ctx.Err() == context.Canceled {
				code = ErrCodeCosmosRemoteStatusCanceled
			}
			a.PushAsyncMessageCallback(a.impl, "deadline", a.process.startupID, id, nil, NewError(code, "async callback expired, delivery outcome unknown"))
		}
		entry.timer = clock.AfterFunc(timeout, expire)
		if ctx != nil {
			entry.cancel = context.AfterFunc(ctx, expire)
		}
	}
	a.asyncCallbackMap[id] = entry
	a.asyncCallMutex.Unlock()
	return a.process.startupID, id
}

func (c asyncCallbackWrap) release() {
	if c.stopTransport != nil {
		c.stopTransport()
	}
	if c.timer != nil {
		c.timer.Stop()
	}
	if c.cancel != nil {
		c.cancel()
	}
	if c.budget != nil {
		c.budget.callbacks.Add(-1)
	}
}

// A reply, cancellation or deadline may reserve only one queue entry per
// callback. Shutdown can still consume the registration before it executes.
func (a *BaseAtomos) claimCompletion(id uint64) (bool, *Error) {
	a.asyncCallMutex.Lock()
	defer a.asyncCallMutex.Unlock()
	c, ok := a.asyncCallbackMap[id]
	if !ok || c.queued {
		return false, nil
	}
	c.queued = true
	a.asyncCallbackMap[id] = c
	return true, contextFailure(c.ctx, true)
}

// Once a reply or deadline owns the completion slot, a later transport
// rejection must not remove it or return a second terminal outcome.
func withdrawCallback(caller idInternal, id uint64) func(proto.Message, error) {
	if a := callbackOwner(caller); a != nil {
		return a.takeCallback(id, true)
	}
	return caller.asyncPop(id)
}
