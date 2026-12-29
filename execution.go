package atomos

import (
	"context"
	"fmt"
	"strconv"
	"sync/atomic"
	"time"

	"google.golang.org/grpc/metadata"
)

// Execution is an immutable-by-copy description of an actor turn. Actor and
// Caller include their activation identities. ParentTurn identifies the
// calling mailbox turn, if the request originated inside a handler.
type Execution struct {
	Actor, Caller                                  *IDInfo
	Turn, ParentTurn                               uint64
	RequestID, ParentRequestID, TraceID, WaitToken string
}

type turnKey struct{}
type actorTurn struct {
	owner  *BaseAtomos
	info   Execution
	chain  []string
	active atomic.Bool
}
type turnSender struct {
	idInternal
	ctx context.Context
}

// CallContext returns the context attached to the handler's from argument.
// Pass it to generated references to preserve cancellation and ancestry.
func CallContext(from ID) context.Context {
	if f, ok := from.(*turnSender); ok {
		return f.ctx
	}
	return context.Background()
}

// ExecutionFrom returns a snapshot of the runtime-owned turn in ctx.
func ExecutionFrom(ctx context.Context) (Execution, bool) {
	t, ok := ctx.Value(turnKey{}).(*actorTurn)
	if !ok {
		return Execution{}, false
	}
	e := t.info
	e.Actor = snapshotID(e.Actor)
	e.Caller = snapshotID(e.Caller)
	return e, true
}

type callOption struct {
	ctx     context.Context
	inbound *Execution
	pinned  bool
}

func (callOption) getArgType() ArgType { return argTypeCallContext }
func (callOption) argForBaseAtomos()   {}

// WithCallContext applies an end-to-end deadline and cancellation to a call.
// Nested calls use CallContext(from) to carry the current activation and turn.
func WithCallContext(ctx context.Context) ArgsForBaseAtomos { return callOption{ctx: ctx} }

func contextFailure(ctx context.Context, accepted bool) *Error {
	if ctx == nil || ctx.Err() == nil {
		return nil
	}
	if !accepted {
		return NewError(ErrCodeAtomosPushTimeoutReject, "call canceled before execution")
	}
	if ctx.Err() == context.Canceled {
		return NewError(ErrCodeCosmosRemoteStatusCanceled, "call canceled after admission, outcome unknown")
	}
	return NewError(ErrCodeAtomosPushTimeoutHandling, "call deadline exceeded after admission, outcome unknown")
}

func activeTurn(ctx context.Context, caller *BaseAtomos) (*actorTurn, *Error) {
	t, _ := ctx.Value(turnKey{}).(*actorTurn)
	if t != nil && (t.owner != caller || !t.active.Load() || t.info.Turn != caller.turn.Load()) {
		return nil, NewError(ErrCodeFrameworkIncorrectUsage, "caller does not own an active turn")
	}
	return t, nil
}

func (h *baseAtomosHelper) prepareCall(p *CosmosProcess, from ID, syncCall bool) (context.CancelFunc, *Error) {
	if h.ctx == nil {
		return func() {}, nil
	}
	if e := contextFailure(h.ctx, false); e != nil {
		return nil, e
	}
	if h.inbound == nil {
		caller := callbackOwner(from)
		if caller == nil || caller.process != p {
			return nil, NewError(ErrCodeFrameworkInvalidID, "explicit calls require a local runtime caller")
		}
		parent, err := activeTurn(h.ctx, caller)
		if err != nil {
			return nil, err
		}
		h.parent = parent
		id := fmt.Sprintf("%x-%x", p.startupID, p.waitSequence.Add(1))
		h.request = Execution{RequestID: id, TraceID: id}
		if h.parent != nil {
			prev := h.parent.info
			h.request.TraceID, h.request.ParentRequestID, h.request.ParentTurn = prev.TraceID, prev.RequestID, prev.Turn
		}
	} else {
		h.request = *h.inbound
	}
	h.request.Caller = from.GetIDInfo()
	cancel := func() {}
	if syncCall {
		// CallAtom already owns a bounded context spanning resolution and
		// dispatch. Reuse it unless the receiving process is stricter.
		budget := p.syncCallTimeout(h.timeout)
		if deadline, ok := h.ctx.Deadline(); !h.pinned || !ok || time.Until(deadline) > budget {
			h.ctx, cancel = context.WithTimeout(h.ctx, budget)
		}
		if deadline, ok := h.ctx.Deadline(); ok {
			h.timeout = time.Until(deadline)
		}
	}
	return cancel, nil
}

func (h *baseAtomosHelper) dependency(p *CosmosProcess, to *IDInfo, target uint64, kind, method string) (waitRegistration, *Error) {
	if h.ctx == nil {
		return p.beginDependency(to, target, kind, method)
	}
	if h.parent == nil {
		return waitRegistration{}, nil
	}
	return p.beginTurnDependency(h.parent.owner, h.parent.chain, to, target, kind, method)
}

// One deadline is carried by gRPC. Incoming metadata describes ancestry only.
// The caller identity comes from the authenticated request and the target
// creates its own turn. No sender can supply a local execution capability.
func (h *baseAtomosHelper) outgoingContext(ctx context.Context) context.Context {
	if h.ctx == nil {
		return ctx
	}
	e := h.request
	return metadata.AppendToOutgoingContext(ctx, "atomos-request", e.RequestID, "atomos-parent", e.ParentRequestID,
		"atomos-trace", e.TraceID, "atomos-parent-turn", strconv.FormatUint(e.ParentTurn, 10))
}

func incomingCall(ctx context.Context, ext []ArgsForBaseAtomos) []ArgsForBaseAtomos {
	read := func(key string) string {
		values := metadata.ValueFromIncomingContext(ctx, key)
		if len(values) == 1 && len(values[0]) <= 128 {
			return values[0]
		}
		return ""
	}
	id := read("atomos-request")
	if id == "" {
		return ext
	}
	turn, _ := strconv.ParseUint(read("atomos-parent-turn"), 10, 64)
	e := &Execution{RequestID: id, ParentRequestID: read("atomos-parent"), TraceID: read("atomos-trace"), ParentTurn: turn}
	return append(ext, callOption{ctx: ctx, inbound: e})
}

func (a *BaseAtomos) enterTurn(am *baseAtomosMail) func() {
	info := am.request
	info.Actor = a.GetIDInfo()
	info.Turn = a.turn.Load()
	info.WaitToken = am.waitID
	t := &actorTurn{owner: a, info: info, chain: am.waitChain}
	t.active.Store(true)
	ctx, cancel := context.WithCancel(am.ctx)
	ctx = context.WithValue(ctx, turnKey{}, t)
	am.from = &turnSender{idInternal: am.from.(idInternal), ctx: ctx}
	return func() { t.active.Store(false); cancel() }
}
