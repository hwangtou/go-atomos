//go:build integration && release && rc2

package atomos

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"
	"go.etcd.io/etcd/server/v3/embed"
	"google.golang.org/protobuf/proto"
)

// Unlike a failed client connection, a minority member still accepts TCP
// and serializable reads. It cannot confirm current ownership.
func TestRC2QuorumLoss(t *testing.T) {
	var cfgs [3]*embed.Config
	var members [3]*embed.Etcd
	var cluster []string
	ports := map[int]bool{}
	addr := func() []url.URL {
		for {
			p := reserveLocalPort(t)
			if !ports[p] {
				ports[p] = true
				return []url.URL{{Scheme: "http", Host: fmt.Sprintf("127.0.0.1:%d", p)}}
			}
		}
	}
	for i := range cfgs {
		c := embed.NewConfig()
		c.Dir = t.TempDir()
		c.Name = fmt.Sprintf("voter%d", i)
		c.ListenClientUrls = addr()
		c.AdvertiseClientUrls = c.ListenClientUrls
		c.ListenPeerUrls = addr()
		c.AdvertisePeerUrls = c.ListenPeerUrls
		c.LogLevel = "error"
		c.ElectionMs = 500
		c.TickMs = 50
		cfgs[i] = c
		cluster = append(cluster, c.Name+"="+c.ListenPeerUrls[0].String())
	}
	stop := func(i int) {
		if members[i] != nil {
			members[i].Close()
			members[i] = nil
		}
	}
	t.Cleanup(func() {
		for i := range members {
			stop(i)
		}
	})
	start := func(i int) {
		c := cfgs[i]
		c.InitialCluster = strings.Join(cluster, ",")
		s, err := embed.StartEtcd(c)
		if err != nil {
			t.Fatal(err)
		}
		members[i] = s
	}
	ready := func(i int) {
		select {
		case <-members[i].Server.ReadyNotify():
		case <-time.After(15 * time.Second):
			t.Fatalf("voter %d not ready", i)
		}
	}
	for i := range members {
		start(i)
	}
	for i := range members {
		ready(i)
	}
	// Retain a follower to avoid a graceful leadership transfer from the minority.
	survivor := 0
	if uint64(members[0].Server.MemberID()) == uint64(members[0].Server.Lead()) {
		survivor = 1
	}
	endpoint := cfgs[survivor].ListenClientUrls[0].Host
	cli, err := clientv3.New(clientv3.Config{Endpoints: []string{endpoint}, DialTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	p := movementNode(t, &embeddedEtcd{endpoint: endpoint}, "keeper", true, nil)
	callHandler(p, func(_ ID, _ Atomos, _ proto.Message) (proto.Message, error) {
		return &ForTestGreetingO{Nested: &ForTestData{Name: "ok"}}, nil
	})
	old := movementSpawn(t, p, "ledger")
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	pin, err := NewForTestAtomosRef(p.local, "ledger").Pin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer pin.Close()
	call := func() error {
		child, done := context.WithTimeout(ctx, time.Second)
		defer done()
		_, e := pin.Greeting(child, p.local, rcMessage("read"))
		return e
	}
	if err = call(); err != nil {
		t.Fatal(err)
	}
	if err = p.SaveActorCheckpoint(ctx, old, []byte("before")); err != nil {
		t.Fatal(err)
	}
	first, second := (survivor+1)%3, (survivor+2)%3
	if uint64(members[first].Server.MemberID()) == uint64(members[first].Server.Lead()) {
		first, second = second, first
	}
	stop(second)
	if e := call(); e != nil {
		t.Fatal("lost service with quorum", e)
	}
	stop(first)
	startLoss := time.Now()
	minority, done := context.WithTimeout(ctx, time.Second)
	_, err = cli.Get(minority, "/", clientv3.WithSerializable())
	done()
	if err != nil {
		t.Fatal("minority unreachable", err)
	}
	wait := func(want bool) {
		until := time.Now().Add(12 * time.Second)
		for time.Now().Before(until) {
			r := p.Readiness()
			if r.Serving == want && r.Placement == want {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("expected serving and placement %t: %+v", want, p.Readiness())
	}
	wait(false)
	if call() == nil {
		t.Fatal("minority admitted actor request")
	}
	write, done := context.WithTimeout(ctx, time.Second)
	err = p.SaveActorCheckpoint(write, old, []byte("minority"))
	done()
	if err == nil {
		t.Fatal("minority acknowledged write")
	}
	t.Logf("minority stayed reachable, closed admission and rejected checkpoint after %s", time.Since(startLoss))
	start(first)
	ready(first)
	start(second)
	ready(second)
	wait(true)
	if err = call(); err != nil {
		t.Fatal("healthy pin did not resume", err)
	}
	data, _, err := p.lifecycle.readCheckpoint(ctx, old)
	if err != nil || string(data) != "before" {
		t.Fatalf("recovered checkpoint %q %v", data, err)
	}
	t.Log("all voters restored, original pin and checkpoint verified")
}
