//go:build integration && release

package atomos

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hwangtou/go-atomos/v3/internal/monitor"
	clientv3 "go.etcd.io/etcd/client/v3"
)

type rehearsal struct {
	t                  *testing.T
	dir, reader, admin string
	ca                 *securityTestCertificate
	etcd               *embeddedEtcd
}
type rcProcess struct {
	*rehearsal
	name, addr string
	cmd        *exec.Cmd
	input      io.WriteCloser
	output     *bufio.Scanner
}

func newRehearsal(t *testing.T) *rehearsal {
	dir := os.Getenv("ATOMOS_REHEARSAL")
	if dir == "" {
		t.Fatal("use make test-transitions to build historical executables")
	}
	return &rehearsal{t, dir, rand.Text(), rand.Text(), newSecurityTestCA(t), newEmbeddedEtcd(t)}
}

func (r *rehearsal) start(name, build string) *rcProcess {
	t := r.t
	bin := filepath.Join(r.dir, "beta")
	if build == "candidate" {
		var e error
		bin, e = os.Executable()
		if e != nil {
			t.Fatal(e)
		}
	}
	cfg := rcConfig{name, r.etcd.endpoint, r.reader, r.admin, rcCert(t, r.ca, name)}
	data, e := json.Marshal(cfg)
	if e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 110*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, bin, "-test.run=^TestReleaseNode$", "-test.timeout=105s")
	cmd.Env = append(os.Environ(), "ATOMOS_RC_CHILD="+string(data))
	cmd.Stderr = os.Stderr
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	p := &rcProcess{r, name, "", cmd, input, bufio.NewScanner(output)}
	if e := cmd.Start(); e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() {
		if p.cmd != nil {
			cancel()
			_ = cmd.Wait()
		}
	})
	p.addr = p.receive().Address
	if !strings.HasPrefix(p.addr, "127.0.0.1:") {
		t.Fatal("bad manager address")
	}
	p.await("ready -", "")
	t.Logf("%s %s ready, pid %d", build, name, cmd.Process.Pid)
	return p
}

func (p *rcProcess) receive() rcReply {
	for p.output.Scan() {
		line := p.output.Text()
		if strings.HasPrefix(line, "RC: ") {
			var reply rcReply
			if err := json.Unmarshal([]byte(line[4:]), &reply); err != nil {
				p.t.Fatal(err)
			}
			return reply
		}
		p.t.Logf("%s: %s", p.name, line)
	}
	p.t.Fatalf("child %s disconnected: %v", p.name, p.output.Err())
	return rcReply{}
}
func (p *rcProcess) stop() {
	if _, e := fmt.Fprintln(p.input, "stop -"); e != nil {
		p.t.Fatal(e)
	}
	_ = p.input.Close()
	for p.output.Scan() {
		p.t.Log(p.output.Text())
	}
	e := p.cmd.Wait()
	p.cmd = nil
	if e != nil {
		p.t.Fatal(e)
	}
}
func (p *rcProcess) request(command string) rcReply {
	if _, e := fmt.Fprintln(p.input, command); e != nil {
		p.t.Fatal(e)
	}
	return p.receive()
}
func (p *rcProcess) once(command string) rcReply {
	p.t.Helper()
	r := p.request(command)
	if r.Error != "" {
		p.t.Fatalf("%s %s: %s", p.name, command, r.Error)
	}
	return r
}
func (p *rcProcess) await(command, value string) {
	p.t.Helper()
	// Only retry read-only checks during discovery and handoff.
	if !strings.HasPrefix(command, "read ") && command != "ready -" {
		p.t.Fatal("unsafe retry")
	}
	until := time.Now().Add(20 * time.Second)
	for {
		r := p.request(command)
		if r.Error == "" && (command != "ready -" || r.Ready) {
			if r.Value != value {
				p.t.Fatalf("%s got %q, want %q", command, r.Value, value)
			}
			return
		}
		if time.Now().After(until) {
			p.t.Fatalf("timed out: %s %s %+v", p.name, command, r)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (r *rehearsal) cli(out any, args ...string) {
	r.t.Helper()
	ctx, cancel := context.WithTimeout(r.t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(r.dir, "atomosctl"), args...)
	cmd.Env = append(os.Environ(), "ATOMOS_DEBUG_TOKEN="+r.reader, "ATOMOS_ADMIN_TOKEN="+r.admin)
	b, e := cmd.CombinedOutput()
	if e != nil {
		r.t.Fatalf("atomosctl %v: %v %s", args, e, b)
	}
	if e = json.Unmarshal(b, out); e != nil {
		r.t.Fatalf("CLI response: %s %v", b, e)
	}
}

func (r *rehearsal) move(from, to *rcProcess, want string, prior uint64) uint64 {
	t := r.t
	to.await("read "+from.name, want)
	list := from.addr + "," + to.addr
	var plan ShardPlan
	r.cli(&plan, "preview", list, to.name, "0", "preview")
	if len(plan.Blockers) != 0 || plan.Source != from.name || plan.Target != to.name || plan.Action != "move" || len(plan.Actors) != 1 || plan.Actors[0].Atom != "ledger" || plan.Fence != strconv.FormatUint(prior, 10) {
		t.Fatalf("invalid preview %+v", plan)
	}
	var op ShardMove
	r.cli(&op, "apply", list, to.name, "0", "preview", plan.Revision)
	if op.ID == "" || op.Phase != "planned" {
		t.Fatalf("invalid approval %+v", op)
	}
	var status monitor.ShardStatus
	r.cli(&status, "wait-move", list, to.name, "0", op.ID, "20s")
	if status.Operation != op.ID || status.Phase != "ready" {
		t.Fatal("operation did not settle", status)
	}
	from.await("read "+to.name, want)
	next := to.once("pin " + to.name).Fence
	if next <= prior || from.once("retired -").Value != "fenced" {
		t.Fatal("old authority survived handoff")
	}
	var cluster []struct{ Runtime *monitor.Node }
	r.cli(&cluster, "cluster", list)
	if len(cluster) != 2 {
		t.Fatal("missing member")
	}
	for _, member := range cluster {
		n := member.Runtime
		if n == nil || !n.Readiness.Serving || len(n.Shards) != 1 || n.Shards[0].Owner != to.name || n.Shards[0].Operation != op.ID || n.Shards[0].Phase != "ready" {
			t.Fatalf("unconfirmed operation %s: %+v", op.ID, n)
		}
	}
	t.Logf("%s -> %s, fence %d -> %d, verified checkpoint %s, old handle and writer refused", from.name, to.name, prior, next, want)
	return next
}

func TestReleaseRolling(t *testing.T) {
	r := newRehearsal(t)
	a := r.start("blue", "beta")
	a.once("spawn 40")
	f := a.once("pin blue").Fence
	b := r.start("green", "beta")
	b.await("read blue", "40")
	if b.once("add blue").Value != "41" {
		t.Fatal("initial write")
	}
	c := r.start("canary", "candidate")
	c.await("read blue", "41")
	b.stop()
	f = r.move(a, c, "41", f)
	if a.once("add canary").Value != "42" {
		t.Fatal("mixed version write")
	}
	d := r.start("next", "candidate")
	d.await("read canary", "42")
	a.stop()
	f = r.move(c, d, "42", f)
	if c.once("add next").Value != "43" {
		t.Fatal("candidate write")
	}
	// Reverse the rollout using current data, never an older snapshot.
	e := r.start("rollback", "beta")
	e.await("read next", "43")
	c.stop()
	r.move(d, e, "43", f)
	if d.once("add rollback").Value != "44" {
		t.Fatal("rollback write")
	}
	last := r.start("standby", "beta")
	last.await("read rollback", "44")
	d.stop()
	last.await("read rollback", "44")
	last.stop()
	e.stop()
	t.Log("PASS all-Beta -> mixed -> all-candidate -> mixed -> all-Beta, ledger 40 to 44")
}

// Read the complete etcd snapshot stream, check its appended checksum and
// persist it to a private scratch directory for the duration of the rehearsal.
func rcBackup(t *testing.T, endpoint string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cli, e := clientv3.New(clientv3.Config{Endpoints: []string{endpoint}, DialTimeout: 3 * time.Second})
	if e != nil {
		t.Fatal(e)
	}
	defer cli.Close()
	snapshot, e := cli.Snapshot(ctx)
	if e != nil {
		t.Fatal(e)
	}
	defer snapshot.Close()
	data, e := io.ReadAll(snapshot)
	if e != nil || len(data) <= sha256.Size {
		t.Fatal("empty snapshot", e)
	}
	n := len(data) - sha256.Size
	if sha256.Sum256(data[:n]) != [sha256.Size]byte(data[n:]) {
		t.Fatal("damaged snapshot")
	}
	path := filepath.Join(t.TempDir(), "backup.db")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	t.Logf("verified %d-byte etcd snapshot", len(data))
	return path
}

type legacyLedger struct {
	Schema, Account string
	Balance         uint64
}

func decodeLedger(b []byte) (string, error) {
	var row struct {
		Schema, Account string
		Balance         *uint64
	}
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if dec.Decode(&row) != nil || dec.Decode(new(any)) != io.EOF || row.Schema != "legacy-1" || row.Account != "ledger" || row.Balance == nil || *row.Balance >= 1<<63 {
		return "", fmt.Errorf("refuse incompatible ledger")
	}
	return strconv.FormatUint(*row.Balance, 10), nil
}

func TestReleaseCutover(t *testing.T) {
	r := newRehearsal(t)
	old := newEmbeddedEtcd(t)
	// A separate store and trust root. The legacy runtime reads the old keys.
	server := newTestCert(t, "legacy-server", false, nil)
	client := newTestCert(t, "legacy-client", false, nil)
	for key, b := range map[string][]byte{"cluster_server_cert": server.certPEM, "cluster_server_key": server.keyPEM, "cluster_client_cert": client.certPEM, "cluster_client_key": client.keyPEM} {
		putTLSKey(t, old.client, key, b)
	}
	const key = "/application/ledger"
	ctx, cancel := context.WithTimeout(t.Context(), 65*time.Second)
	defer cancel()
	runLegacy := func() {
		cmd := exec.CommandContext(ctx, filepath.Join(r.dir, "legacy"), "-test.run=^TestLegacyLedger$", "-test.timeout=30s")
		cmd.Env = append(os.Environ(), "RC_LEGACY_ETCD="+old.endpoint, fmt.Sprintf("RC_LEGACY_PORT=%d", reserveLocalPort(t)))
		if b, e := cmd.CombinedOutput(); e != nil {
			t.Fatalf("legacy: %s %v", b, e)
		}
	}
	read := func(want string) ([]byte, int64) {
		rsp, e := old.client.Get(ctx, key)
		if e != nil || len(rsp.Kvs) != 1 {
			t.Fatal("missing ledger", e)
		}
		row := rsp.Kvs[0]
		got, err := decodeLedger(row.Value)
		if err != nil || got != want {
			t.Fatal("legacy ledger", got, err)
		}
		return row.Value, row.ModRevision
	}
	if _, e := old.client.Put(ctx, key, `{"Schema":"legacy-1","Account":"ledger","Balance":40}`, 0); e != nil {
		t.Fatal(e)
	}
	runLegacy() // Command.Wait proves the legacy writer is no longer running.
	exported, mod := read("41")
	rcBackup(t, old.endpoint)
	if err := os.WriteFile(filepath.Join(t.TempDir(), "application.json"), exported, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := decodeLedger([]byte(`{"Schema":"future","Account":"ledger","Balance":1}`)); err == nil {
		t.Fatal("bad migration accepted")
	}
	value, e := decodeLedger(exported)
	if e != nil {
		t.Fatal(e)
	}
	v3 := r.start("fresh", "candidate")
	v3.once("spawn " + value)
	v3.await("read fresh", "41")
	if got := v3.once("add fresh").Value; got != "42" {
		t.Fatal(got)
	}
	// The deployment must have no live legacy discovery namespace.
	resp, e := r.etcd.client.Get(ctx, "/cosmos/release/node/", clientv3.WithPrefix())
	if e != nil || len(resp.Kvs) != 0 {
		t.Fatal("legacy discovery leaked into v3", e)
	}
	rcBackup(t, r.etcd.endpoint)
	value = v3.once("read fresh").Value
	v3.stop()
	// Restore the old binary only after reconciling the latest v3 value
	// against the original export revision. A conflicting write must abort.
	balance, e := strconv.ParseUint(value, 10, 63)
	if e != nil {
		t.Fatal(e)
	}
	updated, e := json.Marshal(legacyLedger{"legacy-1", "ledger", balance})
	if e != nil {
		t.Fatal(e)
	}
	reconcile := func() bool {
		txn, err := old.client.Txn(ctx).If(clientv3.Compare(clientv3.ModRevision(key), "=", mod)).Then(EtcdOpPut(key, string(updated), 0)).Commit()
		if err != nil {
			t.Fatal(err)
		}
		return txn.Succeeded
	}
	if !reconcile() || reconcile() {
		t.Fatal("unsafe reverse migration")
	}
	read("42")
	runLegacy()
	read("43")
	t.Log("PASS coordinated cutover and reverse migration, disjoint stores and CAs, ledger 40 to 43")
}
