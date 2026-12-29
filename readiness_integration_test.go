//go:build integration

package atomos

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"
)

// Pause just the ownership stream. Reads, lease renewals and the independent
// membership watch still reach a real etcd server.
type pausedOwnershipClient struct {
	EtcdClient
	paused    atomic.Bool
	compacted atomic.Bool
	replay    atomic.Int64
}

func (c *pausedOwnershipClient) RequestProgress(ctx context.Context) error {
	return c.EtcdClient.(interface{ RequestProgress(context.Context) error }).RequestProgress(ctx)
}

func (c *pausedOwnershipClient) Watch(ctx context.Context, key string, opts ...clientv3.OpOption) clientv3.WatchChan {
	if !strings.HasSuffix(key, "/lifecycle/") {
		return c.EtcdClient.Watch(ctx, key, opts...)
	}
	if rev := c.replay.Swap(0); rev > 0 {
		opts = append(opts, clientv3.WithRev(rev))
	}
	stream := c.EtcdClient.Watch(ctx, key, opts...)
	out := make(chan clientv3.WatchResponse)
	go func() {
		defer close(out)
		for {
			select {
			case <-ctx.Done():
				return
			case rsp, ok := <-stream:
				if !ok {
					return
				}
				if rsp.CompactRevision > 0 {
					c.compacted.Store(true)
				} else if c.paused.Load() {
					continue
				}
				select {
				case <-ctx.Done():
					return
				case out <- rsp:
				}
			}
		}
	}()
	return out
}

func TestOwnershipReadinessStallAndCompaction(t *testing.T) {
	ee := newEmbeddedEtcd(t)
	c := &pausedOwnershipClient{EtcdClient: ee.client}
	p := newShardProcessWithClient(t, ee, "watchProgress", "test", c)
	id, err := SpawnForTestAtomosAtom(p.local, p.local, "watched", &ForTestSpawnArg{})
	if err != nil {
		t.Fatal(err)
	}
	defer id.Release()
	m := p.lifecycle
	wait := func(label string, cond func() bool) {
		t.Helper()
		until := time.Now().Add(12 * time.Second)
		for !cond() {
			if time.Now().After(until) {
				t.Fatalf("%s: %+v", label, p.Readiness())
			}
			time.Sleep(25 * time.Millisecond)
		}
	}
	first := m.progress.Load()
	wait("quiet stream stopped progressing", func() bool {
		if !p.IsHealthy() {
			t.Fatalf("quiet watch: %+v", p.Readiness())
		}
		return m.progress.Load().at.Sub(first.at) > ownerProgressLimit
	})
	c.paused.Store(true)
	lease := m.lease.Load()
	old := m.progress.Load()
	key := m.ownerKey(ForTestAtomosName, "watched")
	deleted, err := c.Delete(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := clientv3.New(clientv3.Config{Endpoints: []string{ee.endpoint}})
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err = raw.Compact(ctx, deleted.Header.Revision); err != nil {
		t.Fatal(err)
	}
	c.replay.Store(old.revision)
	wait("no timeout or no lease renewal", func() bool {
		l := m.lease.Load()
		return !m.watchReady() && l != nil && l.until.After(lease.until)
	})
	if _, err := c.Get(context.Background(), key); err != nil {
		t.Fatal(err)
	}
	r := p.Readiness()
	if !r.Live || r.Serving || r.Placement || p.IsHealthy() || !p.EtcdClusterHealthy() || len(r.Reasons) != 1 || r.Reasons[0] != "ownership_watch_stale" || r.WatchRevision == "" || r.WatchAgeMS < ownerProgressLimit.Milliseconds() {
		t.Fatalf("stalled watch: %+v", r)
	}
	ds := &debugServer{process: p, started: time.Now()}
	for path, expected := range map[string]int{"/livez": 200, "/readyz": 503, "/placementz": 503} {
		w := httptest.NewRecorder()
		ds.handleReadiness(w, httptest.NewRequest("GET", path, nil))
		var observed ClusterReadiness
		if err := json.Unmarshal(w.Body.Bytes(), &observed); err != nil || w.Code != expected || observed.Serving || observed.WatchRevision != r.WatchRevision || len(observed.Reasons) == 0 || observed.Reasons[0] != "ownership_watch_stale" {
			t.Fatalf("%s: HTTP %d %s", path, w.Code, w.Body)
		}
	}
	if n := ds.runtimeSnapshot(); n.Healthy || n.Readiness.Placement || n.Readiness.WatchRevision != r.WatchRevision {
		t.Fatalf("runtime snapshot readiness: %+v", n.Readiness)
	}
	if _, err = id.Greeting(p.local, &ForTestGreetingI{Mode: 1}); !errors.Is(err, ErrOwnershipNotReady) {
		t.Fatalf("delivery: %v", err)
	}
	if _, err = SpawnForTestAtomosAtom(p.local, p.local, "new", &ForTestSpawnArg{}); !errors.Is(err, ErrOwnershipNotReady) {
		t.Fatalf("spawn: %v", err)
	}
	wait("compaction was not exercised", c.compacted.Load)
	if p.IsHealthy() {
		t.Fatal("snapshot alone reopened admission")
	}
	c.paused.Store(false)
	wait("resnapshot did not restore readiness", func() bool { return p.Readiness().Placement })
	if m.cachedOwner(ForTestAtomosName, "watched") != nil || m.progress.Load().revision < deleted.Header.Revision || m.authorize(id.GetIDInfo()) == nil {
		t.Fatal("stale owner survived compaction")
	}
}
