package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"time"

	"github.com/hwangtou/go-atomos/v3/internal/monitor"
)

// A successful logical call can still reach the source during a handoff.
// Require the exact operation, consistent ownership and live target actors
// before an operator retires the source.
func moveStatus(rows []nodeResult, target string, shard uint32, op string) (monitor.ShardStatus, string, error) {
	var result monitor.ShardStatus
	var dst *monitor.Node
	var cosmos string
	seen := map[string]bool{}
	for _, row := range rows {
		n := row.Runtime
		if n == nil || n.ClusterError != "" || !n.Managed || !n.Readiness.Serving {
			return result, "member unavailable or unready", nil
		}
		if n.Cosmos == "" || n.Node == "" || seen[n.Node] || cosmos != "" && n.Cosmos != cosmos {
			return result, "", fmt.Errorf("registry must contain distinct nodes of one Cosmos")
		}
		seen[n.Node] = true
		cosmos = n.Cosmos
		if n.Node == target {
			dst = n
		}
		var s *monitor.ShardStatus
		for i := range n.Shards {
			if n.Shards[i].Shard == shard {
				s = &n.Shards[i]
				break
			}
		}
		if s == nil {
			return result, "missing shard", nil
		}
		if s.Operation != op || s.Target != target || s.Phase == "cancelled" {
			return result, "", fmt.Errorf("operation mismatch or cancellation at %s, inspect the audit log", n.Node)
		}
		if s.Phase != "ready" || s.Failure != "" || s.Owner != target {
			return result, "phase " + s.Phase + " on " + n.Node, nil
		}
		if fence, e := strconv.ParseUint(s.Fence, 10, 64); e != nil || fence == 0 {
			return result, "invalid fence", nil
		}
		if result.Fence != "" && result != *s {
			return result, "inconsistent shard views", nil
		}
		result = *s
	}
	if dst == nil {
		return result, "", fmt.Errorf("target absent from registry")
	}
	live := map[[2]string]bool{}
	for _, a := range dst.Actors {
		if a.Atom == "" || a.Shard != shard {
			continue
		}
		key := [2]string{a.Element, a.Atom}
		if a.Fence != result.Fence || live[key] || (a.State != "Waiting" && a.State != "Busy") {
			return result, "target activation not ready", nil
		}
		live[key] = true
	}
	if len(live) == 0 || len(live) != result.Actors {
		return result, "incomplete target inventory", nil
	}
	for _, row := range rows {
		n := row.Runtime
		found := map[[2]string]bool{}
		for _, a := range n.Directory {
			if a.Shard != shard {
				continue
			}
			key := [2]string{a.Element, a.Atom}
			if a.Node != target || a.State != "running" || !live[key] || found[key] {
				return result, "directory and live inventory disagree", nil
			}
			found[key] = true
		}
		if len(found) != len(live) {
			return result, "incomplete directory", nil
		}
		if n != dst {
			for _, a := range n.Actors {
				if a.Atom != "" && a.Shard == shard {
					return result, "source retirement pending", nil
				}
			}
		}
	}
	return result, "", nil
}

func (f *fleet) waitMove(args []string, out, stderr io.Writer) int {
	if len(args) < 5 || len(args) > 6 || args[2] == "" || args[4] == "" {
		return failUsage(stderr, "wait-move <nodes> <target> <shard> <operation-id> [timeout]")
	}
	s, e := strconv.ParseUint(args[3], 10, 32)
	if e != nil {
		return failUsage(stderr, "invalid shard")
	}
	budget := time.Minute
	if len(args) == 6 {
		budget, e = time.ParseDuration(args[5])
		if e != nil || budget <= 0 {
			return failUsage(stderr, "expected a positive timeout such as 30s")
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		result, pending, err := moveStatus(f.poll(ctx), args[2], uint32(s), args[4])
		if err != nil {
			return fatal(stderr, err.Error())
		}
		if pending == "" && ctx.Err() == nil {
			if err = json.NewEncoder(out).Encode(result); err != nil {
				return fatal(stderr, err.Error())
			}
			return 0
		}
		select {
		case <-ctx.Done():
			return fatal(stderr, "move unconfirmed: "+pending+". Check cluster status before stopping any node")
		case <-ticker.C:
		}
	}
}
