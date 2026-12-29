package atomos

import (
	"context"

	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type lifecycleSpawnClaim struct {
	writeFence        uint64
	previousOperation string
	operation         *AtomOperationRecord
	owner             *AtomOwnershipRecord
	result            *AtomControlResult
	shard             *ShardOwnershipRecord
	retain            bool
}

func lifecycleOperationMatchesIdentity(operation *AtomOperationInfo, id *IDInfo) bool {
	if operation == nil || operation.Id == nil || id == nil {
		return false
	}
	return operation.Id.Element == id.Element && operation.Id.Atom == id.Atom &&
		operation.Id.Incarnation == id.Incarnation && operation.Id.StartupId == id.StartupId && operation.Id.Fence == id.Fence
}

func (m *lifecycleManager) persistedOperationResult(operationID, fingerprint string, kind AtomOperationKind, id *IDInfo) (*AtomControlResult, *Error) {
	op, _, err := m.loadOperation(operationID)
	if err != nil {
		return nil, err
	}
	if op.Operation == nil || op.Operation.OperationId != operationID || op.Operation.Fingerprint != fingerprint || op.Operation.Kind != kind || !lifecycleOperationMatchesIdentity(op.Operation, id) {
		return nil, lifecycleError(operationID, ErrCodeOperationConflict, "lifecycle: operation fingerprint/kind/identity conflict")
	}
	if op.Operation.State != AtomOperationState_AtomOperationStateRunning {
		if op.Result == nil || op.Result.OperationId != operationID || !lifecycleOperationMatchesIdentity(op.Operation, op.Result.Id) {
			return nil, lifecycleError(operationID, ErrCodeOperationConflict, "lifecycle: terminal operation result identity conflict")
		}
		return proto.Clone(op.Result).(*AtomControlResult), nil
	}
	return nil, lifecycleError(operationID, ErrCodeOperationOutcomeUnknown, "lifecycle: operation result is unknown")
}

func (m *lifecycleManager) persistedSpawnResult(operationID string, claim *lifecycleSpawnClaim) (*AtomControlResult, *Error) {
	result, err := m.persistedOperationResult(operationID, claim.operation.Operation.Fingerprint, claim.operation.Operation.Kind, claim.owner.Ownership.Id)
	if err != nil || result.Error != nil {
		return result, err
	}
	owner, ownerMod, loadErr := m.resolvedOwner(claim.owner.Ownership.Id.Element, claim.owner.Ownership.Id.Atom)
	if loadErr != nil {
		return nil, loadErr
	}
	if owner == nil || owner.OperationId != operationID || !proto.Equal(owner.GetOwnership().GetId(), result.Id) || owner.GetOwnership().GetState() != AtomLifecycleState_AtomLifecycleStateRunning {
		return nil, lifecycleError(operationID, ErrCodeStaleFence, "lifecycle: completed activation has been superseded")
	}
	m.cacheOwnerPut(m.ownerKey(claim.owner.Ownership.Id.Element, claim.owner.Ownership.Id.Atom), owner, ownerMod)
	return result, nil
}

func (m *lifecycleManager) persistedSpawnCompletion(operationID string, claim *lifecycleSpawnClaim) (*AtomControlResult, *Error) {
	result, err := m.persistedSpawnResult(operationID, claim)
	if err == nil && result != nil && result.Error != nil {
		switch CodeOf(result.Error) {
		case ErrCodeOwnershipLost, ErrCodeStaleFence:
			return nil, result.Error
		}
	}
	return result, err
}

func (m *lifecycleManager) recoverSpawnClaim(operationID, fingerprint string, kind AtomOperationKind) (*lifecycleSpawnClaim, *Error) {
	op, _, err := m.loadOperation(operationID)
	if err != nil {
		return nil, err
	}
	if op.Operation == nil || op.Operation.OperationId != operationID || op.Operation.Fingerprint != fingerprint || op.Operation.Kind != kind {
		return nil, lifecycleError(operationID, ErrCodeOperationConflict, "lifecycle: operation fingerprint/kind conflict")
	}
	if op.Operation.State != AtomOperationState_AtomOperationStateRunning {
		if op.Result == nil {
			return nil, lifecycleError(operationID, ErrCodeOperationOutcomeUnknown, "lifecycle: terminal operation has no result")
		}
		return &lifecycleSpawnClaim{result: proto.Clone(op.Result).(*AtomControlResult)}, nil
	}
	id := op.Operation.Id
	if id == nil {
		return nil, nil
	}
	owner, ownerMod, err := m.loadOwner(id.Element, id.Atom)
	if err != nil || owner == nil || owner.OperationId != operationID || owner.Ownership == nil ||
		owner.Ownership.State != AtomLifecycleState_AtomLifecycleStateSpawning || !lifecycleOperationMatchesIdentity(op.Operation, owner.Ownership.Id) ||
		!lifecycleSameIdentity(id, owner.Ownership) {
		return nil, err
	}
	leaseID, healthy := m.currentLease()
	if !healthy || owner.LeaseId != int64(leaseID) || id.Node != m.process.local.GetNodeName() || id.StartupId != m.process.startupID {
		return nil, nil
	}
	writeFence := id.Fence
	var shard *ShardOwnershipRecord
	if m.perShard() {
		var shardMod int64
		shard, shardMod, err = m.loadShardOwner(id.ShardId)
		if err != nil || shard == nil || shard.Fence != id.Fence || shard.LeaseId != int64(leaseID) || shard.Node != id.Node || shard.StartupId != id.StartupId {
			return nil, err
		}
		m.cacheShardPut(m.shardOwnerKey(id.ShardId), shard, shardMod)
		// A spawning owner and its persistence generation were committed
		// together. Never borrow a later activation's generation on retry.
		record, recordMod, readErr := m.loadRecord(id.Element, id.Atom)
		if readErr != nil {
			return nil, readErr
		}
		if record == nil || recordMod != ownerMod || record.NextFence <= id.Fence {
			return nil, lifecycleError(operationID, ErrCodeOwnershipLost, "lifecycle: persistence generation changed")
		}
		writeFence = record.NextFence - 1
	}
	result := op.Result
	if result == nil {
		result = &AtomControlResult{OperationId: operationID, Id: id, Ownership: owner.Ownership, Operation: op.Operation}
	}
	m.cacheOwnerPut(m.ownerKey(id.Element, id.Atom), owner, ownerMod)
	return &lifecycleSpawnClaim{writeFence: writeFence, operation: op, owner: owner, result: proto.Clone(result).(*AtomControlResult), shard: shard}, nil
}

func (m *lifecycleManager) claimSpawn(ctx context.Context, operationID, fingerprint string, kind AtomOperationKind, element, atom string, previous *IDInfo, takeover bool) (*lifecycleSpawnClaim, *Error) {
	if m.managed() && takeover {
		return nil, NewError(ErrCodeTakeoverRequired, "managed clusters require an approved shard move")
	}
	if !m.watchReady() {
		return nil, NewError(ErrCodeOwnershipNotReady, "lifecycle: owner watch has not caught up")
	}
	if result, exists, err := m.existingOperation(operationID, fingerprint, kind); err != nil {
		return nil, err
	} else if exists {
		if result.Operation != nil && result.Operation.State == AtomOperationState_AtomOperationStateRunning {
			claim, recoverErr := m.recoverSpawnClaim(operationID, fingerprint, kind)
			if recoverErr != nil {
				return nil, recoverErr
			}
			if claim != nil {
				return claim, nil
			}
			result, err = m.waitOperation(ctx, operationID, fingerprint, kind)
			if err != nil {
				return nil, err
			}
		}
		return &lifecycleSpawnClaim{result: result}, nil
	}
	leaseID, healthy := m.currentLease()
	if !healthy {
		return nil, lifecycleError(operationID, ErrCodeOwnershipNotReady, "lifecycle: cannot claim without a healthy process lease")
	}
	for attempt := 0; attempt < 32; attempt++ {
		record, recordMod, err := m.loadRecord(element, atom)
		if err != nil {
			return nil, err
		}
		readOwner := m.resolvedOwner
		if takeover {
			readOwner = m.loadOwner
		}
		owner, ownerMod, err := readOwner(element, atom)
		if err != nil {
			err.OperationId = operationID
			return nil, err
		}
		if !takeover && owner != nil && owner.Ownership != nil && owner.Ownership.State != AtomLifecycleState_AtomLifecycleStateHalted {
			code := lifecycleAtomStateErrorCode(owner.Ownership.State)
			if owner.Ownership.State == AtomLifecycleState_AtomLifecycleStateRunning {
				code = ErrCodeAtomAlreadyExists
			}
			return nil, lifecycleError(operationID, code, "lifecycle: atom %s::%s is %s", element, atom, owner.Ownership.State)
		}
		if takeover {
			if previous == nil || owner == nil || !lifecycleSameIdentity(previous, owner.Ownership) ||
				previous.Node != owner.Ownership.Id.Node || previous.InstanceId != owner.Ownership.Id.InstanceId || previous.ShardId != owner.Ownership.Id.ShardId {
				return nil, lifecycleError(operationID, ErrCodeStaleFence, "lifecycle: takeover previous_id does not match current owner")
			}
		}
		if takeover && (record == nil || record.NextFence <= previous.Fence) {
			return nil, lifecycleError(operationID, ErrCodeStaleFence, "lifecycle: missing or regressed takeover generation")
		}
		previousOperation := owner.GetOperationId()
		var checks []clientv3.Cmp
		var writes []EtcdOp
		shard, err := m.prepareShardClaim(element, atom, leaseID, previous, &checks, &writes)
		if err != nil {
			return nil, lifecycleError(operationID, CodeOf(err), "lifecycle: shard ownership: %s", err.Message)
		}
		fence := uint64(1)
		if shard != nil {
			fence = shard.Fence
		} else if record != nil && record.NextFence > 0 {
			fence = record.NextFence
		}
		incarnation, er := randomNonZeroUint64()
		if er != nil {
			return nil, lifecycleError(operationID, ErrCodeFrameworkInternalError, "lifecycle: random incarnation: %v", er)
		}
		if takeover && (fence <= previous.Fence || incarnation == previous.Incarnation) {
			return nil, lifecycleError(operationID, ErrCodeStaleFence, "lifecycle: invalid takeover generation")
		}
		atomID := &IDInfo{
			Type: IDType_Atom, Cosmos: m.process.local.runnable.config.Cosmos, Node: m.process.local.GetNodeName(),
			Element: element, Atom: atom, Incarnation: incarnation, StartupId: m.process.startupID, Fence: fence,
		}
		if shard != nil {
			atomID.ShardId = shard.ShardId
		}
		op := newOperationInfo(m.process.getClock().Now(), operationID, kind, fingerprint, atomID)
		ownership := &AtomOwnershipInfo{Id: atomID, Incarnation: incarnation, StartupId: m.process.startupID, Fence: fence, State: AtomLifecycleState_AtomLifecycleStateSpawning}
		owner = &AtomOwnershipRecord{Ownership: ownership, LeaseId: int64(leaseID), OperationId: operationID}
		if record == nil {
			record = &AtomLifecycleRecord{Element: element, Atom: atom}
		}
		// The routing fence is shared for the life of a shard. Persistence
		// needs a distinct, increasing token for every activation of this name.
		writeFence := max(fence, record.NextFence)
		// Reserve a representable successor before publishing any ownership.
		if writeFence == ^uint64(0) {
			return nil, lifecycleError(operationID, ErrCodeStaleFence, "lifecycle: actor generation exhausted")
		}
		record.NextFence = writeFence + 1
		operation := &AtomOperationRecord{Operation: op, Result: &AtomControlResult{OperationId: operationID, Id: atomID, Ownership: ownership, Operation: op}}
		recordBuf, err := lifecycleBytes(record)
		if err != nil {
			return nil, err
		}
		ownerBuf, err := lifecycleBytes(owner)
		if err != nil {
			return nil, err
		}
		opBuf, err := lifecycleBytes(operation)
		if err != nil {
			return nil, err
		}

		recordKey, ownerKey, opKey := m.recordKey(element, atom), m.ownerKey(element, atom), m.operationKey(operationID)
		checks = append(checks,
			clientv3.Compare(clientv3.ModRevision(recordKey), "=", recordMod),
			clientv3.Compare(clientv3.ModRevision(ownerKey), "=", ownerMod),
			clientv3.Compare(clientv3.Version(opKey), "=", 0),
		)
		writes = append(writes,
			EtcdOpPut(recordKey, recordBuf, 0),
			EtcdOpPut(ownerKey, ownerBuf, leaseID),
			EtcdOpPut(opKey, opBuf, 0),
		)
		if m.managed() {
			if e := m.guardPlacement(ctx, atomID, writeFence, &checks, &writes); e != nil {
				return nil, e
			}
		}
		rsp, er := m.process.cluster.etcdClient.Txn(ctx).If(checks...).Then(writes...).Commit()
		if er != nil {
			claim, recoverErr := m.recoverSpawnClaim(operationID, fingerprint, kind)
			if recoverErr != nil {
				if CodeOf(recoverErr) == ErrCodeOperationNotFound {
					return nil, lifecycleError(operationID, ErrCodeOperationOutcomeUnknown, "lifecycle: claim result is unknown: %v", er)
				}
				return nil, recoverErr
			}
			if claim == nil {
				return nil, lifecycleError(operationID, ErrCodeOperationOutcomeUnknown, "lifecycle: claim result is unknown: %v", er)
			}
			claim.previousOperation = previousOperation
			return claim, nil
		}
		if rsp.Succeeded {
			if shard != nil {
				m.cacheShardPut(m.shardOwnerKey(shard.ShardId), shard, rsp.Header.Revision)
			}
			m.cacheOwnerPut(ownerKey, owner, rsp.Header.Revision)
			return &lifecycleSpawnClaim{writeFence: writeFence, previousOperation: previousOperation, operation: operation, owner: owner, result: operation.Result, shard: shard}, nil
		}
		if result, exists, err := m.existingOperation(operationID, fingerprint, kind); err != nil {
			return nil, err
		} else if exists {
			if result.Operation != nil && result.Operation.State == AtomOperationState_AtomOperationStateRunning {
				claim, recoverErr := m.recoverSpawnClaim(operationID, fingerprint, kind)
				if recoverErr != nil {
					return nil, recoverErr
				}
				if claim != nil {
					return claim, nil
				}
			}
			result, err = m.waitOperation(ctx, operationID, fingerprint, kind)
			return &lifecycleSpawnClaim{result: result}, err
		}
	}
	return nil, lifecycleError(operationID, ErrCodeOperationContended, "lifecycle: claim contention")
}

func (m *lifecycleManager) finishSpawn(operationID string, claim *lifecycleSpawnClaim, businessErr *Error) (*AtomControlResult, *Error) {
	opRecord, opMod, err := m.loadOperation(operationID)
	if err != nil {
		return nil, err
	}
	if opRecord.Operation != nil && opRecord.Operation.State != AtomOperationState_AtomOperationStateRunning {
		return m.persistedSpawnCompletion(operationID, claim)
	}
	owner, ownerMod, err := m.loadOwner(claim.owner.Ownership.Id.Element, claim.owner.Ownership.Id.Atom)
	if err != nil {
		return nil, err
	}
	if owner == nil || !lifecycleSameIdentity(claim.owner.Ownership.Id, owner.Ownership) || owner.OperationId != operationID {
		return nil, lifecycleError(operationID, ErrCodeOwnershipLost, "lifecycle: spawn completion lost ownership")
	}
	owner.Ownership.Id.InstanceId = claim.owner.Ownership.Id.InstanceId
	opRecord.Operation.Id.InstanceId = claim.owner.Ownership.Id.InstanceId
	if opRecord.Result != nil && opRecord.Result.Id != nil {
		opRecord.Result.Id.InstanceId = claim.owner.Ownership.Id.InstanceId
	}
	result := proto.Clone(claim.result).(*AtomControlResult)
	result.Operation = opRecord.Operation
	result.Ownership = proto.Clone(owner.Ownership).(*AtomOwnershipInfo)
	result.Error = businessErr
	opRecord.Operation.State = AtomOperationState_AtomOperationStateSucceeded
	opRecord.Operation.FinishTime = timestamppb.New(m.process.getClock().Now())
	opRecord.Operation.Error = businessErr
	opRecord.Operation.RetainUntilUnixNano = lifecycleRetention(m.process.getClock().Now(), false, claim.retain)
	if businessErr != nil {
		opRecord.Operation.State = AtomOperationState_AtomOperationStateFailed
	}
	opRecord.Result = result
	result.Operation = opRecord.Operation

	opBuf, err := lifecycleBytes(opRecord)
	if err != nil {
		return nil, err
	}
	ownerKey := m.ownerKey(owner.Ownership.Id.Element, owner.Ownership.Id.Atom)
	leaseID, healthy := m.currentLease()
	if !healthy || leaseID != clientv3.LeaseID(owner.LeaseId) {
		return nil, lifecycleError(operationID, ErrCodeOwnershipLost, "lifecycle: lease changed before spawn completion")
	}
	_, shardMod, guardErr := m.shardWriteGuard(claim.owner.Ownership.Id)
	if guardErr != nil {
		return nil, lifecycleError(operationID, CodeOf(guardErr), "lifecycle: spawn shard guard: %s", guardErr.Message)
	}
	comparisons := []clientv3.Cmp{
		clientv3.Compare(clientv3.ModRevision(m.operationKey(operationID)), "=", opMod),
		clientv3.Compare(clientv3.ModRevision(ownerKey), "=", ownerMod),
	}
	if m.perShard() {
		comparisons = append(comparisons, clientv3.Compare(clientv3.ModRevision(m.shardOwnerKey(claim.owner.Ownership.Id.ShardId)), "=", shardMod))
	}
	var updates []EtcdOp
	if m.managed() {
		id := owner.Ownership.Id
		updates = []EtcdOp{m.bump(), EtcdOpDelete(m.actorKey(id.Element, id.Atom))}
		if businessErr == nil {
			updates[1] = m.entryOp(id, "running", claim.writeFence)
		}
	}
	txn := m.process.cluster.etcdClient.Txn(context.Background()).If(comparisons...)
	if businessErr == nil {
		owner.Ownership.State = AtomLifecycleState_AtomLifecycleStateRunning
		result.Ownership = proto.Clone(owner.Ownership).(*AtomOwnershipInfo)
		opRecord.Result.Ownership = result.Ownership
		opBuf, err = lifecycleBytes(opRecord)
		if err != nil {
			return nil, err
		}
		ownerBuf, encodeErr := lifecycleBytes(owner)
		if encodeErr != nil {
			return nil, encodeErr
		}
		txn = txn.Then(append(updates, EtcdOpPut(m.operationKey(operationID), opBuf, 0), EtcdOpPut(ownerKey, ownerBuf, leaseID))...)
	} else {
		txn = txn.Then(append(updates, EtcdOpPut(m.operationKey(operationID), opBuf, 0), EtcdOpDelete(ownerKey))...)
	}
	rsp, er := txn.Commit()
	if er != nil {
		return m.persistedSpawnCompletion(operationID, claim)
	}
	if !rsp.Succeeded {
		if result, resultErr := m.persistedSpawnCompletion(operationID, claim); resultErr == nil {
			return result, nil
		}
		return nil, lifecycleError(operationID, ErrCodeOwnershipLost, "lifecycle: spawn completion CAS failed")
	}
	if businessErr == nil {
		m.cacheOwnerPut(ownerKey, owner, rsp.Header.Revision)
	} else {
		m.cacheOwnerDelete(ownerKey, rsp.Header.Revision)
	}
	return result, nil
}

func (m *lifecycleManager) spawn(ctx context.Context, callerID ID, element, atom string, arg proto.Message, operationID, fingerprint string, retain bool, args ...ArgsForBaseAtomos) (*AtomControlResult, *Error) {
	if err := m.requireUsable(); err != nil {
		return nil, err
	}
	if err := m.process.beginAtomSpawn(); err != nil {
		return &AtomControlResult{OperationId: operationID, Error: err}, nil
	}
	defer m.process.endAtomSpawn()
	if operationID == "" {
		var er error
		operationID, er = NewOperationID()
		if er != nil {
			return nil, NewErrorf(ErrCodeFrameworkInternalError, "lifecycle: operation ID: %v", er)
		}
	}
	if fingerprint == "" {
		var buf []byte
		if arg != nil {
			buf = lifecycleMessageBytes(arg)
		}
		fingerprint = lifecycleFingerprint(AtomOperationKind_AtomOperationKindSpawn, element, atom, buf, nil)
	}
	unlock := m.lockOperation(operationID)
	defer unlock()
	claim, err := m.claimSpawn(ctx, operationID, fingerprint, AtomOperationKind_AtomOperationKindSpawn, element, atom, nil, false)
	if err != nil {
		return &AtomControlResult{OperationId: operationID, Error: err}, nil
	}
	if claim.operation == nil {
		return m.replayActivation(claim.result)
	}
	claim.retain = retain
	if callerID == nil {
		callerID = m.process.local
	}
	elem, localErr := m.process.local.getLocalElement(element)
	if localErr != nil {
		localErr.OperationId = operationID
		return m.finishSpawn(operationID, claim, localErr)
	}
	beforeReady := func(actualID *IDInfo) *Error {
		claim.owner.Ownership.Id.InstanceId = actualID.InstanceId
		claim.operation.Operation.Id.InstanceId = actualID.InstanceId
		claim.result.Id.InstanceId = actualID.InstanceId
		result, finishErr := m.finishSpawn(operationID, claim, nil)
		if finishErr != nil {
			return finishErr
		}
		claim.result = result
		return nil
	}
	marker := &argBaseAtomosLifecycle{identity: claim.owner.Ownership.Id, writeFence: claim.writeFence, beforeReady: beforeReady}
	spawnArgs := append(append([]ArgsForBaseAtomos{}, args...), marker)
	atomID, _, spawnErr := elem.SpawnAtom(callerID, atom, arg, nil, spawnArgs...)
	if spawnErr != nil {
		businessErr := asError(spawnErr)
		businessErr.OperationId = operationID
		result, finishErr := m.finishSpawn(operationID, claim, businessErr)
		if finishErr != nil {
			return nil, finishErr
		}
		return result, nil
	}
	if claim.result == nil || claim.result.Operation == nil || claim.result.Operation.State != AtomOperationState_AtomOperationStateSucceeded {
		return nil, lifecycleError(operationID, ErrCodeOperationOutcomeUnknown, "lifecycle: local spawn returned without a completed operation")
	}
	claim.result.Id = atomID.GetIDInfo()
	return claim.result, nil
}

func (m *lifecycleManager) recoverHaltClaim(operationID, fingerprint string, id *IDInfo) (*AtomOwnershipRecord, *AtomControlResult, *Error) {
	op, _, err := m.loadOperation(operationID)
	if err != nil {
		return nil, nil, err
	}
	if op.Operation == nil || op.Operation.OperationId != operationID || op.Operation.Fingerprint != fingerprint || op.Operation.Kind != AtomOperationKind_AtomOperationKindHalt || !lifecycleOperationMatchesIdentity(op.Operation, id) {
		return nil, nil, lifecycleError(operationID, ErrCodeOperationConflict, "lifecycle: operation fingerprint/kind/identity conflict")
	}
	if op.Operation.State != AtomOperationState_AtomOperationStateRunning {
		if op.Result == nil {
			return nil, nil, lifecycleError(operationID, ErrCodeOperationOutcomeUnknown, "lifecycle: terminal operation has no result")
		}
		return nil, proto.Clone(op.Result).(*AtomControlResult), nil
	}
	owner, _, err := m.loadOwner(id.Element, id.Atom)
	if err != nil || owner == nil || owner.OperationId != operationID || owner.Ownership == nil ||
		owner.Ownership.State != AtomLifecycleState_AtomLifecycleStateStopping || !lifecycleSameIdentity(id, owner.Ownership) {
		return nil, nil, err
	}
	leaseID, healthy := m.currentLease()
	if !healthy || owner.LeaseId != int64(leaseID) || id.Node != m.process.local.GetNodeName() || id.StartupId != m.process.startupID {
		return nil, nil, nil
	}
	if m.perShard() {
		shard, _, shardErr := m.loadShardOwner(id.ShardId)
		if shardErr != nil || shard == nil || shard.Fence != id.Fence || shard.LeaseId != int64(leaseID) || shard.Node != id.Node || shard.StartupId != id.StartupId {
			return nil, nil, shardErr
		}
	}
	return owner, nil, nil
}

func (m *lifecycleManager) executeHalt(callerID ID, id *IDInfo, operationID string, claim *AtomOwnershipRecord, retain bool, args ...ArgsForBaseAtomos) (*AtomControlResult, *Error) {
	elem, err := m.process.local.getLocalElement(id.Element)
	if err != nil {
		return nil, err
	}
	atom, err := elem.getAtomFromRemote(id.Atom, id.InstanceId)
	if err != nil {
		return m.finishHalt(operationID, claim, err, retain, false)
	}
	if callerID == nil {
		callerID = m.process.local
	}
	killArgs := append([]ArgsForBaseAtomos{}, args...)
	if !createBaseAtomosHelper(BaseAtomosMailKill, args).waitKilled {
		killArgs = append(killArgs, ArgBaseAtomosWaitKilled())
	}
	type completion struct {
		result *AtomControlResult
		err    *Error
	}
	done := make(chan completion, 1)
	killArgs = append(killArgs, &argBaseAtomosLifecycle{
		identity: id, internal: true,
		afterHalt: func(stopErr *Error) {
			result, finishErr := m.finishHalt(operationID, claim, cloneError(stopErr), retain, false)
			done <- completion{result, finishErr}
		},
	})
	killErr := asError(atom.atomos.PushKillMail(callerID, killArgs...))
	select {
	case finished := <-done:
		return finished.result, finished.err
	default:
		// No reply yet. A handling timeout leaves completion to the mailbox.
		if CodeOf(killErr) == ErrCodeAtomosPushTimeoutHandling {
			return nil, killErr
		}
		// A rejected timeout removed the kill from the queue. Restore the
		// running owner rather than deleting an atom that is still live.
		return m.finishHalt(operationID, claim, killErr, retain, CodeOf(killErr) == ErrCodeAtomosPushTimeoutReject || CodeOf(killErr) == ErrCodeIDFirstSyncCallDeadlock || CodeOf(killErr) == ErrCodeFrameworkIncorrectUsage)
	}
}

func (m *lifecycleManager) halt(ctx context.Context, callerID ID, id *IDInfo, operationID, fingerprint string, retain bool, args ...ArgsForBaseAtomos) (*AtomControlResult, *Error) {
	if err := m.requireUsable(); err != nil {
		return nil, err
	}
	if id == nil {
		return nil, NewError(ErrCodeCosmosRemoteRequestInvalid, "lifecycle: halt missing ID")
	}
	if helper := createBaseAtomosHelper(BaseAtomosMailKill, args); helper.hasErrors() {
		return nil, helper.getError()
	}
	if operationID == "" {
		var er error
		operationID, er = NewOperationID()
		if er != nil {
			return nil, NewErrorf(ErrCodeFrameworkInternalError, "lifecycle: operation ID: %v", er)
		}
	}
	if fingerprint == "" {
		fingerprint = lifecycleFingerprint(AtomOperationKind_AtomOperationKindHalt, id.Element, id.Atom, nil, id)
	}
	unlock := m.lockOperation(operationID)
	defer unlock()
	if result, exists, err := m.existingOperation(operationID, fingerprint, AtomOperationKind_AtomOperationKindHalt); err != nil {
		return nil, err
	} else if exists {
		if result.Operation != nil && result.Operation.State == AtomOperationState_AtomOperationStateRunning {
			claim, recovered, recoverErr := m.recoverHaltClaim(operationID, fingerprint, id)
			if recoverErr != nil {
				return nil, recoverErr
			}
			if recovered != nil {
				return recovered, nil
			}
			if claim != nil {
				return m.executeHalt(callerID, id, operationID, claim, retain, args...)
			}
			return m.waitOperation(ctx, operationID, fingerprint, AtomOperationKind_AtomOperationKindHalt)
		}
		return result, nil
	}
	if m.process.executing() != nil {
		preflight, err := m.process.beginDependency(id, id.InstanceId, "halt", "Kill")
		if err != nil {
			return nil, err
		}
		preflight.end()
	}
	owner, _, loadErr := m.loadOwner(id.Element, id.Atom)
	if loadErr != nil {
		return nil, loadErr
	}
	if owner != nil && lifecycleSameIdentity(id, owner.Ownership) && owner.Ownership.State == AtomLifecycleState_AtomLifecycleStateStopping && owner.OperationId != operationID {
		return m.joinStoppingHalt(ctx, operationID, fingerprint, retain, owner)
	}
	if err := m.authorize(id); err != nil {
		return &AtomControlResult{OperationId: operationID, Id: id, Error: err}, nil
	}
	_, shardMod, guardErr := m.shardWriteGuard(id)
	if guardErr != nil {
		return &AtomControlResult{OperationId: operationID, Id: id, Error: guardErr}, nil
	}

	var claim *AtomOwnershipRecord
	for attempt := 0; attempt < 16; attempt++ {
		owner, ownerMod, err := m.loadOwner(id.Element, id.Atom)
		if err != nil {
			return nil, err
		}
		if owner == nil || !lifecycleSameIdentity(id, owner.Ownership) {
			return &AtomControlResult{OperationId: operationID, Id: id, Error: lifecycleError(operationID, ErrCodeStaleFence, "lifecycle: halt stale identity")}, nil
		}
		if owner.Ownership.State == AtomLifecycleState_AtomLifecycleStateStopping && owner.OperationId != operationID {
			return m.joinStoppingHalt(ctx, operationID, fingerprint, retain, owner)
		}
		if owner.Ownership.Id.InstanceId != id.InstanceId {
			return nil, lifecycleError(operationID, ErrCodeAtomInstanceMismatch, "lifecycle: halt instance mismatch")
		}
		// Do not stop the mailbox if its persistent counter cannot be trusted.
		record, recordMod, readErr := m.loadRecord(id.Element, id.Atom)
		if readErr != nil {
			return nil, readErr
		}
		if record == nil || record.NextFence <= id.Fence {
			return nil, lifecycleError(operationID, ErrCodeStorageDataCorrupted, "lifecycle: missing or regressed halt generation")
		}
		op := newOperationInfo(m.process.getClock().Now(), operationID, AtomOperationKind_AtomOperationKindHalt, fingerprint, id)
		ownership := proto.Clone(owner.Ownership).(*AtomOwnershipInfo)
		ownership.State = AtomLifecycleState_AtomLifecycleStateStopping
		operation := &AtomOperationRecord{Operation: op, Result: &AtomControlResult{OperationId: operationID, Id: id, Ownership: ownership, Operation: op}}
		newOwner := &AtomOwnershipRecord{Ownership: ownership, LeaseId: owner.LeaseId, OperationId: operationID}
		ownerBuf, err := lifecycleBytes(newOwner)
		if err != nil {
			return nil, err
		}
		opBuf, err := lifecycleBytes(operation)
		if err != nil {
			return nil, err
		}
		comparisons := []clientv3.Cmp{
			sameMod(m.recordKey(id.Element, id.Atom), recordMod),
			clientv3.Compare(clientv3.ModRevision(m.ownerKey(id.Element, id.Atom)), "=", ownerMod),
			clientv3.Compare(clientv3.Version(m.operationKey(operationID)), "=", 0),
		}
		if m.perShard() {
			comparisons = append(comparisons, clientv3.Compare(clientv3.ModRevision(m.shardOwnerKey(id.ShardId)), "=", shardMod))
		}
		var updates []EtcdOp
		if m.managed() {
			if _, paused := m.agent.paused.Load(id.Incarnation); paused {
				return nil, NewError(ErrCodeOwnershipNotReady, "shard moving")
			}
			comparisons = append(comparisons, sameMod(m.lockKey(id.ShardId), 0))
			updates = []EtcdOp{m.bump(), m.entryOp(id, "stopping", 0)}
		}
		ctxTxn, cancel := etcdContext()
		rsp, er := m.process.cluster.etcdClient.Txn(ctxTxn).If(comparisons...).Then(append(updates,
			EtcdOpPut(m.ownerKey(id.Element, id.Atom), ownerBuf, clientv3.LeaseID(owner.LeaseId)),
			EtcdOpPut(m.operationKey(operationID), opBuf, 0))...).Commit()
		cancel()
		if er != nil {
			recoveredClaim, result, recoverErr := m.recoverHaltClaim(operationID, fingerprint, id)
			if recoverErr != nil {
				if CodeOf(recoverErr) == ErrCodeOperationNotFound {
					return nil, lifecycleError(operationID, ErrCodeOperationOutcomeUnknown, "lifecycle: halt claim result is unknown: %v", er)
				}
				return nil, recoverErr
			}
			if result != nil {
				return result, nil
			}
			if recoveredClaim == nil {
				return nil, lifecycleError(operationID, ErrCodeOperationOutcomeUnknown, "lifecycle: halt claim result is unknown: %v", er)
			}
			return m.executeHalt(callerID, id, operationID, recoveredClaim, retain, args...)
		}
		if rsp.Succeeded {
			m.cacheOwnerPut(m.ownerKey(id.Element, id.Atom), newOwner, rsp.Header.Revision)
			claim = newOwner
			break
		}
		if _, exists, err := m.existingOperation(operationID, fingerprint, AtomOperationKind_AtomOperationKindHalt); err == nil && exists {
			recoveredClaim, result, recoverErr := m.recoverHaltClaim(operationID, fingerprint, id)
			if recoverErr != nil {
				return nil, recoverErr
			}
			if result != nil {
				return result, nil
			}
			if recoveredClaim != nil {
				return m.executeHalt(callerID, id, operationID, recoveredClaim, retain, args...)
			}
			return m.waitOperation(ctx, operationID, fingerprint, AtomOperationKind_AtomOperationKindHalt)
		}
	}
	if claim == nil {
		return nil, lifecycleError(operationID, ErrCodeOperationContended, "lifecycle: halt claim contention")
	}
	return m.executeHalt(callerID, id, operationID, claim, retain, args...)
}

func (m *lifecycleManager) joinStoppingHalt(ctx context.Context, operationID, fingerprint string, retain bool, owner *AtomOwnershipRecord) (*AtomControlResult, *Error) {
	if owner.OperationId == operationID {
		return nil, lifecycleError(operationID, ErrCodeOperationConflict, "lifecycle: cannot join its own halt operation")
	}
	joined, _, err := m.loadOperation(owner.OperationId)
	if err != nil {
		return nil, err
	}
	joinedResult, err := m.waitOperation(ctx, owner.OperationId, joined.Operation.Fingerprint, joined.Operation.Kind)
	if err != nil {
		return nil, err
	}
	now := timestamppb.New(m.process.getClock().Now())
	op := &AtomOperationInfo{
		OperationId: operationID, Kind: AtomOperationKind_AtomOperationKindHalt,
		State: joinedResult.Operation.State, Id: owner.Ownership.Id, Fingerprint: fingerprint,
		StartTime: now, FinishTime: now, Error: joinedResult.Error,
		RetainUntilUnixNano: lifecycleRetention(m.process.getClock().Now(), false, retain),
	}
	result := proto.Clone(joinedResult).(*AtomControlResult)
	result.OperationId = operationID
	result.Operation = op
	record := &AtomOperationRecord{Operation: op, Result: result}
	buf, encodeErr := lifecycleBytes(record)
	if encodeErr != nil {
		return nil, encodeErr
	}
	ctxTxn, cancel := etcdContext()
	rsp, er := m.process.cluster.etcdClient.Txn(ctxTxn).If(clientv3.Compare(clientv3.Version(m.operationKey(operationID)), "=", 0)).Then(EtcdOpPut(m.operationKey(operationID), buf, 0)).Commit()
	cancel()
	if er != nil {
		return nil, asError(er)
	}
	if !rsp.Succeeded {
		return m.waitOperation(ctx, operationID, fingerprint, AtomOperationKind_AtomOperationKindHalt)
	}
	return result, nil
}

func (m *lifecycleManager) finishHalt(operationID string, owner *AtomOwnershipRecord, businessErr *Error, retain, rejected bool) (*AtomControlResult, *Error) {
	id := owner.Ownership.Id
	op, opMod, err := m.loadOperation(operationID)
	if err != nil {
		return nil, err
	}
	if op.Operation != nil && op.Operation.State != AtomOperationState_AtomOperationStateRunning {
		return m.persistedOperationResult(operationID, op.Operation.Fingerprint, op.Operation.Kind, id)
	}
	currentOwner, ownerMod, err := m.loadOwner(id.Element, id.Atom)
	if err != nil {
		return nil, err
	}
	if currentOwner == nil || currentOwner.OperationId != operationID || !lifecycleSameIdentity(id, currentOwner.Ownership) {
		return nil, lifecycleError(operationID, ErrCodeOwnershipLost, "lifecycle: halt completion lost ownership")
	}
	leaseID, healthy := m.currentLease()
	if !healthy || leaseID != clientv3.LeaseID(currentOwner.LeaseId) {
		return nil, lifecycleError(operationID, ErrCodeOwnershipLost, "lifecycle: lease changed before halt completion")
	}
	_, shardMod, guardErr := m.shardWriteGuard(id)
	if guardErr != nil {
		return nil, lifecycleError(operationID, CodeOf(guardErr), "lifecycle: halt shard guard: %s", guardErr.Message)
	}
	ownerKey := m.ownerKey(id.Element, id.Atom)
	ownerWrite := EtcdOpDelete(ownerKey)
	if rejected {
		currentOwner.Ownership.State = AtomLifecycleState_AtomLifecycleStateRunning
		buf, encodeErr := lifecycleBytes(currentOwner)
		if encodeErr != nil {
			return nil, encodeErr
		}
		ownerWrite = EtcdOpPut(ownerKey, buf, leaseID)
	}
	result := &AtomControlResult{OperationId: operationID, Id: id, Ownership: currentOwner.Ownership, Operation: op.Operation, Error: businessErr}
	op.Operation.State = AtomOperationState_AtomOperationStateSucceeded
	op.Operation.Error = businessErr
	op.Operation.FinishTime = timestamppb.New(m.process.getClock().Now())
	op.Operation.RetainUntilUnixNano = lifecycleRetention(m.process.getClock().Now(), false, retain)
	if businessErr != nil {
		op.Operation.State = AtomOperationState_AtomOperationStateFailed
	}
	op.Result = result
	op.Result.Operation = op.Operation
	opBuf, err := lifecycleBytes(op)
	if err != nil {
		return nil, err
	}
	record, recordMod, err := m.loadRecord(id.Element, id.Atom)
	if err != nil {
		return nil, err
	}
	if record == nil || record.NextFence <= id.Fence {
		// A routing fence alone cannot reconstruct an actor's persistence token.
		return nil, lifecycleError(operationID, ErrCodeStorageDataCorrupted, "lifecycle: missing or regressed halt generation")
	}
	if businessErr == nil {
		record.Terminal = AtomLifecycleState_AtomLifecycleStateHalted
		record.TerminalId = id
	}
	recordBuf, err := lifecycleBytes(record)
	if err != nil {
		return nil, err
	}
	comparisons := []clientv3.Cmp{
		clientv3.Compare(clientv3.ModRevision(m.operationKey(operationID)), "=", opMod),
		clientv3.Compare(clientv3.ModRevision(m.ownerKey(id.Element, id.Atom)), "=", ownerMod),
		clientv3.Compare(clientv3.ModRevision(m.recordKey(id.Element, id.Atom)), "=", recordMod),
	}
	if m.perShard() {
		comparisons = append(comparisons, clientv3.Compare(clientv3.ModRevision(m.shardOwnerKey(id.ShardId)), "=", shardMod))
	}
	ctx, cancel := etcdContext()
	updates := []EtcdOp{EtcdOpPut(m.operationKey(operationID), opBuf, 0), EtcdOpPut(m.recordKey(id.Element, id.Atom), recordBuf, 0), ownerWrite}
	if m.managed() {
		change := EtcdOpDelete(m.actorKey(id.Element, id.Atom))
		if rejected {
			change = m.entryOp(id, "running", record.NextFence-1)
		}
		updates = append(updates, m.bump(), change)
	}
	rsp, er := m.process.cluster.etcdClient.Txn(ctx).If(comparisons...).Then(updates...).Commit()
	cancel()
	if er != nil {
		return m.persistedOperationResult(operationID, op.Operation.Fingerprint, op.Operation.Kind, id)
	}
	if !rsp.Succeeded {
		if persisted, resultErr := m.persistedOperationResult(operationID, op.Operation.Fingerprint, op.Operation.Kind, id); resultErr == nil {
			return persisted, nil
		}
		return nil, lifecycleError(operationID, ErrCodeOwnershipLost, "lifecycle: halt completion CAS failed")
	}
	if rejected {
		m.cacheOwnerPut(ownerKey, currentOwner, rsp.Header.Revision)
	} else {
		m.cacheOwnerDelete(ownerKey, rsp.Header.Revision)
	}
	return result, nil
}

func (m *lifecycleManager) supersedeOperation(operationID, takeoverID string) {
	op, mod, err := m.loadOperation(operationID)
	if err != nil || op.Operation.State != AtomOperationState_AtomOperationStateRunning {
		return
	}
	op.Operation.State = AtomOperationState_AtomOperationStateFailed
	op.Operation.FinishTime = timestamppb.New(m.process.getClock().Now())
	op.Operation.Error = lifecycleError(operationID, ErrCodeOwnershipLost, "lifecycle: operation superseded by takeover %s", takeoverID)
	op.Operation.RetainUntilUnixNano = lifecycleRetention(m.process.getClock().Now(), false, false)
	if op.Result == nil {
		op.Result = &AtomControlResult{OperationId: operationID, Id: op.Operation.Id}
	}
	op.Result.Error = op.Operation.Error
	op.Result.Operation = op.Operation
	buf, err := lifecycleBytes(op)
	if err != nil {
		return
	}
	ctx, cancel := etcdContext()
	_, _ = m.process.cluster.etcdClient.Txn(ctx).If(clientv3.Compare(clientv3.ModRevision(m.operationKey(operationID)), "=", mod)).Then(EtcdOpPut(m.operationKey(operationID), buf, 0)).Commit()
	cancel()
}

func (m *lifecycleManager) takeover(ctx context.Context, callerID ID, id, previous *IDInfo, arg proto.Message, operationID, fingerprint string, retain bool, args ...ArgsForBaseAtomos) (*AtomControlResult, *Error) {
	if err := m.requireUsable(); err != nil {
		return nil, err
	}
	if err := m.process.beginAtomSpawn(); err != nil {
		return &AtomControlResult{OperationId: operationID, Error: err}, nil
	}
	defer m.process.endAtomSpawn()
	if previous == nil {
		return nil, NewError(ErrCodeCosmosRemoteRequestInvalid, "lifecycle: takeover previous_id is required")
	}
	if operationID == "" {
		var er error
		operationID, er = NewOperationID()
		if er != nil {
			return nil, NewErrorf(ErrCodeFrameworkInternalError, "lifecycle: operation ID: %v", er)
		}
	}
	var buf []byte
	if arg != nil {
		buf = lifecycleMessageBytes(arg)
	}
	if fingerprint == "" {
		fingerprint = lifecycleFingerprint(AtomOperationKind_AtomOperationKindTakeover, id.Element, id.Atom, buf, previous)
	}
	unlock := m.lockOperation(operationID)
	defer unlock()
	// claimSpawn resolves replays and conflicts before comparing previous
	// and atomically reserves the new generation before any local shutdown.
	claim, err := m.claimSpawn(ctx, operationID, fingerprint, AtomOperationKind_AtomOperationKindTakeover, id.Element, id.Atom, previous, true)
	if err != nil {
		return &AtomControlResult{OperationId: operationID, Error: err}, nil
	}
	if claim.operation == nil {
		return m.replayActivation(claim.result)
	}
	claim.retain = retain
	if claim.previousOperation != "" {
		m.supersedeOperation(claim.previousOperation, operationID)
	}
	if callerID == nil {
		callerID = m.process.local
	}
	elem, localErr := m.process.local.getLocalElement(id.Element)
	if localErr != nil {
		localErr.OperationId = operationID
		return m.finishSpawn(operationID, claim, localErr)
	}
	if previous.Node == m.process.local.GetNodeName() && previous.StartupId == m.process.startupID {
		// Recovery may find that the previous mailbox has already stopped.
		elem.lock.RLock()
		old := elem.atoms[id.Atom]
		elem.lock.RUnlock()
		if old != nil && old.atomos.isNotHalt() {
			if old.atomos.instanceID != previous.InstanceId {
				return m.finishSpawn(operationID, claim, lifecycleError(operationID, ErrCodeAtomInstanceMismatch, "lifecycle: takeover instance changed"))
			}
			if haltErr := old.atomos.PushKillMail(callerID, ArgBaseAtomosWaitKilled(), &argBaseAtomosLifecycle{identity: previous, internal: true}); haltErr != nil {
				return m.finishSpawn(operationID, claim, asError(haltErr))
			}
		}
	}
	beforeReady := func(actualID *IDInfo) *Error {
		claim.owner.Ownership.Id.InstanceId = actualID.InstanceId
		claim.operation.Operation.Id.InstanceId = actualID.InstanceId
		claim.result.Id.InstanceId = actualID.InstanceId
		result, finishErr := m.finishSpawn(operationID, claim, nil)
		if finishErr == nil {
			claim.result = result
		}
		return finishErr
	}
	marker := &argBaseAtomosLifecycle{identity: claim.owner.Ownership.Id, writeFence: claim.writeFence, beforeReady: beforeReady}
	atom, _, spawnErr := elem.SpawnAtom(callerID, id.Atom, arg, nil, append(args, marker)...)
	if spawnErr != nil {
		businessErr := asError(spawnErr)
		businessErr.OperationId = operationID
		return m.finishSpawn(operationID, claim, businessErr)
	}
	claim.result.Id = atom.GetIDInfo()
	return claim.result, nil
}
