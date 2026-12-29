package atomos

import (
	"context"
	"strconv"
	"strings"
	"time"

	"go.etcd.io/etcd/api/v3/mvccpb"
	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/protobuf/proto"
)

var (
	lifecycleWatchReconnect = 200 * time.Millisecond
	lifecycleWatchProbe     = time.Second
)

type lifecycleOwnerSnapshot struct {
	record      *AtomOwnershipRecord
	modRevision int64
}

func (m *lifecycleManager) ownerPrefix() string {
	return "/cosmos/" + lifecycleEscape(m.process.local.runnable.config.Cosmos) + "/lifecycle/"
}

func (m *lifecycleManager) cacheOwnerPut(key string, record *AtomOwnershipRecord, modRevision int64) {
	if m == nil || record == nil || modRevision <= 0 {
		return
	}
	m.ownerMu.Lock()
	defer m.ownerMu.Unlock()
	if current, ok := m.owners[key]; ok && current.modRevision >= modRevision {
		return
	}
	m.owners[key] = lifecycleOwnerSnapshot{record: proto.Clone(record).(*AtomOwnershipRecord), modRevision: modRevision}
}

func (m *lifecycleManager) cacheOwnerDelete(key string, modRevision int64) {
	if m == nil || modRevision <= 0 {
		return
	}
	m.ownerMu.Lock()
	defer m.ownerMu.Unlock()
	if current, ok := m.owners[key]; ok && current.modRevision >= modRevision {
		return
	}
	m.owners[key] = lifecycleOwnerSnapshot{modRevision: modRevision}
}

func (m *lifecycleManager) cachedOwner(element, atom string) *AtomOwnershipRecord {
	m.ownerMu.RLock()
	snapshot := m.owners[m.ownerKey(element, atom)]
	m.ownerMu.RUnlock()
	return snapshot.record
}

func (m *lifecycleManager) syncOwnerSnapshot(ctx context.Context) (int64, *Error) {
	m.watchHealthy.Store(false)
	ctx, cancel := context.WithTimeout(ctx, etcdOpTimeout)
	defer cancel()
	rsp, err := m.cli.Get(ctx, m.ownerPrefix(), clientv3.WithPrefix())
	if err != nil {
		return 0, NewErrorf(ErrCodeStorageUnavailable, "lifecycle: sync owner snapshot: %v", err)
	}
	revision := rsp.Header.Revision
	owners := make(map[string]lifecycleOwnerSnapshot, len(rsp.Kvs))
	shards := make(map[string]lifecycleShardSnapshot)
	for _, kv := range rsp.Kvs {
		key := string(kv.Key)
		if !strings.HasSuffix(key, "/owner") {
			continue
		}
		switch {
		case strings.Contains(key, "/lifecycle/atom/"):
			record := &AtomOwnershipRecord{}
			if err := proto.Unmarshal(kv.Value, record); err != nil {
				return 0, NewErrorf(ErrCodeStorageDataCorrupted, "lifecycle: decode owner %s: %v", key, err)
			}
			owners[key] = lifecycleOwnerSnapshot{record: record, modRevision: kv.ModRevision}
		case strings.Contains(key, "/lifecycle/shard/"):
			record := &ShardOwnershipRecord{}
			if err := proto.Unmarshal(kv.Value, record); err != nil {
				return 0, NewErrorf(ErrCodeStorageDataCorrupted, "lifecycle: decode shard owner %s: %v", key, err)
			}
			shards[key] = lifecycleShardSnapshot{record: record, modRevision: kv.ModRevision}
		}
	}
	m.ownerMu.Lock()
	for key, current := range m.owners {
		if current.modRevision > revision {
			owners[key] = current
		}
	}
	m.owners = owners
	m.ownerMu.Unlock()
	m.shardMu.Lock()
	for key, current := range m.shards {
		if current.modRevision > revision {
			shards[key] = current
		}
	}
	m.shards = shards
	m.shardMu.Unlock()
	return revision, nil
}

func (m *lifecycleManager) startWatch() *Error {
	if m == nil || m.watchDone != nil {
		return nil
	}
	m.cli = m.process.cluster.etcdClient
	started := m.process.getClock().Now()
	revision, err := m.syncOwnerSnapshot(context.Background())
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.confirmOwnerProgress(revision, started)
	m.watchCancel = cancel
	m.watchDone = make(chan struct{})
	go m.watchOwners(ctx, revision+1)
	return nil
}

const ownerProgressLimit = 4 * time.Second

type ownerProgress struct {
	revision int64
	at       time.Time
}

func (m *lifecycleManager) confirmOwnerProgress(revision int64, at time.Time) {
	m.progress.Store(&ownerProgress{revision, at})
	m.watchHealthy.Store(true)
}

func (m *lifecycleManager) watchReady() bool {
	progress := m.progress.Load()
	return m.watchHealthy.Load() && progress != nil && m.process.getClock().Now().Sub(progress.at) < ownerProgressLimit
}

// The read sets a lower bound only. The same watch stream must then
// deliver that revision before we extend admission past the previous bound.
func (m *lifecycleManager) probeOwnerWatch(ctx context.Context, startRevision int64) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, min(etcdOpTimeout, lifecycleWatchProbe))
	defer cancel()
	rsp, err := m.cli.Get(ctx, m.ownerPrefix(), clientv3.WithPrefix(), clientv3.WithLimit(1))
	if err != nil {
		return 0, err
	}
	if client, ok := m.cli.(interface{ RequestProgress(context.Context) error }); ok && rsp.Header.Revision >= startRevision {
		return rsp.Header.Revision, client.RequestProgress(ctx)
	}
	// etcd cannot report progress for a watch starting in the future.
	// On a quiet reconnect or a custom backend use a leased marker
	// within this prefix. It can never be mistaken for an ownership record.
	lease, ok := m.currentLease()
	if !ok {
		return 0, ErrOwnershipLost
	}
	key := m.ownerPrefix() + "progress/" + strconv.FormatUint(m.process.startupID, 16)
	put, err := m.cli.Put(ctx, key, "", lease)
	if err != nil {
		return 0, err
	}
	return put.Header.Revision, nil
}

func (m *lifecycleManager) watchOwners(ctx context.Context, revision int64) {
	defer close(m.watchDone)
	defer m.watchHealthy.Store(false)
	for {
		if revision == 0 {
			updated, err := m.syncOwnerSnapshot(ctx)
			if err != nil {
				timer := m.process.getClock().NewTimer(lifecycleWatchReconnect)
				select {
				case <-ctx.Done():
					timer.Stop()
					return
				case <-timer.C():
				}
				continue
			}
			revision = updated + 1
		}
		watchCtx, cancelWatch := context.WithCancel(ctx)
		watchCtx = clientv3.WithRequireLeader(watchCtx)
		watchCh := m.cli.Watch(watchCtx, m.ownerPrefix(), clientv3.WithPrefix(), clientv3.WithRev(revision))
		probe := m.process.getClock().NewTicker(lifecycleWatchProbe)
		var pending ownerProgress
		reconnect := false
		for !reconnect {
			select {
			case <-ctx.Done():
				probe.Stop()
				cancelWatch()
				return
			case <-probe.C():
				now := m.process.getClock().Now()
				if pending.revision == 0 {
					target, err := m.probeOwnerWatch(watchCtx, revision)
					if err == nil {
						pending = ownerProgress{target, now}
						continue
					}
				} else if now.Sub(pending.at) < ownerProgressLimit {
					continue
				}
				m.watchHealthy.Store(false)
				reconnect = true
			case rsp, ok := <-watchCh:
				if !ok || rsp.Err() != nil || rsp.CompactRevision > 0 {
					m.watchHealthy.Store(false)
					reconnect = true
					continue
				}
				for _, event := range rsp.Events {
					key := string(event.Kv.Key)
					if !strings.HasSuffix(key, "/owner") {
						continue
					}
					isAtomOwner := strings.Contains(key, "/lifecycle/atom/")
					isShardOwner := strings.Contains(key, "/lifecycle/shard/")
					if !isAtomOwner && !isShardOwner {
						continue
					}
					switch event.Type {
					case mvccpb.PUT:
						if isShardOwner {
							record := &ShardOwnershipRecord{}
							if err := proto.Unmarshal(event.Kv.Value, record); err != nil {
								m.watchHealthy.Store(false)
								reconnect = true
								continue
							}
							m.cacheShardPut(key, record, event.Kv.ModRevision)
						} else {
							record := &AtomOwnershipRecord{}
							if err := proto.Unmarshal(event.Kv.Value, record); err != nil {
								m.watchHealthy.Store(false)
								reconnect = true
								continue
							}
							m.cacheOwnerPut(key, record, event.Kv.ModRevision)
						}
					case mvccpb.DELETE:
						if isShardOwner {
							m.cacheShardDelete(key, event.Kv.ModRevision)
						} else {
							m.cacheOwnerDelete(key, event.Kv.ModRevision)
						}
					}
				}
				// An event header may be ahead of its batch during replay.
				// Only an explicit progress response covers the full header.
				var applied int64
				if rsp.IsProgressNotify() {
					applied = rsp.Header.Revision
				} else if len(rsp.Events) > 0 {
					applied = rsp.Events[len(rsp.Events)-1].Kv.ModRevision
				}
				if !reconnect && pending.revision > 0 && applied >= pending.revision {
					m.confirmOwnerProgress(applied, pending.at)
					pending = ownerProgress{}
				}
			}
		}
		probe.Stop()
		cancelWatch()
		timer := m.process.getClock().NewTimer(lifecycleWatchReconnect)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C():
		}
		updated, err := m.syncOwnerSnapshot(ctx)
		if err != nil {
			revision = 0
			continue
		}
		revision = updated + 1
	}
}
