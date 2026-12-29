package atomos

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sort"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/protobuf/proto"
)

// MoveActor identifies a logical actor and its recovery decision.
type MoveActor struct {
	Element, Atom string
	Mode          RecoveryMode
}

// ShardPlan is a read-only preview. Revision binds approval to the exact
// membership, shard generation, directory and previous operation.
type ShardPlan struct {
	Shard                                   uint32
	Source, Target, Action, Fence, Revision string
	Actors                                  []MoveActor
	Blockers                                []string
}

// ShardMove contains no application data. Each phase is durable.
type ShardMove struct {
	Shard                                        uint32
	ID, Source, Target, Phase, Operator, Failure string
	Updated                                      time.Time
}
type moveRecord struct {
	ShardMove
	SourceStartup, TargetStartup string
	Crash                        bool
	Previous, Next               []actorEntry
}

func (m *lifecycleManager) checkpointKey(id *IDInfo) string {
	return "/cosmos/" + lifecycleEscape(id.Cosmos) + "/checkpoints/" + lifecycleEscape(id.Element) + "/" + lifecycleEscape(id.Atom)
}

type checkpoint struct {
	Generation uint64
	Digest     [32]byte
	Data       []byte
}

func checkpointValue(id *IDInfo, data []byte) string {
	b, _ := json.Marshal(checkpoint{id.Incarnation, sha256.Sum256(data), data})
	return string(b)
}
func (m *lifecycleManager) readCheckpoint(ctx context.Context, id *IDInfo) ([]byte, int64, error) {
	r, err := m.process.cluster.etcdClient.Get(ctx, m.checkpointKey(id))
	if err != nil {
		return nil, 0, err
	}
	var c checkpoint
	if len(r.Kvs) != 1 || json.Unmarshal(r.Kvs[0].Value, &c) != nil || c.Generation != id.Incarnation || c.Digest != sha256.Sum256(c.Data) || len(c.Data) > 32768 {
		return nil, 0, errors.New("missing or corrupt checkpoint")
	}
	policy, _ := m.process.local.runnable.recoveryFor(id.Element, id.Atom)
	if policy.Validate == nil || policy.Validate(id.Atom, c.Data) != nil {
		return nil, 0, errors.New("checkpoint failed validation")
	}
	return c.Data, r.Kvs[0].ModRevision, nil
}

// SaveActorCheckpoint commits a small validated checkpoint only if the exact
// local activation still owns both keys. Call from a serialized handler.
func (p *CosmosProcess) SaveActorCheckpoint(ctx context.Context, id *IDInfo, data []byte) error {
	return p.lifecycle.writeCheckpoint(ctx, id, data, "")
}
func (m *lifecycleManager) writeCheckpoint(ctx context.Context, id *IDInfo, data []byte, moveID string) error {
	if !m.managed() || id == nil || id.Cosmos != m.process.local.runnable.config.Cosmos || id.StartupId != m.process.startupID || id.Node != m.process.local.GetNodeName() {
		return ErrOwnershipLost
	}
	if len(data) > 32768 {
		return errors.New("checkpoint exceeds 32 KiB")
	}
	policy, mode := m.process.local.runnable.recoveryFor(id.Element, id.Atom)
	if mode != Checkpointed || policy.Validate == nil || policy.Validate(id.Atom, data) != nil {
		return errors.New("checkpoint failed validation")
	}
	if moveID == "" {
		if err := m.authorize(id); err != nil {
			return err
		}
	}
	owner, mod, e := m.loadOwnerContext(ctx, id.Element, id.Atom)
	if e != nil {
		return e
	}
	if owner == nil || !proto.Equal(owner.GetOwnership().GetId(), id) || owner.Ownership.State != AtomLifecycleState_AtomLifecycleStateRunning {
		return ErrStaleFence
	}
	_, rev, guard := m.shardWriteGuard(id)
	if guard != nil {
		return guard
	}
	lock := sameMod(m.lockKey(id.ShardId), 0)
	if moveID != "" {
		lock = clientv3.Compare(clientv3.Value(m.lockKey(id.ShardId)), "=", moveID)
	}
	r, err := m.process.cluster.etcdClient.Txn(ctx).If(lock, sameMod(m.ownerKey(id.Element, id.Atom), mod), sameMod(m.shardOwnerKey(id.ShardId), rev)).Then(EtcdOpPut(m.checkpointKey(id), checkpointValue(id, data), 0)).Commit()
	if err != nil {
		return err
	}
	if !r.Succeeded {
		return ErrStaleFence
	}
	return nil
}

func (m *lifecycleManager) preview(ctx context.Context, shard uint32, target string, cancelMove bool) (ShardPlan, *clusterView, error) {
	plan := ShardPlan{Shard: shard, Target: target, Action: "move"}
	v, err := m.view(ctx, shard)
	if err != nil {
		return plan, nil, err
	}
	if target == "" || target != m.process.local.GetNodeName() {
		return plan, nil, errors.New("contact the explicit target node")
	}
	block := func(msg string) { plan.Blockers = append(plan.Blockers, msg) }
	dst := v.nodes[target]
	existing := v.moves[shard]
	if v.owner == nil {
		plan.Action = "recover"
	} else {
		plan.Source = v.owner.Node
		plan.Fence = fmt.Sprint(v.owner.Fence)
	}
	if cancelMove {
		plan.Action = "cancel"
		if v.locks[shard] == "" || existing.Source != target || (existing.Phase != "planned" && existing.Phase != "quiesced" && existing.Phase != "checkpointed") || existing.Crash || v.owner == nil || v.owner.Node != target || v.owner.StartupId != m.process.startupID {
			block("only the current source may cancel before transfer")
		}
	} else {
		if v.locks[shard] != "" && v.owner != nil {
			block("another move is active")
		}
		if plan.Source == target {
			block("source already owns the shard")
		}
		if dst.Startup != fmt.Sprintf("%x", m.process.startupID) || !m.process.Readiness().Placement {
			block("target cannot admit actors")
		}
	}
	var members []actorEntry
	for _, a := range v.entries {
		id := a.ID
		if id.ShardId != shard {
			continue
		}
		members = append(members, a)
		if plan.Source == "" {
			plan.Source = id.Node
			plan.Fence = fmt.Sprint(id.Fence)
		}
		plan.Actors = append(plan.Actors, MoveActor{id.Element, id.Atom, a.Mode})
		if cancelMove {
			continue
		}
		name := id.Element + "/" + id.Atom + ": "
		if id.Node != plan.Source || fmt.Sprint(id.Fence) != plan.Fence || (v.owner != nil && (v.owner.StartupId != id.StartupId || a.State != "running")) {
			block(name + "inconsistent or pending ownership")
		}
		if !eligible(dst, id.Element, m.process.local.runnable.placement.Rules[id.Element], len(members)) {
			block(name + "target capacity, readiness or placement rule")
		}
		policy, mode := m.process.local.runnable.recoveryFor(id.Element, id.Atom)
		switch {
		case a.Mode == MemoryOnly:
			block(name + "memory-only state requires an operator decision")
		case mode != a.Mode || policy.Prepare == nil:
			block(name + "target lacks matching recovery policy")
		case mode == Checkpointed:
			if policy.Validate == nil || policy.Snapshot == nil {
				block(name + "missing checkpoint hooks")
			} else if v.owner == nil {
				if _, _, e := m.readCheckpoint(ctx, id); e != nil {
					block(name + e.Error())
				}
			}
		}
	}
	if len(members) == 0 {
		block("empty shard")
	}
	if len(members) > 20 {
		block("shard exceeds the atomic move limit of 20 actors")
	}
	sort.Strings(plan.Blockers)
	b, _ := json.Marshal([]any{plan, members, v.rev[m.memberKey(target)], v.rev[m.moveKey(shard)], v.rev[m.shardOwnerKey(shard)], dst.Startup, m.process.local.runnable.config.Cosmos})
	plan.Revision = fmt.Sprintf("%x", sha256.Sum256(b))
	return plan, v, nil
}

// PreviewShardMove previews a planned move or lease-confirmed crash recovery
// at the target. Set cancelMove on the source for a pre-transfer rollback.
func (p *CosmosProcess) PreviewShardMove(ctx context.Context, shard uint32, target string, cancelMove bool) (ShardPlan, error) {
	plan, _, err := p.lifecycle.preview(ctx, shard, target, cancelMove)
	return plan, err
}

// ApproveShardMove rechecks the preview and records one durable decision.
// Callers exposing this method must authenticate the administrator.
func (p *CosmosProcess) ApproveShardMove(ctx context.Context, plan ShardPlan, operator string) (ShardMove, error) {
	m := p.lifecycle
	if !m.managed() {
		return ShardMove{}, ErrOwnershipNotReady
	}
	// Serialize rollback with source barriers, even if an HTTP request times out.
	m.agent.tick.Lock()
	defer m.agent.tick.Unlock()
	fresh, v, err := m.preview(ctx, plan.Shard, plan.Target, plan.Action == "cancel")
	if err != nil {
		return ShardMove{}, err
	}
	if operator == "" || fresh.Action != plan.Action || fresh.Revision != plan.Revision || len(fresh.Blockers) > 0 {
		return ShardMove{}, errors.New("blocked or stale preview")
	}
	s := plan.Shard
	checks := m.checks(v, s, m.serialKey(), m.memberKey(plan.Target))
	if fresh.Action == "cancel" {
		j := v.moves[s]
		j.Phase = "cancelled"
		j.Operator = operator
		j.Failure = ""
		err = m.persist(ctx, &j, checks, []EtcdOp{EtcdOpDelete(m.lockKey(s))})
		if err == nil {
			m.resume(j)
		}
		return j.ShardMove, err
	}
	id, err := NewOperationID()
	if err != nil {
		return ShardMove{}, err
	}
	j := moveRecord{ShardMove: ShardMove{Shard: s, ID: id, Source: fresh.Source, Target: fresh.Target, Phase: "planned", Operator: operator}, TargetStartup: v.nodes[fresh.Target].Startup, Crash: v.owner == nil}
	for _, a := range v.entries {
		if a.ID.ShardId == s {
			j.Previous = append(j.Previous, a)
			j.SourceStartup = fmt.Sprintf("%x", a.ID.StartupId)
		}
	}
	if j.Crash {
		j.Phase = "checkpointed"
	}
	err = m.persist(ctx, &j, checks, []EtcdOp{EtcdOpPut(m.lockKey(s), id, 0)})
	return j.ShardMove, err
}

func (m *lifecycleManager) checks(v *clusterView, s uint32, keys ...string) []clientv3.Cmp {
	var out []clientv3.Cmp
	for _, k := range append(keys, m.shardOwnerKey(s), m.moveKey(s), m.lockKey(s)) {
		out = append(out, sameMod(k, v.rev[k]))
	}
	return out
}
func (m *lifecycleManager) persist(ctx context.Context, j *moveRecord, checks []clientv3.Cmp, ops []EtcdOp) error {
	j.Updated = time.Now().UTC()
	data, err := json.Marshal(j)
	if err != nil {
		return err
	}
	audit, _ := json.Marshal(j.ShardMove)
	auditKey := m.auditPrefix() + j.ID + "/" + j.Phase + "/" + fmt.Sprint(j.Updated.UnixNano())
	ops = append(ops, EtcdOpPut(m.moveKey(j.Shard), string(data), 0), EtcdOpPut(auditKey, string(audit), 0))
	rsp, err := m.process.cluster.etcdClient.Txn(ctx).If(checks...).Then(ops...).Commit()
	if err != nil {
		return err
	}
	if !rsp.Succeeded {
		return errors.New("shard or approval changed, reload operation")
	}
	log.Printf("atomos shard=%d operation=%s operator=%q target=%q phase=%s failure=%q", j.Shard, j.ID, j.Operator, j.Target, j.Phase, j.Failure)
	return nil
}

func (m *lifecycleManager) localActor(id *IDInfo) (*AtomLocal, error) {
	e, err := m.process.local.getLocalElement(id.Element)
	if err != nil {
		return nil, err
	}
	a, err := e.getAtomFromRemote(id.Atom, id.InstanceId)
	if err != nil {
		return nil, err
	}
	if !proto.Equal(a.GetIDInfo(), id) {
		return nil, ErrStaleFence
	}
	return a, nil
}

// A barrier goes through the ordinary bounded FIFO. No application snapshot
// code runs concurrently with a handler. A timed-out barrier can be retried.
func (m *lifecycleManager) barrier(ctx context.Context, j moveRecord, a actorEntry, snapshot bool) error {
	id := a.ID
	local, err := m.localActor(id)
	if err != nil {
		return err
	}
	am := allocBaseAtomosMail()
	initBaseAtomosMailSync(am, m.process.local, "ShardBarrier", nil)
	am.barrier = func() (failure *Error) {
		defer func() {
			if recover() != nil {
				failure = NewError(ErrCodeFrameworkRecoverFromPanic, "checkpoint hook panicked")
			}
		}()
		if ctx.Err() != nil {
			return asError(ctx.Err())
		}
		if local.atomos.AsyncCallbackPending() != 0 {
			return NewError(ErrCodeHandlerBusy, "actor has pending callbacks")
		}
		if prev, ok := m.agent.paused.Load(id.Incarnation); ok && prev != j.ID {
			return asError(ErrOwnershipNotReady)
		}
		r, e := m.process.cluster.etcdClient.Get(ctx, m.lockKey(id.ShardId))
		if e != nil {
			return asError(e)
		}
		if len(r.Kvs) != 1 || string(r.Kvs[0].Value) != j.ID {
			return asError(ErrStaleFence)
		}
		m.agent.paused.Store(id.Incarnation, j.ID)
		if !snapshot || a.Mode != Checkpointed {
			return nil
		}
		policy, _ := m.process.local.runnable.recoveryFor(id.Element, id.Atom)
		if policy.Snapshot == nil {
			return NewError(ErrCodeOwnershipNotReady, "missing checkpoint hook")
		}
		data, e := policy.Snapshot(local.atomos.instance)
		if e != nil {
			return asError(e)
		}
		return asError(m.writeCheckpoint(ctx, id, data, j.ID))
	}
	if !local.atomos.mailbox.pushTail(am.mail) {
		releaseMail(am.mail)
		return ErrHandlerBusy
	}
	select {
	case <-ctx.Done():
		if local.atomos.mailbox.removeOwnedMail(am) {
			releaseMail(am.mail)
		}
		return ctx.Err()
	case reply := <-am.waitCh:
		return errOrNil(reply.err)
	}
}
func (m *lifecycleManager) resume(j moveRecord) {
	for _, a := range j.Previous {
		if _, ok := m.agent.paused.Load(a.ID.Incarnation); !ok {
			continue
		}
		if _, _, err := m.shardWriteGuard(a.ID); err != nil {
			continue
		}
		m.agent.paused.CompareAndDelete(a.ID.Incarnation, j.ID)
	}
}
func (m *lifecycleManager) retire(j moveRecord) {
	for _, a := range j.Previous {
		local, err := m.localActor(a.ID)
		if err == nil {
			// Keep the admission barrier until the old mailbox has exited,
			// even when the local ownership watch trails the transfer.
			if local.retired.CompareAndSwap(false, true) {
				if local.atomos.PushKillMail(m.process.local, &argBaseAtomosLifecycle{internal: true}, ArgBaseAtomosAppendToHead()) != nil {
					local.retired.Store(false)
					continue
				}
			}
			continue
		}
		m.agent.paused.CompareAndDelete(a.ID.Incarnation, j.ID)
	}
}

// Transfer the whole shard and reserve every new writer generation in one
// transaction. No new route can resolve to Running until publishReady.
func (m *lifecycleManager) transfer(ctx context.Context, v *clusterView, j *moveRecord) error {
	s := j.Shard
	p := m.process
	lease, ok := m.currentLease()
	if !ok || !p.Readiness().Placement {
		return ErrOwnershipNotReady
	}
	if j.Crash != (v.owner == nil) {
		return ErrOwnershipLost
	}
	if !j.Crash && (v.owner.Node != j.Source || v.owner.StartupId != j.Previous[0].ID.StartupId || v.owner.Fence != j.Previous[0].ID.Fence) {
		return ErrStaleFence
	}
	dst := v.nodes[j.Target]
	if dst.Startup != j.TargetStartup {
		return ErrOwnershipLost
	}
	checks := m.checks(v, s, m.serialKey(), m.memberKey(j.Target))
	rec, mod, e := m.loadShardRecord(s)
	if e != nil {
		return e
	}
	if rec == nil || rec.NextFence <= j.Previous[0].ID.Fence || rec.NextFence == ^uint64(0) {
		return ErrStaleFence
	}
	checks = append(checks, sameMod(m.shardRecordKey(s), mod))
	shard := &ShardOwnershipRecord{ShardId: s, Node: j.Target, StartupId: p.startupID, LeaseId: int64(lease), Fence: rec.NextFence}
	rec.NextFence++
	ops := []EtcdOp{m.bump(), EtcdOpPut(m.shardRecordKey(s), string(lifecycleMessageBytes(rec)), 0), EtcdOpPut(m.shardOwnerKey(s), string(lifecycleMessageBytes(shard)), lease)}
	for _, a := range j.Previous {
		old := a.ID
		policy, mode := p.local.runnable.recoveryFor(old.Element, old.Atom)
		if mode != a.Mode || mode == MemoryOnly || policy.Prepare == nil || !eligible(dst, old.Element, p.local.runnable.placement.Rules[old.Element], len(j.Previous)) {
			return errors.New("destination no longer eligible")
		}
		entry, rev, err := m.loadRecord(old.Element, old.Atom)
		if err != nil {
			return err
		}
		if entry == nil || entry.NextFence == ^uint64(0) || entry.NextFence <= a.WriteFence {
			return ErrStaleFence
		}
		key := m.recordKey(old.Element, old.Atom)
		checks = append(checks, sameMod(key, rev))
		fence := max(shard.Fence, entry.NextFence)
		entry.NextFence = fence + 1
		id := snapshotID(old)
		inc, failure := randomNonZeroUint64()
		if failure != nil {
			return failure
		}
		id.Node, id.StartupId, id.Fence, id.Incarnation, id.InstanceId = j.Target, p.startupID, shard.Fence, inc, 0
		if a.Mode == Checkpointed {
			data, mod, err := m.readCheckpoint(ctx, old)
			if err != nil {
				return err
			}
			checks = append(checks, sameMod(m.checkpointKey(old), mod))
			ops = append(ops, EtcdOpPut(m.checkpointKey(id), checkpointValue(id, data), 0))
		}
		owner := m.moveOwner(id, lease, AtomLifecycleState_AtomLifecycleStateSpawning)
		ops = append(ops, EtcdOpPut(key, string(lifecycleMessageBytes(entry)), 0), EtcdOpPut(m.ownerKey(id.Element, id.Atom), string(lifecycleMessageBytes(owner)), lease), m.entryOp(id, "restoring", fence))
		j.Next = append(j.Next, actorEntry{id, mode, "restoring", fence})
	}
	j.Phase = "transferred"
	return m.persist(ctx, j, checks, ops)
}

func (m *lifecycleManager) moveOwner(id *IDInfo, lease clientv3.LeaseID, state AtomLifecycleState) *AtomOwnershipRecord {
	return &AtomOwnershipRecord{LeaseId: int64(lease), Ownership: &AtomOwnershipInfo{Id: id, Incarnation: id.Incarnation, StartupId: id.StartupId, Fence: id.Fence, State: state}}
}

func (m *lifecycleManager) restore(ctx context.Context, v *clusterView, j *moveRecord) error {
	p := m.process
	if failure := p.beginAtomSpawn(); failure != nil {
		return failure
	}
	defer p.endAtomSpawn()
	for _, a := range j.Next {
		id := a.ID
		if _, _, err := m.shardWriteGuard(id); err != nil {
			return err
		}
		elem, e := p.local.getLocalElement(id.Element)
		if e != nil {
			return e
		}
		elem.lock.RLock()
		local := elem.atoms[id.Atom]
		elem.lock.RUnlock()
		// A previous attempt can have created the mailbox before the phase CAS.
		if local != nil && local.atomos.isNotHalt() {
			actual := local.GetIDInfo()
			if actual.Incarnation != id.Incarnation || actual.StartupId != id.StartupId || actual.Fence != id.Fence {
				return ErrStaleFence
			}
			id.InstanceId = actual.InstanceId
			continue
		}
		var data []byte
		if a.Mode == Checkpointed {
			b, _, err := m.readCheckpoint(ctx, id)
			if err != nil {
				return err
			}
			data = b
		}
		policy, mode := p.local.runnable.recoveryFor(id.Element, id.Atom)
		if mode != a.Mode || policy.Prepare == nil {
			return errors.New("recovery policy changed")
		}
		arg, err := policy.Prepare(snapshotID(id), a.WriteFence, data)
		if err != nil {
			return errors.New("application rejected fenced restore")
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		marker := &argBaseAtomosLifecycle{identity: id, writeFence: a.WriteFence}
		// Prepare supplied the validated state. Do not reload stale AutoData.
		atom, _, fail := elem.elementAtomSpawn(p.local, id.Atom, arg, elem.elemImpl, nil, nil, true, false, marker)
		if fail != nil {
			return errors.New("recovered actor failed to start")
		}
		actual := atom.GetIDInfo()
		if actual.Incarnation != id.Incarnation {
			return ErrStaleFence
		}
		id.InstanceId = actual.InstanceId
	}
	j.Phase = "restored"
	return m.persist(ctx, j, m.checks(v, j.Shard), nil)
}

func (m *lifecycleManager) publishReady(ctx context.Context, v *clusterView, j *moveRecord) error {
	lease, ok := m.currentLease()
	if !ok || !m.process.Readiness().Serving {
		return ErrOwnershipNotReady
	}
	checks := m.checks(v, j.Shard)
	ops := []EtcdOp{m.bump(), EtcdOpDelete(m.lockKey(j.Shard))}
	for _, a := range j.Next {
		id := a.ID
		if _, err := m.localActor(id); err != nil {
			return err
		}
		if _, _, err := m.shardWriteGuard(id); err != nil {
			return err
		}
		key := m.ownerKey(id.Element, id.Atom)
		owner, rev, err := m.loadOwnerContext(ctx, id.Element, id.Atom)
		if err != nil {
			return err
		}
		if owner == nil || !lifecycleSameIdentity(id, owner.Ownership) || owner.Ownership.State != AtomLifecycleState_AtomLifecycleStateSpawning {
			return ErrStaleFence
		}
		checks = append(checks, sameMod(key, rev))
		ready := m.moveOwner(id, lease, AtomLifecycleState_AtomLifecycleStateRunning)
		ops = append(ops, EtcdOpPut(key, string(lifecycleMessageBytes(ready)), lease), m.entryOp(id, "running", a.WriteFence))
	}
	j.Phase = "ready"
	return m.persist(ctx, j, checks, ops)
}

// AdvanceShardMove resumes one durable phase on its designated node. A failed
// restore never reopens the source. Retry or recover after target lease loss.
func (p *CosmosProcess) AdvanceShardMove(ctx context.Context, shard uint32, id string) (ShardMove, error) {
	m := p.lifecycle
	if !m.managed() || id == "" {
		return ShardMove{}, ErrOwnershipNotReady
	}
	m.agent.tick.Lock()
	defer m.agent.tick.Unlock()
	v, err := m.view(ctx, shard)
	if err != nil {
		return ShardMove{}, err
	}
	j := v.moves[shard]
	if j.ID != id {
		return ShardMove{}, ErrStaleFence
	}
	src := p.local.GetNodeName() == j.Source && fmt.Sprintf("%x", p.startupID) == j.SourceStartup
	dst := p.local.GetNodeName() == j.Target && fmt.Sprintf("%x", p.startupID) == j.TargetStartup
	if j.Phase == "cancelled" {
		if src {
			m.resume(j)
		}
		return j.ShardMove, nil
	}
	if src && (j.Phase == "transferred" || j.Phase == "restored" || j.Phase == "ready") {
		m.retire(j)
		return j.ShardMove, nil
	}
	if j.Phase == "ready" {
		return j.ShardMove, nil
	}
	if v.locks[shard] != id || !p.Readiness().Serving {
		return j.ShardMove, ErrOwnershipNotReady
	}
	if (j.Phase == "planned" || j.Phase == "quiesced") && !src || (j.Phase != "planned" && j.Phase != "quiesced") && !dst {
		return j.ShardMove, ErrOwnershipLost
	}
	if j.Phase != "checkpointed" && (v.owner == nil || v.owner.StartupId != p.startupID) {
		return j.ShardMove, ErrOwnershipLost
	}
	// Keep the pre-step record immutable so an error cannot accidentally publish
	// a partially staged destination or a phase whose CAS response was lost.
	previous := v.moves[shard]
	j.Next = append([]actorEntry(nil), j.Next...)
	for i := range j.Next {
		j.Next[i].ID = snapshotID(j.Next[i].ID)
	}
	j.Failure = ""
	err = m.step(ctx, v, &j)
	if err != nil {
		if previous.Failure == "" {
			previous.Failure = "phase failed, check ownership, capacity and checkpoint hooks"
			_ = m.persist(ctx, &previous, m.checks(v, shard), nil)
		}
		return previous.ShardMove, err
	}
	return j.ShardMove, nil
}

func (m *lifecycleManager) step(ctx context.Context, v *clusterView, j *moveRecord) (err error) {
	defer func() {
		if recover() != nil {
			err = errors.New("shard recovery hook panicked")
		}
	}()
	switch j.Phase {
	case "planned", "quiesced":
		for _, a := range j.Previous {
			if _, _, failure := m.shardWriteGuard(a.ID); failure != nil {
				return failure
			}
			if err := m.barrier(ctx, *j, a, j.Phase == "quiesced"); err != nil {
				return err
			}
		}
		if j.Phase == "planned" {
			j.Phase = "quiesced"
		} else {
			j.Phase = "checkpointed"
		}
		return m.persist(ctx, j, m.checks(v, j.Shard), nil)
	case "checkpointed":
		return m.transfer(ctx, v, j)
	case "transferred":
		return m.restore(ctx, v, j)
	case "restored":
		return m.publishReady(ctx, v, j)
	}
	return errors.New("unknown move phase")
}
func (m *lifecycleManager) reconcile(ctx context.Context) {
	v, err := m.view(ctx, 0)
	if err != nil {
		return
	}
	for shard, j := range v.moves {
		if ctx.Err() != nil {
			return
		}
		isSrc := j.Source == m.process.local.GetNodeName() && j.SourceStartup == fmt.Sprintf("%x", m.process.startupID)
		if isSrc && (j.Phase == "ready" || j.Phase == "cancelled") {
			if j.Phase == "ready" {
				m.retire(j)
			} else {
				m.resume(j)
			}
			continue
		}
		if isSrc && j.Phase != "checkpointed" || j.Target == m.process.local.GetNodeName() && (j.Phase == "checkpointed" || j.Phase == "transferred" || j.Phase == "restored") {
			_, _ = m.process.AdvanceShardMove(ctx, shard, j.ID)
		}
	}
}
