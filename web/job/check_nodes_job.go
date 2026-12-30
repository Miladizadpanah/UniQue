package job

import (
	"github.com/mhsanaei/3x-ui/v2/logger"
	"github.com/mhsanaei/3x-ui/v2/web/service"
)

// CheckNodesJob polls the registered multi-node registry and refreshes each
// enabled remote panel's health snapshot. The poll itself is a pure reader of
// remote panels: one bounded HTTP GET per node per tick, so a down or slow
// node only ever shows up as "offline", never takes the scheduler with it.
// The two usage syncs beside it are the deliberate exceptions: they pull the
// node's counters to the hub and mirror the hub's counters back (see Run).
//
// A no-op when the registry is empty, so panels that never use multi-node pay
// nothing for it.
type CheckNodesJob struct{}

// NewCheckNodesJob creates the job.
func NewCheckNodesJob() *CheckNodesJob {
	return &CheckNodesJob{}
}

// Run polls every enabled node. A single poll's transport failure is already
// reflected in that node's online flag by the service; nothing to escalate.
//
// The poll is also where the hub pulls the usage its node-hosted accounts
// actually moved: the customer's subscription reads the hub's OWN client_traffics
// row, and for an account that lives only on a node that row was created zeroed
// at provision and never touched again — "I used 3GB but the app says 0.0B".
// Pulling the node's counters after every successful poll keeps the two sides'
// numbers the same within a minute, which is what "the two sides must match"
// means for usage.
func (j *CheckNodesJob) Run() {
	var nodeService service.NodeService
	if err := nodeService.PollAll(); err != nil {
		// PollAll only errors on a registry read failure; the per-node transport
		// errors are logged and stored per row, so this is the real problem.
		logger.Warning("node poll: ", err)
	}
	// Best effort: an unreachable node keeps the usage it last reported, and the
	// next successful poll catches it up. A sync failure must not take the job
	// down — this is the same "collect, don't escalate" rule as the poll above.
	if err := nodeService.SyncNodeUsageToHub(); err != nil {
		logger.Warning("node usage sync: ", err)
	}
	// The mirror image of the pull: usage measured on the hub's OWN inbounds
	// is invisible to the node's counters, so without this push the
	// destination's clients page drifts away from the hub's figure (the
	// destination showed 0 B for a customer the hub showed hundreds of MB).
	// PushHubUsageToNodes raises each diverged membership's counters to the
	// hub's totals; converged memberships cost nothing.
	if err := nodeService.PushHubUsageToNodes(); err != nil {
		logger.Warning("node usage push: ", err)
	}
	// Same tick, one step further: the usage pull reads where the ownership
	// rows SAY the account lives; this makes the rows tell the truth about
	// that. An account deleted on the node, or moved to another of its
	// inbounds, stops being listed (or stops pointing at the wrong inbound)
	// within one poll — the hub-side half of "the two sides match".
	nodeService.ReconcileNodeAccountsWithRemote()
	// Same tick, the inbound mirror: whatever the node lists is what this panel
	// offers as a choice, and an inbound added (or deleted) on the destination
	// follows here within one tick. It runs after the reconcile so an account
	// adopted on the node in this pass already has its inbound mirrored.
	//
	// Every inbound is mirrored, including the protocols the federation API
	// cannot provision (mtproxy, wireguard, …) — an operator-built inbound on
	// the destination must still be visible on the source.
	if synced, failed := nodeService.SyncAllNodeInbounds(); failed > 0 {
		logger.Warning("node inbound mirror: synced ", synced, ", failed ", failed)
	}
}
