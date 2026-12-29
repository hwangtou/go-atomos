package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hwangtou/go-atomos/v3/internal/monitor"
)

func TestClusterRegistryAndApproval(t *testing.T) {
	t.Setenv("ATOMOS_DEBUG_TOKEN", "viewer")
	t.Setenv("ATOMOS_ADMIN_TOKEN", "admin")
	t.Setenv("ATOMOS_EDITOR_TOKEN", "editor")
	var changes atomic.Int32
	var contacted atomic.Bool
	untrusted := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { contacted.Store(true) }))
	defer untrusted.Close()
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer viewer" || r.Header.Get("X-Atomos-Editor") != "" {
			t.Error("credential mixup")
		}
		if r.Method != "POST" && r.Header.Get("X-Atomos-Admin") != "" {
			t.Error("admin credential leaked to viewer path")
		}
		if r.URL.Path == "/runtime" {
			_ = json.NewEncoder(w).Encode(monitor.Node{Node: "east", Cosmos: "demo", Peers: []string{untrusted.URL}, Administer: true, Managed: true})
			return
		}
		if r.URL.Path != "/shard" || r.URL.Query().Get("target") != "east" {
			t.Error("bad target")
			return
		}
		if r.URL.Query().Get("shard") == "9" {
			http.Redirect(w, r, untrusted.URL, 307)
			return
		}
		if r.Method == "POST" {
			if r.Header.Get("X-Atomos-Admin") != "admin" || r.Header.Get("If-Match") != `"revision"` {
				t.Error("missing admin or preview")
			}
			changes.Add(1)
		}
		_, _ = io.WriteString(w, `{"Shard":5,"Target":"east","Revision":"revision"}`)
	}))
	defer node.Close()
	path := filepath.Join(t.TempDir(), "registry.json")
	b, _ := json.Marshal([]endpoint{{"demo", "east", node.URL}})
	if e := os.WriteFile(path, b, 0600); e != nil {
		t.Fatal(e)
	}
	f, e := newFleet("@" + path)
	if e != nil {
		t.Fatal(e)
	}
	nodes := f.poll(context.Background())
	if len(nodes[0].Missing) != 1 || !nodes[0].Runtime.Administer {
		t.Fatal(nodes)
	}
	cli := func(args ...string) string {
		var out, stderr bytes.Buffer
		if code := run(args, &out, &stderr); code != 0 {
			t.Fatal(stderr.String())
		}
		return strings.TrimSpace(out.String())
	}
	ui := f.console("session")
	console := func(method string) string {
		r := httptest.NewRequest(method, "/shard?node=0&target=east&shard=5&action=preview", nil)
		r.Header.Set("Authorization", "Bearer session")
		r.Header.Set("If-Match", `"revision"`)
		w := httptest.NewRecorder()
		ui.ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatalf("status %d %s", w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	if cli("preview", "@"+path, "east", "5", "preview") != console("GET") || cli("apply", "@"+path, "east", "5", "preview", "revision") != console("POST") || changes.Load() != 2 {
		t.Fatal("manager transports diverged")
	}
	if status, _ := f.shardRequest(context.Background(), 0, "POST", "east", "9", "preview", `"revision"`); status != 307 {
		t.Fatal("followed redirect")
	}
	f.admin = ""
	if status, _ := f.shardRequest(context.Background(), 0, "POST", "east", "5", "preview", `"revision"`); status != 403 {
		t.Fatal("viewer could approve")
	}
	if contacted.Load() {
		t.Fatal("sent request to an untrusted endpoint")
	}
	f.registry[0].Node = "wrong"
	if rows := f.poll(context.Background()); rows[0].Runtime != nil {
		t.Fatal("ignored registry mismatch")
	}
}

func TestFleetWaitPath(t *testing.T) {
	rows := []nodeResult{
		{Runtime: &monitor.Node{Cosmos: "x", Waits: []monitor.Wait{{From: "A", To: "B"}}}},
		{Runtime: &monitor.Node{Cosmos: "x", Waits: []monitor.Wait{{From: "B", To: "C"}, {From: "C", To: "A"}}}},
		{Runtime: &monitor.Node{Cosmos: "y", Waits: []monitor.Wait{{From: "B", To: "D"}}}},
	}
	joinWaits(rows)
	if rows[0].Runtime.WaitPaths[0] != "A → B → C → A" {
		t.Fatal(rows[0].Runtime.WaitPaths)
	}
}
