//go:build integration && release && rc2

package atomos

import (
	"context"
	"crypto/rand"
	"fmt"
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

// These fixtures only run inside scripts/test-hosts.sh. A private virtual
// cable joins two fresh machines. Neither guest has an external interface.
const vmOwner = "10.44.0.1"
const vmEndpoint = vmOwner + ":2379"

func TestRC2IssueHostCredentials(t *testing.T) {
	dest := os.Getenv("ATOMOS_GUEST_ROOT")
	if dest == "" {
		t.Skip("host provisioning only")
	}
	ca := newSecurityTestCA(t)
	for i, name := range []string{"owner", "peer"} {
		ip := net.ParseIP(fmt.Sprintf("10.44.0.%d", i+1))
		cfg := writeSecurityTestTLSConfig(t, ca, testLeafFor(t, ca, rcCosmos, name, true, ip), newSecurityTestLeaf(t, ca, rcCosmos, name, false))
		dir := filepath.Join(dest, name)
		if err := os.Mkdir(dir, 0700); err != nil {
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
	ip := "10.44.0.2"
	if name == "owner" {
		ip = vmOwner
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
	if name == "peer" && await("/test/owner") == host {
		t.Fatal("guests share a kernel")
	}
	tls := &CertConfig{CertPath: "/server-chain.crt", KeyPath: "/server.key", ClientCaPath: "/client-ca.crt", ClientCertPath: "/client.crt", ClientKeyPath: "/client.key"}
	if name == "peer" {
		t.Cleanup(func() {
			if !t.Failed() {
				if _, e := cli.Put(ctx, "/test/peer", host); e != nil {
					t.Error(e)
				}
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
		if _, e = cli.Put(ctx, "/test/owner", host); e != nil {
			t.Fatal(e)
		}
		if await("/test/peer") == host {
			t.Fatal("duplicate guest")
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
