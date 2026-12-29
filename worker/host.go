// Package worker bridges a trusted local handler to a Go-owned mailbox.
// The transport and process supervisor are supplied by the application.
package worker

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	atomos "github.com/hwangtou/go-atomos/v3"
	pb "github.com/hwangtou/go-atomos/v3/worker/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// Callback is the only operation the host authorizes during one dispatch.
// Use the supplied context and the original self ID for nested calls.
// This runs on an RPC goroutine. Capture immutable values, never actor state,
// and stop promptly when the context is canceled.
type Callback func(context.Context, []byte) (proto.Message, error)

// Host binds one trusted worker session to pending mailbox turns.
type Host struct {
	pb.UnimplementedHostServer
	secret  string
	pending sync.Map
	last    atomic.Pointer[atomos.RuntimeProfile]
}

type pending struct {
	ctx context.Context
	run Callback
}

func nonce() []byte {
	b := make([]byte, 32)
	rand.Read(b)
	return b
}

// NewHost creates a distinct random session for a single worker.
func NewHost() *Host { return &Host{secret: hex.EncodeToString(nonce())} }

// Secret returns the credential to privately provision on the worker.
func (h *Host) Secret() string { return h.secret }

func authenticated(ctx context.Context, secret string) bool {
	values := metadata.ValueFromIncomingContext(ctx, "authorization")
	return secret != "" && len(values) == 1 && subtle.ConstantTimeCompare([]byte(values[0]), []byte("Bearer "+secret)) == 1
}
func authorize(ctx context.Context, secret string) context.Context {
	return metadata.NewOutgoingContext(ctx, metadata.Pairs("authorization", "Bearer "+secret))
}

// Profile reports metadata from the last completed dispatch. Health describes
// transport success on that sample, not an independent liveness probe.
func (h *Host) Profile() atomos.RuntimeProfile {
	if p := h.last.Load(); p != nil {
		return *p
	}
	return atomos.RuntimeProfile{}
}

// Dispatch holds the current actor turn until completion. The worker can
// request at most one nested call. It cannot supply a caller or a route.
func (h *Host) Dispatch(ctx context.Context, client pb.WorkerClient, method string, in, state, out proto.Message, next Callback) error {
	e, ok := atomos.ExecutionFrom(ctx)
	end, bounded := ctx.Deadline()
	if !ok || !bounded || ctx.Err() != nil || h.secret == "" {
		return errors.New("worker requires a live bounded actor turn")
	}
	input, err := proto.Marshal(in)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	turn := &pb.Turn{
		Actor: e.Actor, Caller: e.Caller, Turn: e.Turn, ParentTurn: e.ParentTurn,
		RequestId: e.RequestID, ParentRequestId: e.ParentRequestID,
		TraceId: e.TraceID, WaitToken: e.WaitToken, Method: method, Input: input,
	}
	if state != nil {
		turn.State, err = proto.Marshal(state)
		if err != nil {
			return err
		}
	}
	if next != nil {
		turn.Capability = nonce()
		key := string(turn.Capability)
		h.pending.Store(key, pending{ctx, next})
		defer h.pending.Delete(key)
	}
	turn.RemainingNanos = time.Until(end).Nanoseconds()
	result, err := client.Dispatch(authorize(ctx, h.secret), turn)
	if err != nil {
		last := h.Profile()
		last.Healthy = false
		h.last.Store(&last)
		// A missing response after dispatch never authorizes a blind retry.
		return atomos.NewError(atomos.ErrCodeCosmosRemoteResponseFailed, "worker dispatch failed: "+status.Code(err).String())
	}
	info := result.GetWorker()
	h.last.Store(&atomos.RuntimeProfile{Healthy: true, Language: info.GetLanguage(), Version: info.GetVersion(), MemoryBytes: info.GetMemoryBytes()})
	switch v := result.GetOutcome().(type) {
	case *pb.Result_Failure:
		if v.Failure != nil && v.Failure.Code != 0 {
			return v.Failure
		}
	case *pb.Result_Output:
		return proto.Unmarshal(v.Output, out)
	}
	return errors.New("invalid worker response")
}

// Invoke consumes a single-use capability and restores the host's turn.
// Both the worker RPC and the original actor can cancel the nested call.
func (h *Host) Invoke(ctx context.Context, c *pb.Call) (*pb.Result, error) {
	if !authenticated(ctx, h.secret) {
		return nil, status.Error(codes.Unauthenticated, "invalid session")
	}
	value, ok := h.pending.LoadAndDelete(string(c.Capability))
	if !ok {
		return nil, status.Error(codes.PermissionDenied, "unknown or consumed turn")
	}
	p := value.(pending)
	call, cancel := context.WithCancel(p.ctx)
	defer cancel()
	stop := context.AfterFunc(ctx, cancel)
	defer stop()
	if call.Err() != nil || ctx.Err() != nil {
		return nil, status.Error(codes.Canceled, "turn canceled")
	}
	return execute(func() (proto.Message, error) { return p.run(call, c.Input) })
}

func execute(handle func() (proto.Message, error)) (reply *pb.Result, failure error) {
	defer func() {
		if recover() != nil {
			reply = nil
			failure = status.Error(codes.Internal, "worker handler panic")
		}
	}()
	msg, err := handle()
	if err != nil {
		var e *atomos.Error
		if !errors.As(err, &e) || e == nil {
			e = atomos.NewError(atomos.ErrCodeFrameworkInternalError, "worker handler failed")
		}
		return &pb.Result{Outcome: &pb.Result_Failure{Failure: &atomos.Error{Code: e.Code, Message: e.Message, OperationId: e.OperationId}}}, nil
	}
	b, err := proto.Marshal(msg)
	if err != nil {
		return nil, err
	}
	return &pb.Result{Outcome: &pb.Result_Output{Output: b}}, nil
}

// Reference is the Go implementation of the local worker service.
type Reference struct {
	pb.UnimplementedWorkerServer
	Secret string
	Handle func(context.Context, *pb.Turn) (proto.Message, error)
}

// Dispatch verifies the session and caps the handler deadline at the turn budget.
func (r *Reference) Dispatch(ctx context.Context, t *pb.Turn) (*pb.Result, error) {
	if !authenticated(ctx, r.Secret) {
		return nil, status.Error(codes.Unauthenticated, "invalid session")
	}
	if t.Actor == nil || t.RequestId == "" || t.RemainingNanos <= 0 {
		return nil, status.Error(codes.InvalidArgument, "invalid turn")
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(t.RemainingNanos))
	defer cancel()
	result, err := execute(func() (proto.Message, error) { return r.Handle(ctx, t) })
	if err == nil {
		var mem runtime.MemStats
		runtime.ReadMemStats(&mem)
		result.Worker = &pb.WorkerInfo{Language: "Go", Version: runtime.Version(), MemoryBytes: mem.HeapAlloc}
	}
	return result, err
}
