package atomos

import (
	"context"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// An admission RPC finishes before the asynchronous turn. A cancellation
// applies only to a live request from the original authenticated node.
type requestKey struct{ node, id string }
type admittedCall struct{ cancel context.CancelFunc }
type callControlServer struct {
	UnimplementedCallControlServer
	p *CosmosProcess
}

func (s callControlServer) Cancel(_ context.Context, r *CancelCallRequest) (*Nil, error) {
	if r.GetCallerId().GetNode() == "" || r.GetRequestId() == "" {
		return nil, status.Error(codes.InvalidArgument, "missing caller or request ID")
	}
	key := requestKey{r.CallerId.Node, r.RequestId}
	if v, ok := s.p.asyncTurns.Load(key); ok {
		v.(*admittedCall).cancel()
	}
	return &Nil{}, nil
}

func (p *CosmosProcess) acceptAsync(am *baseAtomosMail) *Error {
	if err := contextFailure(am.ctx, false); err != nil {
		return err
	}
	key := requestKey{am.request.Caller.Node, am.request.RequestID}
	d, ok := am.ctx.Deadline()
	if !ok {
		d = time.Now().Add(p.admission.limits.defaults().CallbackTimeout)
	}
	ctx, cancel := context.WithDeadline(context.Background(), d)
	call := &admittedCall{cancel: cancel}
	if _, loaded := p.asyncTurns.LoadOrStore(key, call); loaded {
		cancel()
		return NewError(ErrCodeAsyncDuplicateMessage, "async turn is already active")
	}
	am.ctx = ctx
	am.finishAsync = func() {
		p.asyncTurns.CompareAndDelete(key, call)
		cancel()
	}
	return nil
}

func (am *baseAtomosMail) finishRequest() {
	if am.finishAsync != nil {
		am.finishAsync()
	}
}

// Use the same connection as the enqueue RPC. A failed cancellation never
// warrants resubmission. The propagated deadline also bounds detached work.
func (h *baseAtomosHelper) watchCancellation(conn *grpc.ClientConn, caller ID, id uint64) func() {
	if h.ctx == nil {
		return func() {}
	}
	ctx := h.ctx
	r := &CancelCallRequest{CallerId: h.request.Caller, RequestId: h.request.RequestID}
	stop := context.AfterFunc(ctx, func() {
		if ctx.Err() != context.Canceled {
			return
		}
		deadline, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_, _ = NewCallControlClient(conn).Cancel(deadline, r)
	})
	detach := func() {
		if ctx.Err() == nil {
			stop()
		}
	}
	if owner := callbackOwner(caller); owner != nil && id != 0 {
		owner.asyncCallMutex.Lock()
		if entry, ok := owner.asyncCallbackMap[id]; ok {
			entry.stopTransport = detach
			owner.asyncCallbackMap[id] = entry
		} else {
			detach()
		}
		owner.asyncCallMutex.Unlock()
	}
	return detach
}
