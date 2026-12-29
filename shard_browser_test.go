//go:build integration && browser

package atomos

import (
	"context"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// This optional test needs Node, Playwright and Chromium. It uses the real
// console proxy, three authenticated debug endpoints and one embedded etcd.
func TestManagedBrowser(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "atomosctl")
	if out, err := exec.Command("go", "build", "-o", bin, "./cmd/atomosctl").CombinedOutput(); err != nil {
		t.Fatalf("build: %s", out)
	}
	ee := newEmbeddedEtcd(t)
	a := movementNode(t, ee, "west", false, nil)
	movementSpawn(t, a, "ledger")
	movementSpawn(t, a, "cache")
	b := movementNode(t, ee, "east", false, nil)
	c := movementNode(t, ee, "north", false, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "node", "scripts/test-cluster-browser.cjs", bin, a.debugServer.addr(), b.debugServer.addr(), c.debugServer.addr(), ForTestAtomosName)
	out, err := cmd.CombinedOutput()
	t.Log(string(out))
	if err != nil {
		t.Fatal(err)
	}
}
