package atomos

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"os"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

type betaVectors struct {
	Identity    json.RawMessage
	IdentityHex string
	Shards      []struct {
		Element, Atom string
		Count, Shard  uint32
	}
	Errors map[string]struct {
		Code                           int64
		Class, Outcome, Recovery, GRPC string
	}
	Deadlines struct{ BeforeAdmission, AfterAdmission, CancelAfterAdmission int64 }
	Callback  struct {
		TimeoutMillis int
		Expired       int64
		Completions   int
	}
	Takeover struct {
		OperationID      string
		FenceDelta       uint64
		ReplayedIdentity bool
		StaleWrite       int64
	}
	Greeter struct{ Name, Reply string }
}

func betaFile(t *testing.T, name string, data []byte) {
	t.Helper()
	path := "conformance/v3/" + name
	if os.Getenv("ATOMOS_UPDATE_CONTRACT") == "1" {
		if err := os.WriteFile(path, data, 0644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(want, data) {
		lines := bytes.Split(want, []byte("\n"))
		for i, line := range bytes.Split(data, []byte("\n")) {
			if i >= len(lines) || !bytes.Equal(line, lines[i]) {
				t.Fatalf("%s:%d contract drift, got %.160s", path, i+1, line)
			}
		}
		t.Fatalf("%s contract truncated", path)
	}
}
func betaJSON(t *testing.T, name string, v any) {
	t.Helper()
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	betaFile(t, name, append(b, '\n'))
}

func readVectors(t *testing.T) betaVectors {
	t.Helper()
	data, err := os.ReadFile("conformance/v3/vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var v betaVectors
	if err = json.Unmarshal(data, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestBetaVectors(t *testing.T) {
	var v betaVectors
	id := &IDInfo{Type: IDType_Atom, Cosmos: "example", Node: "west", Element: "Greeter", Atom: "世界", Version: 3, InstanceId: 1<<63 + 17, Incarnation: 2, StartupId: 1<<61 + 3, Fence: 9}
	for _, item := range [][2]string{{"Greeter", "世界"}, {"Player", "10086"}, {"ab", "c"}, {"a", "bc"}, {"Greeter", "world"}} {
		for _, n := range []uint32{1, 31, 4096} {
			m := lifecycleManager{process: &CosmosProcess{lifecycleShardCount: int(n)}}
			shard := m.shardID(item[0], item[1])
			if item[1] == id.Atom {
				id.ShardId = shard
			}
			v.Shards = append(v.Shards, struct {
				Element, Atom string
				Count, Shard  uint32
			}{item[0], item[1], n, shard})
		}
	}
	raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(id)
	if err != nil {
		t.Fatal(err)
	}
	v.IdentityHex = hex.EncodeToString(raw)
	v.Identity, err = protojson.Marshal(id)
	if err != nil {
		t.Fatal(err)
	}
	v.Errors = make(map[string]struct {
		Code                           int64
		Class, Outcome, Recovery, GRPC string
	})
	for name, code := range errorCodeSnapshot {
		if code == 0 {
			continue
		}
		s, ok := errorSpecOf(code)
		if !ok {
			t.Fatal(name)
		}
		v.Errors[name] = struct {
			Code                           int64
			Class, Outcome, Recovery, GRPC string
		}{
			code, []string{"unspecified", "invalidRequest", "notFound", "alreadyExists", "failedPrecondition", "conflict", "timeout", "unavailable", "permissionDenied", "dataLoss", "internal", "canceled", "resourceExhausted", "unauthenticated", "unsupported"}[s.class],
			[]string{"notApplicable", "notExecuted", "unknown"}[s.outcome], []string{"none", "backoff", "rebind", "queryOperation", "manual"}[s.recovery], s.grpc.String()}
	}
	ctx, cancel := context.WithDeadline(context.Background(), time.Unix(0, 0))
	defer cancel()
	v.Deadlines.BeforeAdmission = contextFailure(ctx, false).Code
	v.Deadlines.AfterAdmission = contextFailure(ctx, true).Code
	ctx, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	v.Deadlines.CancelAfterAdmission = contextFailure(ctx, true).Code
	v.Callback.TimeoutMillis = 100
	v.Callback.Expired = ErrCodeAtomosPushTimeoutHandling
	v.Callback.Completions = 1
	v.Takeover.OperationID = "transfer"
	v.Takeover.FenceDelta = 1
	v.Takeover.ReplayedIdentity = true
	v.Takeover.StaleWrite = ErrCodeStaleFence
	v.Greeter.Name = "世界"
	v.Greeter.Reply = "Hello, 世界!"
	betaJSON(t, "vectors.json", v)
}
