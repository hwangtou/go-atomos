//go:build integration

package atomos

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"
)

func TestClusterContractJoinAndDiscovery(t *testing.T) {
	const cosmos = "contractJoin"
	ee := newEmbeddedEtcd(t)
	p := newShardLifecycleProcess(t, ee, cosmos, "active")
	r := newTestCosmosRunnable(&IDInfo{Type: IDType_Cosmos, Cosmos: cosmos, Node: "other"}).
		SetLifecycleMode(LifecycleModePerShardStrict).SetLifecycleShardCount(2)
	r.config.EnableCluster = &CosmosClusterConfig{Enable: true, AllowInsecure: true, EtcdEndpoints: []string{ee.endpoint}, OptionalPorts: []int32{0}}
	r.config.Customize = map[string][]byte{configKeyClusterAdvertiseIP: []byte("127.0.0.1")}
	other, err := newCosmosProcess(cosmos, "other", &reproLogger{})
	if err != nil {
		t.Fatal(err)
	}
	if e := other.Start(r); CodeOf(e) != ErrCodeCosmosConfigInvalid {
		if e == nil {
			_ = other.Stop()
		}
		t.Fatalf("incompatible join: %v", e)
	}
	keys, e := ee.client.Get(context.Background(), etcdCosmosNodeLockURI(cosmos, "other"), clientv3.WithPrefix())
	if e != nil || len(keys.Kvs) > 0 || other.cluster.grpcServer != nil {
		t.Fatalf("rejected node advertised: %v %v", keys, e)
	}

	const node = "peer"
	key := etcdCosmosNodeVersionURI(cosmos, node, 123)
	info := &CosmosNodeVersionInfo{Node: node, Id: &IDInfo{Type: IDType_Cosmos, Node: node, Cosmos: cosmos}, Address: "127.0.0.1:1", StartupId: 10, State: ClusterNodeState_Started}
	writeLockInfo(t, ee.client, etcdCosmosNodeLockURI(cosmos, node), &CosmosNodeVersionLock{Current: 123, Versions: []int64{123}})
	publish := func(version uint32, digest string, accepted bool) {
		t.Helper()
		info.ProtocolVersion, info.ClusterContract = version, digest
		b, marshalErr := json.Marshal(info)
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		if e := etcdPut(ee.client, key, b); e != nil {
			t.Fatal(e)
		}
		waitForRemote(t, p, node, 4*time.Second, func(remote *CosmosRemote) bool {
			return remoteEnabled(remote) == accepted && (remoteVersionCount(remote) == 1) == accepted
		}, "registration compatibility")
	}
	digest := p.cluster.contractHash
	publish(3, digest, true)
	info.State = ClusterNodeState_Draining
	publish(0, digest, false)
	publish(3, digest, true)
	info.StartupId++
	publish(2, digest, false)
	publish(3, digest, true)
	publish(3, "wrong-contract", false)
	publish(3, digest, true)
	// The same validation must run when a reconnect rebuilds from a snapshot.
	info.ProtocolVersion = 0
	raw, _ := json.Marshal(info)
	prefix := etcdCosmosNodeWatchAllURI(cosmos)
	snapshot, snapshotErr := etcdGetPrefix(ee.client, prefix)
	if snapshotErr != nil {
		t.Fatal(snapshotErr)
	}
	for _, kv := range snapshot.Kvs {
		if string(kv.Key) == key {
			kv.Value = raw
		}
	}
	p.applyClusterSnapshot(snapshot.Kvs, prefix)
	if remoteEnabled(getRemote(p, node)) {
		t.Fatal("snapshot accepted unversioned peer")
	}
}
