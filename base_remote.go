package atomos

import (
	"context"
	"fmt"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
)

// pinnedConnBox guards the pinned gRPC connection against concurrent access.
// BaseRemote is copied by value (embedded in AtomRemote, returned from
// constructors), so the lock must live behind a pointer: every copy of the
// same logical BaseRemote shares one box, and go vet's copylocks stays clean.
type pinnedConnBox struct {
	mu   sync.RWMutex
	conn *grpc.ClientConn
}

type BaseRemote struct {
	cosmos *CosmosRemote
	info   *IDInfo
	// pinned holds the gRPC connection captured at ID-creation time.
	//
	// Without this, getCli would always ask cosmos.getCurrentClient(), whose
	// answer changes when the node's "current" version switches (e.g. during a
	// drain/hot-upgrade). That would silently reroute existing calls — which
	// target an atom living on the *old* version — to the *new* version, where
	// the atom does not exist, breaking in-flight stateful sessions.
	//
	// By pinning the connection at creation time, an ID keeps talking to the
	// same version/instance for its entire lifetime, regardless of current
	// changes. The box's conn may be nil (legacy/newBaseRemote path); in that
	// case getCli falls back to getCurrentClient for backward compatibility.
	pinned *pinnedConnBox
}

func newBaseRemote(cosmos *CosmosRemote, info *IDInfo) BaseRemote {
	return BaseRemote{
		cosmos: cosmos,
		info:   info,
		pinned: &pinnedConnBox{},
	}
}

// newBaseRemoteWithPinnedConn creates a BaseRemote that pins the given
// connection so subsequent getCli calls always use it, independent of
// CosmosRemote.current changes. Pass the connection the caller used to resolve
// the ID (typically cosmos.getCurrentClient() at that moment).
func newBaseRemoteWithPinnedConn(cosmos *CosmosRemote, info *IDInfo, conn *grpc.ClientConn) BaseRemote {
	return BaseRemote{
		cosmos: cosmos,
		info:   info,
		pinned: &pinnedConnBox{conn: conn},
	}
}

// getCliConn returns the raw gRPC connection this BaseRemote would use.
// Used by ElementRemote.GetAtomID/SpawnAtom to pin the connection into the
// newly created AtomRemote, so the atom ID keeps talking to the same version.
func (a *BaseRemote) getCliConn() *grpc.ClientConn {
	if c := a.validPinnedConn(); c != nil {
		return c
	}
	return a.cosmos.getCurrentClient()
}

// validPinnedConn returns the pinned connection if it is still usable, or nil
// if the pin is absent / has been closed (Shutdown). When the pin is dead it is
// cleared so subsequent calls fall back to getCurrentClient and (eventually)
// get re-pinned to the new version's connection.
func (a *BaseRemote) validPinnedConn() *grpc.ClientConn {
	p := a.pinned
	p.mu.RLock()
	c := p.conn
	p.mu.RUnlock()
	if c == nil {
		return nil
	}
	// connectivity.Shutdown means the ClientConn was closed (e.g. the remote
	// node restarted, or setDisable ran). TransientFailure/Connecting are
	// temporary — we keep the pin and let the call retry on the live transport.
	if st := c.GetState(); st == connectivity.Shutdown {
		p.mu.Lock()
		// Clear only if it is still the same dead connection, so a concurrent
		// re-pin is not clobbered.
		if p.conn == c {
			p.conn = nil
		}
		p.mu.Unlock()
		return nil
	}
	return c
}

// getPinnedConn returns the pinned connection as-is (nil if absent or already
// cleared). Unlike validPinnedConn it does not probe connectivity state and
// has no side effects. Used by tests to assert pin lifecycle.
func (a *BaseRemote) getPinnedConn() *grpc.ClientConn {
	p := a.pinned
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.conn
}

func (a *BaseRemote) getCli(timeout time.Duration) (AtomosRemoteServiceClient, context.Context, context.CancelFunc, *Error) {
	client, _, ctx, cancel, err := a.getCliWithConn(timeout)
	return client, ctx, cancel, err
}

func (a *BaseRemote) getCliWithConn(timeout time.Duration) (AtomosRemoteServiceClient, *grpc.ClientConn, context.Context, context.CancelFunc, *Error) {
	return a.getCliContext(nil, timeout, false)
}

func (a *BaseRemote) getCliContext(parent context.Context, timeout time.Duration, pinned bool) (AtomosRemoteServiceClient, *grpc.ClientConn, context.Context, context.CancelFunc, *Error) {
	if parent == nil {
		parent = context.Background()
	}
	if err := contextFailure(parent, false); err != nil {
		return nil, nil, nil, nil, err
	}

	// Return the exact selected connection so a newly resolved ID can be pinned
	// to the same version that served its resolution RPC.
	conn := a.validPinnedConn()
	if conn == nil && pinned {
		return nil, nil, nil, nil, NewError(ErrCodeAtomInstanceMismatch, "pinned connection is closed")
	}
	if conn == nil && a.info != nil && a.info.Fence != 0 {
		return nil, nil, nil, nil, NewError(ErrCodeOwnershipLost, "AtomRemote: fenced ID connection is no longer valid").AddStack(nil)
	}
	if conn == nil {
		conn = a.cosmos.getCurrentClientContext(parent)
	}
	if conn == nil {
		return nil, nil, nil, nil, NewError(ErrCodeCosmosRemoteConnectFailed, "AtomRemote: SyncMessagingByName client error.").AddStack(nil)
	}

	client := NewAtomosRemoteServiceClient(conn)
	ctx, cancel := context.WithTimeout(parent, timeout+atomosClientTimeout)
	return client, conn, ctx, cancel, nil
}

func (a *BaseRemote) State() BaseAtomosState {
	state, err := a.stateWithError()
	if err != nil {
		if p := a.rpcProcess(); p != nil && p.logging != nil {
			p.logging.pushFrameworkErrorLog("BaseRemote: GetIDState failed. id=(%s),err=(%v)", a.info.Info(), err)
		}
		return BaseAtomosInvalidState
	}
	return state
}

func (a *BaseRemote) stateWithError() (BaseAtomosState, error) {
	cli, ctx, cancel, err := a.getCli(atomosClientTimeout)
	if err != nil {
		return BaseAtomosInvalidState, err.AddStack(nil)
	}
	defer cancel()

	rsp, er := cli.GetIDState(ctx, &CosmosRemoteGetIDStateReq{Id: a.info})
	if er != nil {
		return BaseAtomosInvalidState, grpcErrorToError(er).AddStack(nil)
	}
	if rsp == nil {
		return BaseAtomosInvalidState, NewError(ErrCodeCosmosRemoteResponseInvalid, "BaseRemote: GetIDState empty response.").AddStack(nil)
	}
	if rsp.Error != nil {
		return BaseAtomosInvalidState, rsp.Error.AddStack(nil)
	}

	return BaseAtomosState(rsp.State), nil
}

func (a *BaseRemote) IdleTime() time.Duration {
	cli, ctx, cancel, err := a.getCli(atomosClientTimeout)
	if err != nil {
		return 0
	}
	defer cancel()

	rsp, er := cli.GetIDIdleTime(ctx, &CosmosRemoteGetIDIdleTimeReq{Id: a.info})
	if er != nil || rsp == nil || rsp.Error != nil {
		return 0
	}

	return time.Duration(rsp.IdleTime)
}

// rpcProcess returns the owning process for metrics recording, nil-safe.
func (a *BaseRemote) rpcProcess() *CosmosProcess {
	if a == nil || a.cosmos == nil {
		return nil
	}
	return a.cosmos.process
}

func (a *BaseRemote) PushSyncMessage(from ID, name string, in proto.Message, ext ...ArgsForBaseAtomos) (reply proto.Message, err error) {
	if p := a.rpcProcess(); p != nil {
		defer p.observeRPC("SyncMessaging", time.Now())
	}
	helper := createBaseAtomosHelper(BaseAtomosMailSync, ext)
	if helper.hasErrors() {
		return nil, helper.getError()
	}

	// A remote sync call without an explicit timeout is bounded by the same
	// process-wide default as local sync calls (plus the client margin).
	finish, invalid := helper.prepareCall(a.cosmos.process, from, true)
	if invalid != nil {
		return nil, invalid
	}
	defer finish()
	client, _, ctx, cancel, cerr := a.getCliContext(helper.ctx, a.cosmos.process.syncCallTimeout(helper.timeout), helper.pinned)
	if cerr != nil {
		return nil, cerr.AddStack(nil)
	}
	defer cancel()

	var er error
	var arg *anypb.Any
	if in != nil {
		arg, er = anypb.New(in)
		if er != nil {
			return nil, NewErrorf(ErrCodeCosmosRemoteRequestInvalid, "BaseRemote: SyncMessagingByName arg error. err=(%v)", er).AddStack(nil)
		}
	}
	// A returning chain triggers a live probe. Only the mailbox executing
	// this call contributes a wait, regardless of the supplied caller ID.
	wait, fail := helper.dependency(a.cosmos.process, a.info, 0, "remote", name)
	if fail != nil {
		return nil, fail
	}
	defer wait.end()
	outChain := wait.chain
	if wait.token != "" {
		ctx = metadata.AppendToOutgoingContext(ctx, waitHeader, wait.token)
	}
	rsp, er := client.SyncMessagingByName(helper.outgoingContext(ctx), &CosmosRemoteSyncMessagingByNameReq{
		CallerId:   from.GetIDInfo(),
		To:         a.info,
		CosmosArgs: withWaitChain(helper.getRemoteArg(), outChain),
		Message:    name,
		Args:       arg,
	})
	if er != nil {
		// Prefer the *Error carried in the gRPC status details (it preserves
		// the remote code and call stacks); fall back to a reverse-mapped
		// status code for transport-level failures.
		return nil, grpcErrorToError(er).AddStack(nil)
	}
	if rsp.Reply != nil {
		reply, er = rsp.Reply.UnmarshalNew()
		if er != nil {
			return nil, NewErrorf(ErrCodeCosmosRemoteResponseInvalid, "BaseRemote: SyncMessagingByName reply unmarshal error. err=(%v)", er).AddStack(nil)
		}
	}
	if rsp.Error != nil {
		return reply, rsp.Error.AddStack(nil)
	}
	return reply, nil
}

// withWaitChain attaches a cross-node wait chain to CosmosArgs, allocating the
// args only when needed (local calls construct CosmosArgs without a chain).
func withWaitChain(args *CosmosArgs, chain []string) *CosmosArgs {
	if args == nil {
		args = &CosmosArgs{ProtocolVersion: clusterProtocolVersion}
	}
	args.WaitChain = chain
	return args
}

func (a *BaseRemote) PushAsyncMessage(callerID ID, name string, in proto.Message, callback func(out proto.Message, err error), ext ...ArgsForBaseAtomos) (errBeforeExec error) {
	if p := a.rpcProcess(); p != nil {
		defer p.observeRPC("AsyncMessaging", time.Now())
	}
	helper := createBaseAtomosHelper(BaseAtomosMailAsync, ext)
	if helper.hasErrors() {
		return helper.getError()
	}
	if callerID == nil {
		return NewError(ErrCodeFrameworkIncorrectUsage, "BaseRemote: async caller is nil")
	}
	if helper.ctx != nil {
		if _, invalid := helper.prepareCall(a.rpcProcess(), callerID, false); invalid != nil {
			return invalid
		}
	}
	var arg *anypb.Any
	if in != nil {
		var er error
		arg, er = anypb.New(in)
		if er != nil {
			return NewErrorf(ErrCodeCosmosRemoteRequestInvalid, "BaseRemote: AsyncMessagingByName arg error. err=(%v)", er).AddStack(nil)
		}
	}
	if helper.retryableID != "" {
		return a.pushRetryableAsyncMessage(callerID, name, arg, callback, helper)
	}
	return a.pushAsyncMessageOnce(callerID, name, arg, callback, helper, "")
}

func (a *BaseRemote) pushAsyncMessageOnce(callerID ID, name string, arg *anypb.Any, callback func(proto.Message, error), helper *baseAtomosHelper, messageID string) error {
	var callerInternal idInternal
	var startupID, asyncID uint64
	if callback != nil {
		var err *Error
		callerInternal, err = asIDInternal(callerID)
		if err != nil {
			return err
		}
		startupID, asyncID = registerPending(callerInternal, callback, helper.ctx)
		if startupID == 0 && asyncID == 0 {
			return ErrHandlerBusy
		}
		if asyncID == 0 {
			return nil
		}
	}
	if err := a.sendAsyncMessage(callerID, name, arg, helper, messageID, startupID, asyncID); err != nil {
		return rejectAsyncSend(callerInternal, asyncID, err)
	}
	return nil
}

// If a reply or shutdown already claimed the callback, that path owns
// completion. Otherwise remove it and report the rejection only by return.
func rejectAsyncSend(caller idInternal, asyncID uint64, err error) error {
	// Incoming RPC references carry a remote callback ID. Only the
	// originating process can remove its registration.
	switch caller.(type) {
	case *atomRemoteInTargetProcess, *elementRemoteInTargetProcess, *cosmosRemoteInTargetProcess:
		return err
	}
	if asyncID != 0 && withdrawCallback(caller, asyncID) == nil {
		return nil
	}
	return err
}

func (a *BaseRemote) pushRetryableAsyncMessage(callerID ID, name string, arg *anypb.Any, callback func(proto.Message, error), helper *baseAtomosHelper) error {
	var callerInternal idInternal
	var startupID, asyncID uint64
	if callback != nil {
		var err *Error
		callerInternal, err = asIDInternal(callerID)
		if err != nil {
			return err
		}
		startupID, asyncID = registerPending(callerInternal, callback, helper.ctx)
		if startupID == 0 && asyncID == 0 {
			return ErrHandlerBusy
		}
		if asyncID == 0 {
			return nil
		}
	}
	terminate := func(failure error) {
		if failure == nil {
			return
		}
		terminalCallback := callback
		if callerInternal != nil && asyncID != 0 {
			terminalCallback = withdrawCallback(callerInternal, asyncID)
		}
		a.terminateAsyncMessageCallback(name, terminalCallback, failure)
	}
	process := a.rpcProcess()
	if process == nil || process.retry == nil {
		err := NewError(ErrCodeAsyncRetryUnavailable, "BaseRemote: async retry manager is unavailable").AddStack(nil)
		return rejectAsyncSend(callerInternal, asyncID, err)
	}
	target := fmt.Sprintf("%s#%d/%d/%d", a.info.Info(), a.info.Incarnation, a.info.StartupId, a.info.Fence)
	deliver := func(int) error {
		return a.sendAsyncMessage(callerID, name, arg, helper, helper.retryableID, startupID, asyncID)
	}
	if err := process.retry.submit(target, helper.retryableID, deliver, terminate); err != nil {
		return rejectAsyncSend(callerInternal, asyncID, err)
	}
	return nil
}

func (a *BaseRemote) sendAsyncMessage(callerID ID, name string, arg *anypb.Any, helper *baseAtomosHelper, messageID string, startupID, asyncID uint64) error {
	timeout := helper.timeout
	if helper.ctx != nil {
		if d, ok := helper.ctx.Deadline(); ok {
			timeout = time.Until(d)
		}
	}
	client, conn, ctx, cancel, err := a.getCliContext(helper.ctx, timeout, helper.pinned)
	if err != nil {
		return err.AddStack(nil)
	}
	defer cancel()
	detach := helper.watchCancellation(conn, callerID, asyncID)
	rsp, er := client.AsyncMessagingByName(helper.outgoingContext(ctx), &CosmosRemoteAsyncMessagingByNameReq{
		CallerId: callerID.GetIDInfo(), ToId: a.info, CosmosArgs: helper.getRemoteArg(),
		StartupId: startupID, AsyncId: asyncID, Message: name, Args: arg, MessageId: messageID,
	})
	if er != nil || rsp == nil || rsp.Error != nil {
		detach()
	}
	if er != nil {
		return grpcErrorToError(er).AddStack(nil)
	}
	if rsp == nil {
		return NewError(ErrCodeCosmosRemoteResponseInvalid, "BaseRemote: AsyncMessagingByName empty response.").AddStack(nil)
	}
	if rsp.Error != nil {
		return rsp.Error.AddStack(nil)
	}
	return nil
}

func isAsyncRetryableError(err error) bool {
	code := CodeOf(err)
	if errorRecoveryOf(code) != recoveryBackoff {
		return false
	}
	// RecoveryBackoff is necessary but not sufficient: this call context only
	// retries delivery and routing temporary failures. Async retries reuse the
	// message ID, so an unknown outcome remains the same logical delivery.
	switch code {
	case ErrCodeCosmosRemoteConnectFailed,
		ErrCodeCosmosRemoteStatusDeadlineExceeded,
		ErrCodeCosmosRemoteStatusUnavailable,
		ErrCodeCosmosRemoteStatusResourceExhausted,
		ErrCodeAtomosPushTimeoutHandling,
		ErrCodeAtomosPushTimeoutReject,
		ErrCodeAtomSpawning,
		ErrCodeOwnershipNotReady:
		return true
	default:
		return false
	}
}

func (a *BaseRemote) terminateAsyncMessageCallback(name string, callback func(out proto.Message, err error), err error) {
	if callback == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			if p := a.rpcProcess(); p != nil && p.logging != nil {
				p.logging.pushFrameworkErrorLog("BaseRemote: AsyncMessagingByName terminal callback panicked. name=(%s),err=(%v),panic=(%v)", name, err, r)
			}
		}
	}()
	callback(nil, err)
}

func (a *BaseRemote) PushAsyncMessageCallback(callbackID, toID ID, name string, startupID, asyncID uint64, reply proto.Message, err error) {
	if asyncID == 0 {
		//a.cosmos.process.logging.pushFrameworkInfoLog("PushAsyncMessageCallback called with empty asyncID. from=(%v),to=(%v),name=(%s),reply=(%v),err=(%v)", callbackID, toID, name, reply, err)
		return
	}
	//a.cosmos.process.logging.PushLogging(callbackID.GetIDInfo(), LogLevel_Debug, fmt.Sprintf("Async Step 3: (%s)=>(%s) startupID=(%d) asyncID=(%d) message=(%s) args=(%v)", callbackID, toID, startupID, asyncID, name, reply))
	cli, ctx, cancel, cerr := a.getCli(atomosClientTimeout)
	if cerr != nil {
		// TODO: need retry?
		a.cosmos.process.logging.pushFrameworkErrorLog("PushAsyncMessageCallback getCli error. name=(%s),err=(%v),cliErr=(%v)", name, err, cerr)
		return
	}
	defer cancel()

	var anyReply *anypb.Any
	var er error
	if reply != nil {
		anyReply, er = anypb.New(reply)
		if er != nil {
			a.cosmos.process.logging.pushFrameworkErrorLog("PushAsyncMessageCallback marshal reply error. name=(%s),err=(%v),marshalErr=(%v)", name, err, er)
			return
		}
	}
	rsp, er := cli.AsyncOnMessageCallback(ctx, &CosmosRemoteAsyncOnMessageCallbackReq{
		ToId:       toID.GetIDInfo(),
		CallbackId: callbackID.GetIDInfo(),
		StartupId:  startupID,
		AsyncId:    asyncID,
		Message:    name,
		Args:       anyReply,
		Error:      asError(err),
		CallerId:   a.cosmos.process.local.GetIDInfo(),
	})
	if er != nil {
		a.cosmos.process.logging.pushFrameworkErrorLog("PushAsyncMessageCallback response error. name=(%s),err=(%v),respErr=(%v)", name, err, er)
		return
	}
	if rsp != nil && rsp.Error != nil {
		a.cosmos.process.logging.pushFrameworkErrorLog("PushAsyncMessageCallback response returned error. name=(%s),err=(%v),respErr=(%v)", name, err, rsp.Error)
	}
}

func (a *BaseRemote) Kill(callerID ID, ext ...ArgsForBaseAtomos) error {
	if p := a.rpcProcess(); p != nil {
		defer p.observeRPC("Kill", time.Now())
	}
	helper := createBaseAtomosHelper(BaseAtomosMailKill, ext)
	if helper.hasErrors() {
		return helper.getError()
	}

	cli, ctx, cancel, cerr := a.getCli(helper.timeout)
	if cerr != nil {
		return cerr.AddStack(nil)
	}
	defer cancel()

	rsp, er := cli.KillAtom(ctx, &CosmosRemoteKillAtomReq{
		CallerId:   callerID.GetIDInfo(),
		Id:         a.info,
		CosmosArgs: helper.getRemoteArg(),
	})
	if er != nil {
		return grpcErrorToError(er).AddStack(nil)
	}

	if rsp.Error != nil {
		return rsp.Error.AddStack(nil)
	}
	return nil
}
