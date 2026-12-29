//go:build integration && release && rc2

package atomos

import (
	"context"
	"crypto/rand"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"
	"go.etcd.io/etcd/server/v3/embed"
)

// On QEMU the isolated cable uses fixed addresses. The same test can run
// on two prepared hosts on a private, firewalled test subnet.
func rehearsalIPs(t *testing.T) [2]string {
	t.Helper()
	a, b := os.Getenv("ATOMOS_OWNER_IP"), os.Getenv("ATOMOS_PEER_IP")
	if a == "" && b == "" {
		return [2]string{"10.44.0.1", "10.44.0.2"}
	}
	if a == b {
		t.Fatal("distinct host addresses required")
	}
	for _, ip := range []string{a, b} {
		addr := net.ParseIP(ip)
		if addr.To4() == nil || !addr.IsPrivate() || addr.String() != ip {
			t.Fatal("private IPv4 required")
		}
	}
	return [2]string{a, b}
}

func TestRC2IssueHostCredentials(t *testing.T) {
	dest := os.Getenv("ATOMOS_GUEST_ROOT")
	if dest == "" {
		t.Skip("host provisioning only")
	}
	ca := newSecurityTestCA(t)
	ips := rehearsalIPs(t)
	runID := rand.Text()
	for i, name := range []string{"owner", "peer"} {
		ip := net.ParseIP(ips[i])
		cfg := writeSecurityTestTLSConfig(t, ca, testLeafFor(t, ca, rcCosmos, name, true, ip), newSecurityTestLeaf(t, ca, rcCosmos, name, false))
		dir := filepath.Join(dest, name)
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "run-id"), []byte(runID), 0600); err != nil {
			t.Fatal(err)
		}
		for _, src := range []string{cfg.CertPath, cfg.KeyPath, cfg.ClientCaPath, cfg.ClientCertPath, cfg.ClientKeyPath} {
			b, err := os.ReadFile(src)
			if err != nil {
				t.Fatal(err)
			}
			if err = os.WriteFile(filepath.Join(dir, filepath.Base(src)), b, 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestRC2VirtualHost(t *testing.T) {
	name := os.Getenv("ATOMOS_GUEST")
	if name == "" {
		t.Skip("guest only")
	}
	if name != "owner" && name != "peer" {
		t.Fatal("invalid host")
	}
	ips := rehearsalIPs(t)
	ip := ips[1]
	vmEndpoint := net.JoinHostPort(ips[0], "2379")
	dir := os.Getenv("ATOMOS_FIXTURE_DIR")
	if dir == "" {
		dir = "/"
	}
	file := func(base string) string { return filepath.Join(dir, base) }
	run, err := os.ReadFile(file("run-id"))
	if err != nil || len(run) < 16 {
		t.Fatal("missing run identity")
	}
	prefix := "/test/" + string(run) + "/"
	if name == "owner" {
		ip = ips[0]
		cfg := embed.NewConfig()
		cfg.Dir = t.TempDir()
		cfg.ListenClientUrls = []url.URL{{Scheme: "http", Host: vmEndpoint}}
		cfg.AdvertiseClientUrls = cfg.ListenClientUrls
		cfg.ListenPeerUrls = []url.URL{{Scheme: "http", Host: "127.0.0.1:2380"}}
		cfg.AdvertisePeerUrls = cfg.ListenPeerUrls
		cfg.InitialCluster = cfg.InitialClusterFromName(cfg.Name)
		cfg.LogLevel = "error"
		srv, err := embed.StartEtcd(cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(srv.Close)
		select {
		case <-srv.Server.ReadyNotify():
		case <-time.After(45 * time.Second):
			t.Fatal("etcd start")
		}
	}
	cli, err := clientv3.New(clientv3.Config{Endpoints: []string{vmEndpoint}, DialTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Second)
	t.Cleanup(cancel)
	await := func(key string) string {
		for ctx.Err() == nil {
			v, e := cli.Get(ctx, key)
			if e == nil && len(v.Kvs) == 1 {
				return string(v.Kvs[0].Value)
			}
			time.Sleep(200 * time.Millisecond)
		}
		t.Fatal("guest readiness deadline: " + key)
		return ""
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		t.Fatal(err)
	}
	host := strings.TrimSpace(string(boot))
	if name == "peer" && await(prefix+"owner") == host {
		t.Fatal("guests share a kernel")
	}
	tls := &CertConfig{CertPath: file("server-chain.crt"), KeyPath: file("server.key"), ClientCaPath: file("client-ca.crt"), ClientCertPath: file("client.crt"), ClientKeyPath: file("client.key")}
	if name == "peer" {
		t.Cleanup(func() {
			result := host
			if t.Failed() {
				result = "failed"
			}
			if _, e := cli.Put(ctx, prefix+"peer", result); e != nil {
				t.Error(e)
			}
		})
	}
	p := rcNodeAt(t, rcConfig{name, vmEndpoint, rand.Text(), rand.Text(), tls}, ip)
	if name == "owner" {
		id, e := SpawnForTestAtomosAtom(p.local, p.local, "ledger", &ForTestSpawnArg{Name: "40"})
		if e != nil {
			t.Fatal(e)
		}
		defer id.Release()
		if _, e = cli.Put(ctx, prefix+"owner", host); e != nil {
			t.Fatal(e)
		}
		switch await(prefix + "peer") {
		case host:
			t.Fatal("duplicate guest")
		case "failed":
			t.Fatal("peer reported failure")
		}
		out, e := NewForTestAtomosRef(p.local, "ledger").Greeting(ctx, p.local, rcMessage("read"))
		if e != nil || out.GetNested().GetName() != "41" {
			t.Fatalf("missing peer write: %v %v", out, e)
		}
	} else {
		for p.local.GetCosmosNode("owner") == nil && ctx.Err() == nil {
			time.Sleep(50 * time.Millisecond)
		}
		dst := p.local.GetCosmosNode("owner")
		if dst == nil {
			t.Fatal("owner missing")
		}
		// Discovery can publish the address before the first mTLS connection
		// is ready. Bound cold-start retries to connection setup only.
		ready, stop := context.WithTimeout(ctx, 15*time.Second)
		defer stop()
		for dst.getCurrentClientContext(ready) == nil {
			if ready.Err() != nil {
				t.Fatal("owner mTLS transport never became ready")
			}
			time.Sleep(100 * time.Millisecond)
		}
		pin, e := NewForTestAtomosRef(dst, "ledger").Pin(ctx)
		if e != nil {
			t.Fatal(e)
		}
		defer pin.Close()
		for i := 0; i <= 1000; i++ {
			op, want := "echo", "echo"
			if i == 1000 {
				op, want = "add", "41"
			}
			out, e := pin.Greeting(ctx, p.local, rcMessage(op))
			if e != nil || out.GetNested().GetName() != want {
				t.Fatalf("call %d: %v %v", i, out, e)
			}
		}

	}
	t.Logf("host=%s ip=%s kernel_boot=%s mTLS echoes=1000 balance=41", name, ip, host)
}
