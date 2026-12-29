package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
)

// A registry is a local list of trusted origins. Discovery is informational.
// Deliberately never turn a peer name or advertised URL into an HTTP request.
type endpoint struct{ Cosmos, Node, URL string }

func registry(path string) ([]endpoint, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var nodes []endpoint
	if err := json.Unmarshal(b, &nodes); err != nil || len(nodes) == 0 {
		return nil, fmt.Errorf("expected an array of named endpoints")
	}
	seen := map[[2]string]bool{}
	for _, n := range nodes {
		id := [2]string{n.Cosmos, n.Node}
		if seen[id] || n.Cosmos == "" || n.Node == "" || n.URL == "" || strings.Contains(n.URL, ",") {
			return nil, fmt.Errorf("invalid or duplicate trusted endpoint")
		}
		seen[id] = true
	}
	return nodes, nil
}
func (f *fleet) matches(i int, cosmos, node string) bool {
	return len(f.registry) == 0 || i >= 0 && i < len(f.registry) && f.registry[i].Node == node && f.registry[i].Cosmos == cosmos
}

// Connect live edges only inside a single cosmos. A repeated vertex closes a
// cycle, and a missing peer simply ends the observed path.
func joinWaits(rows []nodeResult) {
	type key struct{ cosmos, actor string }
	next := map[key]string{}
	known := map[key]bool{}
	for _, r := range rows {
		if n := r.Runtime; n != nil {
			known[key{n.Cosmos, n.Node}] = true
			for _, w := range n.Waits {
				next[key{n.Cosmos, w.From}] = w.To
			}
		}
	}
	for i, r := range rows {
		if n := r.Runtime; n != nil {
			for _, peer := range n.Peers {
				if !known[key{n.Cosmos, peer}] {
					rows[i].Missing = append(rows[i].Missing, peer)
				}
			}
			for _, w := range n.Waits {
				path := []string{w.From}
				seen := map[string]bool{w.From: true}
				for cur := w.To; cur != "" && len(path) <= 128; cur = next[key{n.Cosmos, cur}] {
					path = append(path, cur)
					if seen[cur] {
						break
					}
					seen[cur] = true
				}
				n.WaitPaths = append(n.WaitPaths, strings.Join(path, " → "))
			}
		}
	}
}

func (f *fleet) shardRequest(ctx context.Context, i int, method, target, number, action, tag string) (int, []byte) {
	_, err := strconv.ParseUint(number, 10, 32)
	if i < 0 || i >= len(f.nodes) || target == "" || err != nil || (action != "preview" && action != "cancel") || (method != "GET" && method != "POST") {
		return 400, []byte("invalid target or action")
	}
	if len(f.registry) > 0 && f.registry[i].Node != target {
		return 409, []byte("registry target mismatch")
	}
	path := "/shard?" + url.Values{"target": {target}, "shard": {number}, "action": {action}}.Encode()
	return f.request(ctx, i, method, path, tag, nil)
}

func (f *fleet) clusterCLI(args []string, out, stderr io.Writer) int {
	rows := f.poll(context.Background())
	if args[0] == "cluster" {
		if len(args) != 2 {
			return failUsage(stderr, "cluster expects a registry or node list")
		}
		if err := json.NewEncoder(out).Encode(rows); err != nil {
			return fatal(stderr, err.Error())
		}
		return 0
	}
	apply := args[0] == "apply"
	if (!apply && len(args) != 5) || (apply && len(args) != 6) {
		return failUsage(stderr, "preview|apply <nodes> <target> <shard> preview|cancel [revision]")
	}
	target := args[2]
	index := -1
	for i, r := range rows {
		if r.Runtime != nil && r.Runtime.Node == target {
			if index >= 0 {
				return fatal(stderr, "ambiguous target name, narrow the registry")
			}
			index = i
		}
	}
	if index < 0 {
		return fatal(stderr, "target unavailable in trusted registry")
	}
	method, tag := "GET", ""
	if apply {
		method = "POST"
		tag = strconv.Quote(args[5])
	}
	status, b := f.shardRequest(context.Background(), index, method, target, args[3], args[4], tag)
	if status != http.StatusOK {
		return fatal(stderr, fmt.Sprintf("HTTP %d %s", status, strings.TrimSpace(string(b))))
	}
	if err := writeOutput(out, b); err != nil {
		return fatal(stderr, err.Error())
	}
	return 0
}
