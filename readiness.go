package atomos

import (
	"strconv"

	"github.com/hwangtou/go-atomos/v3/internal/monitor"
)

// ClusterReadiness describes process liveness, existing work and new placement.
type ClusterReadiness = monitor.Readiness

// Readiness reports local admission decisions without issuing any network I/O.
// A draining node may still serve existing actors.
func (p *CosmosProcess) Readiness() ClusterReadiness {
	if !p.IsRunning() {
		return ClusterReadiness{Reasons: []string{"not_running"}}
	}
	r := ClusterReadiness{Live: true, Serving: true}
	if !p.EtcdClusterHealthy() {
		r.Serving = false
		r.Reasons = append(r.Reasons, "membership_unhealthy")
	}
	if m := p.lifecycle; m != nil {
		if _, ok := m.currentLease(); !ok {
			r.Serving = false
			r.Reasons = append(r.Reasons, "lease_unconfirmed")
		}
		if progress := m.progress.Load(); progress != nil {
			r.WatchRevision = strconv.FormatInt(progress.revision, 10)
			r.WatchAgeMS = p.getClock().Now().Sub(progress.at).Milliseconds()
		}
		if !m.watchReady() {
			r.Serving = false
			r.Reasons = append(r.Reasons, "ownership_watch_stale")
		}
	}
	r.Placement = r.Serving
	if p.isDraining() {
		r.Placement = false
		r.Reasons = append(r.Reasons, "draining")
	}
	return r
}
