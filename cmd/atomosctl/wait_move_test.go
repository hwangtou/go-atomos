package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/hwangtou/go-atomos/v3/internal/monitor"
)

func moveFixture() []nodeResult {
	n := monitor.Node{Managed: true, Cosmos: "app", Node: "new", Readiness: monitor.Readiness{Serving: true},
		Shards:    []monitor.ShardStatus{{Operation: "op", Target: "new", Owner: "new", Phase: "ready", Fence: "7", Actors: 1}},
		Directory: []monitor.DirectoryEntry{{Element: "E", Atom: "a", Node: "new", State: "running"}}}
	old := n
	old.Node = "old"
	old.Shards = append([]monitor.ShardStatus(nil), n.Shards...)
	n.Actors = []monitor.Actor{{Element: "E", Atom: "a", State: "Waiting", Fence: "7"}}
	return []nodeResult{{Runtime: &old}, {Runtime: &n}}
}

func TestMoveStatus(t *testing.T) {
	check := func(rows []nodeResult) bool {
		status, pending, err := moveStatus(rows, "new", 0, "op")
		return err == nil && pending == "" && status.Fence == "7"
	}
	if !check(moveFixture()) {
		t.Fatal("ready move not recognized")
	}
	for name, change := range map[string]func(*monitor.Node, *monitor.Node){
		"stale fence":        func(_, n *monitor.Node) { n.Actors[0].Fence = "6" },
		"old mailbox":        func(o, n *monitor.Node) { o.Actors = n.Actors },
		"pending":            func(o, _ *monitor.Node) { o.Shards[0].Phase = "transferred" },
		"partial directory":  func(o, _ *monitor.Node) { o.Directory = nil },
		"missing actor":      func(_, n *monitor.Node) { n.Actors = nil },
		"previous operation": func(o, _ *monitor.Node) { o.Shards[0].Operation = "previous" },
		"different cosmos":   func(o, _ *monitor.Node) { o.Cosmos = "other" },
		"target unavailable": func(_, n *monitor.Node) { n.Readiness.Serving = false },
		"identity repeated":  func(o, n *monitor.Node) { o.Node = n.Node },
	} {
		rows := moveFixture()
		change(rows[0].Runtime, rows[1].Runtime)
		if check(rows) {
			t.Errorf("%s accepted", name)
		}
	}
}
func TestWaitMoveTimeoutIsReadOnly(t *testing.T) {
	n := moveFixture()[1].Runtime
	n.Shards[0].Phase = "planned"
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/runtime" || r.Header.Get("X-Atomos-Admin") != "" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		_ = json.NewEncoder(w).Encode(n)
	}))
	defer s.Close()
	t.Setenv("ATOMOS_ADMIN_TOKEN", "separate-admin")
	if managerCLI([]string{"wait-move", s.URL, "new", "0", "op", "50ms"}, io.Discard, io.Discard) == 0 {
		t.Fatal("pending move reported ready")
	}
}
