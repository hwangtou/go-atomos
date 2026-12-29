//go:build integration

package atomos

import (
	"errors"
	"fmt"
	"testing"

	"google.golang.org/protobuf/proto"
)

// Each case uses an isolated namespace. A refusal must leave the bad record
// intact for diagnosis and must not reserve an operation or a shard.
func TestLifecycleFenceBoundary(t *testing.T) {
	ee := newEmbeddedEtcd(t)
	const name = "ledger"
	const maximum = ^uint64(0)
	for i, tc := range []struct {
		record string
		next   uint64
		code   int64
	}{
		{"atom", maximum, ErrCodeStaleFence},
		{"atom", 0, ErrCodeStorageDataCorrupted},
		{"shard", maximum, ErrCodeStaleFence},
		{"shard", 0, ErrCodeStorageDataCorrupted},
		{"writer", maximum, ErrCodeStaleFence},
		{"writer", 0, ErrCodeStorageDataCorrupted},
	} {
		t.Run(fmt.Sprintf("%s-%d", tc.record, tc.next), func(t *testing.T) {
			start := newStrictLifecycleProcess
			if tc.record != "atom" {
				start = newDefaultShardProcess
			}
			p := start(t, ee, fmt.Sprintf("fenceBoundary%d", i), "nodeA")
			m := p.lifecycle
			shard := m.shardID(ForTestAtomosName, name)
			key := m.recordKey(ForTestAtomosName, name)
			var record proto.Message = &AtomLifecycleRecord{Element: ForTestAtomosName, Atom: name, NextFence: tc.next}
			if tc.record == "shard" {
				key = m.shardRecordKey(shard)
				record = &ShardLifecycleRecord{ShardId: shard, NextFence: tc.next}
			}
			encoded := string(lifecycleMessageBytes(record))
			if _, err := ee.client.Put(t.Context(), key, encoded, 0); err != nil {
				t.Fatal(err)
			}
			op := "boundary-spawn"
			id, tracker, err := p.local.CosmosSpawnAtom(p.local, ForTestAtomosName, name, &ForTestSpawnArg{}, ArgBaseAtomosOperationID(op))
			if tracker != nil {
				defer tracker.Release()
			}
			if err == nil || CodeOf(err) != tc.code {
				t.Fatalf("invalid counter accepted or wrong failure: id=%v err=%v want code %d", id, err, tc.code)
			}
			got, err := ee.client.Get(t.Context(), key)
			if err != nil || len(got.Kvs) != 1 || string(got.Kvs[0].Value) != encoded {
				t.Fatal("failed claim changed counter")
			}
			for _, k := range []string{m.ownerKey(ForTestAtomosName, name), m.shardOwnerKey(shard), m.operationKey(op)} {
				got, err := ee.client.Get(t.Context(), k)
				if err != nil || len(got.Kvs) != 0 {
					t.Fatalf("unexpected claim %s: %v", k, err)
				}
			}
		})
	}
	t.Run("last-usable-generation", func(t *testing.T) {
		p := newStrictLifecycleProcess(t, ee, "fenceBoundaryLast", "nodeA")
		key := p.lifecycle.recordKey(ForTestAtomosName, name)
		record := &AtomLifecycleRecord{Element: ForTestAtomosName, Atom: name, NextFence: maximum - 1}
		if _, err := ee.client.Put(t.Context(), key, string(lifecycleMessageBytes(record)), 0); err != nil {
			t.Fatal(err)
		}
		id, tracker, err := p.local.CosmosSpawnAtom(p.local, ForTestAtomosName, name, &ForTestSpawnArg{})
		if err != nil {
			t.Fatal(err)
		}
		defer tracker.Release()
		if id.GetIDInfo().Fence != maximum-1 {
			t.Fatal("last usable generation changed")
		}
		if err := id.Kill(p.local, ArgBaseAtomosWaitKilled()); err != nil {
			t.Fatal(err)
		}
		_, again, err := p.local.CosmosSpawnAtom(p.local, ForTestAtomosName, name, &ForTestSpawnArg{})
		if again != nil {
			defer again.Release()
		}
		if !errors.Is(err, ErrStaleFence) {
			t.Fatalf("exhausted token reissued: %v", err)
		}
	})
}

func TestLifecycleFenceMissingBeforeHalt(t *testing.T) {
	ee := newEmbeddedEtcd(t)
	p := newShardLifecycleProcess(t, ee, "missingRecord", "nodeA")
	id, tracker, err := p.local.CosmosSpawnAtom(p.local, ForTestAtomosName, "ledger", &ForTestSpawnArg{})
	if err != nil {
		t.Fatal(err)
	}
	defer tracker.Release()
	key := p.lifecycle.recordKey(ForTestAtomosName, "ledger")
	r, err := ee.client.Get(t.Context(), key)
	if err != nil || len(r.Kvs) != 1 {
		t.Fatalf("missing fixture record: %v", err)
	}
	original := string(r.Kvs[0].Value)
	if _, err = ee.client.Delete(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := ee.client.Put(t.Context(), key, original, 0); err != nil {
			t.Error(err)
		}
	}()
	const op = "missing-generation"
	err = id.Kill(p.local, ArgBaseAtomosWaitKilled(), ArgBaseAtomosOperationID(op))
	if CodeOf(err) != ErrCodeStorageDataCorrupted {
		t.Fatalf("halt without counter: %v", err)
	}
	if _, err = p.local.CosmosGetAtomOperation(op); !errors.Is(err, ErrOperationNotFound) {
		t.Fatalf("halt claimed operation: %v", err)
	}
	if id.State() == BaseAtomosHalt {
		t.Fatal("untrusted counter stopped the actor")
	}
}

func TestLifecycleFenceRegressedBeforeMove(t *testing.T) {
	ee := newEmbeddedEtcd(t)
	a := movementNode(t, ee, "blue", true, nil)
	// A second activation on the same shard now has a storage generation
	// greater than its routing fence. Regress only the stored counter.
	id, tracker, err := a.local.CosmosSpawnAtom(a.local, ForTestAtomosName, "ledger", &ForTestSpawnArg{Name: "first"})
	if err != nil {
		t.Fatal(err)
	}
	err = id.Kill(a.local, ArgBaseAtomosWaitKilled())
	tracker.Release()
	if err != nil {
		t.Fatal(err)
	}
	old := movementSpawn(t, a, "ledger")
	actor, localErr := a.lifecycle.localActor(old)
	if localErr != nil {
		t.Fatal(localErr)
	}
	if actor.writeFence <= old.Fence {
		t.Fatal("expected independent actor generation")
	}
	key := a.lifecycle.recordKey(old.Element, old.Atom)
	b := movementNode(t, ee, "green", true, nil)
	op := approveTestMove(t, b, false)
	advanceTestMove(t, a, op.ID, "quiesced")
	advanceTestMove(t, a, op.ID, "checkpointed")
	record, _, e := a.lifecycle.loadRecord(old.Element, old.Atom)
	if e != nil || record == nil {
		t.Fatal("missing fixture record")
	}
	restore := string(lifecycleMessageBytes(record))
	record.NextFence = actor.writeFence
	if _, err = ee.client.Put(t.Context(), key, string(lifecycleMessageBytes(record)), 0); err != nil {
		t.Fatal(err)
	}
	_, err = b.AdvanceShardMove(t.Context(), 0, op.ID)
	if !errors.Is(err, ErrStaleFence) {
		t.Fatalf("regressed counter allowed transfer: %v", err)
	}
	owner, _, e := a.lifecycle.loadShardOwner(0)
	if e != nil || owner.GetNode() != old.Node || owner.GetFence() != old.Fence {
		t.Fatal("partial transfer published")
	}
	if _, err = ee.client.Put(t.Context(), key, restore, 0); err != nil {
		t.Fatal(err)
	}
	for _, phase := range []string{"transferred", "restored", "ready"} {
		advanceTestMove(t, b, op.ID, phase)
	}
}
