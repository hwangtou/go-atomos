package atomos

import (
	"context"
	"reflect"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
)

// AtomosRemoteService is the remote service of Atomos.
// It is used to communicate with the remote Atomos.
type atomosRemoteService struct {
	process *CosmosProcess
}

var (
	atomosClientTimeout = 5 * time.Second
)

// Management-plane RPC: errors stay body-embedded only (no gRPC status
// mapping); management tooling prefers an always-OK transport. See §8 of
// docs/DESIGN_V3_API.md.
func (a *atomosRemoteService) TryKilling(ctx context.Context, req *CosmosRemoteTryKillingReq) (*CosmosRemoteTryKillingRsp, error) {
	defer func() {
		Recover(a.process.local)
	}()
	rsp := &CosmosRemoteTryKillingRsp{}
	if err := a.process.stopFromOtherNode(); err != nil {
		rsp.Error = err.AddStack(a.process.local)
		return rsp, nil
	}
	go func() {
		<-ctx.Done()
		a.process.stopFromOtherNodeAfterResponse()
	}()
	return rsp, nil
}

// DrainNode handles a remote drain request: enter Draining state, stop
// accepting new atoms, and exit once existing atoms finish (or deadline hits).
// Management-plane RPC: body-embedded errors only (see TryKilling).
func (a *atomosRemoteService) DrainNode(ctx context.Context, req *CosmosRemoteDrainNodeReq) (*CosmosRemoteDrainNodeRsp, error) {
	defer func() {
		Recover(a.process.local)
	}()
	rsp := &CosmosRemoteDrainNodeRsp{}
	deadline := time.Duration(0)
	if req.GetDeadlineSec() > 0 {
		deadline = time.Duration(req.GetDeadlineSec()) * time.Second
	}
	if err := a.process.Drain(deadline); err != nil {
		rsp.Error = asError(err).AddStack(a.process.local)
		return rsp, nil
	}
	return rsp, nil
}

func (a *atomosRemoteService) GetAtomID(ctx context.Context, req *CosmosRemoteGetAtomIDReq) (*CosmosRemoteGetAtomIDRsp, error) {
	// Call-class RPC: double-write the error (see atomos_grpc_status.go).
	return callRspWithStatus(a.getAtomID(ctx, req))
}

func (a *atomosRemoteService) getAtomID(ctx context.Context, req *CosmosRemoteGetAtomIDReq) (*CosmosRemoteGetAtomIDRsp, error) {
	defer func() {
		Recover(a.process.local)
	}()
	rsp := &CosmosRemoteGetAtomIDRsp{}
	if a.process.lifecycle != nil {
		lookup, err := a.process.lifecycle.lookupContext(ctx, req.Element, req.Atom)
		if err != nil {
			rsp.Error = err
			return rsp, nil
		}
		switch lookup.State {
		case AtomLifecycleState_AtomLifecycleStateRunning:
			if lookup.Id.Node != a.process.local.GetNodeName() {
				rsp.Error = NewError(ErrCodeOwnershipLost, "CosmosRemote: GetAtomID reached non-owner")
			} else {
				rsp.Id = lookup.Id
			}
		case AtomLifecycleState_AtomLifecycleStateAbsent:
			elem, elemErr := a.process.local.getLocalElement(req.Element)
			if elemErr != nil {
				rsp.Error = elemErr
				return rsp, nil
			}
			if persistence, ok := elem.elemImpl.Developer.(AutoData); !ok || persistence == nil {
				rsp.Error = NewError(ErrCodeAtomNotExists, "CosmosRemote: atom not exists")
				return rsp, nil
			}
			controlled, _ := a.SpawnAtomControlled(ctx, &CosmosRemoteSpawnAtomControlledReq{CallerId: a.process.local.GetIDInfo(), Element: req.Element, Atom: req.Atom})
			rsp.Error = controlled.Error
			if controlled.Result != nil {
				rsp.Id = controlled.Result.Id
				rsp.Error = controlled.Result.Error
			}
		default:
			rsp.Error = NewErrorf(lifecycleAtomStateErrorCode(lookup.State), "CosmosRemote: atom lifecycle is %s", lookup.State)
		}
		return rsp, nil
	}
	// Get element.
	elem, ierr := a.process.local.getLocalElement(req.Element)
	if ierr != nil {
		rsp.Error = ierr.AddStack(a.process.local)
		return rsp, nil
	}
	// Get atom.
	atom, _, err := elem.GetAtomID(req.Atom, nil, WithCallContext(ctx))
	//a.process.logging.PushLogging(elem.GetIDInfo(), LogLevel_Debug, fmt.Sprintf("GetAtomID: element=(%s) atom=(%s) atom=(%v) err=(%v)", req.Element, req.Atom, atom, err))
	if err != nil {
		rsp.Error = asError(err).AddStack(a.process.local)
		return rsp, nil
	}

	rsp.Id = atom.GetIDInfo()
	return rsp, nil
}

func (a *atomosRemoteService) GetIDState(ctx context.Context, req *CosmosRemoteGetIDStateReq) (*CosmosRemoteGetIDStateRsp, error) {
	// Call-class RPC: double-write the error (see atomos_grpc_status.go).
	return callRspWithStatus(a.getIDState(ctx, req))
}

func (a *atomosRemoteService) getIDState(ctx context.Context, req *CosmosRemoteGetIDStateReq) (*CosmosRemoteGetIDStateRsp, error) {
	defer func() {
		Recover(a.process.local)
	}()
	rsp := &CosmosRemoteGetIDStateRsp{}
	if req == nil || req.Id == nil {
		rsp.Error = NewError(ErrCodeCosmosRemoteRequestInvalid, "CosmosRemote: GetIDState missing ID").AddStack(nil)
		return rsp, nil
	}
	elem, err := a.process.local.getLocalElement(req.Id.Element)
	if err != nil {
		rsp.Error = err.AddStack(a.process.local)
		return rsp, nil
	}
	switch req.Id.Type {
	case IDType_Atom:
		atom, err := elem.getAtomFromRemote(req.Id.Atom, req.Id.InstanceId)
		if err != nil {
			rsp.Error = err.AddStack(a.process.local)
			return rsp, nil
		}
		rsp.State = int32(atom.State())
	case IDType_Element:
		rsp.State = int32(elem.State())
	default:
		rsp.Error = NewErrorf(ErrCodeCosmosRemoteRequestInvalid, "CosmosRemote: GetIDState invalid id type. id=(%s)", req.Id.Info()).AddStack(nil)
	}
	return rsp, nil
}

func (a *atomosRemoteService) GetIDIdleTime(ctx context.Context, req *CosmosRemoteGetIDIdleTimeReq) (*CosmosRemoteGetIDIdleTimeRsp, error) {
	// Call-class RPC: double-write the error (see atomos_grpc_status.go).
	return callRspWithStatus(a.getIDIdleTime(ctx, req))
}

func (a *atomosRemoteService) getIDIdleTime(ctx context.Context, req *CosmosRemoteGetIDIdleTimeReq) (*CosmosRemoteGetIDIdleTimeRsp, error) {
	defer func() {
		Recover(a.process.local)
	}()
	rsp := &CosmosRemoteGetIDIdleTimeRsp{}
	if req == nil || req.Id == nil {
		rsp.Error = NewError(ErrCodeCosmosRemoteRequestInvalid, "CosmosRemote: GetIDIdleTime missing ID").AddStack(nil)
		return rsp, nil
	}
	elem, err := a.process.local.getLocalElement(req.Id.Element)
	if err != nil {
		rsp.Error = err.AddStack(a.process.local)
		return rsp, nil
	}
	switch req.Id.Type {
	case IDType_Atom:
		atom, err := elem.getAtomFromRemote(req.Id.Atom, req.Id.InstanceId)
		if err != nil {
			rsp.IdleTime = 0
		} else {
			rsp.IdleTime = int64(atom.IdleTime())
		}
	case IDType_Element:
		rsp.IdleTime = int64(elem.IdleTime())
	default:
		rsp.Error = NewErrorf(ErrCodeCosmosRemoteRequestInvalid, "CosmosRemote: GetIDIdleTime invalid id type. id=(%s)", req.Id.Info()).AddStack(nil)
	}
	return rsp, nil
}

// Management-plane RPC: body-embedded errors only (see TryKilling).
func (a *atomosRemoteService) GetElementInfo(ctx context.Context, req *CosmosRemoteGetElementInfoReq) (*CosmosRemoteGetElementInfoRsp, error) {
	defer func() {
		Recover(a.process.local)
	}()
	elem, err := a.process.local.getLocalElement(req.Element)
	if err != nil {
		return nil, err.AddStack(a.process.local)
	}
	return &CosmosRemoteGetElementInfoRsp{
		AtomsNum:       uint64(elem.GetAtomsNum()),
		ActiveAtomsNum: uint64(elem.GetActiveAtomsNum()),
	}, nil
}

func (a *atomosRemoteService) SpawnAtom(ctx context.Context, req *CosmosRemoteSpawnAtomReq) (*CosmosRemoteSpawnAtomRsp, error) {
	// Call-class RPC: double-write the error (see atomos_grpc_status.go).
	return callRspWithStatus(a.spawnAtom(ctx, req))
}

func (a *atomosRemoteService) spawnAtom(ctx context.Context, req *CosmosRemoteSpawnAtomReq) (*CosmosRemoteSpawnAtomRsp, error) {
	defer func() {
		Recover(a.process.local)
	}()
	rsp := &CosmosRemoteSpawnAtomRsp{}
	if a.process.lifecycle != nil {
		controlled, _ := a.SpawnAtomControlled(ctx, &CosmosRemoteSpawnAtomControlledReq{
			CallerId: req.CallerId, Element: req.Element, Atom: req.Atom, Args: req.Args, CosmosArgs: req.CosmosArgs,
		})
		rsp.Error = controlled.Error
		if controlled.Result != nil {
			rsp.Id = controlled.Result.Id
			rsp.Error = controlled.Result.Error
		}
		return rsp, nil
	}
	callerID := a.getRemoteInTargetProcessIDFromIDInfo(req.CallerId, 0, 0)
	if callerID == nil || reflect.ValueOf(callerID).IsNil() {
		rsp.Error = NewErrorf(ErrCodeCosmosRemoteRequestInvalid, "CosmosRemote: SpawnAtom invalid callerID. callerID=(%v)", req.CallerId).AddStack(nil)
		return rsp, nil
	}

	elem, err := a.process.local.getLocalElement(req.Element)
	if err != nil {
		rsp.Error = err.AddStack(a.process.local)
		return rsp, nil
	}

	var in proto.Message
	var er error
	// Unmarshal args.
	if req.Args != nil {
		in, er = anypb.UnmarshalNew(req.Args, proto.UnmarshalOptions{})
		if er != nil {
			rsp.Error = NewErrorf(ErrCodeCosmosRemoteRequestInvalid, "CosmosRemote: SpawnAtom unmarshal args failed. err=(%v)", er).AddStack(nil)
			return rsp, nil
		}
	}

	atom, _, serr := elem.SpawnAtom(callerID, req.Atom, in, nil, createExtForCosmosArgs(req.CosmosArgs)...)
	if atom != nil {
		rsp.Id = atom.GetIDInfo()
	}
	if serr != nil {
		rsp.Error = asError(serr).AddStack(a.process.local)
	}

	return rsp, nil
}

// SyncMessagingByName sync messaging by name.
// CallerID is the caller id.
// CallerContext is the caller context.
// To is the target id.
// Args is the args.
// Rsp is the rsp.
// Error is the error.
func (a *atomosRemoteService) SyncMessagingByName(ctx context.Context, req *CosmosRemoteSyncMessagingByNameReq) (*CosmosRemoteSyncMessagingByNameRsp, error) {
	rsp, err := a.syncMessagingByName(ctx, req)
	// gRPC discards response messages on non-OK status. Preserve the public
	// (partial reply, error) contract through the body for this exceptional case.
	if rsp != nil && rsp.Reply != nil && rsp.Error != nil {
		return rsp, nil
	}
	return callRspWithStatus(rsp, err)
}

func (a *atomosRemoteService) syncMessagingByName(ctx context.Context, req *CosmosRemoteSyncMessagingByNameReq) (*CosmosRemoteSyncMessagingByNameRsp, error) {
	defer func() { Recover(a.process.local) }()

	rsp := &CosmosRemoteSyncMessagingByNameRsp{}
	if req == nil || req.To == nil {
		rsp.Error = NewError(ErrCodeCosmosRemoteRequestInvalid, "CosmosRemote: SyncMessagingByName missing target ID").AddStack(nil)
		return rsp, nil
	}
	a.process.local.Log().Debug("atomosRemoteService: SyncMessagingByName target=(%s) message=(%q)", req.To.Info(), req.Message)
	if fenceErr := a.process.lifecycle.authorize(req.To); fenceErr != nil {
		rsp.Error = fenceErr
		return rsp, nil
	}

	// A chain entry closes a cycle only while that target is still blocked in
	// an outgoing sync call. Entries left by a timed-out upstream are stale and
	// must not reject a fresh callback.
	token := incomingWait(ctx)
	if len(req.CosmosArgs.GetWaitChain()) > 128 {
		rsp.Error = NewError(ErrCodeCosmosRemoteRequestInvalid, "oversize wait chain")
		return rsp, nil
	}
	if token != "" {
		for _, link := range req.CosmosArgs.GetWaitChain() {
			if link != syncChainLink(req.To) {
				continue
			}
			if path := a.process.probeCycle(ctx, req.To, token); path != "" {
				rsp.Error = a.process.crossCycle(req.CallerId, req.To, req.Message, path)
				return rsp, nil
			}
			break
		}
	}
	if token == "" && len(req.CosmosArgs.GetWaitChain()) > 0 {
		to := req.To.Info()
		targetLink := syncChainLink(req.To)
		for _, link := range req.CosmosArgs.GetWaitChain() {
			if link == targetLink && a.process.isSyncWaiting(req.To) {
				chainStr := strings.Join(req.CosmosArgs.GetWaitChain(), "→") + "→" + to + " (cycle)"
				rsp.Error = NewErrorf(ErrCodeIDFirstSyncCallDeadlock,
					"CosmosRemote: Sync call deadlock (cross-node cycle). target=(%s) name=(%s) chain=%s",
					to, req.Message, chainStr).AddStack(a.process.local)
				a.process.onDeadlockEvent(&DeadlockEvent{
					Kind: DeadlockEventCycle, Caller: req.CallerId.Info(), Target: to,
					Name: req.Message, Chain: chainStr, Err: errOrNil(rsp.Error),
				})
				return rsp, nil
			}
		}
	}

	switch req.To.Type {
	case IDType_Atom, IDType_Element:
		// Caller id.
		callerID := a.getRemoteInTargetProcessIDFromIDInfo(req.CallerId, 0, 0)
		if callerID == nil || reflect.ValueOf(callerID).IsNil() {
			rsp.Error = NewErrorf(ErrCodeCosmosRemoteRequestInvalid, "CosmosRemote: SpawnAtom invalid callerID. callerID=(%v)", req.CallerId).AddStack(nil)
			return rsp, nil
		}

		var in proto.Message
		var er error
		// Unmarshal args.
		if req.Args != nil {
			in, er = anypb.UnmarshalNew(req.Args, proto.UnmarshalOptions{})
			if er != nil {
				rsp.Error = NewErrorf(ErrCodeCosmosRemoteRequestInvalid, "CosmosRemote: SyncMessagingByName unmarshal args failed. err=(%v)", er).AddStack(nil)
				return rsp, nil
			}
		}

		var id SelfID
		// Get element.
		elem, err := a.process.local.getLocalElement(req.To.Element)
		if err != nil {
			rsp.Error = err.AddStack(a.process.local)
			return rsp, nil
		}
		switch req.To.Type {
		case IDType_Atom:
			if req.To.StartupId != 0 && req.To.StartupId != a.process.startupID {
				rsp.Error = NewError(ErrCodeAtomInstanceMismatch, "actor belongs to a previous process")
				return rsp, nil
			}
			atom, err := elem.getAtomFromRemote(req.To.Atom, req.To.InstanceId)
			if err != nil {
				rsp.Error = err.AddStack(a.process.local)
				return rsp, nil
			}
			id = atom
		case IDType_Element:
			id = elem
		default:
			rsp.Error = NewErrorf(ErrCodeCosmosRemoteRequestInvalid, "CosmosRemote: SyncMessagingByName invalid ToID type. to=(%v)", req.To).AddStack(nil)
			return rsp, nil
		}

		// Sync messaging.
		ext := createExtForCosmosArgs(req.CosmosArgs)
		if token != "" && len(req.CosmosArgs.GetWaitChain()) > 0 {
			ext[len(ext)-1] = argBaseAtomosWaitChain{chain: req.CosmosArgs.WaitChain, incoming: token}
		}
		ext = incomingCall(ctx, ext)
		out, serr := id.SyncMessagingByName(callerID, req.Message, in, ext...)
		if out != nil {
			rsp.Reply, _ = anypb.New(out)
		}
		if serr != nil {
			rsp.Error = asError(serr).AddStack(a.process.local)
		}
		return rsp, nil
	default:
		rsp.Error = NewErrorf(ErrCodeCosmosRemoteRequestInvalid, "CosmosRemote: SyncMessagingByName invalid ToID type. to=(%v)", req.To).AddStack(nil)
		return rsp, nil
	}
}

func (a *atomosRemoteService) AsyncMessagingByName(ctx context.Context, req *CosmosRemoteAsyncMessagingByNameReq) (*CosmosRemoteAsyncMessagingByNameRsp, error) {
	// Call-class RPC: double-write the error (see atomos_grpc_status.go).
	return callRspWithStatus(a.asyncMessagingByName(ctx, req))
}

func (a *atomosRemoteService) asyncMessagingByName(ctx context.Context, req *CosmosRemoteAsyncMessagingByNameReq) (*CosmosRemoteAsyncMessagingByNameRsp, error) {
	defer func() { Recover(a.process.local) }()

	rsp := &CosmosRemoteAsyncMessagingByNameRsp{}
	if req == nil || req.ToId == nil {
		rsp.Error = NewError(ErrCodeCosmosRemoteRequestInvalid, "CosmosRemote: AsyncMessagingByName missing target ID").AddStack(nil)
		return rsp, nil
	}
	a.process.local.Log().Debug("atomosRemoteService: AsyncMessagingByName target=(%s) message=(%q)", req.ToId.Info(), req.Message)
	if fenceErr := a.process.lifecycle.authorize(req.ToId); fenceErr != nil {
		rsp.Error = fenceErr
		return rsp, nil
	}

	switch req.ToId.Type {
	case IDType_Atom, IDType_Element:
	default:
		rsp.Error = NewErrorf(ErrCodeCosmosRemoteRequestInvalid, "CosmosRemote: AsyncMessagingByName invalid ToID type. to=(%v)", req.ToId).AddStack(nil)
		return rsp, nil
	}
	// Caller id.
	callerID := a.getRemoteInTargetProcessIDFromIDInfo(req.CallerId, req.StartupId, req.AsyncId)
	if caller, ok := callerID.(*atomRemoteInTargetProcess); ok && req.AsyncId != 0 && req.CallerId.Fence != 0 {
		if req.StartupId != req.CallerId.StartupId || caller.remote.validPinnedConn() == nil {
			rsp.Error = NewError(ErrCodeOwnershipLost, "AsyncMessagingByName: caller startup is unavailable")
			return rsp, nil
		}
	}
	if callerID == nil || reflect.ValueOf(callerID).IsNil() {
		rsp.Error = NewErrorf(ErrCodeCosmosRemoteRequestInvalid, "CosmosRemote: SpawnAtom invalid callerID. callerID=(%v)", req.CallerId).AddStack(nil)
		return rsp, nil
	}

	var in proto.Message
	var er error
	// Unmarshal args.
	if req.Args != nil {
		in, er = anypb.UnmarshalNew(req.Args, proto.UnmarshalOptions{})
		if er != nil {
			rsp.Error = NewErrorf(ErrCodeCosmosRemoteRequestInvalid, "CosmosRemote: AsyncMessagingByName unmarshal args failed. err=(%v)", er).AddStack(nil)
			return rsp, nil
		}
	}

	var id SelfID
	// Get element.
	elem, err := a.process.local.getLocalElement(req.ToId.Element)
	if err != nil {
		rsp.Error = err.AddStack(a.process.local)
		return rsp, nil
	}
	switch req.ToId.Type {
	case IDType_Atom:
		if req.ToId.StartupId != 0 && req.ToId.StartupId != a.process.startupID {
			rsp.Error = NewError(ErrCodeAtomInstanceMismatch, "actor belongs to a previous process")
			return rsp, nil
		}
		atom, err := elem.getAtomFromRemote(req.ToId.Atom, req.ToId.InstanceId)
		if err != nil {
			rsp.Error = err.AddStack(a.process.local)
			return rsp, nil
		}
		id = atom
	case IDType_Element:
		id = elem
	default:
		rsp.Error = NewErrorf(ErrCodeCosmosRemoteRequestInvalid, "CosmosRemote: AsyncMessagingByName invalid ToID type. to=(%v)", req.ToId).AddStack(nil)
		return rsp, nil
	}

	// Async messaging.
	var callback func(message proto.Message, err error)
	if req.AsyncId != 0 {
		callback = func(message proto.Message, err error) {
			a.process.logging.PushLogging(callerID.GetIDInfo(), LogLevel_CoreFatal, "Should not execute callback of async messaging because async id is not 0. This should never happen.")
		}
	}

	//a.process.logging.PushLogging(callerID.GetIDInfo(), LogLevel_Debug, fmt.Sprintf("Async Step 2: (%s)=>(%s) startupID=(%d) asyncID=(%d) message=(%s) args=(%v)", callerID, id, req.StartupId, req.AsyncId, req.Message, in))
	ext := createExtForCosmosArgs(req.CosmosArgs)
	if req.MessageId != "" {
		ext = append(ext, ArgBaseAtomosRetryable(req.MessageId))
	}
	ext = incomingCall(ctx, ext)
	if err := id.AsyncMessagingByName(callerID, req.Message, in, callback, ext...); err != nil {
		rsp.Error = asError(err).AddStack(a.process.local)
		return rsp, nil
	}
	return rsp, nil
}

// AsyncOnMessageCallback is the callback for async messaging.
// CallbackId is the callback id, which is local.
// ToId is the target id, which is remote.
// Management-plane RPC: body-embedded errors only (see TryKilling).
func (a *atomosRemoteService) AsyncOnMessageCallback(ctx context.Context, req *CosmosRemoteAsyncOnMessageCallbackReq) (*CosmosRemoteAsyncOnMessageCallbackRsp, error) {
	defer func() { Recover(a.process.local) }()
	rsp := &CosmosRemoteAsyncOnMessageCallbackRsp{}
	fail := func(message string) (*CosmosRemoteAsyncOnMessageCallbackRsp, error) {
		a.log().coreError("atomosRemoteService: %s", message)
		rsp.Error = NewError(ErrCodeCosmosRemoteRequestInvalid, message).AddStack(nil)
		return rsp, nil
	}
	if req == nil {
		return fail("atomosRemoteService: AsyncOnMessageCallback missing request")
	}
	if req.CallbackId == nil {
		return fail("atomosRemoteService: AsyncOnMessageCallback no callback id")
	}
	if req.ToId == nil {
		return fail("atomosRemoteService: AsyncOnMessageCallback no to id")
	}
	if req.StartupId != a.process.startupID {
		return fail("atomosRemoteService: AsyncOnMessageCallback invalid startup id")
	}

	callbackID := a.getLocalIDFromIDInfo(req.CallbackId)
	if callbackID == nil || reflect.ValueOf(callbackID).IsNil() {
		return fail("atomosRemoteService: AsyncOnMessageCallback invalid callback id")
	}
	toID := a.getRemoteInTargetProcessIDFromIDInfo(req.ToId, req.StartupId, req.AsyncId)
	if toID == nil || reflect.ValueOf(toID).IsNil() {
		return fail("atomosRemoteService: AsyncOnMessageCallback invalid to id")
	}

	var in proto.Message
	var er error
	if req.Args != nil {
		in, er = anypb.UnmarshalNew(req.Args, proto.UnmarshalOptions{})
		if er != nil {
			rsp.Error = NewErrorf(ErrCodeCosmosRemoteRequestInvalid, "CosmosRemote: AsyncOnMessageCallback unmarshal args failed. err=(%v)", er).AddStack(nil)
			return rsp, nil
		}
	}
	callbackIDInternal, err := asIDInternal(callbackID)
	if err != nil {
		rsp.Error = err.AddStack(nil)
		return rsp, nil
	}
	callbackIDInternal.asyncCallback(toID, req.Message, req.StartupId, req.AsyncId, in, errOrNil(req.Error))
	return rsp, nil
}

func (a *atomosRemoteService) KillAtom(ctx context.Context, req *CosmosRemoteKillAtomReq) (*CosmosRemoteKillAtomRsp, error) {
	// Call-class RPC: double-write the error (see atomos_grpc_status.go).
	return callRspWithStatus(a.killAtom(ctx, req))
}

func (a *atomosRemoteService) killAtom(ctx context.Context, req *CosmosRemoteKillAtomReq) (*CosmosRemoteKillAtomRsp, error) {
	defer func() { Recover(a.process.local) }()
	rsp := &CosmosRemoteKillAtomRsp{}
	if req == nil || req.Id == nil {
		rsp.Error = NewError(ErrCodeCosmosRemoteRequestInvalid, "CosmosRemote: KillAtom missing atom ID").AddStack(nil)
		return rsp, nil
	}
	if a.process.lifecycle != nil {
		controlled, _ := a.HaltAtomControlled(ctx, &CosmosRemoteHaltAtomControlledReq{CallerId: req.CallerId, Id: req.Id, CosmosArgs: req.CosmosArgs})
		rsp.Error = controlled.Error
		if controlled.Result != nil {
			rsp.Error = controlled.Result.Error
		}
		return rsp, nil
	}

	// Get element.
	elem, err := a.process.local.getLocalElement(req.Id.Element)
	if err != nil {
		rsp.Error = err.AddStack(a.process.local)
		return rsp, nil
	}
	// Caller id.
	callerID := a.getRemoteInTargetProcessIDFromIDInfo(req.CallerId, 0, 0)
	if callerID == nil || reflect.ValueOf(callerID).IsNil() {
		rsp.Error = NewErrorf(ErrCodeCosmosRemoteRequestInvalid, "CosmosRemote: SpawnAtom invalid callerID. callerID=(%v)", req.CallerId).AddStack(nil)
		return rsp, nil
	}

	cosmosArgs := createExtForCosmosArgs(req.CosmosArgs)

	// Resolve only the exact live instance held by the remote caller. Never
	// auto-respawn or kill a replacement with the same atom name.
	atom, gerr := elem.getAtomFromRemote(req.Id.Atom, req.Id.InstanceId)
	if gerr != nil {
		rsp.Error = gerr.AddStack(a.process.local)
		return rsp, nil
	}
	// Kill atom.
	if kerr := atom.Kill(callerID, cosmosArgs...); kerr != nil {
		rsp.Error = asError(kerr).AddStack(a.process.local)
	}
	return rsp, nil
}

// Management-plane RPC: body-embedded errors only (see TryKilling).
func (a *atomosRemoteService) ElementBroadcast(ctx context.Context, req *CosmosRemoteElementBroadcastReq) (*CosmosRemoteElementBroadcastRsp, error) {
	defer func() {
		Recover(a.process.local)
	}()
	rsp := &CosmosRemoteElementBroadcastRsp{}

	callerID := a.getRemoteInTargetProcessIDFromIDInfo(req.CallerId, 0, 0)
	if callerID == nil || reflect.ValueOf(callerID).IsNil() {
		rsp.Error = NewErrorf(ErrCodeCosmosRemoteRequestInvalid, "CosmosRemote: SpawnAtom invalid callerID. callerID=(%v)", req.CallerId).AddStack(nil)
		return rsp, nil
	}
	err := a.process.local.ElementBroadcast(callerID, req.Key, req.ContentType, req.ContentBuffer)
	if err != nil {
		rsp.Error = asError(err).AddStack(a.process.local)
	}
	return rsp, nil
}

func (a *atomosRemoteService) mustEmbedUnimplementedAtomosRemoteServiceServer() {}

func (a *atomosRemoteService) getRemoteInTargetProcessIDFromIDInfo(idInfo *IDInfo, startupID, asyncID uint64) ID {
	if idInfo == nil {
		return nil
	}

	// Cosmos
	cosmosNode := a.process.local.GetCosmosNode(idInfo.Node)
	if cosmosNode == nil {
		return nil
	}
	if idInfo.Type == IDType_Cosmos {
		return newCosmosRemoteInTargetProcess(cosmosNode, startupID, asyncID)
	}

	if idInfo.Type != IDType_Element && idInfo.Type != IDType_Atom {
		return nil
	}

	// Element
	elem, err := cosmosNode.getElement(idInfo.Element)
	if err != nil {
		if CodeOf(err) != ErrCodeElementNotFound {
			return nil
		}
		// An incoming caller is only a return-route reference; its interface
		// need not exist locally during a mixed-version deployment.
		elem = newElementRemoteFromSource(cosmosNode, &IDInfo{
			Type:    IDType_Element,
			Cosmos:  idInfo.Cosmos,
			Node:    idInfo.Node,
			Element: idInfo.Element,
		}, nil, "")
	}
	if idInfo.Type == IDType_Element {
		return newElementRemoteInTargetProcess(elem.ElementRemote, startupID, asyncID)
	}

	// Atom
	return newAtomRemoteInTargetProcess(elem.ElementRemote, idInfo, startupID, asyncID)
}

func (a *atomosRemoteService) getLocalIDFromIDInfo(idInfo *IDInfo) ID {
	if idInfo == nil || idInfo.Node != a.process.local.GetIDInfo().Node {
		return nil
	}
	if idInfo.Type == IDType_Cosmos {
		return a.process.local
	}

	// Element
	elem, err := a.process.local.getLocalElement(idInfo.Element)
	if err != nil {
		return nil
	}
	if idInfo.Type == IDType_Element {
		return elem
	}

	// Atom
	if idInfo.Type != IDType_Atom {
		return nil
	}
	atom, err := elem.getAtomFromRemote(idInfo.Atom, idInfo.InstanceId)
	if err != nil {
		return nil
	}
	return atom
}

func (a *atomosRemoteService) log() loggingInternal {
	return a.process.local.coreLog()
}
