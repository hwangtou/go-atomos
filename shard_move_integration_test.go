//go:build integration

package atomos

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/hwangtou/go-atomos/v3/internal/monitor"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
)

func (a *testRunnableAtom) InspectRuntime() (json.RawMessage, error) {
	return json.Marshal(a.recoveryValue)
}
func (a *testRunnableAtom) UpdateRuntime(b json.RawMessage) error {
	return json.Unmarshal(b, &a.recoveryValue)
}

func movementNode(t *testing.T, ee *embeddedEtcd, node string, manual bool, fail *atomic.Bool, setup ...func(*CosmosRunnable)) *CosmosProcess {
	t.Helper()
	const cosmos = "handoff"
	p, err := newCosmosProcess(cosmos, node, &reproLogger{})
	if err != nil {
		t.Fatal(err)
	}
	r := newTestCosmosRunnable(&IDInfo{Type: IDType_Cosmos, Cosmos: cosmos, Node: node}).SetLifecycleMode(LifecycleModePerShardStrict).SetLifecycleShardCount(1)
	r.SetShardPlacement(ShardPlacement{Weight: 1, Capacity: 8, ManualSteps: manual})
	r.SetActorRecovery(ForTestAtomosName, ActorRecovery{
		ModeFor: func(name string) RecoveryMode {
			switch name {
			case "fragile":
				return MemoryOnly
			case "cache":
				return Disposable
			}
			return Checkpointed
		},
		Snapshot: func(a Atomos) ([]byte, error) { return []byte(a.(*testRunnableAtom).recoveryValue), nil },
		Validate: func(name string, b []byte) error {
			if len(b) == 0 || string(b) == "invalid" {
				return errors.New("invalid")
			}
			return nil
		},
		Prepare: func(id *IDInfo, w uint64, b []byte) (proto.Message, error) {
			if id.Atom == "ledger" && fail != nil && fail.Swap(false) {
				return nil, errors.New("interrupted")
			}
			if w < 2 {
				return nil, fmt.Errorf("stale writer %d", w)
			}
			return &ForTestSpawnArg{Name: string(b)}, nil
		},
	})
	r.config.EnableCluster = &CosmosClusterConfig{Enable: true, EtcdEndpoints: []string{ee.endpoint}, OptionalPorts: []int32{int32(reserveLocalPort(t))}, AllowInsecure: true}
	r.config.Customize = map[string][]byte{configKeyClusterAdvertiseIP: []byte("127.0.0.1"), configKeyDebugServer: []byte("127.0.0.1:0"), configKeyDebugServerToken: []byte("reader")}
	r.SetRuntimeEditor("editor", "local-integration-editor-token").SetClusterAdministrator("ops", "local-integration-administrator")
	for _, f := range setup {
		f(r)
	}
	if err := p.Start(r); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Stop() })
	return p
}
func movementSpawn(t *testing.T, p *CosmosProcess, name string) *IDInfo {
	t.Helper()
	id, tracker, e := p.local.CosmosSpawnAtom(p.local, ForTestAtomosName, name, &ForTestSpawnArg{Name: "saved-" + name})
	if e != nil {
		t.Fatal(e)
	}
	defer tracker.Release()
	return id.GetIDInfo()
}
func approveTestMove(t *testing.T, p *CosmosProcess, abort bool) ShardMove {
	t.Helper()
	plan, err := p.PreviewShardMove(context.Background(), 0, p.local.GetNodeName(), abort)
	if err != nil || len(plan.Blockers) != 0 {
		t.Fatalf("preview %+v %v", plan, err)
	}
	move, err := p.ApproveShardMove(context.Background(), plan, "operator")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = p.ApproveShardMove(context.Background(), plan, "operator"); err == nil {
		t.Fatal("replayed stale preview")
	}
	return move
}
func advanceTestMove(t *testing.T, p *CosmosProcess, id, phase string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	j, e := p.AdvanceShardMove(ctx, 0, id)
	if e != nil || j.Phase != phase {
		t.Fatalf("wanted %s: %+v, %v", phase, j, e)
	}
}
func TestManagedShardHandoff(t *testing.T) {
	ee := newEmbeddedEtcd(t)
	ctx := context.Background()
	a := movementNode(t, ee, "alpha", true, nil)
	old := movementSpawn(t, a, "ledger")
	movementSpawn(t, a, "cache")
	b := movementNode(t, ee, "bravo", true, nil)
	var failure atomic.Bool
	c := movementNode(t, ee, "charlie", true, &failure)
	if node, err := b.lifecycle.place(ctx, ForTestAtomosName, "new", ""); err != nil || node != "alpha" {
		t.Fatalf("adding capacity shifted ownership: %s %v", node, err)
	}
	direct, er := a.lifecycle.localActor(old)
	if er != nil {
		t.Fatal(er)
	}
	if err := a.SaveActorCheckpoint(ctx, old, []byte("invalid")); err == nil {
		t.Fatal("bad checkpoint accepted")
	}
	for _, phase := range []string{"planned", "quiesced", "checkpointed"} {
		op := approveTestMove(t, c, false)
		if phase != "planned" {
			advanceTestMove(t, a, op.ID, "quiesced")
		}
		if phase == "checkpointed" {
			advanceTestMove(t, a, op.ID, "checkpointed")
		}
		if _, err := a.local.CosmosLookupAtom(ForTestAtomosName, "ledger"); err != nil {
			t.Fatal(err)
		}
		if _, err := b.AdvanceShardMove(ctx, 0, op.ID); err == nil {
			t.Fatal("unrelated process advanced move")
		}
		approveTestMove(t, a, true)
		if err := a.lifecycle.authorize(old); err != nil {
			t.Fatal(err)
		}
	}
	op := approveTestMove(t, c, false)
	advanceTestMove(t, a, op.ID, "quiesced")
	if _, err := direct.SyncMessagingByName(a.local, "Greeting", &ForTestGreetingI{}); err == nil {
		t.Fatal("quiesced source admitted work")
	}
	advanceTestMove(t, a, op.ID, "checkpointed")
	advanceTestMove(t, c, op.ID, "transferred")
	if err := a.SaveActorCheckpoint(ctx, old, []byte("stale")); err == nil {
		t.Fatal("stale writer accepted")
	}
	abort, err := a.PreviewShardMove(ctx, 0, "alpha", true)
	if err != nil || len(abort.Blockers) == 0 {
		t.Fatal("unsafe rollback allowed")
	}
	failure.Store(true)
	if _, err := c.AdvanceShardMove(ctx, 0, op.ID); err == nil {
		t.Fatal("injected restore failure ignored")
	}
	for _, phase := range []string{"restored", "ready"} {
		for _, name := range []string{"ledger", "cache"} {
			got, err := b.local.CosmosLookupAtom(ForTestAtomosName, name)
			if err != nil || got.State != AtomLifecycleState_AtomLifecycleStateSpawning {
				t.Fatalf("published before all restored: %+v %v", got, err)
			}
		}
		advanceTestMove(t, c, op.ID, phase)
	}
	advanceTestMove(t, c, op.ID, "ready")
	advanceTestMove(t, a, op.ID, "ready")
	got, err := b.local.CosmosLookupAtom(ForTestAtomosName, "ledger")
	if err != nil || got.Id.Node != "charlie" || got.Id.Fence <= old.Fence {
		t.Fatalf("replacement %+v %v", got, err)
	}
	waitDSTLifecycle(t, func() bool { return c.lifecycle.authorize(got.Id) == nil }, "target never admitted")
	replacement, err := c.lifecycle.localActor(got.Id)
	if err != nil || replacement.atomos.instance.(*testRunnableAtom).recoveryValue != "saved-ledger" {
		t.Fatalf("checkpoint lost: %v", err)
	}
	if err = c.SaveActorCheckpoint(ctx, got.Id, []byte("new")); err != nil {
		t.Fatal(err)
	}
	if err = a.SaveActorCheckpoint(ctx, old, []byte("stale")); err == nil {
		t.Fatal("obsolete writer accepted after publish")
	}
	if err = a.Drain(30 * time.Second); err != nil {
		t.Fatal(err)
	}
	movementSpawn(t, c, "fragile")
	blocked, err := b.PreviewShardMove(ctx, 0, "bravo", false)
	if err != nil || len(blocked.Blockers) == 0 {
		t.Fatalf("memory-only actor not blocked: %+v %v", blocked, err)
	}
	if _, err = b.ApproveShardMove(ctx, blocked, "operator"); err == nil {
		t.Fatal("blocked plan approved")
	}
}

func TestManagedCrashRecovery(t *testing.T) {
	ee := newEmbeddedEtcd(t)
	ctx := context.Background()
	a := movementNode(t, ee, "primary", true, nil)
	old := movementSpawn(t, a, "ledger")
	movementSpawn(t, a, "cache")
	b := movementNode(t, ee, "secondary", true, nil)
	c := movementNode(t, ee, "standby", true, nil)
	if e := a.SaveActorCheckpoint(ctx, old, []byte("before-crash")); e != nil {
		t.Fatal(e)
	}
	revoke := func(p *CosmosProcess) {
		lease, ok := p.lifecycle.currentLease()
		if !ok {
			t.Fatal("missing lease")
		}
		if _, err := ee.client.Revoke(ctx, lease); err != nil {
			t.Fatal(err)
		}
	}
	revoke(a)
	if e := a.SaveActorCheckpoint(ctx, old, []byte("obsolete")); e == nil {
		t.Fatal("write accepted without lease")
	}
	op := approveTestMove(t, b, false)
	if op.Phase != "checkpointed" {
		t.Fatal(op)
	}
	advanceTestMove(t, b, op.ID, "transferred")
	revoke(b)
	op = approveTestMove(t, c, false)
	for _, s := range []string{"transferred", "restored", "ready"} {
		advanceTestMove(t, c, op.ID, s)
	}
	got, err := c.local.CosmosLookupAtom(ForTestAtomosName, "ledger")
	if err != nil || got.Id.Fence < old.Fence+2 {
		t.Fatalf("did not refence %+v %v", got, err)
	}
	local, err := c.lifecycle.localActor(got.Id)
	if err != nil || local.atomos.instance.(*testRunnableAtom).recoveryValue != "before-crash" {
		t.Fatal("crash recovery lost state")
	}
}

func TestManagedAdministratorAndAutomaticHandoff(t *testing.T) {
	ee := newEmbeddedEtcd(t)
	a := movementNode(t, ee, "west", false, nil)
	old := movementSpawn(t, a, "ledger")
	b := movementNode(t, ee, "east", false, nil)
	c := movementNode(t, ee, "north", false, nil)
	const editor = "local-integration-editor-token"
	const admin = "local-integration-administrator"
	do := func(p *CosmosProcess, path, method, credential, revision string, want int, out any) {
		t.Helper()
		req, err := http.NewRequest(method, "http://"+p.debugServer.addr()+path, strings.NewReader(`"edited"`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer reader")
		req.Header.Set("Content-Type", "application/json")
		if revision != "" {
			req.Header.Set("If-Match", strconv.Quote(revision))
		}
		if method == "PUT" {
			req.Header.Set("X-Atomos-Editor", credential)
		} else {
			req.Header.Set("X-Atomos-Admin", credential)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != want {
			t.Fatalf("%s %s: got %d want %d", method, path, res.StatusCode, want)
		}
		if out != nil {
			if err := json.NewDecoder(res.Body).Decode(out); err != nil {
				t.Fatal(err)
			}
		}
	}
	actor := "/actor?element=" + ForTestAtomosName + "&atom=ledger"
	var before monitor.View
	do(a, actor, "GET", "", "", 200, &before)
	do(a, actor, "PUT", "", before.Revision, 403, nil)
	do(a, actor, "PUT", admin, before.Revision, 403, nil)
	const path = "/shard?shard=0&target=east&action=preview"
	var plan ShardPlan
	do(b, path, "GET", "", "", 200, &plan)
	if len(plan.Actors) != 1 || len(plan.Blockers) > 0 {
		t.Fatalf("preview %+v", plan)
	}
	do(b, path, "POST", "", plan.Revision, 403, nil)
	do(b, path, "POST", editor, plan.Revision, 403, nil)
	do(b, path, "POST", admin, "", 428, nil)
	do(c, path, "POST", admin, plan.Revision, 400, nil)
	var op ShardMove
	do(b, path, "POST", admin, plan.Revision, 200, &op)
	do(b, path, "POST", admin, plan.Revision, 409, nil)
	deadline := time.Now().Add(20 * time.Second)
	for {
		v, err := c.lifecycle.view(context.Background(), 0)
		if err != nil {
			t.Fatal(err)
		}
		j := v.moves[0]
		if j.Phase == "ready" && b.lifecycle.authorize(j.Next[0].ID) == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("stalled operation %+v", j)
		}
		time.Sleep(100 * time.Millisecond)
	}
	var status monitor.Node
	do(c, "/runtime", "GET", "", "", 200, &status)
	if len(status.Shards) != 1 || status.Shards[0].Owner != "east" || status.Shards[0].Operation != op.ID || len(status.Changes) < 6 || len(status.Directory) != 1 {
		t.Fatalf("incomplete manager view %+v", status)
	}
	do(b, actor, "PUT", editor, before.Revision, 412, nil)
	var after monitor.View
	do(b, actor, "GET", "", "", 200, &after)
	if string(after.Data) != string(before.Data) || after.Revision == before.Revision {
		t.Fatal("stale edit affected replacement")
	}
	do(b, actor, "PUT", editor, after.Revision, 200, nil)
	if err := a.SaveActorCheckpoint(context.Background(), old, []byte("old")); err == nil {
		t.Fatal("obsolete checkpoint")
	}
}

// Exercise loss of the coordinating process, including the window after
// restore but before publishing readiness. Every retry reads only etcd.
func TestManagedInterruptedPhases(t *testing.T) {
	for _, phase := range []string{"planned", "quiesced", "checkpointed", "transferred", "restored"} {
		t.Run(phase, func(t *testing.T) {
			ctx := context.Background()
			ee := newEmbeddedEtcd(t)
			source := movementNode(t, ee, "source", true, nil)
			old := movementSpawn(t, source, "ledger")
			if err := source.SaveActorCheckpoint(ctx, old, []byte("last-committed")); err != nil {
				t.Fatal(err)
			}
			dst := movementNode(t, ee, "target", true, nil)
			alternate := movementNode(t, ee, "alternate", true, nil)
			op := approveTestMove(t, dst, false)
			lost := source
			expected := "last-committed"
			for _, stage := range []string{"planned", "quiesced", "checkpointed", "transferred", "restored"} {
				if stage == "checkpointed" {
					expected = "saved-ledger"
				}
				if stage == "transferred" {
					lost = dst
				}
				if stage != "planned" {
					advanceTestMove(t, lost, op.ID, stage)
				}
				if stage == phase {
					break
				}
			}
			lease, ok := lost.lifecycle.currentLease()
			if !ok {
				t.Fatal("missing lease")
			}
			if _, err := ee.client.Revoke(ctx, lease); err != nil {
				t.Fatal(err)
			}
			next := approveTestMove(t, alternate, false)
			for _, s := range []string{"transferred", "restored", "ready"} {
				advanceTestMove(t, alternate, next.ID, s)
			}
			got, err := alternate.local.CosmosLookupAtom(ForTestAtomosName, "ledger")
			if err != nil || got.Id.Fence <= old.Fence {
				t.Fatalf("replacement: %+v %v", got, err)
			}
			if lost == dst && got.Id.Fence < old.Fence+2 {
				t.Fatal("destination generation was reused")
			}
			actor, err := alternate.lifecycle.localActor(got.Id)
			if err != nil || actor.atomos.instance.(*testRunnableAtom).recoveryValue != expected {
				t.Fatalf("expected %q, err %v", expected, err)
			}
			if _, err := dst.AdvanceShardMove(ctx, 0, op.ID); err == nil {
				t.Fatal("superseded operation resumed")
			}
			if err = source.SaveActorCheckpoint(ctx, old, []byte("late")); err == nil {
				t.Fatal("obsolete write")
			}
		})
	}
}
