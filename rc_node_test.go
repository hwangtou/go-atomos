//go:build integration && release

package atomos

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
)

// The same adapter is compiled against the pinned Beta and the checkout.
// Only the parent drives it. No test control socket is exposed.
type rcConfig struct {
	Node, Endpoint, Reader, Admin string
	TLS                           *CertConfig
}

const rcCosmos = "release"

func rcCert(t *testing.T, ca *securityTestCertificate, node string) *CertConfig {
	return writeSecurityTestTLSConfig(t, ca, newSecurityTestLeaf(t, ca, rcCosmos, node, true), newSecurityTestLeaf(t, ca, rcCosmos, node, false))
}

func rcNode(t *testing.T, c rcConfig) *CosmosProcess {
	return rcNodeAt(t, c, "127.0.0.1")
}

func rcNodeAt(t *testing.T, c rcConfig, ip string, options ...func(*CosmosRunnable)) *CosmosProcess {
	t.Helper()
	p, e := newCosmosProcess(rcCosmos, c.Node, &reproLogger{})
	if e != nil {
		t.Fatal(e)
	}
	r := newTestCosmosRunnable(&IDInfo{Type: IDType_Cosmos, Cosmos: rcCosmos, Node: c.Node}).
		SetLifecycleMode(LifecycleModePerShardStrict).SetLifecycleShardCount(1).
		SetShardPlacement(ShardPlacement{Weight: 1, Capacity: 16}).
		SetClusterAdministrator("release", c.Admin)
	r.config.EnableCluster = &CosmosClusterConfig{Enable: true, EtcdEndpoints: []string{c.Endpoint}, OptionalPorts: []int32{int32(reserveLocalPort(t))}, EnableCert: c.TLS}
	r.config.Customize = map[string][]byte{configKeyClusterAdvertiseIP: []byte(ip), configKeyDebugServer: []byte("127.0.0.1:0"), configKeyDebugServerToken: []byte(c.Reader)}
	r.SetActorRecovery(ForTestAtomosName, ActorRecovery{
		ModeFor:  func(string) RecoveryMode { return Checkpointed },
		Validate: func(_ string, b []byte) error { _, err := strconv.ParseUint(string(b), 10, 63); return err },
		Snapshot: func(a Atomos) ([]byte, error) { return []byte(a.(*testRunnableAtom).recoveryValue), nil },
		Prepare: func(id *IDInfo, generation uint64, b []byte) (proto.Message, error) {
			if generation < 2 {
				return nil, fmt.Errorf("bad storage generation %d", generation)
			}
			return &ForTestSpawnArg{Name: string(b)}, nil
		},
	})
	r.implements[ForTestAtomosName].AtomHandlers["Greeting"] = func(from ID, to Atomos, in proto.Message) (proto.Message, error) {
		a := to.(*testRunnableAtom)
		value := a.recoveryValue
		switch op := in.(*ForTestGreetingI).GetNested().GetName(); op {
		case "echo":
			value = op
		case "read":
		case "add", "save":
			n, err := strconv.ParseUint(value, 10, 63)
			if err != nil {
				return nil, err
			}
			if op == "add" {
				n++
			}
			value = strconv.FormatUint(n, 10)
			if err = p.SaveActorCheckpoint(CallContext(from), a.self.GetIDInfo(), []byte(value)); err != nil {
				return nil, err
			}
			a.recoveryValue = value
		default:
			return nil, fmt.Errorf("unknown ledger command %q", op)
		}
		return &ForTestGreetingO{Nested: &ForTestData{Name: value}}, nil
	}
	for _, option := range options {
		option(r)
	}
	if err := p.Start(r); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := p.Stop(); err != nil {
			t.Error(err)
		}
	})
	return p
}

func rcMessage(action string) *ForTestGreetingI {
	return &ForTestGreetingI{Nested: &ForTestData{Name: action}}
}

type rcReply struct {
	Address, Value, Error string
	Fence                 uint64
	Ready                 bool
}

func TestReleaseNode(t *testing.T) {
	raw := os.Getenv("ATOMOS_RC_CHILD")
	if raw == "" {
		t.Skip("child only")
	}
	var cfg rcConfig
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatal(err)
	}
	p := rcNode(t, cfg)
	send := func(r rcReply) { data, _ := json.Marshal(r); fmt.Println("RC:", string(data)) }
	send(rcReply{Address: p.ManagerAddress()})
	var pin *ForTestAtomosHandle
	defer func() {
		if pin != nil {
			_ = pin.Close()
		}
	}()
	input := bufio.NewScanner(os.Stdin)
	for input.Scan() {
		fields := strings.Fields(input.Text())
		if len(fields) != 2 {
			t.Fatal("expected verb and argument")
		}
		if fields[0] == "stop" {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		command := func() (rcReply, error) {
			target := CosmosNode(p.local)
			if fields[0] == "spawn" {
				id, e := SpawnForTestAtomosAtom(p.local, p.local, "ledger", &ForTestSpawnArg{Name: fields[1]})
				if e != nil {
					return rcReply{}, e
				}
				defer id.Release()
				return rcReply{Fence: id.GetIDInfo().Fence}, nil
			}
			if fields[0] == "ready" {
				return rcReply{Ready: p.Readiness().Placement}, nil
			}
			if fields[0] == "retired" {
				if pin == nil {
					return rcReply{}, fmt.Errorf("missing old handle")
				}
				if _, err := pin.Greeting(ctx, p.local, rcMessage("read")); err == nil {
					return rcReply{}, fmt.Errorf("stale call succeeded")
				}
				if err := p.SaveActorCheckpoint(ctx, pin.GetIDInfo(), []byte("999")); err == nil {
					return rcReply{}, fmt.Errorf("stale write succeeded")
				}
				return rcReply{Value: "fenced"}, nil
			}
			if fields[1] != cfg.Node {
				peer := p.local.GetCosmosNode(fields[1])
				if peer == nil {
					return rcReply{}, fmt.Errorf("discovery pending")
				}
				target = peer
			}
			ref := NewForTestAtomosRef(target, "ledger")
			if fields[0] == "pin" {
				if pin != nil {
					return rcReply{}, fmt.Errorf("already pinned")
				}
				var err error
				pin, err = ref.Pin(ctx)
				if err != nil {
					return rcReply{}, err
				}
				return rcReply{Fence: pin.GetIDInfo().Fence}, nil
			}
			out, err := ref.Greeting(ctx, p.local, rcMessage(fields[0]))
			if err != nil {
				return rcReply{}, err
			}
			return rcReply{Value: out.GetNested().GetName()}, nil
		}
		reply, err := command()
		cancel()
		if err != nil {
			reply.Error = err.Error()
		}
		send(reply)
	}
	if err := input.Err(); err != nil {
		t.Fatal(err)
	}
}
