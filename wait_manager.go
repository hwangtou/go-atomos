package atomos

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"time"

	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"
)

// SetSyncRanks restricts blocking calls between ranked elements to increasing
// ranks. Omit an element to leave its relationships unrestricted. Configure
// before starting, using the same ranks on every node.
func (r *CosmosRunnable) SetSyncRanks(ranks map[string]int) *CosmosRunnable {
	r.syncRanks = make(map[string]int, len(ranks))
	for k, v := range ranks {
		r.syncRanks[k] = v
	}
	return r
}

// The legacy SelfID API can be used on arbitrary goroutines. Only the
// registered mailbox actually executing this turn can create a dependency.
func (p *CosmosProcess) executing() *BaseAtomos {
	v, _ := p.executors.Load(getGoID())
	a, _ := v.(*BaseAtomos)
	return a
}

type waitRegistration struct {
	p      *CosmosProcess
	source uint64
	token  string
	chain  []string
}

func (w waitRegistration) end() {
	if w.p == nil {
		return
	}
	p := w.p
	p.waitMu.Lock()
	if e, ok := p.waitGraph[w.source]; ok && e.token == w.token {
		delete(p.waitGraph, w.source)
		delete(p.waitIndex, waitAddressOf(e.source))
	}
	p.waitMu.Unlock()
}

type waitAddress struct {
	node, element, atom                   string
	instance, incarnation, startup, fence uint64
}

func waitAddressOf(id *IDInfo) waitAddress {
	return waitAddress{id.Node, id.Element, id.Atom, id.InstanceId, id.Incarnation, id.StartupId, id.Fence}
}

func (p *CosmosProcess) beginDependency(to *IDInfo, target uint64, kind, method string) (waitRegistration, *Error) {
	a := p.executing()
	if a == nil {
		return waitRegistration{}, nil
	}
	return p.beginTurnDependency(a, p.currentSyncChain(a.mailbox.goID), to, target, kind, method)
}

func (p *CosmosProcess) beginTurnDependency(a *BaseAtomos, chain []string, to *IDInfo, target uint64, kind, method string) (waitRegistration, *Error) {
	from := a.id
	if p.local != nil && p.local.runnable != nil {
		ranks := p.local.runnable.syncRanks
		i, ok := ranks[from.Element]
		j, also := ranks[to.Element]
		if ok && also && i >= j {
			return waitRegistration{}, NewErrorf(ErrCodeFrameworkIncorrectUsage, "blocking %s violates sync rank: %s (%d) -> %s (%d)", kind, from.Info(), i, to.Info(), j)
		}
	}
	if len(chain) >= 128 {
		return waitRegistration{}, NewError(ErrCodeAtomosInvalidArguments, "sync wait chain exceeds 128 hops")
	}
	chain = append(chain[:len(chain):len(chain)], syncChainLink(from))
	token := fmt.Sprintf("%x-%x", p.startupID, p.waitSequence.Add(1))
	edge := waitEdge{targetID: to, targetMailbox: target, source: from, token: token, kind: kind, method: method, started: time.Now(), turn: a.turn.Load()}
	if p.syncDeadlockDebug {
		pcs := make([]uintptr, 32)
		edge.frames = pcs[:runtime.Callers(3, pcs)]
	}
	p.waitMu.Lock()
	for cur := target; cur != 0; {
		if cur == a.instanceID {
			p.waitMu.Unlock()
			why := "cycle"
			if target == cur {
				why = "self"
			}
			path := p.waitChain(target, a.instanceID)
			err := NewErrorf(ErrCodeIDFirstSyncCallDeadlock, "Atomos: Sync call deadlock (%s). caller=(%s) target=(%s) name=(%s) chain=%s%s", why, from.Info(), to.Info(), method, path, p.waitChainStacks(target, a.instanceID))
			p.onDeadlockEvent(&DeadlockEvent{Kind: DeadlockEventCycle, Caller: from.Info(), Target: to.Info(), Name: method, Chain: path, Err: err})
			return waitRegistration{}, err
		}
		cur = p.waitGraph[cur].targetMailbox
	}
	if _, busy := p.waitGraph[a.instanceID]; busy {
		p.waitMu.Unlock()
		return waitRegistration{}, NewError(ErrCodeFrameworkIncorrectUsage, "overlapping blocking calls in one mailbox")
	}
	if p.waitIndex == nil {
		p.waitIndex = make(map[waitAddress]uint64)
	}
	if p.waitGraph == nil {
		p.waitGraph = make(map[uint64]waitEdge)
	}
	p.waitGraph[a.instanceID] = edge
	p.waitIndex[waitAddressOf(from)] = a.instanceID
	p.waitMu.Unlock()
	return waitRegistration{p, a.instanceID, token, chain}, nil
}

// No peer can request a recursive traversal. Each server answers only for
// its own active edge, even when the destination mailbox cannot make progress.
type waitProbeServer struct {
	UnimplementedWaitProbeServer
	p *CosmosProcess
}

func (s waitProbeServer) Inspect(_ context.Context, q *WaitQuery) (*WaitState, error) {
	p := s.p
	if q.Actor == nil || q.Actor.Cosmos != p.local.GetIDInfo().Cosmos || q.Actor.Node != p.local.GetNodeName() {
		return &WaitState{}, nil
	}
	p.waitMu.Lock()
	edge := p.waitGraph[p.waitIndex[waitAddressOf(q.Actor)]]
	p.waitMu.Unlock()
	_, queued := p.pendingWaits.Load(q.Incoming)
	return &WaitState{WaitId: edge.token, Target: edge.targetID, IncomingQueued: queued}, nil
}

func (p *CosmosProcess) queryWait(ctx context.Context, q *WaitQuery) *WaitState {
	if q.Actor.Node == p.local.GetNodeName() {
		state, _ := (waitProbeServer{p: p}).Inspect(ctx, q)
		return state
	}
	remote := p.local.GetCosmosNode(q.Actor.Node)
	if remote == nil {
		return nil
	}
	remote.mutex.RLock()
	current := remote.current
	remote.mutex.RUnlock()
	if current == nil {
		return nil
	}
	conn := current.getClient()
	if conn == nil {
		return nil
	}
	state, _ := NewWaitProbeClient(conn).Inspect(ctx, q)
	return state
}

const waitHeader = "atomos-wait-id"

func incomingWait(ctx context.Context) string {
	vals := metadata.ValueFromIncomingContext(ctx, waitHeader)
	if len(vals) == 1 && len(vals[0]) <= 64 {
		return vals[0]
	}
	return ""
}

// A candidate is a live directed ring, not a historical chain of callers.
// Re-read each unique edge after discovery. A completed wait cannot reappear
// with the same token. Choose just one queued victim, never an executing mail.
func (p *CosmosProcess) probeCycle(ctx context.Context, id *IDInfo, token string) string {
	if p.probes.Add(1) > 32 {
		p.probes.Add(-1)
		return ""
	}
	defer p.probes.Add(-1)
	ctx, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancel()
	q := &WaitQuery{Actor: id, Incoming: token}
	var path []*WaitQuery
	var states []*WaitState
	var labels []string
	seen := map[string]bool{}
	for len(path) < 64 && ctx.Err() == nil {
		st := p.queryWait(ctx, q)
		if st == nil || st.WaitId == "" || st.Target == nil || seen[st.WaitId] {
			return ""
		}
		if st.IncomingQueued && q.Incoming > token {
			return ""
		}
		seen[st.WaitId] = true
		path = append(path, q)
		states = append(states, st)
		labels = append(labels, q.Actor.Info())
		if st.WaitId == token {
			if waitAddressOf(st.Target) != waitAddressOf(id) {
				return ""
			}
			for i, item := range path {
				if ctx.Err() != nil || !proto.Equal(states[i], p.queryWait(ctx, item)) {
					return ""
				}
			}
			return strings.Join(append(labels, id.Info()), "→") + " (cycle)"
		}
		q = &WaitQuery{Actor: st.Target, Incoming: st.WaitId}
	}
	return ""
}

func (p *CosmosProcess) crossCycle(from, to *IDInfo, name, path string) *Error {
	err := NewErrorf(ErrCodeIDFirstSyncCallDeadlock, "Atomos: Sync call deadlock (cross-node cycle). chain=%s", path)
	p.onDeadlockEvent(&DeadlockEvent{Kind: DeadlockEventCycle, Caller: from.Info(), Target: to.Info(), Name: name, Chain: path, Err: err})
	return err
}

// SetHandlerWatchdog rejects new user calls with ErrHandlerBusy while a turn
// exceeds d. It never replaces a running actor. A non-positive d disables it.
func (r *CosmosRunnable) SetHandlerWatchdog(d time.Duration) *CosmosRunnable {
	r.watchdog = d
	return r
}

func (a *BaseAtomos) isQuarantined() bool {
	if a.process.watchdog <= 0 {
		return false
	}
	a.mailbox.mutex.Lock()
	defer a.mailbox.mutex.Unlock()
	return a.quarantined
}
