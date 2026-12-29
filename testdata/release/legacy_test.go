// Compiled only in the pinned pre-v3 checkout, which returns *Error.
package atomos

import (
	"context"
	"encoding/json"
	"os"
	"strconv"
	"testing"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/protobuf/proto"
)

// The ledger is application data, separate from framework metadata. Load
// the legacy schema, execute a real mailbox write and persist before exit.
func TestLegacyLedger(t *testing.T) {
	endpoint := os.Getenv("RC_LEGACY_ETCD")
	port, err := strconv.Atoi(os.Getenv("RC_LEGACY_PORT"))
	if err != nil || endpoint == "" {
		t.Fatal("missing legacy configuration")
	}
	cli, err := clientv3.New(clientv3.Config{Endpoints: []string{endpoint}, DialTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	const key = "/application/ledger"
	stored, err := cli.Get(ctx, key)
	if err != nil || len(stored.Kvs) != 1 {
		t.Fatal("missing ledger", err)
	}
	var data struct {
		Schema, Account string
		Balance         uint64
	}
	if e := json.Unmarshal(stored.Kvs[0].Value, &data); e != nil || data.Schema != "legacy-1" || data.Account != "ledger" {
		t.Fatal("invalid ledger", e)
	}
	p, e := newCosmosProcess("release", "legacy", &reproLogger{})
	if e != nil {
		t.Fatal(e)
	}
	r := newTestCosmosRunnable(&IDInfo{Type: IDType_Cosmos, Cosmos: "release", Node: "legacy"})
	r.config.EnableCluster = &CosmosClusterConfig{Enable: true, EtcdEndpoints: []string{endpoint}, OptionalPorts: []int32{int32(port)}}
	r.implements[ForTestAtomosName].AtomHandlers["Greeting"] = func(_ ID, _ Atomos, _ proto.Message) (proto.Message, *Error) {
		data.Balance++
		return &ForTestGreetingO{}, nil
	}
	if e := p.Start(r); e != nil {
		t.Fatal(e)
	}
	defer func() {
		if e := p.Stop(); e != nil {
			t.Error(e)
		}
	}()
	id, e := SpawnForTestAtomosAtom(p.local, p.local, "ledger", &ForTestSpawnArg{})
	if e != nil {
		t.Fatal(e)
	}
	defer id.Release()
	if _, e = id.Greeting(p.local, &ForTestGreetingI{}); e != nil {
		t.Fatal(e)
	}
	b, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	txn, err := cli.Txn(ctx).If(clientv3.Compare(clientv3.ModRevision(key), "=", stored.Kvs[0].ModRevision)).Then(clientv3.OpPut(key, string(b))).Commit()
	if err != nil || !txn.Succeeded {
		t.Fatal("legacy store conflict", err)
	}
}
