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
	"sort"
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

// The three stages belong to the same synchronous request. GC overlap
// covers recorded stop-the-world pauses, not concurrent marking. Throttling
// is a cgroup-wide delta since the preceding sample, not a causal label.
type rcSlowCall struct {
	AtSeconds, TotalMS, BeforeQueueMS, QueueMS, AfterDequeueMS, GCOverlapMS float64
	ThrottlePeriodsSinceSample, StealTicksSinceSample                       int64
}

func rcThrottle() int64 {
	for _, line := range strings.Split(rcPath("/sys/fs/cgroup/cpu.stat"), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == "nr_throttled" {
			if n, e := strconv.ParseInt(fields[1], 10, 64); e == nil {
				return n
			}
		}
	}
	return -1
}

// The aggregate CPU line in Linux /proc/stat records time the hypervisor
// spent running other guests, in USER_HZ ticks summed across virtual CPUs.
func rcStealTicks(stat string) int64 {
	line, _, _ := strings.Cut(stat, "\n")
	fields := strings.Fields(line)
	if len(fields) < 9 || fields[0] != "cpu" {
		return -1
	}
	v, err := strconv.ParseInt(fields[8], 10, 64)
	if err != nil || v < 0 {
		return -1
	}
	return v
}

func rcCounterDelta(atStart, atEnd int64) int64 {
	if atStart < 0 || atEnd < atStart {
		return -1
	}
	return atEnd - atStart
}

func rcOverlap(m *runtime.MemStats, at, now time.Time) float64 {
	var ns int64
	for i, end := range m.PauseEnd {
		if end == 0 {
			continue
		}
		left := max(at.UnixNano(), int64(end)-int64(m.PauseNs[i]))
		right := min(now.UnixNano(), int64(end))
		if right > left {
			ns += right - left
		}
	}
	return float64(ns) / 1e6
}

type rcLoadResult struct {
	AllocatedBytes, Allocations                                       uint64
	GCCycles                                                          uint32
	GCPauseMS                                                         float64
	ThrottlePeriods, StealTicks                                       int64
	SlowCalls                                                         uint64
	SlowThresholdMS                                                   float64
	Slowest                                                           []rcSlowCall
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
	// Single synchronous caller, one outstanding greeting at most.
	var admittedAt, dispatchedAt time.Time
	box := local.atomos.mailbox
	box.mutex.Lock()
	box.observeQueue = func(m *mail, admitted bool) {
		if am, ok := m.data.(*baseAtomosMail); !ok || am.name != "Greeting" {
			return
		}
		if admitted {
			admittedAt = time.Now()
		} else {
			dispatchedAt = time.Now()
			queue.add(dispatchedAt.Sub(admittedAt))
		}
	}
	box.mutex.Unlock()
	defer func() { box.mutex.Lock(); box.observeQueue = nil; box.mutex.Unlock() }()

	var result rcLoadResult
	threshold := 2 * time.Millisecond
	if remote {
		threshold = 10 * time.Millisecond
	}
	result.SlowThresholdMS = float64(threshold) / 1e6
	before := rcEtcd(t, ee.endpoint)
	control := func() int64 { return owner.lifecycle.controlReads.Load() + peer.lifecycle.controlReads.Load() }
	reads := control()
	var initial, final runtime.MemStats
	runtime.ReadMemStats(&initial)
	startThrottle, startSteal := rcThrottle(), rcStealTicks(rcPath("/proc/stat"))
	throttled, stolen := startThrottle, startSteal
	start := time.Now()
	next, windowStart := start, start
	var window rcHistogram
	end := start.Add(duration)
	for {
		if !time.Now().Before(next) {
			result.sample(t, ee, owner, peer)
			throttled, stolen = rcThrottle(), rcStealTicks(rcPath("/proc/stat"))
			// Sample at a different cadence than the one-second watch probes.
			next = next.Add(307 * time.Millisecond)
		}
		at := time.Now()
		call()
		now := time.Now()
		if elapsed := now.Sub(at); elapsed >= threshold {
			result.SlowCalls++
			if len(result.Slowest) < 8 || float64(elapsed)/1e6 > result.Slowest[7].TotalMS {
				box.mutex.Lock()
				enter, leave := admittedAt, dispatchedAt
				box.mutex.Unlock()
				if enter.Before(at) || leave.Before(enter) || leave.After(now) {
					t.Fatal("unmatched mailbox observation")
				}
				var m runtime.MemStats
				runtime.ReadMemStats(&m)
				slow := rcSlowCall{
					AtSeconds: now.Sub(start).Seconds(), TotalMS: float64(elapsed) / 1e6,
					BeforeQueueMS: float64(enter.Sub(at)) / 1e6, QueueMS: float64(leave.Sub(enter)) / 1e6,
					AfterDequeueMS: float64(now.Sub(leave)) / 1e6, GCOverlapMS: rcOverlap(&m, at, now),
					ThrottlePeriodsSinceSample: rcCounterDelta(throttled, rcThrottle()),
					StealTicksSinceSample:      rcCounterDelta(stolen, rcStealTicks(rcPath("/proc/stat"))),
				}
				result.Slowest = append(result.Slowest, slow)
				sort.Slice(result.Slowest, func(i, j int) bool { return result.Slowest[i].TotalMS > result.Slowest[j].TotalMS })
				if len(result.Slowest) > 8 {
					result.Slowest = result.Slowest[:8]
				}
			}
		}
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
	runtime.ReadMemStats(&final)
	result.AllocatedBytes = final.TotalAlloc - initial.TotalAlloc
	result.Allocations = final.Mallocs - initial.Mallocs
	result.GCCycles = final.NumGC - initial.NumGC
	result.GCPauseMS = float64(final.PauseTotalNs-initial.PauseTotalNs) / 1e6
	result.ThrottlePeriods = rcCounterDelta(startThrottle, rcThrottle())
	result.StealTicks = rcCounterDelta(startSteal, rcStealTicks(rcPath("/proc/stat")))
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

func TestRC2GCOverlap(t *testing.T) {
	var m runtime.MemStats
	m.PauseEnd[0] = 5e6
	m.PauseNs[0] = 3e6
	m.PauseEnd[1] = 11e6
	m.PauseNs[1] = 4e6
	if got := rcOverlap(&m, time.Unix(0, 3e6), time.Unix(0, 8e6)); got != 3 {
		t.Fatal(got)
	}
}

func TestRC2CPUAccounting(t *testing.T) {
	for stat, want := range map[string]int64{
		"cpu  100 0 2 3 4 5 6 78 90 0\ncpu0 0 0 0 0 0 0 0 2": 78,
		"cpu 0 0 0 0 0 0 0 0":                                0,
		"":                                                   -1,
		"cpu 1 2":                                            -1,
		"cpu0 1 2 3 4 5 6 7 8":                               -1,
		"cpu 1 2 3 4 5 6 7 bad":                              -1,
		"cpu 1 2 3 4 5 6 7 -3":                               -1,
	} {
		if got := rcStealTicks(stat); got != want {
			t.Errorf("steal for %q = %d, want %d", stat, got, want)
		}
	}
	if rcCounterDelta(-1, 8) != -1 || rcCounterDelta(5, 4) != -1 || rcCounterDelta(3, 8) != 5 {
		t.Fatal("missing, reset or increasing CPU counter")
	}
}
