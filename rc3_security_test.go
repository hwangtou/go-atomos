//go:build integration && release && rc3

package atomos

import (
	"crypto/rand"
	"net/http"
	"os"
	"testing"
	"time"
)

// Keep the server trust anchor constant. A retired client's failure must
// come from the server removing trust in its issuing CA.
func TestRC3ClientCARotation(t *testing.T) {
	serverCA, old, fresh := newSecurityTestCA(t), newSecurityTestCA(t), newSecurityTestCA(t)
	server := newSecurityTestLeaf(t, serverCA, rcCosmos, "owner", true)
	config := func(issuer *securityTestCertificate) *CertConfig {
		return writeSecurityTestTLSConfig(t, serverCA, server, newSecurityTestLeaf(t, issuer, rcCosmos, "caller", false))
	}
	a, b := config(old), config(fresh)
	_, _, oldDial, e := getClusterTLSConfigFromFiles(a)
	if e != nil {
		t.Fatal(e)
	}
	_, _, newDial, e := getClusterTLSConfigFromFiles(b)
	if e != nil {
		t.Fatal(e)
	}
	for _, phase := range []struct {
		name         string
		trust        []byte
		oldOK, newOK bool
	}{
		{"before", old.certPEM, true, false},
		{"overlap", append(append([]byte{}, old.certPEM...), fresh.certPEM...), true, true},
		{"retired", fresh.certPEM, false, true},
	} {
		t.Run(phase.name, func(t *testing.T) {
			if err := os.WriteFile(b.ClientCaPath, phase.trust, 0600); err != nil {
				t.Fatal(err)
			}
			_, srv, _, e := getClusterTLSConfigFromFiles(b)
			if e != nil {
				t.Fatal(e)
			}
			_, call := startPeerCNServer(t, srv)
			if _, err := call(oldDial); (err == nil) != phase.oldOK {
				t.Fatalf("old client: %v", err)
			}
			if _, err := call(newDial); (err == nil) != phase.newOK {
				t.Fatalf("new client: %v", err)
			}
		})
	}
}

// Restart the same managed node on the same etcd with three independent new
// secrets. Omit If-Match to test authorization without approving a mutation.
func TestRC3ManagerRotation(t *testing.T) {
	ee := newEmbeddedEtcd(t)
	ca := newSecurityTestCA(t)
	type secrets struct{ read, edit, admin string }
	old, fresh := secrets{rand.Text(), rand.Text(), rand.Text()}, secrets{rand.Text(), rand.Text(), rand.Text()}
	for _, phase := range []struct {
		name          string
		active, other secrets
	}{{"before", old, fresh}, {"retired", fresh, old}} {
		if !t.Run(phase.name, func(t *testing.T) {
			a, b := phase.active, phase.other
			p := rcNodeAt(t, rcConfig{"owner", ee.endpoint, a.read, a.admin, rcCert(t, ca, "owner")}, "127.0.0.1", func(r *CosmosRunnable) { r.SetRuntimeEditor("operator", a.edit) })
			client := http.Client{Timeout: 4 * time.Second}
			check := func(method, path, reader, header, secret string, status int) {
				t.Helper()
				req, err := http.NewRequestWithContext(t.Context(), method, "http://"+p.debugServer.addr()+path, nil)
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Authorization", "Bearer "+reader)
				if header != "" {
					req.Header.Set(header, secret)
				}
				resp, err := client.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				if resp.StatusCode != status {
					t.Fatalf("%s %s: got %d want %d", method, path, resp.StatusCode, status)
				}
			}
			check("GET", "/runtime", a.read, "", "", 200)
			for _, cred := range []string{b.read, a.edit, a.admin} {
				check("GET", "/runtime", cred, "", "", 401)
			}
			const shard = "/shard?target=owner&action=preview&shard=0"
			check("POST", shard, a.read, "X-Atomos-Admin", a.admin, 428)
			check("PUT", "/actor", a.read, "X-Atomos-Editor", a.edit, 428)
			for _, cred := range []string{b.admin, a.edit} {
				check("POST", shard, a.read, "X-Atomos-Admin", cred, 403)
			}
			for _, cred := range []string{b.edit, a.admin} {
				check("PUT", "/actor", a.read, "X-Atomos-Editor", cred, 403)
			}
		}) {
			return
		}
	}
}
