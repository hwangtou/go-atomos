package atomos

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/hwangtou/go-atomos/v3/internal/monitor"
	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/protobuf/proto"
)

// SetClusterAdministrator grants a named operator permission to approve
// shard moves. The viewer and actor editor credentials cannot grant this role.
func (r *CosmosRunnable) SetClusterAdministrator(name, secret string) *CosmosRunnable {
	name, secret = strings.TrimSpace(name), strings.TrimSpace(secret)
	if name != "" && len(secret) >= 24 {
		if r.admins == nil {
			r.admins = map[[32]byte]string{}
		}
		r.admins[sha256.Sum256([]byte(secret))] = name
	}
	return r
}
func (ds *debugServer) admin(r *http.Request) string {
	h := sha256.Sum256([]byte(r.Header.Get("X-Atomos-Admin")))
	cfg := ds.process.local.runnable
	if !ds.authRequired || h == ds.tokenHash || cfg.editors[h] != "" {
		return ""
	}
	for digest, name := range cfg.admins {
		if subtle.ConstantTimeCompare(h[:], digest[:]) == 1 {
			return name
		}
	}
	return ""
}

func (ds *debugServer) handleShard(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !ds.authRequired || !ds.process.lifecycle.managed() {
		http.Error(w, "authenticated managed cluster required", 403)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
	defer cancel()
	q := r.URL.Query()
	target, action := q.Get("target"), q.Get("action")
	number, err := strconv.ParseUint(q.Get("shard"), 10, 32)
	if err != nil || target != ds.process.local.GetNodeName() || (action != "preview" && action != "cancel") {
		http.Error(w, "provide the explicit target, action and shard", 400)
		return
	}
	shard := uint32(number)
	if r.Method == http.MethodGet {
		plan, err := ds.process.PreviewShardMove(ctx, shard, target, action == "cancel")
		if err != nil {
			http.Error(w, "cannot read authoritative preview", 503)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(plan)
		return
	}
	who := ds.admin(r)
	outcome := "denied"
	var operation string
	defer func() {
		log.Printf("atomos admin operator=%q action=%q target=%q shard=%d operation=%q result=%q", who, action, target, shard, operation, outcome)
	}()
	if who == "" {
		http.Error(w, "separate cluster administrator credential required", 403)
		return
	}
	token, err := strconv.Unquote(r.Header.Get("If-Match"))
	if err != nil || len(token) != 64 {
		http.Error(w, "quoted preview revision required", 428)
		return
	}
	plan, err := ds.process.PreviewShardMove(ctx, shard, target, action == "cancel")
	if err != nil || plan.Revision != token || len(plan.Blockers) > 0 {
		outcome = "stale or blocked"
		http.Error(w, "stale or blocked preview", 409)
		return
	}
	move, err := ds.process.ApproveShardMove(ctx, plan, who)
	operation = move.ID
	if err != nil {
		outcome = "unconfirmed"
		http.Error(w, "approval unconfirmed, refresh operation status", 409)
		return
	}
	outcome = move.Phase
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(move)
}

// managementSnapshot reads the directory and shard leases at one revision.
// Never send checkpoints, peer addresses or credentials to the browser.
func (m *lifecycleManager) managementSnapshot(n *monitor.Node) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	resp, err := m.process.cluster.etcdClient.Txn(ctx).Then(
		EtcdOpGet(m.control()+"actors/", clientv3.WithPrefix()),
		EtcdOpGet(m.ownerPrefix()+"shard/", clientv3.WithPrefix()),
		EtcdOpGet(m.control()+"moves/", clientv3.WithPrefix()),
		EtcdOpGet(m.auditPrefix(), clientv3.WithPrefix(), clientv3.WithSort(clientv3.SortByModRevision, clientv3.SortDescend), clientv3.WithLimit(50)),
		EtcdOpGet(m.memberKey(n.Node)),
	).Commit()
	if err != nil {
		return err
	}
	shards := map[uint32]*monitor.ShardStatus{}
	get := func(s uint32) *monitor.ShardStatus {
		if shards[s] == nil {
			shards[s] = &monitor.ShardStatus{Shard: s}
		}
		return shards[s]
	}
	for _, kv := range resp.Responses[1].GetResponseRange().Kvs {
		if !strings.HasSuffix(string(kv.Key), "/owner") {
			continue
		}
		var owner ShardOwnershipRecord
		if err := proto.Unmarshal(kv.Value, &owner); err != nil {
			return err
		}
		row := get(owner.ShardId)
		row.Owner, row.Fence = owner.Node, fmt.Sprint(owner.Fence)
	}
	for _, kv := range resp.Responses[2].GetResponseRange().Kvs {
		var j ShardMove
		if err := json.Unmarshal(kv.Value, &j); err != nil {
			return err
		}
		row := get(j.Shard)
		row.Target, row.Phase, row.Operation, row.Failure = j.Target, j.Phase, j.ID, j.Failure
	}
	for _, kv := range resp.Responses[0].GetResponseRange().Kvs {
		var a actorEntry
		if err := json.Unmarshal(kv.Value, &a); err != nil || a.ID == nil {
			return fmt.Errorf("invalid actor record")
		}
		id := a.ID
		row := get(id.ShardId)
		row.Actors++
		if row.Owner != id.Node || row.Fence != fmt.Sprint(id.Fence) {
			a.State = "recovery required"
		}
		if (row.Phase == "quiesced" || row.Phase == "checkpointed") && row.Owner != "" {
			a.State = "quiesced"
		}
		if a.Mode == MemoryOnly {
			a.State += " · operator decision required"
		}
		n.Directory = append(n.Directory, monitor.DirectoryEntry{Element: id.Element, Atom: id.Atom, Node: id.Node, Recovery: string(a.Mode), State: a.State, Shard: id.ShardId})
	}
	for _, s := range shards {
		n.Shards = append(n.Shards, *s)
	}
	sort.Slice(n.Shards, func(i, j int) bool { return n.Shards[i].Shard < n.Shards[j].Shard })
	for _, kv := range resp.Responses[3].GetResponseRange().Kvs {
		var item monitor.Change
		if err := json.Unmarshal(kv.Value, &item); err != nil {
			return err
		}
		n.Changes = append(n.Changes, item)
	}
	for _, kv := range resp.Responses[4].GetResponseRange().Kvs {
		var node PlacementNode
		if err := json.Unmarshal(kv.Value, &node); err != nil {
			return err
		}
		n.Weight, n.Capacity = node.Weight, node.Capacity
	}
	n.Managed = true
	n.Administer = len(m.process.local.runnable.admins) > 0
	return nil
}
