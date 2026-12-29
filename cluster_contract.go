package atomos

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strconv"

	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

const (
	clusterProtocolVersion uint32 = 3
	protocolHeader                = "atomos-protocol"
	contractHeader                = "atomos-contract"
)

// A contract is immutable for the lifetime of a deployment. Keep the field
// order, spelling and capability order stable across language implementations.
type clusterContract struct {
	ClusterID   string   `json:"cluster_id"`
	Cosmos      string   `json:"cosmos"`
	Epoch       uint64   `json:"configuration_epoch"`
	ProtocolMin uint32   `json:"protocol_min"`
	ProtocolMax uint32   `json:"protocol_max"`
	Required    []string `json:"required_capabilities"`
	Lifecycle   string   `json:"lifecycle_mode"`
	ShardCount  uint32   `json:"shard_count"`
	Hash        string   `json:"shard_hash"`
	MutualTLS   bool     `json:"mutual_tls"`
}

func (p *CosmosProcess) localContract() clusterContract {
	r := p.local.runnable
	id, epoch := r.clusterID, r.clusterEpoch
	if !r.clusterIdentitySet {
		id, epoch = r.config.Cosmos, 1
	}
	c := clusterContract{
		ClusterID: id, Cosmos: r.config.Cosmos, Epoch: epoch,
		ProtocolMin: clusterProtocolVersion, ProtocolMax: clusterProtocolVersion,
		Required:  []string{"rpc-contract-v1", "wait-probe-v1"},
		Lifecycle: "legacy-unsafe", ShardCount: uint32(p.lifecycleShardCount),
		Hash: "fnv1a64-element-nul-atom-mod", MutualTLS: p.cluster.mutualTLS,
	}
	if lifecycleStrictMode(p.lifecycleMode) {
		c.Lifecycle = "per-atom-strict"
		c.Required = append(c.Required, "fenced-activation-v1", "ownership-progress-v1")
		if p.lifecycleMode == LifecycleModePerShardStrict {
			c.Lifecycle = "per-shard-strict"
			c.Required = append(c.Required, "shard-ownership-v1")
			if r.placement != nil {
				rules, _ := json.Marshal(r.placement.Rules)
				c.Required = append(c.Required, fmt.Sprintf("managed-shards-v1-%x", sha256.Sum256(rules)))
			}
		}
	}
	return c
}

func contractKey(cosmos string) string { return etcdCosmosName + "/" + cosmos + "/contract" }

// Establish the contract before taking a node lock, advertising an address or
// opening a listener. Concurrent first starters must agree on identical bytes.
func (p *CosmosProcess) joinContract(cli EtcdClient) *Error {
	c := p.localContract()
	key := contractKey(c.Cosmos)
	payload, err := json.Marshal(c)
	if err != nil {
		return NewErrorf(ErrCodeStorageSerializationFailed, "cluster manifest: %v", err)
	}
	ctx, cancel := etcdContext()
	defer cancel()
	rsp, err := cli.Txn(ctx).If(clientv3.Compare(clientv3.Version(key), "=", 0)).
		Then(EtcdOpPut(key, string(payload), 0)).Else(EtcdOpGet(key)).Commit()
	if err != nil {
		return NewErrorf(ErrCodeStorageUnavailable, "cluster manifest: %v", err)
	}
	if !rsp.Succeeded {
		if len(rsp.Responses) != 1 || len(rsp.Responses[0].GetResponseRange().GetKvs()) != 1 {
			return NewError(ErrCodeStorageDataCorrupted, "cluster manifest missing in compare result")
		}
		kv := rsp.Responses[0].GetResponseRange().Kvs[0]
		if kv.Lease != 0 || !bytes.Equal(kv.Value, payload) {
			return NewErrorf(ErrCodeCosmosConfigInvalid, "incompatible cluster manifest at %s, expected %s", key, payload)
		}
	}
	p.cluster.contractHash = fmt.Sprintf("%x", sha256.Sum256(payload))
	return nil
}

func (p *CosmosProcess) compatibleRegistration(node string, info *CosmosNodeVersionInfo) bool {
	return p.cluster.contractHash != "" && info.ProtocolVersion == clusterProtocolVersion &&
		info.ClusterContract == p.cluster.contractHash && info.Node == node && info.Id.GetNode() == node &&
		info.Id.GetCosmos() == p.local.GetIDInfo().Cosmos
}

// All unary services use the same headers, including methods with no CosmosArgs.
func (p *CosmosProcess) contractClient(ctx context.Context, method string, req, reply any, conn *grpc.ClientConn, invoke grpc.UnaryInvoker, opts ...grpc.CallOption) error {
	md, _ := metadata.FromOutgoingContext(ctx)
	md = md.Copy()
	md.Set(protocolHeader, strconv.FormatUint(uint64(clusterProtocolVersion), 10))
	md.Set(contractHeader, p.cluster.contractHash)
	return invoke(metadata.NewOutgoingContext(ctx, md), method, req, reply, conn, opts...)
}

// Run after peer authentication on every RPC, even on a reused connection.
func (p *CosmosProcess) contractServer(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	versions := metadata.ValueFromIncomingContext(ctx, protocolHeader)
	hashes := metadata.ValueFromIncomingContext(ctx, contractHeader)
	if len(versions) != 1 || versions[0] != strconv.FormatUint(uint64(clusterProtocolVersion), 10) ||
		len(hashes) != 1 || hashes[0] == "" || hashes[0] != p.cluster.contractHash {
		return nil, status.Error(codes.FailedPrecondition, "missing or incompatible Atomos cluster contract")
	}
	if message, ok := req.(interface{ GetCosmosArgs() *CosmosArgs }); ok && message.GetCosmosArgs().GetProtocolVersion() != clusterProtocolVersion {
		return nil, status.Error(codes.FailedPrecondition, "missing or incompatible Atomos message protocol")
	}
	return handler(ctx, req)
}
