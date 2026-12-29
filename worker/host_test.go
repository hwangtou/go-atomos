package worker

import (
	"context"
	"testing"
	"time"

	atomos "github.com/hwangtou/go-atomos/v3"
	pb "github.com/hwangtou/go-atomos/v3/worker/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func TestSessionAndTurnScope(t *testing.T) {
	h := NewHost()
	auth := func(secret string) context.Context {
		return metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "Bearer "+secret))
	}
	ctx := auth(h.Secret())
	call := &pb.Call{Capability: nonce()}
	count := 0
	add := func(ctx context.Context) {
		h.pending.Store(string(call.Capability), pending{ctx, func(context.Context, []byte) (proto.Message, error) {
			count++
			return &atomos.Nil{}, nil
		}})
	}
	add(context.Background())
	for _, token := range []string{"", NewHost().Secret()} {
		if _, e := h.Invoke(auth(token), call); status.Code(e) != codes.Unauthenticated {
			t.Fatal(e)
		}
	}
	if _, e := h.Invoke(ctx, &pb.Call{Capability: nonce()}); status.Code(e) != codes.PermissionDenied {
		t.Fatal(e)
	}
	if _, e := h.Invoke(ctx, call); e != nil {
		t.Fatal(e)
	}
	if _, e := h.Invoke(ctx, call); status.Code(e) != codes.PermissionDenied {
		t.Fatal("replay", e)
	}
	expired, cancel := context.WithCancel(context.Background())
	cancel()
	add(expired)
	if _, e := h.Invoke(ctx, call); status.Code(e) != codes.Canceled || count != 1 {
		t.Fatal("late call", count, e)
	}
	if e := h.Dispatch(context.Background(), nil, "", &atomos.Nil{}, nil, nil, nil); e == nil {
		t.Fatal("unowned turn")
	}
}

func TestReferenceBudget(t *testing.T) {
	h := NewHost()
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "Bearer "+h.Secret()))
	r := Reference{Secret: h.Secret(), Handle: func(ctx context.Context, _ *pb.Turn) (proto.Message, error) {
		<-ctx.Done()
		return nil, atomos.NewError(atomos.ErrCodeAtomosPushTimeoutHandling, "expired")
	}}
	turn := &pb.Turn{Actor: &atomos.IDInfo{}, RequestId: "one", RemainingNanos: int64(time.Millisecond)}
	outer, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	result, e := r.Dispatch(outer, turn)
	if e != nil || result.GetFailure().GetCode() != atomos.ErrCodeAtomosPushTimeoutHandling || outer.Err() != nil {
		t.Fatal(e, result)
	}
	r.Handle = func(context.Context, *pb.Turn) (proto.Message, error) { panic("private details") }
	if _, e = r.Dispatch(ctx, turn); status.Code(e) != codes.Internal {
		t.Fatal(e)
	}
}
