package atomos

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/hwangtou/go-atomos/v3/internal/monitor"
	"google.golang.org/protobuf/proto"
)

func (a *debugAtomDev) InspectRuntime() (json.RawMessage, error) {
	return json.Marshal(map[string]string{"name": a.name})
}
func (a *debugAtomDev) UpdateRuntime(data json.RawMessage) error {
	var v map[string]string
	if json.Unmarshal(data, &v) != nil || len(v) != 1 || v["name"] == "" {
		return errors.New("invalid name")
	}
	a.name = v["name"]
	return nil
}

func TestRuntimeManager(t *testing.T) {
	const secret = "editor-only-test-credential-123"
	p, err := newCosmosProcess("demo", "edge", &reproLogger{})
	if err != nil {
		t.Fatal(err)
	}
	d := &debugDev{}
	impl := NewImplementationFromDeveloper(d)
	impl.Interface = NewInterfaceFromDeveloper(debugElemName, d)
	impl.Interface.ElementSpawner = func(ElementSelfID, Atomos, proto.Message, ...ArgsForBaseAtomos) error { return nil }
	impl.Interface.AtomSpawner = func(AtomSelfID, Atomos, proto.Message, proto.Message, ...ArgsForBaseAtomos) error { return nil }
	impl.ElementHandlers = map[string]MessageHandler{}
	impl.AtomHandlers = map[string]MessageHandler{}
	r := (&CosmosRunnable{}).SetConfig(&Config{Cosmos: "demo", Node: "edge", EnableElements: []string{debugElemName}, Customize: map[string][]byte{configKeyDebugServer: []byte("127.0.0.1:0"), configKeyDebugServerToken: []byte("reader")}}).SetMainScript(&debugMainScript{}).SetRuntimeEditor("ops", secret).AddElementImplementationWithSpawn(impl)
	const shared = "same-key-cannot-grant-both-roles"
	for _, admin := range []bool{false, true} {
		cfg := &Config{Cosmos: "demo", Node: "edge", Customize: map[string][]byte{configKeyDebugServerToken: []byte(shared)}}
		conflict := (&CosmosRunnable{}).SetConfig(cfg).SetMainScript(&debugMainScript{}).SetRuntimeEditor("edit", shared)
		if admin {
			cfg.Customize[configKeyDebugServerToken] = []byte("viewer")
			conflict.SetClusterAdministrator("admin", shared)
		}
		if err := conflict.Check(); err == nil || !strings.Contains(err.Error(), "secrets must differ") {
			t.Fatalf("shared credential accepted: %v", err)
		}
	}
	if e := p.Start(r); e != nil {
		t.Fatal(e)
	}
	defer p.Stop()
	elem, e := p.local.getLocalElement(debugElemName)
	if e != nil {
		t.Fatal(e)
	}
	_, tr, spawnErr := elem.SpawnAtom(p.local, debugAtomName, nil, nil)
	if spawnErr != nil {
		t.Fatal(spawnErr)
	}
	defer tr.Release()
	addr := "http://" + p.debugServer.addr()
	path := "/actor?element=debugElem&atom=debugAtom"
	call := func(method, path, user, admin, rev, data string, status int) []byte {
		t.Helper()
		req, _ := http.NewRequest(method, addr+path, strings.NewReader(data))
		req.Header.Set("Authorization", "Bearer "+user)
		req.Header.Set("X-Atomos-Editor", admin)
		req.Header.Set("Content-Type", "application/json")
		if rev != "" {
			req.Header.Set("If-Match", fmt.Sprintf("%q", rev))
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != status {
			t.Fatalf("expected %d got %d %s", status, resp.StatusCode, body)
		}
		return body
	}
	call("GET", path, "wrong", "", "", "", 401)
	var n monitor.Node
	if err := json.Unmarshal(call("GET", "/runtime", "reader", "", "", "", 200), &n); err != nil || n.Node != "edge" || len(n.Actors) != 2 {
		t.Fatalf("snapshot: %v %+v", err, n)
	}
	for _, path := range []string{"/livez", "/readyz", "/placementz"} {
		call("GET", path, "wrong", "", "", "", 401)
		var ready ClusterReadiness
		if e := json.Unmarshal(call("GET", path, "reader", "", "", "", 200), &ready); e != nil || !ready.Live || !ready.Serving || !ready.Placement || !n.Readiness.Placement {
			t.Fatalf("%s: %+v %v", path, ready, e)
		}
	}
	for _, route := range []string{"waits", "deadlocks", "slow-handlers"} {
		call("GET", "/debug/atomos/"+route, "reader", "", "", "", 200)
	}
	var v monitor.View
	if err := json.Unmarshal(call("GET", path, "reader", "", "", "", 200), &v); err != nil || v.Revision == "" {
		t.Fatal(err)
	}
	rev := v.Revision
	const body = `{"name":"updated"}`
	call("PUT", path, "reader", "reader", rev, body, 403)
	call("PUT", path, "reader", shared, rev, body, 403)
	for _, header := range []string{"X-Atomos-Editor", "X-Atomos-Admin", "If-Match"} {
		req, _ := http.NewRequest("PUT", addr+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer reader")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("If-Match", fmt.Sprintf("%q", rev))
		req.Header.Set("X-Atomos-Editor", secret)
		req.Header.Add(header, "second")
		rsp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		rsp.Body.Close()
		if rsp.StatusCode != http.StatusBadRequest || rsp.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("%s: %v", header, rsp.Status)
		}
	}
	call("PUT", path, "reader", secret, "", body, 428)
	call("PUT", path, "reader", secret, rev, "{", 400)
	call("PUT", path, "reader", secret, rev, `{"other":42}`, 422)
	if err := json.Unmarshal(call("GET", path, "reader", "", "", "", 200), &v); err != nil {
		t.Fatal(err)
	}
	rev = v.Revision
	call("PUT", path, "reader", secret, rev, body, 200)
	call("PUT", path, "reader", secret, rev, `{"name":"stale"}`, 412)
	if err := json.Unmarshal(call("GET", path, "reader", "", "", "", 200), &v); err != nil || string(v.Data) != body {
		t.Fatalf("readback: %v %s", err, v.Data)
	}
}

func TestDeadlock_Continuation(t *testing.T) {
	testElementLocalAtomSpawnHelper(t, func(p *CosmosProcess) {
		elem, e := p.local.getLocalElement(ForTestAtomosName)
		if e != nil {
			t.Fatal(e)
		}
		a, b := spawnTestAtom(t, elem, "one"), spawnTestAtom(t, elem, "two")
		b.remoteHook = matrixCallAtom(t, "one", 1, time.Second)
		elem.elemImpl.AtomHandlers["Continue"] = func(_ ID, _ Atomos, _ proto.Message) (proto.Message, error) {
			return Then(b.self, "Greeting", &ForTestGreetingI{Mode: 5}, time.Second, func(msg *ForTestGreetingO, err error) (*ForTestGreetingO, error) {
				if p.executing() != a.self.(*AtomLocal).atomos {
					return nil, errors.New("wrong mailbox")
				}
				return msg, err
			})
		}
		out, err := a.self.SyncMessagingByName(p.local, "Continue", &ForTestGreetingI{}, ArgBaseAtomosTimeout(2*time.Second))
		if err != nil || out == nil || a.self.AsyncCallbackPending() != 0 {
			t.Fatalf("continuation: %v %v", out, err)
		}
		elem.elemImpl.AtomHandlers["Expire"] = func(_ ID, _ Atomos, _ proto.Message) (proto.Message, error) {
			return Then(b.self, "Greeting", &ForTestGreetingI{Mode: 1}, 30*time.Millisecond, func(msg *ForTestGreetingO, err error) (*ForTestGreetingO, error) {
				t.Error("late callback ran")
				return msg, err
			})
		}
		b.greetingGate = make(chan struct{})
		_, err = a.self.SyncMessagingByName(p.local, "Expire", &ForTestGreetingI{})
		close(b.greetingGate)
		if CodeOf(err) != ErrCodeAtomosPushTimeoutHandling || a.self.AsyncCallbackPending() != 0 {
			t.Fatalf("expiry: %v", err)
		}
	})
}

func TestDeadlock_HaltAndRank(t *testing.T) {
	testElementLocalAtomSpawnHelper(t, func(p *CosmosProcess) {
		elem, e := p.local.getLocalElement(ForTestAtomosName)
		if e != nil {
			t.Fatal(e)
		}
		a := spawnTestAtom(t, elem, "one")
		a.remoteHook = func(self AtomSelfID) *Error { return asError(self.Kill(self, ArgBaseAtomosWaitKilled())) }
		_, err := a.self.SyncMessagingByName(p.local, "Greeting", &ForTestGreetingI{Mode: 5})
		if CodeOf(err) != ErrCodeIDFirstSyncCallDeadlock {
			t.Fatalf("blocking self-halt: %v", err)
		}
		p.local.runnable.SetSyncRanks(map[string]int{ForTestAtomosName: 1})
		_, err = a.self.SyncMessagingByName(p.local, "Greeting", &ForTestGreetingI{Mode: 2})
		if CodeOf(err) != ErrCodeFrameworkIncorrectUsage {
			t.Fatalf("rank: %v", err)
		}
	})
}

func TestDeadlock_Watchdog(t *testing.T) {
	p, err := newCosmosProcess("demo", "watchdog", &reproLogger{})
	if err != nil {
		t.Fatal(err)
	}
	alert := make(chan struct{}, 1)
	r := (&CosmosRunnable{}).SetConfig(&Config{Cosmos: "demo", Node: "watchdog", EnableElements: []string{ForTestAtomosName}}).
		SetMainScript(&debugMainScript{}).SetHandlerWatchdog(40 * time.Millisecond).
		SetDeadlockHook(func(e *DeadlockEvent) {
			if e.Kind == DeadlockEventSlowHandler {
				select {
				case alert <- struct{}{}:
				default:
				}
			}
		}).
		AddElementImplementationWithSpawn(GetForTestAtomosImplement(&testRunnableDev{}))
	if e := p.Start(r); e != nil {
		t.Fatal(e)
	}
	defer p.Stop()
	elem, e := p.local.getLocalElement(ForTestAtomosName)
	if e != nil {
		t.Fatal(e)
	}
	a := spawnTestAtom(t, elem, "watch")
	gate := make(chan struct{})
	a.greetingGate = gate
	call := func() error {
		_, e := a.self.SyncMessagingByName(p.local, "Greeting", &ForTestGreetingI{Mode: 1}, ArgBaseAtomosTimeout(time.Second))
		return e
	}
	done := make(chan error, 1)
	go func() { done <- call() }()
	select {
	case <-alert:
	case <-time.After(time.Second):
		close(gate)
		t.Fatal("missing alert")
	}
	e2 := call()
	close(gate)
	if !errors.Is(e2, ErrHandlerBusy) {
		t.Fatalf("quarantined admission got %v", e2)
	}
	if e := <-done; e != nil {
		t.Fatal(e)
	}
	if e := call(); e != nil {
		t.Fatalf("did not recover: %v", e)
	}
}
