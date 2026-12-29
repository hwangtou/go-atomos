// Command hello_world is the minimal Atomos application: one Greeter element
// with a SayHello atom message, started through the atomos.Run entry point.
//
// Run it with:
//
//	go run ./examples/hello_world
//
// Logs (including the SayHello reply) go to $TMPDIR/atomos-hello_world/log;
// set ATOMOS_LOG_STDOUT=true to log to stdout instead.
package main

import (
	"os"
	"path/filepath"

	atomos "github.com/hwangtou/go-atomos/v3"
	"github.com/hwangtou/go-atomos/v3/examples/hello_world/api"
)

func main() {
	// WithWorkingPath starts the process directly (no daemon fork) with a
	// programmatically built config. Production apps usually keep the config
	// in a YAML file and call plain atomos.Run(runnable) with --config.
	workDir := filepath.Join(os.TempDir(), "atomos-hello_world")
	node := os.Getenv("HELLO_NODE")
	if node == "" {
		node = "hello_node"
	} else {
		workDir += "-" + filepath.Base(node)
	}
	r := newRunnable(&mainScript{})
	var cfg map[string][]byte
	if addr := os.Getenv("HELLO_DEBUG_ADDR"); addr != "" {
		cfg = map[string][]byte{"_debug_server": []byte(addr), "_debug_server_token": []byte(os.Getenv("ATOMOS_DEBUG_TOKEN"))}
		r.SetRuntimeEditor("hello-operator", os.Getenv("ATOMOS_EDITOR_TOKEN"))
	}
	atomos.Run(r,
		atomos.WithWorkingPath(workDir, "hello", node, atomos.LogLevel_Debug, cfg))
}

// newRunnable assembles the application: main script plus the generated
// Greeter element implementation, marked as a spawn entry so the element is
// spawned at process start.
func newRunnable(script atomos.CosmosMainScript) *atomos.CosmosRunnable {
	return (&atomos.CosmosRunnable{}).
		SetMainScript(script).
		AddElementImplementationWithSpawn(api.GetGreeterImplement(&greeterDeveloper{}))
}
