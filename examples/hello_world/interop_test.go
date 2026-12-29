//go:build interop

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	atomos "github.com/hwangtou/go-atomos/v3"
	"github.com/hwangtou/go-atomos/v3/atomostest"
	"github.com/hwangtou/go-atomos/v3/examples/hello_world/api"
	"github.com/hwangtou/go-atomos/v3/internal/monitor"
	"github.com/hwangtou/go-atomos/v3/worker"
	pb "github.com/hwangtou/go-atomos/v3/worker/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

type link struct {
	host              *worker.Host
	client            pb.WorkerClient
	next              string
	entered, canceled chan struct{}
}
type hostedDeveloper struct {
	greeterDeveloper
	links map[string]*link
}
type hostedGreeter struct {
	greeterAtom
	link *link
}

func (d *hostedDeveloper) AtomConstructor(name string) atomos.Atomos {
	return &hostedGreeter{link: d.links[name]}
}

func (a *hostedGreeter) DescribeRuntime() atomos.RuntimeProfile {
	p := a.link.host.Profile()
	p.Persistence = "memory"
	p.Visible = []string{"greeting"}
	p.Editable = []string{"greeting"}
	p.Constraints = map[string]string{"greeting": "nonblank, 1–80 UTF-8 bytes"}
	p.Schema = json.RawMessage(`{"type":"object","properties":{"greeting":{"type":"string","minLength":1,"maxLength":80}},"required":["greeting"],"additionalProperties":false}`)
	return p
}

func (a *hostedGreeter) SayHello(from atomos.ID, in *api.HelloRequest) (*api.HelloReply, error) {
	ctx := atomos.CallContext(from)
	self, link := a.self, a.link
	next := func(ctx context.Context, raw []byte) (proto.Message, error) {
		req := new(api.HelloRequest)
		if e := proto.Unmarshal(raw, req); e != nil {
			return nil, e
		}
		if req.Name == "hold" {
			link.entered <- struct{}{}
			<-ctx.Done()
			link.canceled <- struct{}{}
			return nil, ctx.Err()
		}
		return api.NewGreeterRef(self.Cosmos(), link.next).SayHello(ctx, self, req)
	}
	if a.link.client == nil {
		if in.Name == "cycle" {
			return api.NewGreeterRef(a.self.Cosmos(), "py").SayHello(ctx, a.self, &api.HelloRequest{Name: ">>return"})
		}
		return a.greeterAtom.SayHello(from, in)
	}
	out := new(api.HelloReply)
	err := a.link.host.Dispatch(ctx, a.link.client, "Greeter.SayHello", in, &api.HelloData{Greeting: a.greeting}, out, next)
	if err != nil {
		return nil, err
	}
	return out, nil
}

func serveRPC(t *testing.T, register func(*grpc.Server)) string {
	t.Helper()
	ln, e := net.Listen("tcp", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	s := grpc.NewServer()
	register(s)
	go func() { _ = s.Serve(ln) }()
	t.Cleanup(s.Stop)
	return ln.Addr().String()
}
func connectRPC(t *testing.T, addr string) *grpc.ClientConn {
	t.Helper()
	if !strings.HasPrefix(addr, "127.0.0.1:") {
		t.Fatalf("expected loopback, got %q", addr)
	}
	c, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func newLink(t *testing.T, lang, next string) *link {
	t.Helper()
	h := worker.NewHost()
	addr := serveRPC(t, func(s *grpc.Server) { pb.RegisterHostServer(s, h) })
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, err := pb.NewHostClient(connectRPC(t, addr)).Invoke(ctx, &pb.Call{}); status.Code(err) != codes.Unauthenticated {
		t.Fatal("open host", err)
	}
	var endpoint string
	if lang == "Go" {
		ref := &worker.Reference{Secret: h.Secret(), Handle: func(_ context.Context, turn *pb.Turn) (proto.Message, error) {
			req := new(api.HelloRequest)
			data := new(api.HelloData)
			if proto.Unmarshal(turn.Input, req) != nil || proto.Unmarshal(turn.State, data) != nil {
				return nil, errors.New("bad message")
			}
			return &api.HelloReply{Message: data.Greeting + ", " + req.Name + "!"}, nil
		}}
		endpoint = serveRPC(t, func(s *grpc.Server) { pb.RegisterWorkerServer(s, ref) })
	} else {
		cmd := exec.Command("python3", "../../worker/python/greeter.py")
		if lang == "Rust" {
			cmd = exec.Command(os.Getenv("ATOMOS_RUST"))
		}
		cmd.Env = append(os.Environ(), "ATOMOS_HOST="+addr, "ATOMOS_SESSION="+h.Secret())
		cmd.Stderr = os.Stderr
		stdout, e := cmd.StdoutPipe()
		if e != nil {
			t.Fatal(e)
		}
		if e = cmd.Start(); e != nil {
			t.Fatal(e)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
		ready := make(chan string, 1)
		go func() { line, _ := bufio.NewReader(stdout).ReadString('\n'); ready <- strings.TrimSpace(line) }()
		select {
		case endpoint = <-ready:
		case <-ctx.Done():
			t.Fatal("startup", lang)
		}
	}
	c := pb.NewWorkerClient(connectRPC(t, endpoint))
	if _, err := c.Dispatch(ctx, &pb.Turn{}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("open %s worker: %v", lang, err)
	}
	return &link{h, c, next, make(chan struct{}, 1), make(chan struct{}, 1)}
}

func TestHostedGreeter(t *testing.T) {
	d := &hostedDeveloper{links: map[string]*link{
		"entry": {host: worker.NewHost()}, "go": newLink(t, "Go", "entry"), "py": newLink(t, "Python", "rs"), "rs": newLink(t, "Rust", "entry"),
	}}
	const editor = "unique-editor-credential-for-local-test"
	r := (&atomos.CosmosRunnable{}).SetMainScript(&captureScript{started: make(chan *atomos.CosmosProcess, 1)}).AddElementImplementationWithSpawn(api.GetGreeterImplement(d)).SetRuntimeEditor("owner", editor)
	r.SetConfig(&atomos.Config{Cosmos: "hello", Node: "workers", Customize: map[string][]byte{"_debug_server": []byte("127.0.0.1:0"), "_debug_server_token": []byte("reader")}})
	p := atomostest.Run(t, r)
	self := p.Self()
	for name := range d.links {
		id, e := api.SpawnGreeterAtom(self, self, name, &api.HelloSpawnArg{Name: name})
		if e != nil {
			t.Fatal(e)
		}
		defer id.Release()
	}
	say := func(ctx context.Context, name, msg string) (string, error) {
		out, e := api.NewGreeterRef(self, name).SayHello(ctx, self, &api.HelloRequest{Name: msg})
		return out.GetMessage(), e
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for _, check := range [][2]string{{"go", "世界"}, {"py", ">世界"}, {"rs", ">世界"}, {"py", ">>世界"}} {
		if got, err := say(ctx, check[0], check[1]); err != nil || got != "Hello, 世界!" {
			t.Fatalf("route %v got %q %v", check, got, err)
		}
	}
	if _, e := say(ctx, "entry", "cycle"); atomos.CodeOf(e) != atomos.ErrCodeIDFirstSyncCallDeadlock {
		t.Fatalf("Go → Python → Rust → Go: %v", e)
	}
	for name, lang := range map[string]string{"py": "Python", "rs": "Rust", "go": "Go"} {
		t.Run(lang, func(t *testing.T) {
			if name != "go" {
				l := d.links[name]
				child, stop := context.WithCancel(ctx)
				defer stop()
				done := make(chan error, 1)
				go func() { _, e := say(child, name, ">hold"); done <- e }()
				select {
				case <-l.entered:
				case <-time.After(3 * time.Second):
					t.Fatal("no callback")
				}
				stop()
				select {
				case <-l.canceled:
				case <-time.After(time.Second):
					t.Fatal("child leaked")
				}
				if e := <-done; e == nil {
					t.Fatal("canceled call succeeded")
				}
				if got, e := say(ctx, name, "again"); e != nil || got != "Hello, again!" {
					t.Fatal(got, e)
				}
			}
			request := func(method, token, rev string, want int) monitor.View {
				t.Helper()
				url := "http://" + p.ManagerAddress() + "/actor?element=Greeter&atom=" + name
				req, e := http.NewRequestWithContext(ctx, method, url, strings.NewReader(`{"greeting":"Welcome"}`))
				if e != nil {
					t.Fatal(e)
				}
				req.Header.Set("Authorization", "Bearer reader")
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("X-Atomos-Editor", token)
				if rev != "" {
					req.Header.Set("If-Match", fmt.Sprintf("%q", rev))
				}
				resp, e := http.DefaultClient.Do(req)
				if e != nil {
					t.Fatal(e)
				}
				defer resp.Body.Close()
				b, e := io.ReadAll(resp.Body)
				if e != nil || resp.StatusCode != want {
					t.Fatalf("%s: %d %s %v", method, resp.StatusCode, b, e)
				}
				var v monitor.View
				if want == 200 && json.Unmarshal(b, &v) != nil {
					t.Fatal(string(b))
				}
				return v
			}
			v := request("GET", "", "", 200)
			if v.Profile == nil || v.Profile.Language != lang || !v.Profile.Healthy || v.Profile.Version == "" || len(v.Profile.Schema) == 0 || !v.Editable {
				t.Fatalf("profile %+v", v.Profile)
			}
			request("PUT", "reader", v.Revision, 403)
			request("PUT", editor, v.Revision, 200)
			request("PUT", editor, v.Revision, 412)
			if got, e := say(ctx, name, "edited"); e != nil || got != "Welcome, edited!" {
				t.Fatal(got, e)
			}
		})
	}
}
