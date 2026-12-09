package job

import (
	"github.com/mhsanaei/3x-ui/v2/logger"
	"github.com/mhsanaei/3x-ui/v2/web/service"
)

// NodePairingCleanupJob sweeps the incoming connection requests and drops the
// ones whose hub no longer exists: no node in this panel's registry matches it
// and it has stopped touching this panel for the retention window. Without it,
// the "Incoming connection requests" tile kept listing hubs that had been
// removed from the fleet months earlier, and every poll re-rendered them.
//
// The sweep is a no-op on a panel that never received a request, and it only
// ever deletes rows that are both unmatched and stale, so a live hub's approval
// is never touched. Runs every 30 seconds (registered in web.go).
type NodePairingCleanupJob struct{}

// NewNodePairingCleanupJob creates the job.
func NewNodePairingCleanupJob() *NodePairingCleanupJob {
	return &NodePairingCleanupJob{}
}

// Run executes one sweep. A registry read failure is the only error worth
// logging: the per-row decisions are already conservative.
func (j *NodePairingCleanupJob) Run() {
	var nodeService service.NodeService
	if _, err := nodeService.PruneOrphanPairings(service.PairingRetention); err != nil {
		logger.Warning("pairing cleanup: ", err)
	}
}
