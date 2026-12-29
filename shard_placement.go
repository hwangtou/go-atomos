package atomos

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/protobuf/proto"
)

// ShardPlacement enables managed placement. Capacity counts admitted actors.
// Zero capacity is unlimited. ManualSteps is for external orchestration.
type ShardPlacement struct {
	Weight      uint32
	Capacity    int
	Labels      map[string]string
	Rules       map[string]PlacementRule
	ManualSteps bool
}

// PlacementRule restricts which nodes can host an element.
type PlacementRule struct {
	PinnedNode     string
	RequiredLabels map[string]string
}

// SetShardPlacement enables lease-backed placement and resumable shard moves.
// Configure on all nodes before startup, with the same rules.
func (r *CosmosRunnable) SetShardPlacement(cfg ShardPlacement) *CosmosRunnable {
	if cfg.Weight == 0 {
		cfg.Weight = 1
	}
	r.placement = &cfg
	return r
}

// PlacementNode is a lease-bound advertisement. It contains no credentials or URLs.
type PlacementNode struct {
	Node, Startup  string
	Weight         uint32
	Capacity, Used int
	Labels         map[string]string
	Elements       []string
	Ready          bool
}

func eligible(n PlacementNode, elem string, rule PlacementRule, count int) bool {
	if !n.Ready || n.Weight == 0 || n.Node == "" || (n.Capacity > 0 && n.Used+count > n.Capacity) || (rule.PinnedNode != "" && rule.PinnedNode != n.Node) {
		return false
	}
	for k, v := range rule.RequiredLabels {
		if got, ok := n.Labels[k]; !ok || got != v {
			return false
		}
	}
	for _, e := range n.Elements {
		if e == elem {
			return true
		}
	}
	return false
}

// RendezvousNode chooses the lowest exponential score. An existing owner
// always takes precedence over this recommendation.
func RendezvousNode(shard uint32, element string, nodes []PlacementNode, rule PlacementRule) (string, error) {
	best, score := "", math.Inf(1)
	for _, n := range nodes {
		if !eligible(n, element, rule, 1) {
			continue
		}
		sum := sha256.Sum256([]byte(fmt.Sprintf("%d\x00%s", shard, n.Node)))
		u := (float64(binary.BigEndian.Uint64(sum[:])>>12) + 0.5) / (1 << 52)
		s := -math.Log(u) / float64(n.Weight)
		if s < score || s == score && n.Node < best {
			best, score = n.Node, s
		}
	}
	if best == "" {
		return "", fmt.Errorf("no eligible node for shard %d", shard)
	}
	return best, nil
}

// RecoveryMode is a per-actor decision. The default always blocks recovery.
type RecoveryMode string

const (
	MemoryOnly   RecoveryMode = "memory-only"
	Disposable   RecoveryMode = "disposable"
	Checkpointed RecoveryMode = "checkpointed"
)

// ActorRecovery describes application-owned state. Snapshot runs inside the
// source mailbox. Prepare must validate/decode data and, for external storage,
// install the new monotonic writer fence before returning spawn arguments.
// It must be idempotent for retries of the same generation.
type ActorRecovery struct {
	Mode     RecoveryMode
	ModeFor  func(name string) RecoveryMode
	Snapshot func(actor Atomos) ([]byte, error)
	Validate func(name string, data []byte) error
	Prepare  func(id *IDInfo, writeFence uint64, data []byte) (proto.Message, error)
}

// SetActorRecovery installs the recovery policy for an element before startup.
func (r *CosmosRunnable) SetActorRecovery(element string, policy ActorRecovery) *CosmosRunnable {
	if r.recovery == nil {
		r.recovery = map[string]ActorRecovery{}
	}
	r.recovery[element] = policy
	return r
}
func (r *CosmosRunnable) recoveryFor(e, a string) (ActorRecovery, RecoveryMode) {
	p := r.recovery[e]
	mode := p.Mode
	if p.ModeFor != nil {
		mode = p.ModeFor(a)
	}
	if mode != Checkpointed && mode != Disposable {
		mode = MemoryOnly
	}
	return p, mode
}

type placementAgent struct {
	publish sync.Mutex
	tick    sync.Mutex
	last    string
	done    chan struct{}
	paused  sync.Map // incarnation -> move ID
}

func (m *lifecycleManager) managed() bool {
	return m != nil && m.process != nil && m.process.local != nil && m.process.local.runnable != nil && m.perShard() && m.process.local.runnable.placement != nil
}
func (m *lifecycleManager) control() string {
	return "/cosmos/" + lifecycleEscape(m.process.local.runnable.config.Cosmos) + "/placement/"
}
func (m *lifecycleManager) auditPrefix() string {
	return "/cosmos/" + lifecycleEscape(m.process.local.runnable.config.Cosmos) + "/placement-audit/"
}
func (m *lifecycleManager) memberKey(node string) string {
	return m.control() + "nodes/" + lifecycleEscape(node)
}
func (m *lifecycleManager) actorKey(e, a string) string {
	return m.control() + "actors/" + lifecycleEscape(e) + "/" + lifecycleEscape(a)
}
func (m *lifecycleManager) moveKey(shard uint32) string {
	return m.control() + "moves/" + strconv.FormatUint(uint64(shard), 10)
}
func (m *lifecycleManager) lockKey(shard uint32) string {
	return m.control() + "locks/" + strconv.FormatUint(uint64(shard), 10)
}
func (m *lifecycleManager) serialKey() string { return m.control() + "revision" }
func (m *lifecycleManager) bump() EtcdOp      { return EtcdOpPut(m.serialKey(), "1", 0) }

func (m *lifecycleManager) advertise(ctx context.Context) error {
	m.agent.publish.Lock()
	defer m.agent.publish.Unlock()
	lease, ok := m.currentLease()
	if !ok {
		return ErrOwnershipNotReady
	}
	p := m.process
	cfg := p.local.runnable.placement
	n := PlacementNode{Node: p.local.GetNodeName(), Startup: fmt.Sprintf("%x", p.startupID), Weight: cfg.Weight, Capacity: cfg.Capacity, Labels: cfg.Labels, Ready: p.Readiness().Placement}
	elems, _ := p.local.getLocalAllElements()
	for _, e := range elems {
		n.Elements = append(n.Elements, e.atomos.id.Element)
	}
	sort.Strings(n.Elements)
	b, err := json.Marshal(n)
	if err != nil {
		return err
	}
	stamp := fmt.Sprint(lease, ":", string(b))
	if stamp == m.agent.last {
		return nil
	}
	_, err = m.process.cluster.etcdClient.Put(ctx, m.memberKey(n.Node), string(b), lease)
	if err == nil {
		m.agent.last = stamp
	}
	return err
}

// The controller only advances explicitly approved operations. It never
// derives permission to take ownership from a failed health check.
func (m *lifecycleManager) startPlacement() {
	if !m.managed() {
		return
	}
	ctx, cancel := etcdContext()
	defer cancel()
	if e := m.advertise(ctx); e != nil {
		m.process.local.Log().Warn("placement advertisement failed: %v", e)
	}
	go func() {
		defer close(m.agent.done)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-m.stop:
				return
			case <-ticker.C:
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				_ = m.advertise(ctx)
				if !m.process.local.runnable.placement.ManualSteps {
					m.reconcile(ctx)
				}
				cancel()
			}
		}
	}()
}

type actorEntry struct {
	ID         *IDInfo
	Mode       RecoveryMode
	State      string
	WriteFence uint64
}

func (m *lifecycleManager) entryOp(id *IDInfo, state string, w uint64) EtcdOp {
	_, mode := m.process.local.runnable.recoveryFor(id.Element, id.Atom)
	b, _ := json.Marshal(actorEntry{id, mode, state, w})
	return EtcdOpPut(m.actorKey(id.Element, id.Atom), string(b), 0)
}

type clusterView struct {
	nodes   map[string]PlacementNode
	entries []actorEntry
	moves   map[uint32]moveRecord
	locks   map[uint32]string
	rev     map[string]int64
	owner   *ShardOwnershipRecord
}

func sameMod(k string, r int64) clientv3.Cmp {
	return clientv3.Compare(clientv3.ModRevision(k), "=", r)
}

// Read membership, durable actor directory, operations and the requested
// shard ownership at the same etcd revision. Only control paths call this.
func (m *lifecycleManager) view(ctx context.Context, shard uint32) (*clusterView, error) {
	if !m.managed() {
		return nil, fmt.Errorf("managed shard placement is disabled")
	}
	if shard >= uint32(m.process.lifecycleShardCount) {
		return nil, fmt.Errorf("invalid shard")
	}
	v := &clusterView{nodes: map[string]PlacementNode{}, moves: map[uint32]moveRecord{}, locks: map[uint32]string{}, rev: map[string]int64{}}
	key := m.shardOwnerKey(shard)
	r, err := m.process.cluster.etcdClient.Txn(ctx).Then(EtcdOpGet(m.control(), clientv3.WithPrefix()), EtcdOpGet(key)).Commit()
	if err != nil {
		return nil, err
	}
	for _, kv := range r.Responses[0].GetResponseRange().Kvs {
		k := string(kv.Key)
		v.rev[k] = kv.ModRevision
		rel := strings.TrimPrefix(k, m.control())
		switch {
		case strings.HasPrefix(rel, "nodes/"):
			var n PlacementNode
			if json.Unmarshal(kv.Value, &n) != nil || k != m.memberKey(n.Node) {
				return nil, fmt.Errorf("invalid placement member")
			}
			v.nodes[n.Node] = n
		case strings.HasPrefix(rel, "actors/"):
			var a actorEntry
			if json.Unmarshal(kv.Value, &a) != nil || a.ID == nil || k != m.actorKey(a.ID.Element, a.ID.Atom) {
				return nil, fmt.Errorf("invalid directory record")
			}
			v.entries = append(v.entries, a)
		case strings.HasPrefix(rel, "moves/"):
			var j moveRecord
			if json.Unmarshal(kv.Value, &j) != nil || k != m.moveKey(j.Shard) {
				return nil, fmt.Errorf("invalid move record")
			}
			v.moves[j.Shard] = j
		case strings.HasPrefix(rel, "locks/"):
			id, err := strconv.ParseUint(strings.TrimPrefix(rel, "locks/"), 10, 32)
			if err != nil {
				return nil, err
			}
			v.locks[uint32(id)] = string(kv.Value)
		}
	}
	for _, a := range v.entries {
		n, ok := v.nodes[a.ID.Node]
		if ok && n.Startup == fmt.Sprintf("%x", a.ID.StartupId) {
			n.Used++
			v.nodes[n.Node] = n
		}
	}
	for _, kv := range r.Responses[1].GetResponseRange().Kvs {
		v.rev[key] = kv.ModRevision
		v.owner = &ShardOwnershipRecord{}
		if err := proto.Unmarshal(kv.Value, v.owner); err != nil {
			return nil, err
		}
	}
	return v, nil
}

func (m *lifecycleManager) place(ctx context.Context, element, atom string, routerNode string) (string, *Error) {
	shard := m.shardID(element, atom)
	v, err := m.view(ctx, shard)
	if err != nil {
		return "", asError(err)
	}
	if v.owner != nil {
		return v.owner.Node, nil
	}
	for _, a := range v.entries {
		if a.ID.ShardId == shard {
			return "", NewError(ErrCodeTakeoverRequired, "shard needs approved recovery")
		}
	}
	rule := m.process.local.runnable.placement.Rules[element]
	if routerNode != "" {
		if !eligible(v.nodes[routerNode], element, rule, 1) {
			return "", NewError(ErrCodeOwnershipNotReady, "custom route is ineligible")
		}
		return routerNode, nil
	}
	var nodes []PlacementNode
	for _, n := range v.nodes {
		nodes = append(nodes, n)
	}
	node, err := RendezvousNode(shard, element, nodes, rule)
	if err != nil {
		return "", NewError(ErrCodeOwnershipNotReady, err.Error())
	}
	return node, nil
}

// Include capacity and directory membership in the same CAS as a new claim.
func (m *lifecycleManager) guardPlacement(ctx context.Context, id *IDInfo, w uint64, checks *[]clientv3.Cmp, writes *[]EtcdOp) *Error {
	v, err := m.view(ctx, id.ShardId)
	if err != nil {
		return asError(err)
	}
	n := v.nodes[id.Node]
	if v.locks[id.ShardId] != "" || n.Startup != fmt.Sprintf("%x", m.process.startupID) || !eligible(n, id.Element, m.process.local.runnable.placement.Rules[id.Element], 1) {
		return NewError(ErrCodeOwnershipNotReady, "shard busy or destination is ineligible")
	}
	for _, a := range v.entries {
		if a.ID.ShardId == id.ShardId && (v.owner == nil || a.ID.Fence != id.Fence || a.ID.Atom == id.Atom && a.ID.Element == id.Element) {
			return NewError(ErrCodeTakeoverRequired, "recover the existing shard before spawning")
		}
	}
	for _, k := range []string{m.serialKey(), m.memberKey(id.Node), m.lockKey(id.ShardId)} {
		*checks = append(*checks, sameMod(k, v.rev[k]))
	}
	*writes = append(*writes, m.entryOp(id, "spawning", w), m.bump())
	return nil
}
