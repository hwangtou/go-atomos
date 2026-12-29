package atomos

import (
	"context"
	"encoding/json"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hwangtou/go-atomos/v3/internal/memoryetcd"
	"github.com/hwangtou/go-atomos/v3/internal/testclock"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

func TestClusterContractExplicitMode(t *testing.T) {
	r := newTestCosmosRunnable(&IDInfo{Type: IDType_Cosmos, Cosmos: "explicit", Node: "node"})
	if err := r.Check(); err != nil {
		t.Fatal(err)
	}
	r.config.EnableCluster = &CosmosClusterConfig{Enable: true, AllowInsecure: true, OptionalPorts: []int32{0}, EtcdEndpoints: []string{"unused:0"}}
	if CodeOf(r.Check()) != ErrCodeCosmosConfigInvalid {
		t.Fatal("cluster accepted implicit mode")
	}
	for _, mode := range []LifecycleMode{LifecycleModeLegacyUnsafe, LifecycleModePerAtomStrict, LifecycleModePerShardStrict} {
		if err := r.SetLifecycleMode(mode).Check(); err != nil {
			t.Fatal(err)
		}
	}
	if CodeOf(r.SetLifecycleMode(99).Check()) != ErrCodeCosmosConfigInvalid {
		t.Fatal("invalid lifecycle accepted")
	}
	if CodeOf(r.SetLifecycleMode(LifecycleModePerAtomStrict).SetClusterIdentity("a", 0).Check()) != ErrCodeCosmosConfigInvalid {
		t.Fatal("invalid epoch accepted")
	}
}

func TestConcurrentContractCreation(t *testing.T) {
	const cosmos = "firstJoin"
	cli := memoryetcd.NewMemoryEtcd(testclock.NewVirtualClock())
	defer cli.Close()
	type result struct {
		p   *CosmosProcess
		err *Error
	}
	out := make(chan result, 2)
	start := make(chan struct{})
	for _, node := range []string{"a", "b"} {
		p := newTestCosmosProcessAsClusterNode(t, cosmos, node)
		t.Cleanup(func() { _ = p.Stop() })
		p.local.runnable.SetClusterIdentity(node, 7)
		go func() {
			<-start
			out <- result{p, p.joinContract(cli)}
		}()
	}
	close(start)
	first, second := <-out, <-out
	if first.err != nil {
		first, second = second, first
	}
	if first.err != nil || CodeOf(second.err) != ErrCodeCosmosConfigInvalid || second.p.cluster.contractHash != "" {
		t.Fatalf("incompatible first join: %v / %v", first.err, second.err)
	}
	key := contractKey(cosmos)
	read, err := cli.Get(context.Background(), key)
	if err != nil || len(read.Kvs) != 1 || read.Kvs[0].Lease != 0 {
		t.Fatalf("manifest: %v %v", read, err)
	}
	var c clusterContract
	if err := json.Unmarshal(read.Kvs[0].Value, &c); err != nil || c.ClusterID != first.p.local.runnable.clusterID || c.Epoch != 7 || c.ProtocolMin != 3 || c.ProtocolMax != 3 || c.Hash == "" || c.ShardCount == 0 || len(c.Required) == 0 || c.Lifecycle != "legacy-unsafe" {
		t.Fatalf("manifest %+v: %v", c, err)
	}
	if e := first.p.joinContract(cli); e != nil {
		t.Fatal(e)
	}
	for name, mutate := range map[string]func(*clusterContract){
		"protocol":       func(c *clusterContract) { c.ProtocolMax = 2 },
		"capabilities":   func(c *clusterContract) { c.Required = []string{"future-feature"} },
		"hash":           func(c *clusterContract) { c.Hash = "other" },
		"epoch":          func(c *clusterContract) { c.Epoch++ },
		"mode":           func(c *clusterContract) { c.Lifecycle = "per-atom-strict" },
		"count":          func(c *clusterContract) { c.ShardCount++ },
		"authentication": func(c *clusterContract) { c.MutualTLS = true },
	} {
		changed := c
		mutate(&changed)
		buf, err := json.Marshal(changed)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := cli.Put(context.Background(), key, string(buf), 0); err != nil {
			t.Fatal(err)
		}
		if CodeOf(first.p.joinContract(cli)) != ErrCodeCosmosConfigInvalid {
			t.Errorf("accepted incompatible %s", name)
		}
	}
}

func TestClusterContractAuthenticatedRPC(t *testing.T) {
	const cosmos = "contractRPC"
	p := newTestCosmosProcessAsClusterNode(t, cosmos, "target")
	defer p.Stop()
	p.cluster.contractHash = "test-contract"
	p.cluster.mutualTLS = true
	p.cluster.adminNodes = map[string]struct{}{"caller": {}}
	ca := newSecurityTestCA(t)
	cert := writeSecurityTestTLSConfig(t, ca, newSecurityTestLeaf(t, ca, cosmos, "target", true), newSecurityTestLeaf(t, ca, cosmos, "caller", false))
	_, srv, dial, err := getClusterTLSConfigFromFiles(cert)
	if err != nil {
		t.Fatal(err)
	}
	ln, e := net.Listen("tcp", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	var executed atomic.Int32
	count := func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		executed.Add(1)
		return handler(ctx, req)
	}
	server := grpc.NewServer(*srv, grpc.ChainUnaryInterceptor(p.authenticationMiddleware(), p.contractServer, count))
	RegisterAtomosRemoteServiceServer(server, &atomosRemoteService{process: p})
	RegisterWaitProbeServer(server, waitProbeServer{p: p})
	go func() { _ = server.Serve(ln) }()
	defer server.Stop()
	caller := &IDInfo{Type: IDType_Cosmos, Cosmos: cosmos, Node: "caller"}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	valid := metadata.AppendToOutgoingContext(ctx, protocolHeader, "3", contractHeader, p.cluster.contractHash)
	hold, e := SpawnForTestAtomosAtom(p.local, p.local, "hold", &ForTestSpawnArg{})
	if e != nil {
		t.Fatal(e)
	}
	defer hold.Release()
	for cycle := 0; cycle < 2; cycle++ {
		conn, e := grpc.NewClient(ln.Addr().String(), *dial)
		if e != nil {
			t.Fatal(e)
		}
		defer conn.Close()
		client := NewAtomosRemoteServiceClient(conn)
		info := &CosmosRemoteGetElementInfoReq{Element: ForTestAtomosName}
		if _, e = client.GetElementInfo(valid, info); e != nil {
			t.Fatal(e)
		}
		if cycle == 0 {
			if e = p.Drain(30 * time.Second); e != nil {
				t.Fatal(e)
			}
		}
		before := executed.Load()
		reject := func(e error) {
			t.Helper()
			if status.Code(e) != codes.FailedPrecondition || executed.Load() != before {
				t.Fatalf("cycle %d, invalid RPC passed admission: %v, handlers=%d", cycle, e, executed.Load())
			}
		}
		for _, bad := range []context.Context{
			ctx, metadata.AppendToOutgoingContext(ctx, protocolHeader, "2", contractHeader, p.cluster.contractHash),
			metadata.AppendToOutgoingContext(ctx, protocolHeader, "3", contractHeader, "other"),
			metadata.AppendToOutgoingContext(valid, protocolHeader, "3"),
		} {
			_, e = client.GetElementInfo(bad, info)
			reject(e)
			_, e = client.AsyncOnMessageCallback(bad, &CosmosRemoteAsyncOnMessageCallbackReq{CallerId: caller})
			reject(e)
			_, e = NewWaitProbeClient(conn).Inspect(bad, &WaitQuery{})
			reject(e)
			_, e = client.DrainNode(bad, &CosmosRemoteDrainNodeReq{})
			reject(e)
			_, e = client.TryKilling(bad, &CosmosRemoteTryKillingReq{})
			reject(e)
		}
		for _, args := range []*CosmosArgs{nil, {}, {ProtocolVersion: 2}} {
			_, e = client.SyncMessagingByName(valid, &CosmosRemoteSyncMessagingByNameReq{CallerId: caller, CosmosArgs: args})
			reject(e)
		}
		if _, e = client.GetElementInfo(valid, info); e != nil || executed.Load() != before+1 {
			t.Fatalf("valid call after rejected requests: %v", e)
		}
		_ = conn.Close()
	}
}
