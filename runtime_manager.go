package atomos

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hwangtou/go-atomos/v3/internal/monitor"
)

// RuntimeProfile describes the implementation, resource sample and state schema.
type RuntimeProfile = monitor.Profile

// RuntimeDescriber optionally adds metadata to an authorized inspection.
// Called on the actor mailbox. Return only public, bounded metadata.
type RuntimeDescriber interface {
	DescribeRuntime() RuntimeProfile
}

// ManagerAddress returns the actual listener address, or empty when disabled.
// Read it after startup and before stopping the process.
func (p *CosmosProcess) ManagerAddress() string {
	if p.debugServer == nil {
		return ""
	}
	return p.debugServer.addr()
}

// RuntimeInspector opts an atom or element into authenticated live inspection.
// Return a redacted, deterministic JSON view. This runs on the actor mailbox.
type RuntimeInspector interface {
	InspectRuntime() (json.RawMessage, error)
}

// RuntimeEditor opts into live edits. Validate the entire view before changing
// anything. Reject unknown fields and leave state unchanged on error. Avoid
// blocking or calling other actors. Persistence remains application-owned.
type RuntimeEditor interface {
	RuntimeInspector
	UpdateRuntime(json.RawMessage) error
}

// SetRuntimeEditor grants a named operator write access to opted-in actors.
// Set before startup. The debug bearer token remains mandatory and must differ.
func (r *CosmosRunnable) SetRuntimeEditor(operator, secret string) *CosmosRunnable {
	if r.editors == nil {
		r.editors = map[[32]byte]string{}
	}
	if strings.TrimSpace(operator) != "" && len(strings.TrimSpace(secret)) >= 24 {
		r.editors[sha256.Sum256([]byte(strings.TrimSpace(secret)))] = operator
	}
	return r
}

type waitHistory struct {
	sync.Mutex
	recent           []monitor.Event
	cycles, timeouts atomic.Uint64
}

func (h *waitHistory) record(e *DeadlockEvent) {
	kind := "Cycle"
	if e.Kind == DeadlockEventCycle {
		h.cycles.Add(1)
	} else if e.Kind == DeadlockEventSlowHandler {
		kind = "Slow handler"
	} else {
		h.timeouts.Add(1)
		kind = "Queued timeout"
		if e.Kind == DeadlockEventTimeoutHandling {
			kind = "Handling timeout"
		}
	}
	h.Lock()
	defer h.Unlock()
	if len(h.recent) == 64 {
		copy(h.recent, h.recent[1:])
		h.recent = h.recent[:63]
	}
	h.recent = append(h.recent, monitor.Event{Time: time.Now().UTC().Format(time.RFC3339Nano), Kind: kind, From: e.Caller, To: e.Target, Method: e.Name, Chain: e.Chain})
}

func (ds *debugServer) runtimeSnapshot() monitor.Node {
	p := ds.process
	id := p.local.GetIDInfo()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	ready := p.Readiness()
	n := monitor.Node{RuntimeVersion: runtime.Version(), Readiness: ready, Cosmos: id.Cosmos, Node: id.Node, Startup: fmt.Sprintf("%x", p.startupID), State: ds.processStateSnapshot().String(), Healthy: ready.Serving, UptimeSec: int64(time.Since(ds.started).Seconds()), Goroutines: runtime.NumGoroutine(), HeapBytes: m.HeapAlloc, Cycles: p.history.cycles.Load(), Timeouts: p.history.timeouts.Load()}
	p.cluster.remoteMutex.RLock()
	for peer := range p.cluster.remoteCosmos {
		if peer != id.Node {
			n.Peers = append(n.Peers, peer)
		}
	}
	p.cluster.remoteMutex.RUnlock()
	sort.Strings(n.Peers)
	if ds.authRequired && p.lifecycle.managed() {
		if p.lifecycle.managementSnapshot(&n) != nil {
			n.ClusterError = "Authoritative directory unavailable"
		}
	}
	p.history.Lock()
	n.Events = append(n.Events, p.history.recent...)
	p.history.Unlock()
	for _, e := range ds.waitEdgesSnapshot() {
		n.Waits = append(n.Waits, monitor.Wait{ID: e.token, From: e.source.Info(), To: e.targetID.Info(), Kind: e.kind, Method: e.method, Turn: e.turn, ElapsedMS: time.Since(e.started).Milliseconds()})
	}
	add := func(a *BaseAtomos) {
		_, read := a.instance.(RuntimeInspector)
		_, edit := a.instance.(RuntimeEditor)
		info := a.id
		row := monitor.Actor{Element: info.Element, Atom: info.Atom, Instance: strconv.FormatUint(a.instanceID, 10), Fence: strconv.FormatUint(info.Fence, 10), Incarnation: strconv.FormatUint(info.Incarnation, 10), Shard: info.ShardId, Pending: a.AsyncCallbackPending(), Inspect: read && ds.authRequired, Edit: edit && ds.authRequired && len(p.local.runnable.editors) > 0}
		a.mailbox.mutex.Lock()
		row.State = a.state.String()
		if a.quarantined {
			row.State = "Quarantined"
		}
		row.Queue = a.mailbox.num
		row.Handling = a.mt.current
		if a.state == BaseAtomosBusy {
			row.BusyMS = time.Since(a.busySince).Milliseconds()
		}
		if a.state == BaseAtomosWaiting {
			row.IdleMS = a.mt.idleTime().Milliseconds()
		}
		a.mailbox.mutex.Unlock()
		n.Actors = append(n.Actors, row)
	}
	elems, _ := p.local.getLocalAllElements()
	for _, e := range elems {
		add(e.atomos)
		for _, atom := range e.GetAtoms() {
			add(atom.atomos)
		}
	}
	sort.Slice(n.Actors, func(i, j int) bool {
		a, b := n.Actors[i], n.Actors[j]
		if a.Element == b.Element {
			return a.Atom < b.Atom
		}
		return a.Element < b.Element
	})
	return n
}
func (ds *debugServer) handleRuntime(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	n := ds.runtimeSnapshot()
	var response any = n
	switch r.URL.Path {
	case "/debug/atomos/waits":
		response = n.Waits
	case "/debug/atomos/deadlocks":
		response = n.Events
	case "/debug/atomos/slow-handlers":
		rows := []monitor.Actor{}
		for _, row := range n.Actors {
			if row.BusyMS >= 1000 {
				rows = append(rows, row)
			}
		}
		response = rows
	}
	_ = json.NewEncoder(w).Encode(response)
}

const maxRuntimeData = 1 << 20

type managerResult struct {
	status  int
	message string
	view    monitor.View
}
type managerRequest struct {
	ctx                context.Context
	operator, revision string
	data               json.RawMessage
	result             chan managerResult
}

func (a *BaseAtomos) manage(req *managerRequest) {
	res := managerResult{status: 500, message: "state unavailable"}
	defer func() {
		if recover() != nil {
			res = managerResult{status: 500, message: "actor inspection failed; refresh before retrying"}
		}
		if req.operator != "" {
			log.Printf("atomos runtime edit operator=%q actor=%q instance=%d status=%d", req.operator, a.id.Info(), a.instanceID, res.status)
		}
		req.result <- res
	}()
	if req.ctx.Err() != nil {
		return
	}
	reader, ok := a.instance.(RuntimeInspector)
	if !ok {
		res = managerResult{status: 403, message: "inspection unavailable"}
		return
	}
	editor, editable := a.instance.(RuntimeEditor)
	inspect := func() (monitor.View, bool) {
		data, err := reader.InspectRuntime()
		if err != nil || len(data) > maxRuntimeData || !json.Valid(data) {
			return monitor.View{}, false
		}
		// Include the activation, every business turn, and the visible state.
		rev := fmt.Sprintf("%x-%x-%x-%x", a.process.startupID, a.instanceID, a.turn.Load(), sha256.Sum256(data))
		view := monitor.View{Data: append(json.RawMessage(nil), data...), Revision: rev, Editable: editable && len(a.process.local.runnable.editors) > 0}
		if d, ok := a.instance.(RuntimeDescriber); ok {
			profile := d.DescribeRuntime()
			// Detach mutable maps and slices before leaving the mailbox.
			raw, err := json.Marshal(profile)
			if err != nil || len(raw) > 64<<10 || json.Unmarshal(raw, &view.Profile) != nil {
				return monitor.View{}, false
			}
			if !view.Editable {
				view.Profile.Editable = nil
			}
		}
		return view, true
	}
	view, ok := inspect()
	if !ok {
		return
	}
	if req.operator != "" {
		if !editable {
			res = managerResult{status: 403, message: "actor is read-only"}
			return
		}
		if req.revision != view.Revision {
			res = managerResult{status: 412, message: "state changed; inspect again"}
			return
		}
		if req.ctx.Err() != nil || a.process.lifecycle.authorize(a.id) != nil {
			res = managerResult{status: 409, message: "actor unavailable"}
			return
		}
		a.turn.Add(1)
		if err := editor.UpdateRuntime(req.data); err != nil {
			res = managerResult{status: 422, message: "actor rejected the update"}
			return
		}
		view, ok = inspect()
		if !ok {
			res = managerResult{status: 500, message: "update applied but snapshot failed; refresh"}
			return
		}
	}
	res = managerResult{status: 200, view: view}
}

func (ds *debugServer) handleActor(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !ds.authRequired {
		http.Error(w, "configure a debug token first", 403)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	req := &managerRequest{ctx: ctx, result: make(chan managerResult, 1)}
	if r.Method == http.MethodPut {
		h := sha256.Sum256([]byte(r.Header.Get("X-Atomos-Editor")))
		for hash, who := range ds.process.local.runnable.editors {
			if subtle.ConstantTimeCompare(hash[:], h[:]) == 1 && h != ds.tokenHash {
				req.operator = who
			}
		}
		if req.operator == "" {
			http.Error(w, "editor credential required", 403)
			return
		}
		tag := r.Header.Get("If-Match")
		if len(tag) < 3 || tag[0] != '"' || tag[len(tag)-1] != '"' {
			http.Error(w, "quoted If-Match required", 428)
			return
		}
		req.revision = tag[1 : len(tag)-1]
		if typ, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); typ != "application/json" {
			http.Error(w, "application/json required", 415)
			return
		}
		_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(3 * time.Second))
		data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRuntimeData))
		if err != nil || !json.Valid(data) {
			http.Error(w, "invalid or oversized JSON", 400)
			return
		}
		req.data = data
	}
	q := r.URL.Query()
	e, err := ds.process.local.getLocalElement(q.Get("element"))
	if err != nil {
		http.Error(w, "element unavailable", 404)
		return
	}
	a := e.atomos
	if name := q.Get("atom"); name != "" {
		e.lock.RLock()
		atom := e.atoms[name]
		e.lock.RUnlock()
		if atom == nil {
			http.Error(w, "atom unavailable", 404)
			return
		}
		a = atom.atomos
	}
	if !a.IsInState(BaseAtomosBusy, BaseAtomosWaiting) {
		http.Error(w, "actor not ready", 409)
		return
	}
	select {
	case ds.slots <- struct{}{}:
		defer func() { <-ds.slots }()
	default:
		http.Error(w, "manager busy", 429)
		return
	}
	am := allocBaseAtomosMail()
	initBaseAtomosMailSync(am, ds.process.local, "RuntimeInspector", nil)
	am.manager = req
	if !a.mailbox.pushTail(am.mail) {
		releaseMail(am.mail)
		if am.overloaded {
			http.Error(w, "mailbox busy", http.StatusTooManyRequests)
			return
		}
		http.Error(w, "actor stopped", 409)
		return
	}
	select {
	case <-ctx.Done():
		if a.mailbox.removeOwnedMail(am) {
			releaseMail(am.mail)
			http.Error(w, "expired before execution", 504)
			return
		}
		http.Error(w, "outcome unknown; refresh before retrying", 504)
	case <-am.waitCh:
		http.Error(w, "activation unavailable", 409)
	case out := <-req.result:
		if out.status != 200 {
			http.Error(w, out.message, out.status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", strconv.Quote(out.view.Revision))
		_ = json.NewEncoder(w).Encode(out.view)
	}
}
