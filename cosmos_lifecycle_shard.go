package atomos

import (
	"context"

	"hash/fnv"
	"strconv"

	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/protobuf/proto"
)

type lifecycleShardSnapshot struct {
	record      *ShardOwnershipRecord
	modRevision int64
}

func (m *lifecycleManager) perShard() bool {
	return m != nil && m.process.lifecycleMode == LifecycleModePerShardStrict
}

func (m *lifecycleManager) shardID(element, atom string) uint32 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(element))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(atom))
	return uint32(h.Sum64() % uint64(m.process.lifecycleShardCount))
}

func (m *lifecycleManager) shardKey(shardID uint32, suffix string) string {
	return "/cosmos/" + lifecycleEscape(m.process.local.runnable.config.Cosmos) + "/lifecycle/shard/" + strconv.FormatUint(uint64(shardID), 10) + suffix
}
func (m *lifecycleManager) shardRecordKey(shardID uint32) string {
	return m.shardKey(shardID, "/record")
}
func (m *lifecycleManager) shardOwnerKey(shardID uint32) string {
	return m.shardKey(shardID, "/owner")
}

func (m *lifecycleManager) loadShardRecord(shardID uint32) (*ShardLifecycleRecord, int64, *Error) {
	record := &ShardLifecycleRecord{}
	mod, ok, err := lifecycleGet(m.process.cluster.etcdClient, m.shardRecordKey(shardID), record)
	if err != nil || !ok {
		return nil, mod, err
	}
	if record.ShardId != shardID || record.NextFence < 2 {
		return nil, mod, NewError(ErrCodeStorageDataCorrupted, "lifecycle: invalid shard generation record")
	}
	return record, mod, nil
}

func (m *lifecycleManager) loadShardOwner(shardID uint32) (*ShardOwnershipRecord, int64, *Error) {
	m.controlReads.Add(1)
	owner := &ShardOwnershipRecord{}
	mod, ok, err := lifecycleGet(m.process.cluster.etcdClient, m.shardOwnerKey(shardID), owner)
	if err != nil || !ok {
		return nil, mod, err
	}
	return owner, mod, nil
}

func (m *lifecycleManager) cacheShardPut(key string, record *ShardOwnershipRecord, modRevision int64) {
	if m == nil || record == nil || modRevision <= 0 {
		return
	}
	m.shardMu.Lock()
	defer m.shardMu.Unlock()
	if current, ok := m.shards[key]; ok && current.modRevision >= modRevision {
		return
	}
	m.shards[key] = lifecycleShardSnapshot{record: proto.Clone(record).(*ShardOwnershipRecord), modRevision: modRevision}
}

func (m *lifecycleManager) cacheShardDelete(key string, modRevision int64) {
	if m == nil || modRevision <= 0 {
		return
	}
	m.shardMu.Lock()
	defer m.shardMu.Unlock()
	if current, ok := m.shards[key]; ok && current.modRevision >= modRevision {
		return
	}
	m.shards[key] = lifecycleShardSnapshot{modRevision: modRevision}
}

func (m *lifecycleManager) cachedShard(shardID uint32) *ShardOwnershipRecord {
	m.shardMu.RLock()
	snapshot := m.shards[m.shardOwnerKey(shardID)]
	m.shardMu.RUnlock()
	return snapshot.record
}

// Stage the shard transition in the same transaction as the atom and
// operation. A losing contender must never fence the rest of the shard.
func (m *lifecycleManager) prepareShardClaim(element, atom string, leaseID clientv3.LeaseID, previous *IDInfo, checks *[]clientv3.Cmp, writes *[]EtcdOp) (*ShardOwnershipRecord, *Error) {
	if !m.perShard() {
		return nil, nil
	}
	shardID := m.shardID(element, atom)
	owner, ownerMod, err := m.loadShardOwner(shardID)
	if err != nil {
		return nil, err
	}
	ownerKey := m.shardOwnerKey(shardID)
	*checks = append(*checks, clientv3.Compare(clientv3.ModRevision(ownerKey), "=", ownerMod))
	if owner != nil {
		if owner.Node == m.process.local.GetNodeName() && owner.StartupId == m.process.startupID && owner.LeaseId == int64(leaseID) {
			// A same-owner takeover cannot raise the shared fence without
			// invalidating unrelated atoms. Require an explicit halt/spawn.
			if previous != nil && owner.Fence <= previous.Fence {
				return nil, NewError(ErrCodeStaleFence, "lifecycle: already own this shard generation, halt and spawn instead")
			}
			m.cacheShardPut(ownerKey, owner, ownerMod)
			return owner, nil
		}
		if previous == nil {
			return nil, NewErrorf(ErrCodeTakeoverRequired, "lifecycle: shard %d is owned by node %s", shardID, owner.Node)
		}
		if previous.Fence != owner.Fence || previous.StartupId != owner.StartupId || previous.Node != owner.Node {
			return nil, NewError(ErrCodeStaleFence, "lifecycle: shard ownership changed before takeover")
		}
	}
	record, recordMod, err := m.loadShardRecord(shardID)
	if err != nil {
		return nil, err
	}
	fence := uint64(1)
	if record == nil {
		if owner != nil || previous != nil {
			return nil, NewError(ErrCodeStorageDataCorrupted, "lifecycle: missing shard generation record")
		}
		record = &ShardLifecycleRecord{ShardId: shardID}
	} else {
		fence = record.NextFence
		if fence == ^uint64(0) || fence <= owner.GetFence() || fence <= previous.GetFence() {
			return nil, NewError(ErrCodeStaleFence, "lifecycle: exhausted or regressed shard generation")
		}
	}
	record.NextFence = fence + 1
	newOwner := &ShardOwnershipRecord{ShardId: shardID, Fence: fence, StartupId: m.process.startupID, Node: m.process.local.GetNodeName(), LeaseId: int64(leaseID)}
	recordBuf, err := lifecycleBytes(record)
	if err != nil {
		return nil, err
	}
	ownerBuf, err := lifecycleBytes(newOwner)
	if err != nil {
		return nil, err
	}
	recordKey := m.shardRecordKey(shardID)
	*checks = append(*checks, clientv3.Compare(clientv3.ModRevision(recordKey), "=", recordMod))
	*writes = append(*writes, EtcdOpPut(recordKey, recordBuf, 0), EtcdOpPut(ownerKey, ownerBuf, leaseID))
	return newOwner, nil
}

func (m *lifecycleManager) shardWriteGuard(id *IDInfo) (*ShardOwnershipRecord, int64, *Error) {
	if !m.perShard() {
		return nil, 0, nil
	}
	owner, mod, err := m.loadShardOwner(id.ShardId)
	if err != nil {
		return nil, 0, err
	}
	leaseID, healthy := m.currentLease()
	if owner == nil || !healthy || owner.Fence != id.Fence || owner.LeaseId != int64(leaseID) || owner.Node != m.process.local.GetNodeName() || owner.StartupId != id.StartupId {
		return nil, 0, NewErrorf(ErrCodeOwnershipLost, "lifecycle: shard %d ownership changed", id.ShardId)
	}
	return owner, mod, nil
}

// resolvedOwner reads both keys in one linearizable transaction. The old ID is
// retained only as a precondition for explicit recovery. It is never routable.
func (m *lifecycleManager) resolvedOwner(element, atom string) (*AtomOwnershipRecord, int64, *Error) {
	return m.resolvedOwnerContext(context.Background(), element, atom)
}
func (m *lifecycleManager) resolvedOwnerContext(parent context.Context, element, atom string) (*AtomOwnershipRecord, int64, *Error) {
	if !m.perShard() {
		return m.loadOwnerContext(parent, element, atom)
	}
	ctx, cancel := context.WithTimeout(parent, etcdOpTimeout)
	defer cancel()
	shardID := m.shardID(element, atom)
	m.controlReads.Add(1)
	rsp, err := m.process.cluster.etcdClient.Txn(ctx).Then(
		EtcdOpGet(m.ownerKey(element, atom)), EtcdOpGet(m.shardOwnerKey(shardID))).Commit()
	if err != nil {
		return nil, 0, NewErrorf(ErrCodeStorageUnavailable, "lifecycle: resolve owner: %v", err)
	}
	if len(rsp.Responses) != 2 || rsp.Responses[0].GetResponseRange() == nil || rsp.Responses[1].GetResponseRange() == nil {
		return nil, 0, NewError(ErrCodeStorageDataCorrupted, "lifecycle: incomplete ownership transaction")
	}
	atoms, shards := rsp.Responses[0].GetResponseRange().Kvs, rsp.Responses[1].GetResponseRange().Kvs
	if len(atoms) == 0 {
		return nil, 0, nil
	}
	owner := &AtomOwnershipRecord{}
	if proto.Unmarshal(atoms[0].Value, owner) != nil || owner.GetOwnership().GetId() == nil {
		return nil, 0, NewError(ErrCodeStorageDataCorrupted, "lifecycle: invalid atom owner")
	}
	id := owner.Ownership.Id
	rev := atoms[0].ModRevision
	shard := &ShardOwnershipRecord{}
	if len(shards) > 0 && proto.Unmarshal(shards[0].Value, shard) != nil {
		return nil, 0, NewError(ErrCodeStorageDataCorrupted, "lifecycle: invalid shard owner")
	}
	if len(shards) == 0 || shard.ShardId != shardID || id.ShardId != shardID ||
		id.Node != shard.Node || id.StartupId != shard.StartupId || id.Fence != shard.Fence ||
		owner.LeaseId == 0 || shard.LeaseId != owner.LeaseId ||
		atoms[0].Lease != owner.LeaseId || shards[0].Lease != shard.LeaseId ||
		id.Element != element || id.Atom != atom || id.Cosmos != m.process.local.GetIDInfo().Cosmos ||
		!lifecycleSameIdentity(id, owner.Ownership) {
		return owner, rev, NewErrorf(ErrCodeTakeoverRequired, "lifecycle: %s::%s requires explicit recovery on shard %d", element, atom, shardID)
	}
	return owner, rev, nil
}

// A recorded outcome answers what happened, not whether the ID can still run.
func (m *lifecycleManager) replayActivation(result *AtomControlResult) (*AtomControlResult, *Error) {
	if result == nil || result.Error != nil || result.Id == nil {
		return result, nil
	}
	id := result.Id
	owner, _, err := m.resolvedOwner(id.Element, id.Atom)
	if err != nil {
		err.OperationId = result.OperationId
		return nil, err
	}
	if owner == nil || owner.GetOwnership().GetState() != AtomLifecycleState_AtomLifecycleStateRunning ||
		!proto.Equal(owner.Ownership.Id, id) || !lifecycleSameIdentity(id, owner.Ownership) {
		return nil, lifecycleError(result.OperationId, ErrCodeStaleFence, "lifecycle: recorded activation is no longer current")
	}
	return result, nil
}
