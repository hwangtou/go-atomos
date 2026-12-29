//go:build integration && release && performance

package atomos

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Bounded histograms avoid retaining one sample per call throughout a soak.
// Each bucket reports the inclusive upper bound, rounded up to a microsecond.
type rcHistogram struct {
	buckets [20001]uint64
	count   uint64
	max     time.Duration
}

func (h *rcHistogram) add(d time.Duration) {
	h.count++
	h.max = max(h.max, d)
	h.buckets[min((d+time.Microsecond-1)/time.Microsecond, 20000)]++
}
func (h *rcHistogram) p99() float64 {
	var seen uint64
	for us, n := range h.buckets {
		seen += n
		if seen*100 >= h.count*99 {
			if us == 20000 {
				return float64(h.max) / 1e6
			}
			return float64(us) / 1000
		}
	}
	panic("missing percentile")
}

type rcInterval struct {
	Seconds, CallsPerSecond, P99Millis float64
}

type rcLoadResult struct {
	Windows                                                           []rcInterval
	Calls                                                             uint64
	Seconds, CallsPerSecond, P99Millis, MaxMillis                     float64
	QueueSamples                                                      uint64
	QueueP99Millis, QueueMaxMillis                                    float64
	PeakHeapBytes, PeakRSSBytes                                       uint64
	WatchMaxAgeMillis, WatchMaxRevisionLag                            int64
	EtcdKVRequests, EtcdCommittedProposals, SampleReads, ControlReads int64
	Observations                                                      int
}

func rcPath(path string) string {
	data, _ := os.ReadFile(path)
	return strings.TrimSpace(string(data))
}

func rcCPU() string {
	for _, line := range strings.Split(rcPath("/proc/cpuinfo"), "\n") {
		if strings.HasPrefix(line, "model name") {
			_, cpu, _ := strings.Cut(line, ":")
			return strings.TrimSpace(cpu)
		}
	}
	return runtime.GOARCH
}

type rcCounters struct{ kv, proposals int64 }

// Scrape the actual server, including background reconciliation and probes.
// Reading /metrics itself issues no KV requests.
func rcEtcd(t *testing.T, endpoint string) rcCounters {
	t.Helper()
	client := http.Client{Timeout: 4 * time.Second}
	rsp, err := client.Get("http://" + endpoint + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer rsp.Body.Close()
	if rsp.StatusCode != 200 {
		t.Fatal(rsp.Status)
	}
	var c rcCounters
	scan := bufio.NewScanner(rsp.Body)
	for scan.Scan() {
		line := scan.Text()
		kv := strings.HasPrefix(line, "grpc_server_started_total{") && strings.Contains(line, `grpc_service="etcdserverpb.KV"`)
		proposals := strings.HasPrefix(line, "etcd_server_proposals_committed_total ")
		if !kv && !proposals {
			continue
		}
		_, s, _ := strings.Cut(line, " ")
		n, err := strconv.ParseFloat(s, 64)
		if err != nil {
			t.Fatal(err)
		}
		if kv {
			c.kv += int64(n)
		} else {
			c.proposals = int64(n)
		}
	}
	if e := scan.Err(); e != nil {
		t.Fatal(e)
	}
	if c.kv == 0 || c.proposals == 0 {
		t.Fatalf("missing etcd counters: %+v", c)
	}
	return c
}

func (r *rcLoadResult) sample(t *testing.T, ee *embeddedEtcd, peers ...*CosmosProcess) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	current, err := ee.client.Get(ctx, contractKey(rcCosmos))
	if err != nil {
		t.Fatal(err)
	}
	r.SampleReads++
	for _, p := range peers {
		state := p.Readiness()
		confirmed, e := strconv.ParseInt(state.WatchRevision, 10, 64)
		if !state.Serving || e != nil {
			t.Fatalf("readiness during load: %+v", state)
		}
		r.WatchMaxRevisionLag = max(r.WatchMaxRevisionLag, current.Header.Revision-confirmed)
		r.WatchMaxAgeMillis = max(r.WatchMaxAgeMillis, state.WatchAgeMS)
	}
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	r.PeakHeapBytes = max(r.PeakHeapBytes, m.HeapAlloc)
	if rss := strings.Fields(rcPath("/proc/self/statm")); len(rss) > 1 {
		pages, e := strconv.ParseUint(rss[1], 10, 64)
		if e != nil {
			t.Fatal(e)
		}
		r.PeakRSSBytes = max(r.PeakRSSBytes, pages*uint64(os.Getpagesize()))
	}
	r.Observations++
}

func rcMeasure(t *testing.T, ee *embeddedEtcd, owner, peer *CosmosProcess, remote bool, duration time.Duration) rcLoadResult {
	t.Helper()
	sender := owner
	var dest CosmosNode = owner.local
	if remote {
		sender = peer
		until := time.Now().Add(10 * time.Second)
		for sender.local.GetCosmosNode("primary") == nil && time.Now().Before(until) {
			time.Sleep(20 * time.Millisecond)
		}
		primary := sender.local.GetCosmosNode("primary")
		if primary == nil {
			t.Fatal("peer did not discover the owner")
		}
		dest = primary
	}
	ctx, cancel := context.WithTimeout(t.Context(), duration+20*time.Second)
	defer cancel()
	pin, err := NewForTestAtomosRef(dest, "ledger").Pin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer pin.Close()
	if pin.GetIDInfo().Node != "primary" {
		t.Fatalf("unexpected destination %v", pin.GetIDInfo())
	}
	in := rcMessage("echo")
	call := func() {
		out, e := pin.Greeting(ctx, sender.local, in)
		if e != nil || out.GetNested().GetName() != "echo" {
			t.Fatalf("invalid response %v %v", out, e)
		}
	}
	for i := 0; i < 200; i++ {
		call()
	}
	local, e := owner.lifecycle.localActor(pin.GetIDInfo())
	if e != nil {
		t.Fatal(e)
	}
	var latency, queue rcHistogram
	sent := make(map[*mail]time.Time)
	box := local.atomos.mailbox
	box.mutex.Lock()
	box.observeQueue = func(m *mail, admitted bool) {
		if am, ok := m.data.(*baseAtomosMail); !ok || am.name != "Greeting" {
			return
		}
		if admitted {
			sent[m] = time.Now()
		} else if at, ok := sent[m]; ok {
			queue.add(time.Since(at))
			delete(sent, m)
		}
	}
	box.mutex.Unlock()
	defer func() { box.mutex.Lock(); box.observeQueue = nil; box.mutex.Unlock() }()

	var result rcLoadResult
	before := rcEtcd(t, ee.endpoint)
	control := func() int64 { return owner.lifecycle.controlReads.Load() + peer.lifecycle.controlReads.Load() }
	reads := control()
	start := time.Now()
	next, windowStart := start, start
	var window rcHistogram
	end := start.Add(duration)
	for {
		if !time.Now().Before(next) {
			result.sample(t, ee, owner, peer)
			// Sample at a different cadence than the one-second watch probes.
			next = next.Add(307 * time.Millisecond)
		}
		at := time.Now()
		call()
		now := time.Now()
		latency.add(now.Sub(at))
		window.add(now.Sub(at))
		if now.Sub(windowStart) >= 10*time.Second || !now.Before(end) {
			elapsed := now.Sub(windowStart).Seconds()
			result.Windows = append(result.Windows, rcInterval{elapsed, float64(window.count) / elapsed, window.p99()})
			windowStart = now
			if !now.Before(end) {
				break
			}
			window = rcHistogram{}
		}
	}
	result.Seconds = time.Since(start).Seconds()
	result.ControlReads = control() - reads
	after := rcEtcd(t, ee.endpoint)
	result.EtcdKVRequests = after.kv - before.kv
	result.EtcdCommittedProposals = after.proposals - before.proposals
	result.Calls = latency.count
	result.CallsPerSecond = float64(latency.count) / result.Seconds
	result.P99Millis = latency.p99()
	result.MaxMillis = float64(latency.max) / 1e6
	box.mutex.Lock()
	result.QueueSamples = queue.count
	result.QueueP99Millis = queue.p99()
	result.QueueMaxMillis = float64(queue.max) / 1e6
	box.mutex.Unlock()
	if result.ControlReads != 0 || result.QueueSamples != result.Calls || result.EtcdKVRequests < result.SampleReads || result.EtcdCommittedProposals < 0 {
		t.Errorf("invalid sample accounting %+v", result)
	}
	return result
}

func TestReleaseLoad(t *testing.T) {
	duration := 2 * time.Minute
	if testing.Short() {
		duration = 3 * time.Second
	}
	var goals struct{ Local, Loopback callTarget }
	b, e := os.ReadFile("conformance/v3/targets.json")
	if e != nil {
		t.Fatal(e)
	}
	if err := json.Unmarshal(b, &goals); err != nil {
		t.Fatal(err)
	}
	ee := newEmbeddedEtcd(t)
	ca := newSecurityTestCA(t)
	start := func(name string) *CosmosProcess {
		return rcNode(t, rcConfig{name, ee.endpoint, "load-observer", "separate-operator-secret-for-load", rcCert(t, ca, name)})
	}
	owner := start("primary")
	id, err := SpawnForTestAtomosAtom(owner.local, owner.local, "ledger", &ForTestSpawnArg{Name: "41"})
	if err != nil {
		t.Fatal(err)
	}
	defer id.Release()
	peer := start("peer")
	report := map[string]any{
		"go": runtime.Version(), "os": runtime.GOOS, "arch": runtime.GOARCH, "cpu": rcCPU(),
		"gomaxprocs": runtime.GOMAXPROCS(0), "cpuMax": rcPath("/sys/fs/cgroup/cpu.max"), "memoryMax": rcPath("/sys/fs/cgroup/memory.max"),
		"durationPerPath": duration.String(), "short": testing.Short(), "targets": json.RawMessage(b),
		"workload": "single caller, pinned ledger, nested four-byte echo, managed strict shard, two nodes with mTLS, one embedded etcd, 200 warm-up calls per path",
	}
	for _, tc := range []struct {
		name string
		goal callTarget
	}{{"local", goals.Local}, {"loopback", goals.Loopback}} {
		t.Run(tc.name, func(t *testing.T) {
			r := rcMeasure(t, ee, owner, peer, tc.name == "loopback", duration)
			report[tc.name] = r
			t.Logf("%s: %d calls, %.1f/s, p99 %.3f ms", tc.name, r.Calls, r.CallsPerSecond, r.P99Millis)
			if !testing.Short() && (tc.goal.MinCallsPerSecond <= 0 || tc.goal.MaxP99Millis <= 0 || r.CallsPerSecond < tc.goal.MinCallsPerSecond || r.P99Millis > tc.goal.MaxP99Millis) {
				t.Errorf("missed %s target %+v", tc.name, tc.goal)
			}
		})
	}
	report["passed"] = !t.Failed() && !testing.Short()
	raw, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if path := os.Getenv("ATOMOS_LOAD_REPORT"); path != "" && !testing.Short() {
		if e := os.WriteFile(path, append(raw, '\n'), 0644); e != nil {
			t.Fatal(e)
		}
	}
	fmt.Println(string(raw))
}
