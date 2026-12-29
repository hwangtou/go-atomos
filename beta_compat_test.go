//go:build beta

package atomos

import (
	"encoding/json"
	"fmt"
	"go/types"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/hwangtou/go-atomos/v3/internal/monitor"
	"golang.org/x/tools/go/packages"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/types/descriptorpb"
)

// Include named types, generic constraints, sealed interfaces, exported
// struct fields and tags, pointer/value receivers and exact constant values.
func TestBetaAPI(t *testing.T) {
	pkgs, err := packages.Load(&packages.Config{Mode: packages.NeedName | packages.NeedTypes | packages.NeedImports}, ".", "./atomostest", "./worker", "./worker/v1")
	if err != nil || len(pkgs) != 4 || packages.PrintErrors(pkgs) > 0 {
		t.Fatalf("load public packages: %v", err)
	}
	var lines []string
	for _, p := range pkgs {
		q := types.RelativeTo(p.Types)
		for _, name := range p.Types.Scope().Names() {
			obj := p.Types.Scope().Lookup(name)
			if !obj.Exported() {
				continue
			}
			sig := types.ObjectString(obj, q)
			if c, ok := obj.(*types.Const); ok {
				sig += " = " + c.Val().ExactString()
			}
			if tn, ok := obj.(*types.TypeName); ok {
				// Public aliases can point into internal packages. Cover their
				// actual field sets, constraints and receivers as well.
				named, defined := types.Unalias(tn.Type()).(*types.Named)
				if !defined {
					lines = append(lines, p.PkgPath+" "+sig)
					continue
				}
				if tn.IsAlias() {
					sig += " => " + types.ObjectString(named.Obj(), q)
				}
				if st, ok := named.Underlying().(*types.Struct); ok {
					// The first private field already rules out external positional literals.
					var fields []*types.Var
					var tags []string
					private := false
					for i := 0; i < st.NumFields(); i++ {
						f := st.Field(i)
						if !f.Exported() && !f.Embedded() {
							private = true
							continue
						}
						fields = append(fields, f)
						tags = append(tags, st.Tag(i))
					}
					head, _, _ := strings.Cut(sig, "struct{")
					sig = head + types.TypeString(types.NewStruct(fields, tags), q)
					if private {
						sig += " [non-positional]"
					}
				}
				for i := 0; i < named.NumMethods(); i++ {
					f := named.Method(i)
					if f.Exported() {
						lines = append(lines, p.PkgPath+" "+name+" "+types.ObjectString(f, q))
					}
				}
			}
			lines = append(lines, p.PkgPath+" "+sig)
		}
	}
	sort.Strings(lines)
	betaFile(t, "go-api.txt", []byte(strings.Join(lines, "\n")+"\n"))
}

func TestBetaWire(t *testing.T) {
	out := filepath.Join(t.TempDir(), "wire.pb")
	files := []string{"atomos.proto", "wait_probe.proto", "call_control.proto", "worker/v1/worker.proto"}
	cmd := exec.Command("protoc", append([]string{"-I.", "--descriptor_set_out=" + out}, files...)...)
	if b, e := cmd.CombinedOutput(); e != nil {
		t.Fatalf("protoc %s: %v", b, e)
	}
	raw, e := os.ReadFile(out)
	if e != nil {
		t.Fatal(e)
	}
	var set descriptorpb.FileDescriptorSet
	if err := proto.Unmarshal(raw, &set); err != nil {
		t.Fatal(err)
	}
	compiled := []*descriptorpb.FileDescriptorProto{
		protodesc.ToFileDescriptorProto(File_atomos_proto), protodesc.ToFileDescriptorProto(File_wait_probe_proto), protodesc.ToFileDescriptorProto(File_call_control_proto)}
	if len(set.File) != len(files) {
		t.Fatal("incomplete descriptors")
	}
	for i, fd := range compiled {
		if !proto.Equal(fd, set.File[i]) {
			t.Errorf("%s generated Go bindings disagree with source", files[i])
		}
	}
	// Use normalized reflection output. Source comments and generator timestamps
	// cannot change the baseline, but field numbers, names and RPC types can.
	betaJSON(t, "wire.json", map[string]any{"protocol": clusterProtocolVersion, "headers": []string{protocolHeader, contractHeader}, "descriptors": set.File})
}

// Derive JSON Schema from the actual response types. Fail closed on an
// unhandled kind so a new representation requires an explicit decision.
type schema map[string]any

func (defs schema) describe(typ reflect.Type) schema {
	if typ == reflect.TypeOf(json.RawMessage{}) {
		return schema{}
	}
	if typ == reflect.TypeOf(time.Time{}) {
		return schema{"type": "string", "format": "date-time"}
	}
	switch typ.Kind() {
	case reflect.String:
		return schema{"type": "string"}
	case reflect.Bool:
		return schema{"type": "boolean"}
	case reflect.Int, reflect.Int64, reflect.Int32:
		return schema{"type": "integer", "format": typ.Kind().String()}
	case reflect.Uint32, reflect.Uint64:
		return schema{"type": "integer", "minimum": 0, "format": typ.Kind().String()}
	case reflect.Pointer:
		return schema{"anyOf": []schema{defs.describe(typ.Elem()), {"type": "null"}}}
	case reflect.Slice:
		return schema{"type": []string{"array", "null"}, "items": defs.describe(typ.Elem())}
	case reflect.Map:
		if typ.Key().Kind() != reflect.String {
			panic(typ)
		}
		return schema{"type": []string{"object", "null"}, "additionalProperties": defs.describe(typ.Elem())}
	case reflect.Struct:
		ref := schema{"$ref": "#/$defs/" + typ.Name()}
		if _, exists := defs[typ.Name()]; exists {
			return ref
		}
		props := schema{}
		var required []string
		defs[typ.Name()] = nil
		for i := 0; i < typ.NumField(); i++ {
			field := typ.Field(i)
			key, opts, _ := strings.Cut(field.Tag.Get("json"), ",")
			if !field.IsExported() || key == "-" {
				continue
			}
			if key == "" {
				key = field.Name
			}
			props[key] = defs.describe(field.Type)
			if !strings.Contains(opts, "omitempty") {
				required = append(required, key)
			}
		}
		defs[typ.Name()] = schema{"type": "object", "properties": props, "required": required, "additionalProperties": false}
		return ref
	}
	panic(fmt.Sprintf("missing schema for %v", typ))
}

func TestBetaManagement(t *testing.T) {
	defs, routes := schema{}, schema{}
	for route, v := range map[string]any{
		"GET /runtime": monitor.Node{}, "GET /actor": monitor.View{}, "PUT /actor": monitor.View{},
		"GET /schema": runtimeSchema{}, "GET /shard": ShardPlan{}, "POST /shard": ShardMove{},
		"GET /livez": monitor.Readiness{}, "GET /readyz": monitor.Readiness{}, "GET /placementz": monitor.Readiness{},
		"GET /debug/atomos/waits": []monitor.Wait{}, "GET /debug/atomos/deadlocks": []monitor.Event{}, "GET /debug/atomos/slow-handlers": []monitor.Actor{},
	} {
		routes[route] = defs.describe(reflect.TypeOf(v))
	}
	betaJSON(t, "management.schema.json", schema{"$schema": "https://json-schema.org/draft/2020-12/schema", "$defs": defs, "x-responses": routes})
}

func TestBetaContractDeterministic(t *testing.T) {
	// The cluster admission digest also depends on canonical JSON spelling.
	p := &CosmosProcess{
		local:         &CosmosLocal{runnable: newTestCosmosRunnable(&IDInfo{Cosmos: "example", Node: "west"})},
		lifecycleMode: LifecycleModePerShardStrict, lifecycleShardCount: 4096,
	}
	p.cluster.mutualTLS = true
	p.local.runnable.SetClusterIdentity("example", 7)
	raw, err := json.Marshal(p.localContract())
	if err != nil {
		t.Fatal(err)
	}
	betaFile(t, "cluster.json", append(raw, '\n'))
}
