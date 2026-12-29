package atomos

import (
	"context"
	"sync/atomic"

	"google.golang.org/protobuf/proto"
)

// AtomRef names an actor. It resolves once for each call and never retries a
// submission, even if the reply is lost. Generated references provide typed calls.
type AtomRef struct {
	node          CosmosNode
	element, name string
}

// NewAtomRef creates a logical reference without resolving or spawning it.
func NewAtomRef(node CosmosNode, element, name string) AtomRef {
	return AtomRef{node: node, element: element, name: name}
}

// PinnedAtom holds exactly one activation. Close releases the local tracker.
// Remote handles share their transport with the node.
type PinnedAtom struct {
	id       ID
	identity *IDInfo
	tracker  *IDTracker
	closed   atomic.Bool
}

// Close is idempotent. Calls already in progress retain their original target.
func (p *PinnedAtom) Close() error {
	if p != nil && !p.closed.Swap(true) {
		p.tracker.Release()
	}
	return nil
}

// GetIDInfo returns an independent snapshot, also available after Close.
func (p *PinnedAtom) GetIDInfo() *IDInfo { return snapshotID(p.identity) }

func nodeProcess(node CosmosNode) *CosmosProcess {
	switch c := node.(type) {
	case *CosmosLocal:
		return c.process
	case *CosmosRemote:
		return c.process
	}
	return nil
}

func resolutionContext(args []ArgsForBaseAtomos) context.Context {
	for _, arg := range args {
		if c, ok := arg.(callOption); ok && c.ctx != nil {
			return c.ctx
		}
	}
	return context.Background()
}

// Pin resolves a reference within the supplied budget. A user router or
// persistence hook may block in legacy code. Bound outstanding resolutions
// and release any tracker that arrives after the caller abandons the lookup.
func (r AtomRef) Pin(ctx context.Context) (*PinnedAtom, error) {
	proc := nodeProcess(r.node)
	if ctx == nil || proc == nil {
		return nil, ErrFrameworkInvalidID
	}
	if err := contextFailure(ctx, false); err != nil {
		return nil, err
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, proc.syncCallTimeout(0))
		defer cancel()
	}
	if !reserve(&proc.admission.resolving, proc.admission.limits.ProcessQueue) {
		return nil, ErrHandlerBusy
	}
	type result struct {
		pin *PinnedAtom
		err error
	}
	ready := make(chan result)
	go func() {
		defer proc.admission.resolving.Add(-1)
		var res result
		defer func() {
			if recover() != nil {
				_ = res.pin.Close()
				res.pin = nil
				res.err = NewError(ErrCodeFrameworkRecoverFromPanic, "actor resolution panicked")
			}
			select {
			case ready <- res:
			case <-ctx.Done():
				_ = res.pin.Close()
			}
		}()
		if e := contextFailure(ctx, false); e != nil {
			res.err = e
			return
		}
		res.pin, res.err = pinResolution(r.node.CosmosGetAtomID(r.element, r.name, WithCallContext(ctx)))
	}()
	select {
	case <-ctx.Done():
		return nil, contextFailure(ctx, false)
	case res := <-ready:
		if err := contextFailure(ctx, false); err != nil {
			_ = res.pin.Close()
			return nil, err
		}
		return res.pin, res.err
	}
}

// pinResolution transfers the lookup tracker only after taking the snapshot.
// An incomplete resolution (including a panic in GetIDInfo) releases it here.
func pinResolution(id ID, tracker *IDTracker, err error) (pin *PinnedAtom, result error) {
	defer func() {
		if pin == nil {
			tracker.Release()
		}
	}()
	if err != nil {
		return nil, err
	}
	if id == nil {
		return nil, ErrAtomNotExists
	}
	return &PinnedAtom{id: id, tracker: tracker, identity: id.GetIDInfo()}, nil
}

// AtomTarget is implemented by logical references and pinned handles.
type AtomTarget interface {
	target(context.Context) (ID, func(), error)
}

func (r AtomRef) target(ctx context.Context) (ID, func(), error) {
	handle, err := r.Pin(ctx)
	if err != nil {
		return nil, nil, err
	}
	return handle.id, func() { _ = handle.Close() }, nil
}
func (p *PinnedAtom) target(context.Context) (ID, func(), error) {
	if p == nil || p.closed.Load() || p.id == nil {
		return nil, nil, ErrAtomInstanceMismatch
	}
	// Compare the runtime-owned identity in place. Public accessors must
	// still clone it, but this check never exposes it to a caller.
	var current *IDInfo
	switch id := p.id.(type) {
	case *AtomLocal:
		if !id.atomos.isNotHalt() {
			return nil, nil, ErrAtomInstanceMismatch
		}
		current = id.atomos.id
	case *AtomRemote:
		current = id.remote.info
	default:
		current = id.GetIDInfo()
	}
	if !proto.Equal(p.identity, current) {
		return nil, nil, ErrAtomInstanceMismatch
	}
	return p.id, func() {}, nil
}

func beginReference(ctx context.Context, target AtomTarget, caller SelfID, async bool, ext []ArgsForBaseAtomos) (context.Context, context.CancelFunc, ID, func(), error) {
	a := callbackOwner(caller)
	if ctx == nil || a == nil || target == nil {
		return nil, nil, nil, nil, ErrFrameworkInvalidID
	}
	if _, err := activeTurn(ctx, a); err != nil {
		return nil, nil, nil, nil, err
	}
	// Most typed calls have no options. Avoid allocating a second full
	// dispatch helper just to read the default timeout.
	timeout := a.process.syncCallTimeout(0)
	if len(ext) != 0 {
		kind := BaseAtomosMailSync
		if async {
			kind = BaseAtomosMailAsync
		}
		h := createBaseAtomosHelper(kind, ext)
		if h.hasErrors() {
			return nil, nil, nil, nil, h.getError()
		}
		if h.ctx != nil || h.retryableID != "" {
			return nil, nil, nil, nil, NewError(ErrCodeAtomosInvalidArguments, "references require one context and a single dispatch")
		}
		timeout = a.process.syncCallTimeout(h.timeout)
	}
	if async {
		timeout = a.process.admission.limits.CallbackTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	id, release, err := target.target(ctx)
	if err != nil {
		cancel()
		return nil, nil, nil, nil, err
	}
	return ctx, cancel, id, release, nil
}

func typedReply[Out proto.Message](reply proto.Message, err error) (Out, error) {
	var zero Out
	if reply == nil {
		return zero, err
	}
	out, ok := reply.(Out)
	if !ok {
		return zero, NewError(ErrCodeMessageReplyTypeInvalid, "unexpected reference reply type")
	}
	return out, err
}

// CallAtom performs a single synchronous dispatch using the original deadline.
func CallAtom[Out proto.Message](ctx context.Context, target AtomTarget, caller SelfID, method string, in proto.Message, ext ...ArgsForBaseAtomos) (Out, error) {
	ctx, cancel, id, release, err := beginReference(ctx, target, caller, false, ext)
	if err != nil {
		var zero Out
		return zero, err
	}
	defer cancel()
	defer release()
	return typedReply[Out](id.SyncMessagingByName(caller, method, in, append(ext, callOption{ctx: ctx, pinned: true})...))
}

// SendAtom submits one asynchronous call. A callback owns the handle until
// completion, cancellation or shutdown. Rejected submissions return an error.
func SendAtom[Out proto.Message](ctx context.Context, target AtomTarget, caller SelfID, method string, in proto.Message, callback func(Out, error), ext ...ArgsForBaseAtomos) error {
	ctx, cancel, id, release, err := beginReference(ctx, target, caller, true, ext)
	if err != nil {
		return err
	}
	var cb func(proto.Message, error)
	if callback != nil {
		cb = func(reply proto.Message, err error) {
			defer cancel()
			defer release()
			callback(typedReply[Out](reply, err))
		}
	}
	err = id.AsyncMessagingByName(caller, method, in, cb, append(ext, callOption{ctx: ctx, pinned: true})...)
	// A successfully enqueued one-way message has no acknowledgement of
	// execution. Leave its bounded deadline active for the receiver.
	if err != nil || callback == nil {
		release()
		if err != nil {
			cancel()
		}
	}
	return err
}
