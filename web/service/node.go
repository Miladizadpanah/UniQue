package service

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/shirou/gopsutil/v4/host"
	"github.com/shirou/gopsutil/v4/mem"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v2/config"
	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/logger"
	"github.com/mhsanaei/3x-ui/v2/util/common"
	xray "github.com/mhsanaei/3x-ui/v2/xray"
)

// The node's status, as it last reported. The hub polls this and caches the
// answer; a failed poll just leaves the row offline, it does not error the
// caller because the dashboard must still render an unreachable node.
type nodeHealthState struct {
	// ConsecutiveFailedPolls tracks how many polls in a row have failed. A node
	// is only marked offline after N consecutive failures (default 3), so a
	// transient network blip does not flap the dashboard.
	ConsecutiveFailures int `json:"consecutiveFailures"`
	// LastFailureTime is UnixMilli of the most recent failed poll, or 0.
	LastFailureTime int64 `json:"lastFailureTime"`
}

// nodeHealthMu guards nodeHealth, the per-node failure counters.
//
// These counters MUST live across polls: they were a local variable inside
// Poll, so the counter was incremented from zero on every call and never
// reached the threshold of 3. The consequence was that a node which stopped
// answering stayed "online" forever — no offline webhook, no last_error — and
// the only thing that ever corrected it was the push-side stale-heartbeat
// detector, which skips nodes that have never pushed at all.
var nodeHealthMu sync.Mutex

// nodeHealth is the per-node poll health, keyed by node id.
var nodeHealth = map[int]*nodeHealthState{}

// nodeHealthFor returns the counter for a node, creating it on first use.
func nodeHealthFor(nodeID int) *nodeHealthState {
	nodeHealthMu.Lock()
	defer nodeHealthMu.Unlock()
	h, ok := nodeHealth[nodeID]
	if !ok {
		h = &nodeHealthState{}
		nodeHealth[nodeID] = h
	}
	return h
}

// forgetNodeHealth drops a node's counters. Called when the node row is
// deleted, so a re-created node with the same id does not inherit the old
// node's failure history.
func forgetNodeHealth(nodeID int) {
	nodeHealthMu.Lock()
	defer nodeHealthMu.Unlock()
	delete(nodeHealth, nodeID)
}

// NodeService is the hub side of multi-node management. It keeps the registry of
// remote panels this dashboard watches and polls each one's public status
// endpoint. The hub only READS remote nodes; it never writes to them, so a
// broken or hostile remote panel cannot reach this one through this path.
type NodeService struct{}

// ErrNodeName guards the write path: a node row is meaningless without a name.
var ErrNodeName = errors.New("node name is required")

// ErrNodeUrl guards the write path: a node must point at an http(s) base url.
var ErrNodeUrl = errors.New("node base url must be http or https")

// nodeStatusPath is the public endpoint every remote node exposes for the hub to
// poll. It is token-gated (see NodeStatusController), not session-gated, so the
// hub authenticates with the shared node token rather than a panel login.
const nodeStatusPath = "/panel/node/status"

// The pairing endpoints: how a hub asks a node's operator to approve the
// connection, how it probes the decision back, and how it releases the node when
// it is deleted. All sit in the node's token-gated group, so a hub cannot pair
// with a node it has no token for.
const (
	nodePairingRequestPath = "/panel/node/pairing/request"
	nodePairingStatusPath  = "/panel/node/pairing/status"
	nodePairingForgetPath  = "/panel/node/pairing/forget"
)

// The pairing states, in the order the flow travels: nothing asked yet, asked
// and waiting on the node's operator, and the two decisions.
const (
	PairingNone     = "none"
	PairingPending  = "pending"
	PairingApproved = "approved"
	PairingDeclined = "declined"
)

// nodePollTimeout bounds one poll so a wedged remote panel cannot stall the
// scheduler; well under the 60s poll cadence.
var nodePollTimeout = 8 * time.Second

// nodeOnlineWindow is how recent a remote account's last online stamp has to be
// to count as "online" in the status snapshot. Matches the panel's own notion
// of a live connection (5 minutes), generous enough to ignore poll jitter.
const nodeOnlineWindow = 5 * time.Minute

// List returns every registered node, most recently seen first. The snapshot
// fields (version, counts, latency, online) are the last successful poll.
func (s *NodeService) List() ([]model.Node, error) {
	var nodes []model.Node
	err := database.GetDB().Order("id asc").Find(&nodes).Error
	if err != nil {
		return nil, err
	}
	return nodes, nil
}

// Save creates (id 0) or updates one node. Validation is done up front; the
// snapshot fields are left to the poller, so a save never overwrites a live
// health reading with zeros.
func (s *NodeService) Save(n *model.Node) (*model.Node, error) {
	if strings.TrimSpace(n.Name) == "" {
		return nil, ErrNodeName
	}
	// A node is addressable when it has a Base URL, OR when it has a token the
	// hub can use to auto-discover the URL. The latter is the "operator only
	// typed name + token" case: Save stores the row with a blank BaseUrl and
	// the next Poll fills it in from the node's own status answer.
	if strings.TrimSpace(n.BaseUrl) == "" && strings.TrimSpace(n.Token) == "" {
		return nil, ErrNodeUrl
	}
	if n.BaseUrl != "" && !isHttpUrl(n.BaseUrl) {
		return nil, ErrNodeUrl
	}
	n.BaseUrl = strings.TrimRight(strings.TrimSpace(n.BaseUrl), "/")
	n.Name = strings.TrimSpace(n.Name)
	// Normalize the API TLS mode: an empty value defaults to insecure (a LAN node),
	// and a typo is rejected up front rather than surfacing on the first RPC.
	n.XrayApiHost = strings.TrimSpace(n.XrayApiHost)
	n.ApiCaPem = strings.TrimSpace(n.ApiCaPem)
	n.ApiTlsMode = normalizeApiTlsMode(n.ApiTlsMode)
	db := database.GetDB()
	if n.Id == 0 {
		if err := db.Create(n).Error; err != nil {
			return nil, err
		}
	} else {
		// Update only the operator-editable fields; the snapshot is owned by the
		// poller. A partial update so a stale client body can't zero live data.
		err := db.Model(&model.Node{}).Where("id = ?", n.Id).Updates(map[string]any{
			"name": n.Name, "base_url": n.BaseUrl, "token": n.Token,
			"enable": n.Enable, "remark": n.Remark,
			"xray_api_host": n.XrayApiHost, "xray_api_port": n.XrayApiPort,
			"api_tls_mode": n.ApiTlsMode, "api_ca_pem": n.ApiCaPem,
		}).Error
		if err != nil {
			return nil, err
		}
		db.Model(&model.Node{}).Where("id = ?", n.Id).First(n)
	}
	return n, nil
}

// Delete removes one node and every ownership row for the accounts this hub
// provisioned on it. The node is told to forget this hub's pairing request, so
// the destination's "Incoming connection requests" list stops reporting a hub
// that no longer exists the moment it is deleted here. Dropping the NodeAccount
// rows here is what keeps a deleted node from leaving accounts in the hub's
// subscriptions (and in the client form's node groups) pointing at a panel that
// is no longer registered.
func (s *NodeService) Delete(id int) error {
	// The row is read BEFORE it is deleted, because the forget call needs the
	// node's base url and token. A node that is unreachable (or whose token was
	// never issued) is not a failure of the delete: the node operator sees the
	// row stay until the node's own stale-request sweep removes it, which is the
	// only answer possible for a box that cannot be reached.
	var node model.Node
	if ferr := database.GetDB().First(&node, id).Error; ferr != nil {
		if !errors.Is(ferr, gorm.ErrRecordNotFound) {
			logger.Warning("node forget: could not load node", id, ":", ferr)
		}
	} else {
		if rerr := s.RemoteForgetHub(&node, NodeHubIdentity()); rerr != nil {
			logger.Warning("node forget: the node", node.Name, "could not be told to drop this hub's request:", rerr)
		}
	}
	err := database.GetDB().Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("node_id = ?", id).Delete(&model.NodeAccount{}).Error; err != nil {
			return err
		}
		return tx.Delete(&model.Node{}, "id = ?", id).Error
	})
	if err == nil {
		// Drop the poll health counters too: a node re-created with the same id
		// must not inherit the old one's failure history (which could take it
		// offline immediately).
		forgetNodeHealth(id)
		forgetNodeWarnings(&model.Node{Id: id})
	}
	return err
}

// Poll fetches one node's status, refreshes its snapshot row and returns the
// decoded status. A network or auth failure marks the node offline but does not
// error the caller: the dashboard must still render an unreachable node as
// "offline", not fail the whole refresh.
//
// To avoid flapping on transient network blips, a node is only marked offline
// after 3 consecutive failed polls. If the previous poll succeeded, the
// ConsecutiveFailures counter is reset.
func (s *NodeService) Poll(n *model.Node) (*model.NodeStatus, error) {
	start := time.Now()
	status, err := fetchNodeStatus(n)
	latency := int(time.Since(start).Milliseconds())
	db := database.GetDB()
	updates := map[string]any{"latency_ms": latency}
	becameApproved := false

	// Read the current health state (tracks consecutive failures for anti-flapping).
	// The counter lives in a package-level map keyed by node id, NOT in a local
	// variable: a local one starts at zero on every poll, so the threshold of 3
	// was never reached and a dead node stayed "online" forever.
	healthRow := nodeHealthFor(n.Id)
	wasOnline := n.Online
	if err != nil {
		nodeHealthMu.Lock()
		healthRow.ConsecutiveFailures++
		healthRow.LastFailureTime = time.Now().UnixMilli()
		failures := healthRow.ConsecutiveFailures
		nodeHealthMu.Unlock()

		// Only mark offline after 3 consecutive failures to prevent flapping
		if failures >= 3 {
			updates["online"] = false
			// Record why: an operator looking at an unreachable node needs to see
			// the error, not just a grey dot.
			if len(err.Error()) > 0 {
				updates["last_error"] = err.Error()
			}
			// Fire a webhook alert on the TRANSITION to offline, not on every
			// poll after it.
			if wasOnline {
				s.fireNodeStatusWebhook(n, "node.offline")
			}
		}
		if len(err.Error()) > 0 {
			logNodeRemoteWarning(n, "poll", err)
		}
	} else {
		// A successful poll is also a gauge beat: record the sample against
		// this node's row so the dashboard's CPU/RAM chart has a PULL-side
		// point, even on a node that never pushes. A push beat (RecordHeartbeat)
		// records the same node on the PUSH cadence; both coexist, the chart
		// shows every sample.
		if status != nil {
			RecordNodeMetrics(n.Id, "poll", status)
		}
		// Reset failure counter on success
		nodeHealthMu.Lock()
		healthRow.ConsecutiveFailures = 0
		healthRow.LastFailureTime = 0
		nodeHealthMu.Unlock()
		updates["online"] = true
		updates["last_seen"] = time.Now().UnixNano()
		// A successful poll clears the error that was recorded for it.
		updates["last_error"] = ""
		if status != nil {
			updates["version"] = status.Version
			updates["inbound_count"] = status.InboundCount
			updates["account_count"] = status.AccountCount
			updates["online_count"] = status.OnlineCount
			// Auto-discover the Base URL when the operator only gave a token:
			// the node reports the address the hub reached it on, and the poll
			// keeps it current. A typed URL is never overwritten.
			if n.BaseUrl == "" && status.BaseUrl != "" {
				updates["base_url"] = status.BaseUrl
			}
			// And learn the node's xray API port from the same report. Without it
			// the write path refused with "node has no xray api configured
			// (read-only)" on a node that was perfectly writable: provisioning an
			// account live and pulling the node's live traffic both dial that gRPC
			// port, and nothing published it for the operator to type. A blank
			// port is only filled when the node reports one, so an operator's
			// explicit value is never overwritten either.
			if n.XrayApiPort <= 0 && status.XrayApiPort > 0 {
				updates["xray_api_port"] = status.XrayApiPort
			}
		}
		// Fire a webhook alert on the TRANSITION to online. It used to fire on
		// every successful poll — one POST per node per minute, forever.
		if !wasOnline {
			s.fireNodeStatusWebhook(n, "node.online")
		}
		// Pairing: the node operator's decision for THIS hub, probed by the
		// hub's stable name. An error means the node predates pairing (no such
		// endpoint yet) or is unreachable for it: the flag stays as it was —
		// unknown is not a rejection.
		if n.Token != "" {
			if st, perr := s.RemotePairingStatus(n, NodeHubIdentity()); perr == nil {
				updates["pairing_approved"] = st == PairingApproved
				becameApproved = st == PairingApproved && !n.PairingApproved
			}
		}
	}

	if uerr := db.Model(&model.Node{}).Where("id = ?", n.Id).Updates(updates).Error; uerr != nil {
		return status, uerr
	}
	// Push the live gauges for this node to the Prometheus exporter.
	GetPrometheus().UpdateNodeGauges(
		n.Name,
		err == nil,
		int(n.InboundCount),
		int(n.AccountCount),
		int(n.OnlineCount),
		latency,
	)
	// The moment the node's operator approves, make the dedicated federation
	// inbounds present THERE. Reading first is EnsureFedInbounds' own contract:
	// an existing vless/vmess inbound is reused, only a missing one is created.
	// Best-effort: a hiccup here must not turn a healthy status poll into a
	// failure, and the next manage/ensure action retries it.
	if becameApproved {
		if _, ferr := s.EnsureFedInbounds(n); ferr != nil {
			logger.Warning("node", n.Name, "was approved but its federation inbounds are not ready:", ferr)
		}
	}
	return status, err
}

// fireNodeStatusWebhook sends a webhook notification when a node changes online/offline state.
// Best-effort: a failed webhook must not block the poll.
func (s *NodeService) fireNodeStatusWebhook(n *model.Node, eventType string) {
	var whService WebhookService
	whService.FireEvent(eventType, n.Name, nodeStatusWebhookPayload(n, eventType))
}

// nodeStatusWebhookPayload builds the body of a node status event.
//
// The payload reports the NEW state. It used to send n.Online, the value the
// row had BEFORE this poll, so the "node.offline" event carried
// "online": true — the webhook said the opposite of what it was announcing.
func nodeStatusWebhookPayload(n *model.Node, eventType string) map[string]any {
	return map[string]any{
		"nodeId":  n.Id,
		"baseUrl": n.BaseUrl,
		"version": n.Version,
		"latency": n.LatencyMs,
		"online":  eventType == "node.online",
	}
}

// PollAll refreshes every enabled node. Each poll is independent and bounded,
// so one bad node never blocks the rest.
func (s *NodeService) PollAll() error {
	nodes, err := s.List()
	if err != nil {
		return err
	}
	for i := range nodes {
		if !nodes[i].Enable {
			// A disabled node is not polled for status, but the PAIRING it
			// approved must not look abandoned. The node's own cleanup sweep
			// drops an incoming request whose hub has stopped touching it, and
			// a hub that pauses a node would lose the very approval it needs
			// when the node is enabled again. The probe is one cheap call, and
			// it is the probe that stamps the node's "last seen" for the hub.
			if nodes[i].Token != "" {
				if _, perr := s.RemotePairingStatus(&nodes[i], NodeHubIdentity()); perr != nil {
					logger.Debug("pairing probe for disabled node", nodes[i].Name, ":", perr)
				}
			}
			continue
		}
		if _, perr := s.Poll(&nodes[i]); perr != nil {
			// A poll's transport error is already logged and reflected in the row's
			// online flag; the update itself only errors on a DB failure.
			logNodeRemoteWarning(&nodes[i], "poll", perr)
		}
	}
	return nil
}

// RecordHeartbeat is the HUB's receiving side of a node's push telemetry: the
// node's 30s job POSTs its NodeStatus here, and the hub stamps it onto the
// row the token belongs to. A token with no row yet (a node registered after
// the first beat) is queued as LastSeen-only so the next poll merges the
// full snapshot; nothing is dropped. The gauges (CPU/RAM/uptime/net/xray)
// land immediately, which is the whole point of the push path.
//
// The hub keeps polling regardless: a push gap (node reboot, network blip)
// is a latency issue, and the poll's offline-detection (3 consecutive
// failures) is still the source of truth for the online flag. A beat only
// ever makes a row fresher; it never flips a node back online by itself, so
// an operator cannot trick the dashboard into showing a dead node live.
func (s *NodeService) RecordHeartbeat(token string, st *model.NodeStatus) error {
	db := database.GetDB()
	var node model.Node
	if err := db.Where("token = ?", token).First(&node).Error; err != nil {
		// Unknown token: this beat belongs to a hub this panel does not
		// track. Drop it rather than 404-log every 30s from a stale
		// registration on the other end.
		logger.Debug("node heartbeat for unknown token; ignoring")
		return nil
	}
	updates := map[string]any{
		"last_heartbeat": time.Now().UnixNano(),
	}
	if st != nil {
		updates["cpu_pct"] = st.CpuPct
		updates["mem_pct"] = st.MemPct
		updates["uptime_secs"] = st.UptimeSecs
		updates["net_up"] = st.NetUp
		updates["net_down"] = st.NetDown
		updates["xray_state"] = st.XrayState
		updates["xray_error"] = st.XrayError
		// The beat is a live signal from the node: it just proved reachable.
		// The poll's consecutive-failure counter is reset by the next
		// successful poll, so marking online here cannot flap against it.
		updates["online"] = true
		updates["last_seen"] = time.Now().UnixNano()
		if st.Version != "" {
			updates["version"] = st.Version
		}
		if st.InboundCount > 0 || st.AccountCount > 0 || st.OnlineCount > 0 {
			updates["inbound_count"] = st.InboundCount
			updates["account_count"] = st.AccountCount
			updates["online_count"] = st.OnlineCount
		}
		// The push beat is also a gauge sample: record it against this node's
		// row so the dashboard's CPU/RAM chart has a PUSH-side point on the
		// 30s cadence. A poll (Pull) records the same node on its 60s cadence;
		// both coexist and the chart shows every sample.
		RecordNodeMetrics(node.Id, "heartbeat", st)
	}
	return db.Model(&model.Node{}).Where("id = ?", node.Id).Updates(updates).Error
}

// MarkNodeOfflineAfterStaleHeartbeat is the hub's offline detector: a node
// that has been pushing heartbeats stops being online once its LAST heartbeat
// is older than the threshold (default 90s = three missed 30s beats). The
// legacy pull-poll path handles hubs that are not pushing; this runs after it
// and only tightens the "stale push" case: a node whose last push was 2
// minutes ago is down, even if its poll endpoint still answers (a half-dead
// node can serve HTTP while its service stack is wedged).
func (s *NodeService) MarkNodeOfflineAfterStaleHeartbeat(staleAfter time.Duration) {
	cutoff := time.Now().Add(-staleAfter).UnixNano()
	nodes, err := s.List()
	if err != nil {
		return
	}
	db := database.GetDB()
	for i := range nodes {
		n := &nodes[i]
		if !n.Enable {
			continue
		}
		// Only tighten when a heartbeat was ever seen: a legacy node that
		// never pushes is still judged by the poll alone, as before.
		if n.LastHeartbeat == 0 {
			continue
		}
		if n.LastHeartbeat < cutoff && n.Online {
			if uerr := db.Model(&model.Node{}).Where("id = ?", n.Id).
				Updates(map[string]any{"online": false}).Error; uerr != nil {
				logger.Warning("stale-heartbeat offline mark for node", n.Name, ":", uerr)
				continue
			}
			s.fireNodeStatusWebhook(n, "node.offline")
			logger.Warning("node", n.Name, "marked offline: last heartbeat",
				time.Since(time.Unix(0, n.LastHeartbeat)).Round(time.Second), "old")
		}
	}
}

// UpdateNodePanels asks a set of nodes to run their own panel self-update.
// The hub issues the request through each node's token-gated API (the same
// gate as the federation writes); the node's endpoint kicks off its own
// ServerService.UpdatePanel in the background and answers straight away, so a
// slow download on one node does not hold the whole batch.
//
// dev selects the channel: stable pulls the release asset, dev pulls the
// latest pre-release. The choice is reported per node so the UI can show
// "3 of 5 started, 1 busy, 1 read-only" in one line.
type NodeUpdateResult struct {
	NodeId int    `json:"nodeId"`
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Error  string `json:"error,omitempty"`
}

func (s *NodeService) UpdateNodePanels(ids []int, dev bool) []NodeUpdateResult {
	out := make([]NodeUpdateResult, 0, len(ids))
	for _, id := range ids {
		node, err := s.Get(id)
		if err != nil {
			out = append(out, NodeUpdateResult{NodeId: id, Error: "node not found"})
			continue
		}
		res, uerr := s.RemoteUpdatePanel(node, dev)
		out = append(out, res)
		if uerr != nil {
			out[len(out)-1].Error = uerr.Error()
		}
	}
	return out
}

// RemoteUpdatePanel is one node's half of UpdateNodePanels: POST its
// token-gated update endpoint and report whether the node accepted the job.
// The actual download + swap + restart runs THERE, unwatched; the hub's
// dashboard shows the node's version column flipping on the next beat/poll.
func (s *NodeService) RemoteUpdatePanel(n *model.Node, dev bool) (NodeUpdateResult, error) {
	res := NodeUpdateResult{NodeId: n.Id, Name: n.Name}
	var out struct {
		Accepted bool   `json:"accepted"`
		Error    string `json:"error"`
	}
	err := nodeAPIRoundTrip(n, http.MethodPost, "/panel/node/updatePanel", ginUpdateReq{Dev: dev}, &out)
	if err != nil {
		res.Error = err.Error()
		return res, err
	}
	res.OK = out.Accepted
	if out.Error != "" {
		res.Error = out.Error
	}
	return res, nil
}

// ginUpdateReq is the request body for a node's update-panel endpoint. Named
// without the "gin" prefix (the transport is JSON, not gin bindings) so the
// type is reusable by a future CLI.
type ginUpdateReq struct {
	Dev bool `json:"dev"`
}

// DiscoverNodeBaseUrl asks a node to report its own public base URL, so a
// hub that knows only the node's token does not have to type the URL. The
// node's /panel/node/status endpoint already returns the URL the panel
// reached it on (scheme + host + base path); the hub reads that off the
// first successful poll and uses it as the BaseUrl it stores.
//
// A blank BaseUrl on a node row therefore means "auto-discovered": the poller
// keeps it current on every poll so a node that moves hosts does not need the
// operator to re-edit it. A typed BaseUrl is trusted as-is (the operator may
// point a node at a domain front the panel does not itself serve).
func (s *NodeService) DiscoverNodeBaseUrl(n *model.Node) (string, error) {
	st, err := fetchNodeStatus(n)
	if err != nil {
		return "", err
	}
	if st == nil || st.BaseUrl == "" {
		return "", nil
	}
	return st.BaseUrl, nil
}

// LocalStatus is this panel's own snapshot, shaped like a remote one so the
// dashboard can render "this node" with the same row as the remotes. The
// heartbeat fields (CPU/RAM/Uptime/NetIO/Xray state) are filled in so that a
// hub polling this panel sees the SAME gauges the node's own dashboard does,
// and the node's periodic SelfHeartbeat push uses them verbatim.
func (s *NodeService) LocalStatus() *model.NodeStatus {
	st := &model.NodeStatus{Version: config.GetVersion()}
	db := database.GetDB()
	var inbounds, accounts, online int64
	db.Model(&model.Inbound{}).Count(&inbounds)
	db.Model(&model.Account{}).Where("enable = ?", true).Count(&accounts)
	cutoff := time.Now().Add(-nodeOnlineWindow).UnixMilli()
	db.Model(&xray.ClientTraffic{}).Where("last_online > ? AND enable = ?", cutoff, true).Count(&online)
	st.InboundCount, st.AccountCount, st.OnlineCount = int(inbounds), int(accounts), int(online)
	fillHeartbeatMetrics(st)
	return st
}

// fillHeartbeatMetrics fills the NodeStatus's system gauges from the live
// process/host. A read failure leaves the field at zero, which the hub
// renders as "no data" — a stale gauge is worse than no gauge.
func fillHeartbeatMetrics(st *model.NodeStatus) {
	// CPU. The panel's own 1s-sampled figure: it already knows the kernel's
	// quirks, so reuse it instead of a fresh gopsutil call. sampleCPUUtilization
	// is unexported, so the sample is re-read here through a fresh ServerService.
	if util, err := sampleCpuOnce(); err == nil {
		st.CpuPct = util
	}
	// Memory: percent of used over total, the hub's one-number-at-a-glance view.
	if info, err := mem.VirtualMemory(); err == nil && info.Total > 0 {
		st.MemPct = float64(info.Used) / float64(info.Total) * 100
	}
	// Host uptime: the machine's, not the panel process's — a restarted panel
	// does not read as a rebooted node.
	if up, err := host.Uptime(); err == nil {
		st.UptimeSecs = up
	}
	// Network: the ABSOLUTE counters so the hub (or a fresh restart) can
	// recompute rates against its own stored baseline. A first-ever beat
	// carries the full lifetime counters, which the hub treats as a
	// non-zero-baseline read and only starts reporting rates from the
	// second beat onwards — a one-tick silence, not a wrong number.
	if stats, err := netIOCountersAggregate(); err == nil {
		st.NetUp = stats.Sent
		st.NetDown = stats.Recv
	}
	// Xray core state: running / stopped / the error string that stopped it.
	// A hub watching a node's XrayState can see "the core crashed 2 minutes
	// ago" without opening the node's own dashboard.
	var xs XrayService
	if xs.IsXrayRunning() {
		st.XrayState = "running"
		// The port the hub needs for its write path. Reported HERE, on the one
		// call the hub already makes, so the hub learns it during a poll instead
		// of the operator typing a port nobody publishes (see XrayApiPort on
		// NodeStatus). Zero when the core is not up: the hub then keeps whatever
		// it had rather than unlearning a port it will need again on restart.
		if p != nil {
			if port := p.GetAPIPort(); port > 0 {
				st.XrayApiPort = port
			}
		}
	} else {
		st.XrayState = "stopped"
		if err := xs.GetXrayErr(); err != nil {
			st.XrayError = err.Error()
		}
	}
}

// GetLastNodeHeartbeat is the node's own previous heartbeat payload. The push
// job keeps one in memory (the last SUCCESSFUL push) so the next beat's net
// rates have a baseline; it survives a panel restart as a zero value, which
// only costs the first beat's rates.
var lastNodeHeartbeat *model.NodeStatus
var lastNodeHeartbeatMu sync.Mutex

// GetLastNodeHeartbeat returns the node's own previous successful heartbeat,
// or nil when no beat has been pushed since the panel started.
func GetLastNodeHeartbeat() *model.NodeStatus {
	lastNodeHeartbeatMu.Lock()
	defer lastNodeHeartbeatMu.Unlock()
	return lastNodeHeartbeat
}

// SetLastNodeHeartbeat stores one successful beat as the next beat's baseline.
func SetLastNodeHeartbeat(st *model.NodeStatus) {
	lastNodeHeartbeatMu.Lock()
	defer lastNodeHeartbeatMu.Unlock()
	lastNodeHeartbeat = st
}

// fetchNodeStatus does the HTTP round trip. It authenticates with the node's
// token on the X-Node-Token header and decodes the NodeStatus body.
//
// The status endpoint answers with the panel's standard envelope
// ({"success":true,"msg":"","obj":{...}}), NOT a bare NodeStatus. Decoding the
// envelope straight into NodeStatus "succeeds" while leaving every field at its
// zero value, which is how the hub ended up storing xray_api_port=0 and
// version=<empty> for a healthy node — and then refused its own writes with "has no
// xray api configured (read-only)". The envelope's obj is what carries the
// snapshot, so it is unwrapped here; a bare body is still accepted for
// compatibility with a node that predates the envelope.
func fetchNodeStatus(n *model.Node) (*model.NodeStatus, error) {
	client := &http.Client{Timeout: nodePollTimeout}
	req, err := http.NewRequest(http.MethodGet, strings.TrimRight(n.BaseUrl, "/")+nodeStatusPath, nil)
	if err != nil {
		return nil, err
	}
	if n.Token != "" {
		req.Header.Set("X-Node-Token", n.Token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, &nodeHTTPStatusError{What: "status endpoint", Status: resp.StatusCode}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	status, err := decodeNodeStatusBody(body, n.Token)
	if err != nil {
		return nil, err
	}
	return status, nil
}

// isHttpUrl accepts a scheme-qualified http/https base url and rejects anything
// else (a bare host would silently default to http on some stacks, which is not
// what a remote panel address should be).
func isHttpUrl(s string) bool {
	u, err := url.Parse(strings.TrimSpace(s))
	if err != nil {
		return false
	}
	return u.Host != "" && (u.Scheme == "http" || u.Scheme == "https")
}

// Summary is the aggregate the dashboard header shows: totals across every
// enabled node plus this panel's own counts.
type NodeSummary struct {
	ThisInbounds  int `json:"thisInbounds"`
	ThisAccounts  int `json:"thisAccounts"`
	ThisOnline    int `json:"thisOnline"`
	NodeCount     int `json:"nodeCount"`
	OnlineCount   int `json:"onlineCount"`
	TotalInbounds int `json:"totalInbounds"`
	TotalAccounts int `json:"totalAccounts"`
	TotalOnline   int `json:"totalOnline"`
}

// ComputeSummary folds every enabled node's last snapshot plus this panel's own
// live counts into one header.
func (s *NodeService) ComputeSummary() NodeSummary {
	var sum NodeSummary
	local := s.LocalStatus()
	sum.ThisInbounds, sum.ThisAccounts, sum.ThisOnline = local.InboundCount, local.AccountCount, local.OnlineCount
	nodes, err := s.List()
	if err == nil {
		for i := range nodes {
			if !nodes[i].Enable {
				continue
			}
			sum.NodeCount++
			if nodes[i].Online {
				sum.OnlineCount++
			}
			sum.TotalInbounds += nodes[i].InboundCount
			sum.TotalAccounts += nodes[i].AccountCount
			sum.TotalOnline += nodes[i].OnlineCount
		}
	}
	// Fold this panel in as one more node so the "all nodes" totals are the real
	// fleet total, not just the remotes.
	sum.NodeCount++
	sum.OnlineCount++
	sum.TotalInbounds += sum.ThisInbounds
	sum.TotalAccounts += sum.ThisAccounts
	sum.TotalOnline += sum.ThisOnline
	return sum
}

// normalizeApiTlsMode maps the operator's field to one of the accepted API TLS
// modes, defaulting a blank to insecure. An unknown value falls back to
// insecure (the safe choice for a LAN node) so a stray string never blocks a
// save; the strict check happens at connect time in the xray package.
func normalizeApiTlsMode(m string) string {
	switch strings.ToLower(strings.TrimSpace(m)) {
	case xray.ApiTlsSkip, xray.ApiTlsVerify, xray.ApiTlsInsecure, "":
		if m == "" {
			return xray.ApiTlsInsecure
		}
		return strings.ToLower(strings.TrimSpace(m))
	default:
		return xray.ApiTlsInsecure
	}
}

// nodeHasRemoteApi reports whether a node is configured for the write path: it
// must expose an xray API port. Without that the node stays read-only and the
// hub only monitors it.
func nodeHasRemoteApi(n *model.Node) bool {
	return n != nil && n.XrayApiPort > 0
}

// remoteApiTarget resolves the gRPC target host:port for a node's xray API. An
// empty XrayApiHost means "the same host the panel base url points at".
func remoteApiTarget(n *model.Node) string {
	host := strings.TrimSpace(n.XrayApiHost)
	if host == "" {
		host = baseHostOf(n.BaseUrl)
	}
	return net.JoinHostPort(host, strconv.Itoa(n.XrayApiPort))
}

// baseHostOf pulls the host (no port, no scheme) out of a panel base url so the
// default remote API host tracks the panel's own host.
func baseHostOf(base string) string {
	u, err := url.Parse(strings.TrimSpace(base))
	if err != nil {
		return ""
	}
	h := u.Hostname()
	return h
}

// ErrNodeNoRemoteApi is returned by the write-path methods when a node has no
// xray api configured; the caller should surface it as "node is read-only".
var ErrNodeNoRemoteApi = errors.New("node has no xray api configured (read-only)")

// remoteApiUnreachableError explains WHY a node's core api dial cannot work
// before the panel burns a connection attempt on it. The node's own xray core
// binds its api inbound to 127.0.0.1 (see the panel-generated config), so the
// hub's guess "the node's base-url host, api port" can only answer
// "connection refused" — the raw gRPC text an operator cannot act on. The
// honest answer names the field to fill and what it must point at.
func remoteApiUnreachableError(n *model.Node) error {
	return common.NewError(
		"node ", n.Name,
		": its xray core api (port ", strconv.Itoa(n.XrayApiPort),
		") listens on 127.0.0.1 on the node, so this panel cannot dial it directly.",
		" Set the node's \"xray api host\" field in the node's edit form to an address",
		" reachable from this panel (and expose that port on the node), or use the",
		" node's panel-api actions (test / inbounds / add client) which ride the node's own https api.")
}

// OpenRemote dials a node's xray core API and returns a ready-to-use client. The
// connection is closed by the caller (defer c.Close()). This is the hub acting
// as a gRPC client to the node's own core — the safe write path.
func (s *NodeService) OpenRemote(n *model.Node) (*xray.XrayAPI, error) {
	if !nodeHasRemoteApi(n) {
		return nil, ErrNodeNoRemoteApi
	}
	// Without an explicitly typed api host the target is the node's base-url
	// host — and the node's core api inbound only listens on 127.0.0.1, so the
	// dial can only come back "connection refused". Name the fix instead.
	if strings.TrimSpace(n.XrayApiHost) == "" {
		return nil, remoteApiUnreachableError(n)
	}
	c := &xray.XrayAPI{}
	if err := c.NewRemote(remoteApiTarget(n), n.ApiTlsMode, []byte(n.ApiCaPem)); err != nil {
		return nil, err
	}
	return c, nil
}

// HotAddClient adds one account to a remote node's existing inbound and applies
// it live through the core API. The user map is shaped like the panel's own
// inbound users (protocol + id + email + optional flow/...), so any protocol the
// node runs works.
func (s *NodeService) HotAddClient(n *model.Node, inboundTag, protocol string, user map[string]any) error {
	c, err := s.OpenRemote(n)
	if err != nil {
		return err
	}
	defer c.Close()
	return c.AddUser(protocol, inboundTag, user)
}

// HotRemoveClient drops one account (by email) from a remote node's inbound and
// applies the change live.
func (s *NodeService) HotRemoveClient(n *model.Node, inboundTag, email string) error {
	c, err := s.OpenRemote(n)
	if err != nil {
		return err
	}
	defer c.Close()
	return c.RemoveUser(inboundTag, email)
}

// PullTraffic fetches the remote node's live core statistics (never resetting
// counters) so the dashboard can show real-time in/out per node without waiting
// for the poll cadence.
//
// Three carriers, best-first:
//  1. the node's own panel api — the node reads its core locally and answers
//     over HTTPS; this works for every paired node and is the supported path,
//  2. a direct dial to the node's core api — only for a node whose operator
//     deliberately exposed it (xray_api_host set),
//  3. the node's last known heartbeat gauges — the node's absolute interface
//     counters, so the operator sees real numbers instead of an error toast.
//
// The chain exists because carrier 2 could only ever fail on the stock layout
// (the core api is loopback-only), and a failing pull answered with the raw
// gRPC "connection refused" text — the exact error an operator cannot act on.
func (s *NodeService) PullTraffic(n *model.Node) ([]*xray.Traffic, []*xray.ClientTraffic, error) {
	// 1) the node's own panel api.
	var viaNode struct {
		Traffic []*xray.Traffic       `json:"traffic"`
		Clients []*xray.ClientTraffic `json:"clients"`
	}
	if err := nodeAPIRoundTrip(n, http.MethodGet, nodeTrafficPath, nil, &viaNode); err == nil {
		return viaNode.Traffic, viaNode.Clients, nil
	}
	// 2) a deliberately exposed core api.
	if c, err := s.OpenRemote(n); err == nil {
		traffic, clientTraffic, gerr := c.GetTraffic(false)
		c.Close()
		if gerr == nil {
			return traffic, clientTraffic, nil
		}
	}
	// 3) the last known gauges. Read the row FRESH (the caller's copy may
	// predate the last heartbeat) so the counters are the newest the node
	// reported.
	var fresh model.Node
	if err := database.GetDB().Select("id", "name", "net_up", "net_down").First(&fresh, n.Id).Error; err != nil {
		return nil, nil, ErrNodeNoRemoteApi
	}
	synth := []*xray.Traffic{{
		Tag:        "node:" + fresh.Name,
		IsInbound:  true,
		IsOutbound: false,
		Up:         int64(fresh.NetUp),
		Down:       int64(fresh.NetDown),
	}}
	return synth, []*xray.ClientTraffic{}, nil
}

// ---------------------------------------------------------------------------
// Node federation: the HUB side. The hub calls the node's token-gated panel
// API (the endpoints NodeAPIController exposes) to list its inbounds and to
// provision accounts on them. A hub-provisioned account is tracked locally as
// a NodeAccount so it can ride the hub's own subscriptions: the customer's
// app dials the NODE, not the hub.
// ---------------------------------------------------------------------------

// NodeClientResult is the node API's create response: the account the node
// minted plus the inbound's full row, which the hub snapshots for link
// generation.
type NodeClientResult struct {
	Client  model.Client  `json:"client"`
	Inbound model.Inbound `json:"inbound"`
}

const (
	nodeInboundsPath     = "/panel/node/inbounds"
	nodeInboundClonePath = "/panel/node/inbounds/clone"
	nodeClientsPath      = "/panel/node/clients"
	nodeDelClientPath    = "/panel/node/delClient"
	nodeResetClientPath  = "/panel/node/resetClient"
	nodePurgePath        = "/panel/node/purge"
)

// nodeAPIRoundTrip calls one of a node's token-gated endpoints: GET/POST with
// an optional JSON body, the shared node token on X-Node-Token, and the
// envelope decoded into out when it is non-nil. Transport errors and non-200
// answers come back as concrete errors the UI can show verbatim.
func nodeAPIRoundTrip(n *model.Node, method, path string, body any, out any) error {
	client := &http.Client{Timeout: nodePollTimeout}
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(b)
	}
	u := strings.TrimRight(n.BaseUrl, "/") + path
	req, err := http.NewRequest(method, u, reader)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if n.Token != "" {
		req.Header.Set("X-Node-Token", n.Token)
	}
	// The hub's stable name. The node's write endpoints require it AND require
	// that this hub's pairing request has been approved, so a token alone is not
	// enough to provision on a node whose operator never said yes.
	req.Header.Set("X-Hub-Name", NodeHubIdentity())
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	responseBody, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	env, err := decodeNodeAPIEnvelope(responseBody, n.Token)
	if err != nil {
		if resp.StatusCode != http.StatusOK {
			return &NodeApiError{What: path, Status: resp.StatusCode}
		}
		return err
	}
	if resp.StatusCode != http.StatusOK || !env.Success {
		return &NodeApiError{What: path, Status: resp.StatusCode, Message: env.Msg}
	}
	if out != nil {
		if err := decodeNodeAPIEnvelopeObject(env, n.Token, out); err != nil {
			return err
		}
	}
	return nil
}

// RemoteInbounds lists the node's enabled inbounds with everything the hub's
// link generator needs: protocol, port, listen, stream settings and the full
// settings blob (which carries each account's credential).
func (s *NodeService) RemoteInbounds(n *model.Node) ([]model.Inbound, error) {
	if stubRemoteInbounds != nil {
		return stubRemoteInbounds(n)
	}
	var out []model.Inbound
	if err := nodeAPIRoundTrip(n, http.MethodGet, nodeInboundsPath, nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// RemoteCreateInbound asks the node's panel to make ONE dedicated tcp
// federation inbound of the protocol available there — created on the node
// itself when absent (free port, tcp, no TLS, enabled, hot-applied) — and
// returns the inbound to use. Idempotent: an existing enabled inbound of the
// protocol is returned instead of a duplicate.
func (s *NodeService) RemoteCreateInbound(n *model.Node, protocol string) (*model.Inbound, error) {
	var out model.Inbound
	req := NodeInboundCreate{Protocol: protocol}
	if err := nodeAPIRoundTrip(n, http.MethodPost, nodeInboundsPath, req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// RemoteCreateInboundWithSettings asks the node's panel to make ONE inbound
// available with the HUB's own settings blob — a full inbound-spec clone,
// not just "give me a free-port vless". The hub sends the hub inbound's
// protocol + streamSettings + settings.clients (the accounts to attach there),
// and the node's panel mints the credential per account on its own port,
// hot-applies it, and answers with the node inbound to use. Idempotent: a
// re-clone of the same email onto the same node inbound is a no-op, because
// the hub's NodeAccount tracking already knows which emails it provisioned.
//
// The hub's operator uses this to "clone a local inbound onto a node": the
// node gets a sibling of the hub's inbound (same protocol, same stream
// settings, same account emails) with the node's own port and its own
// credentials, so a customer's link dials the NODE instead of the hub.
// RemoteCreateInboundWithSettings asks the node's panel to make ONE inbound
// available on the NODE, built from a HUB inbound's spec: same protocol, same
// stream settings, same settings blob, but the node picks its own free port
// and mints the accounts' credentials itself (the hub only sends the emails).
// The node's panel hot-applies the inbound and answers with it, so the hub can
// immediately provision accounts onto it through the normal RemoteCreateClient
// path. The hub's operator uses this to "clone a local inbound onto a node":
// the node gets a sibling of the hub's inbound, and a customer's link dials
// the NODE instead of the hub.
//
// The wire body is a NodeInboundClone (the node-side create shape, defined in
// the node service); the hub reads the source inbound's blobs first, and the
// node's panel decodes the NodeInboundClone into its own create handler, which
// builds the inbound with a fresh port, no TLS, and an empty clients array
// (the accounts land through RemoteCreateClient, one per email, so each is
// tracked as a NodeAccount the hub can delete on node removal).
func (s *NodeService) RemoteCreateInboundWithSettings(n *model.Node, sourceInboundId int, remark string) (*model.Inbound, error) {
	// Read the source inbound's spec on the HUB side: protocol + stream settings
	// + settings blob. A missing row is a concrete error the UI shows verbatim.
	protocol, streamSettings, settings, err := cloneInboundBlobs(sourceInboundId)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(remark) == "" {
		remark = "cloned from hub inbound " + strconv.Itoa(sourceInboundId)
	}
	body := NodeInboundClone{
		Protocol:       protocol,
		StreamSettings: streamSettings,
		Settings:       settings,
		Remark:         remark,
	}
	var out model.Inbound
	if err := nodeAPIRoundTrip(n, http.MethodPost, nodeInboundClonePath, body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// cloneInboundBlobs reads one hub inbound's protocol + stream settings +
// settings blob: the three pieces the node's panel needs to build a sibling
// inbound. A missing row is an error (the caller must have named a real
// inbound); an empty blob is a valid answer (the node builds an empty one).
func cloneInboundBlobs(inboundId int) (protocol, streamSettings, settings string, err error) {
	var ib model.Inbound
	if e := database.GetDB().First(&ib, "id = ?", inboundId).Error; e != nil {
		return "", "", "", common.NewError("hub inbound not found: ", inboundId)
	}
	return string(ib.Protocol), ib.StreamSettings, ib.Settings, nil
}

// EnsureFedInbounds guarantees the dedicated federation inbound exists on the
// node and is enabled — ONE plain tcp vmess. Pairing creates a bare empty VMess
// inbound for the hub to provision into, not a VLESS/TLS sibling: the operator
// asked for exactly that ("a node gets a VMess inbound, not VLESS tls"), and a
// plain vmess needs no TLS credentials to stay dialable. Reading happens first;
// creating only what is missing. Existing inbounds are never duplicated or
// touched.
func (s *NodeService) EnsureFedInbounds(n *model.Node) ([]model.Inbound, error) {
	inbounds, err := s.RemoteInbounds(n)
	if err != nil {
		return nil, err
	}
	if !hasEnabledInbound(inbounds, string(model.VMESS)) {
		created, cerr := s.RemoteCreateInbound(n, string(model.VMESS))
		if cerr != nil {
			return nil, cerr
		}
		inbounds = append(inbounds, *created)
	}
	return inbounds, nil
}

// hasEnabledInbound answers "does this list already carry a usable inbound of
// the protocol", which is the only thing EnsureFedInbounds may assume about a
// node's own fleet: a disabled inbound of the right protocol still needs its
// replacement, and a different protocol's inbound does not satisfy it.
func hasEnabledInbound(inbounds []model.Inbound, protocol string) bool {
	for i := range inbounds {
		if inbounds[i].Enable && inbounds[i].Protocol == model.Protocol(protocol) {
			return true
		}
	}
	return false
}

// ReconcileNodeAccountsWithRemote prunes the hub's NodeAccount rows for
// accounts the node no longer serves AT ALL, and refreshes every surviving
// row's snapshot from the node's live inbound. It never moves or merges rows:
// one (node, inbound, email) is one INDEPENDENT membership — SaveNodeAccount
// keys its upsert on exactly that triple, and an account deliberately served on
// three of a node's inbounds is three rows with three credentials. The first
// version of this reconcile repointed every row of an email to the FIRST
// inbound naming it and collapsed the rest, which silently deleted legitimate
// memberships a minute after the operator connected them — found live: three
// federated inbounds, two ownership rows gone on the next poll tick.
//
// Runs on the 60s node poll, right after the usage pull, so a delete that
// reached the node outside this row's knowledge (a direct node-side delete, a
// retried propagation) stops being advertised within a minute. Best effort: an
// unreachable node keeps its rows this tick and is reconciled on the next one —
// never a fatal error.
func (s *NodeService) ReconcileNodeAccountsWithRemote() {
	accounts, err := s.ListNodeAccountsAll()
	if err != nil {
		logger.Warning("node account reconcile: could not read the ownership rows:", err)
		return
	}
	if len(accounts) == 0 {
		return
	}
	db := database.GetDB()
	if db == nil {
		return
	}
	byNode := map[int][]*model.NodeAccount{}
	for i := range accounts {
		na := &accounts[i]
		if na.NodeId > 0 {
			byNode[na.NodeId] = append(byNode[na.NodeId], na)
		}
	}
	for nodeId, rows := range byNode {
		node, gerr := s.Get(nodeId)
		if gerr != nil || node == nil || !node.Enable {
			continue
		}
		inbounds, rerr := s.RemoteInbounds(node)
		if rerr != nil {
			// Unreachable: keep the rows as they are and retry next tick.
			logNodeRemoteWarning(node, "account reconcile", rerr)
			continue
		}
		// Which emails the node serves, and from which inbound each row's
		// snapshot should be read: an email is served by EVERY inbound whose
		// blob names it, one membership each.
		served := map[string]bool{}
		inboundById := map[int]*model.Inbound{}
		for i := range inbounds {
			ib := &inbounds[i]
			inboundById[ib.Id] = ib
			if !ib.Enable {
				continue
			}
			clients, _ := parseSettingsClients(ib.Settings)
			for _, entry := range clients {
				email, _ := entry["email"].(string)
				key := accountKey(email)
				if key != "" {
					served[key] = true
				}
			}
		}
		for _, na := range rows {
			if !served[accountKey(na.Email)] {
				// The node no longer serves this email anywhere: the delete
				// reached it outside this row's knowledge. Drop the row so
				// the hub's list stops advertising an account that is gone.
				if derr := db.Delete(&model.NodeAccount{}, na.Id).Error; derr != nil {
					logger.Warning("node account reconcile: could not drop the row for", na.Email, ":", derr)
					continue
				}
				logger.Info("node account reconcile:", node.Name, "no longer serves", na.Email, "- ownership row dropped")
				continue
			}
			// A live membership: refresh its snapshot from the node's LIVE
			// inbound, so the generated link keeps carrying the credential
			// (and port) the node actually serves — the node-side sweep keeps
			// the newest copy of an account, and a provision-time snapshot can
			// predate it. Placement is NEVER rewritten: the row's inbound is
			// the membership the operator created.
			live := inboundById[na.RemoteInboundId]
			if live == nil {
				continue
			}
			if snap, merr := json.Marshal(live); merr == nil {
				if uerr := db.Model(&model.NodeAccount{}).Where("id = ?", na.Id).
					Update("inbound_snapshot", string(snap)).Error; uerr != nil {
					logger.Warning("node account reconcile: could not refresh the snapshot for", na.Email, ":", uerr)
				}
			}
		}
	}
}

// RemoteClients lists the accounts on one of the node's inbounds, metered, so
// the hub can show the full state of an inbound it provisions into.
func (s *NodeService) RemoteClients(n *model.Node, inboundId int) ([]NodeClientInfo, error) {
	if stubRemoteClients != nil {
		return stubRemoteClients(n, inboundId)
	}
	var out []NodeClientInfo
	path := fmt.Sprintf("%s?inboundId=%d", nodeClientsPath, inboundId)
	if err := nodeAPIRoundTrip(n, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// SyncNodeUsageToHub pulls the traffic the hub's node-hosted accounts actually
// moved on every enabled node and writes it onto the hub's OWN client_traffics
// rows, so the customer's subscription and the Clients page read the node's
// numbers instead of the zeros the hub's row has held since provision.
//
// The hub's account layer resolves a node account's usage from the hub's
// client_traffics row (email-keyed, panel-wide). That row is created zeroed by
// the provision and nothing ever bumped it — the NODE's meter is the one that
// moves. An account the customer actually used therefore reported "0.0B" in the
// app until something rewrote the hub's row. This runs on the 60s node poll and
// makes the two sides read the same number within a minute.
//
// One client list fetch per hub-owned remote inbound, matched back by email, so
// accounts the hub does not own are never touched and an unreachable node keeps
// the usage it last reported. Best effort: a failing node is collected, not
// fatal, exactly like the poll.
func (s *NodeService) SyncNodeUsageToHub() error {
	accounts, err := s.ListNodeAccountsAll()
	if err != nil {
		return err
	}
	if len(accounts) == 0 {
		return nil
	}
	db := database.GetDB()
	// Dedup by (node, remote inbound), not by node: an account may live on
	// several of one node's inbounds, and each inbound's client list is its own
	// fetch. Deduping by node alone would sync only the first inbound and leave
	// every other one's usage stuck at zero.
	key := func(nodeId, remoteInboundId int) string { return fmt.Sprintf("%d:%d", nodeId, remoteInboundId) }

	// Aggregate per account across ALL of the node's inbounds, and per
	// (node, inbound) for the ownership rows. The previous version wrote each
	// inbound's counters onto the one account-wide row as it walked the
	// inbounds, so an account hosted on several inbounds ended the sync with
	// the LAST inbound's numbers — often 0/0 on an idle inbound — instead of
	// the account's real total. Summing is what "the source and the
	// destination show one value" requires.
	type stat struct {
		up, down   int64
		lastOnline int64
		enable     bool
		total      int64
		expiry     int64
	}
	byEmail := make(map[string]*stat)
	byRef := make(map[string]*stat) // "node:inbound:email"
	// cumSamples feeds the rate tracker once the sweep finishes, keyed by
	// (node, remote inbound) SOURCE: each membership's cumulative counters
	// get their own baseline, so an account on two of a node's inbounds
	// reports two rates instead of one delta across two counter universes.
	// (The old map was keyed by email alone and the LAST inbound walked
	// overwrote every earlier one's sample.)
	cumSamples := make(map[string]map[string]struct{ Up, Down int64 })
	done := map[string]bool{}
	// Owned memberships only. The sweep fetches a node's WHOLE inbound client
	// list (that is the read the node API offers), but only the clients this
	// hub actually linked may write the hub's account-wide rows. Writing every
	// fetched client is what zeroed "some other" customers when a node was
	// added: their hub rows were overwritten with the destination's counters
	// (0 for a client that only ever ran on the hub) by a sync that was only
	// supposed to report the newly linked account.
	owned := make(map[string]bool, len(accounts))
	for i := range accounts {
		na := &accounts[i]
		owned[key(na.NodeId, na.RemoteInboundId)+"\x00"+accountKey(na.Email)] = true
	}
	now := time.Now().UnixMilli()
	var firstErr error
	for i := range accounts {
		na := &accounts[i]
		if na.NodeId <= 0 || na.RemoteInboundId <= 0 {
			continue
		}
		if done[key(na.NodeId, na.RemoteInboundId)] {
			continue
		}
		done[key(na.NodeId, na.RemoteInboundId)] = true
		node, gerr := s.Get(na.NodeId)
		if gerr != nil || node == nil || !node.Enable {
			continue
		}
		clients, cerr := s.RemoteClients(node, na.RemoteInboundId)
		if cerr != nil {
			// A remote read is best effort: the node's last known counters stay
			// in place and the next sweep retries. Log the recurring failure
			// through the per-node throttle; returning it here would make the
			// background job print the same node error again on every tick.
			logNodeRemoteWarning(node, "usage sync", cerr)
			continue
		}
		for j := range clients {
			c := &clients[j]
			if c.Email == "" {
				continue
			}
			ek := accountKey(c.Email)
			if !owned[key(na.NodeId, na.RemoteInboundId)+"\x00"+ek] {
				continue
			}
			// Live throughput for a NODE-hosted account. These counters are the
			// only per-account traffic the hub ever sees for such an account, and
			// this sweep already fetches them every 5s — so they are the sample
			// source for the Clients page's rate column. Without this, the column
			// read the local core's map, which never contains a node account, and
			// showed a permanent zero.
			srcKey := SourceKeyNode(na.NodeId, na.RemoteInboundId)
			if cumSamples[srcKey] == nil {
				cumSamples[srcKey] = make(map[string]struct{ Up, Down int64 })
			}
			cumSamples[srcKey][ek] = struct{ Up, Down int64 }{Up: c.Uplink, Down: c.Downlink}
			acc := byEmail[ek]
			if acc == nil {
				acc = &stat{}
				byEmail[ek] = acc
			}
			acc.up += c.Uplink
			acc.down += c.Downlink
			if c.LastOnline > acc.lastOnline {
				acc.lastOnline = c.LastOnline
			}
			if c.Enable {
				acc.enable = true
			}
			if acc.total == 0 {
				acc.total = c.TotalGB
			}
			if c.ExpiryTime > acc.expiry {
				acc.expiry = c.ExpiryTime
			}

			refKey := key(na.NodeId, na.RemoteInboundId) + "\x00" + ek
			ref := byRef[refKey]
			if ref == nil {
				ref = &stat{}
				byRef[refKey] = ref
			}
			ref.up, ref.down, ref.lastOnline, ref.enable = c.Uplink, c.Downlink, c.LastOnline, c.Enable
			ref.total, ref.expiry = c.TotalGB, c.ExpiryTime
			// The node's own liveness stamp for THIS membership, written to
			// the ownership row so the node's page and the hub's Clients page
			// read the same flag from the same data.
			if err := db.Model(&model.NodeAccount{}).
				Where("node_id = ? AND remote_inbound_id = ? AND LOWER(TRIM(email)) = ?",
					na.NodeId, na.RemoteInboundId, ek).
				Updates(map[string]any{
					"up":          c.Uplink,
					"down":        c.Downlink,
					"last_online": c.LastOnline,
				}).Error; err != nil && firstErr == nil {
				firstErr = err
			}

			// Liveness is the node's own stamp, never the sync clock: the row
			// must go offline when the node stops seeing the customer, and a
			// client that has never connected must not look online because a
			// poll happened to run.
			if c.LastOnline > 0 && now-c.LastOnline <= nodeOnlineWindow.Milliseconds() {
				recordNodeOnline(na.NodeId, c.Email, na.RemoteInboundId, c.LastOnline)
			}
		}
	}

	// One upsert per account, with the summed counters. The canonical email
	// comes from the row that already exists so the UI's exact-case lookup
	// keeps matching; a brand-new row uses the node's spelling.
	//
	// The hub counters are MONOTONIC: a node sweep may only ever RAISE the
	// account-wide up/down, never lower them. The previous absolute-set wrote
	// the node's summed counters over the hub row, so linking a fresh node
	// membership (whose destination counters start at zero, or at a seed the
	// destination's own collector then overwrote from a zero core counter)
	// dragged a customer who had already burned gigabytes on the hub back to
	// ~zero — "adding a node resets traffic". The hub row is the account's
	// lifetime usage across every membership; the per-ref NodeAccount rows
	// below keep the node's own per-inbound numbers verbatim. The one
	// exception is an explicit operator reset (nodeTrafficResetActive): for
	// its short window the node's post-reset counters are the truth, so a
	// reset can still reach zero instead of being held up forever by this
	// floor.
	for ek, acc := range byEmail {
		var existing xray.ClientTraffic
		canonical := ek
		found := false
		if err := db.Where("LOWER(TRIM(email)) = ?", ek).First(&existing).Error; err == nil && existing.Email != "" {
			canonical = existing.Email
			found = true
		}
		up, down, lastOnline := acc.up, acc.down, acc.lastOnline
		allTime := acc.up + acc.down
		if found {
			if lastOnline < existing.LastOnline {
				lastOnline = existing.LastOnline
			}
			if !nodeTrafficResetActive(ek) {
				if existing.Up > up {
					up = existing.Up
				}
				if existing.Down > down {
					down = existing.Down
				}
			}
			if existing.AllTime > allTime {
				allTime = existing.AllTime
			}
			if up+down > allTime {
				allTime = up + down
			}
		}
		res := db.Model(&xray.ClientTraffic{}).
			Where("LOWER(TRIM(email)) = ?", ek).
			Updates(map[string]any{
				"up": up, "down": down, "all_time": allTime, "enable": acc.enable,
				"last_online": lastOnline, "total": acc.total, "expiry_time": acc.expiry,
			})
		if res.Error != nil {
			if firstErr == nil {
				firstErr = res.Error
			}
			continue
		}
		if res.RowsAffected == 0 {
			if err := db.Create(&xray.ClientTraffic{
				InboundId: 0, Email: canonical, Up: up, Down: down, AllTime: allTime,
				Total: acc.total, ExpiryTime: acc.expiry, Enable: acc.enable,
				LastOnline: lastOnline,
			}).Error; err != nil && firstErr == nil {
				firstErr = err
			}
		}
		if acc.lastOnline > 0 {
			// The account-wide list lights the row lamp from this email, so it
			// must be the row's own spelling, not the node's.
			recordNodeOnline(0, canonical, 0, acc.lastOnline)
		}
	}

	// The ownership rows keep the per-inbound split the account card renders.
	for ref, acc := range byRef {
		parts := strings.SplitN(ref, "\x00", 2)
		if len(parts) != 2 {
			continue
		}
		ids := strings.SplitN(parts[0], ":", 2)
		if len(ids) != 2 {
			continue
		}
		nodeID, err1 := strconv.Atoi(ids[0])
		inboundID, err2 := strconv.Atoi(ids[1])
		if err1 != nil || err2 != nil {
			continue
		}
		if err := db.Model(&model.NodeAccount{}).
			Where("node_id = ? AND remote_inbound_id = ? AND LOWER(TRIM(email)) = ?", nodeID, inboundID, parts[1]).
			Updates(map[string]any{"up": acc.up, "down": acc.down}).Error; err != nil && firstErr == nil {
			firstErr = err
		}
	}

	// Hand the node-hosted counters to the rate tracker, one cumulative
	// source per (node, remote inbound): the Clients page's rate column
	// reads one map for local and node accounts alike, and this sweep is
	// where the node counters are freshest (same 5s tick as usage).
	for source, samples := range cumSamples {
		ObserveNodeCumulative(source, samples, time.Now())
	}
	return firstErr
}

// PushHubUsageToNodes mirrors the hub's account-wide usage onto every node
// membership the hub owns, so the destination's clients page shows the same
// consumption the hub shows — including bytes the customer burned on the
// hub's own inbounds, which the node's core counters can never see.
//
// The pull (SyncNodeUsageToHub) only ever raises the hub row, so without
// this push the numbers ratchet apart in one direction: a customer adopted
// or provisioned onto a node after months of hub-side usage arrived there
// at 0 B, and every later byte burned on the hub stayed invisible on the
// node — "the destination shows 0 B / 50 GB, the hub shows 364 MB". The
// push is the node API's raise-only seed: the destination lifts its
// counters to the hub's measured totals per direction and never lowers
// them, and the pull's monotonic floor keeps the hub consistent in the
// other direction. One bounded POST per diverged membership per poll; a
// converged membership costs nothing. Best effort like the pull: failures
// are logged through the per-node throttle and retried next poll.
//
// The hub is the account authority in this federation (its edits already
// overwrite the node's limits), so a usage reset done only on the
// destination is re-raised here to the hub's figure; resets belong on the
// hub, the only place that zeroes every membership at once
// (ResetClientTrafficOnNodes). During that reset's window the pull writes
// the node's absolute counters and the push stays out of the way.
func (s *NodeService) PushHubUsageToNodes() error {
	accounts, err := s.ListNodeAccountsAll()
	if err != nil {
		return err
	}
	if len(accounts) == 0 {
		return nil
	}
	db := database.GetDB()
	if db == nil {
		return nil
	}
	nodes := make(map[int]*model.Node)
	hubUsage := make(map[string][2]int64)
	for i := range accounts {
		na := &accounts[i]
		if na.NodeId <= 0 || na.RemoteInboundId <= 0 {
			continue
		}
		ek := accountKey(na.Email)
		if ek == "" {
			continue
		}
		usage, ok := hubUsage[ek]
		if !ok {
			var ct xray.ClientTraffic
			if terr := db.Where("LOWER(TRIM(email)) = ?", ek).First(&ct).Error; terr == nil {
				usage = [2]int64{ct.Up, ct.Down}
			}
			hubUsage[ek] = usage
		}
		if usage[0] <= na.Up && usage[1] <= na.Down {
			continue // already mirrored (or the node is ahead on its own)
		}
		if nodeTrafficResetActive(ek) {
			continue // an explicit hub reset is converging; do not resurrect
		}
		node, ok := nodes[na.NodeId]
		if !ok {
			n, gerr := s.Get(na.NodeId)
			if gerr != nil || n == nil || !n.Enable {
				nodes[na.NodeId] = nil
				continue
			}
			node = n
			nodes[na.NodeId] = n
		}
		if node == nil {
			continue
		}
		// The membership's own current limits ride along unchanged, and
		// Enable stays nil (keep the destination's): this call exists only
		// to raise the counters, never to re-plan the account. UpdateOnly
		// makes the destination refuse rather than mint if the account is
		// no longer there — the pull/reconcile owns that fact, not us.
		if _, serr := s.RemoteCreateClient(node, NodeClientCreate{
			InboundId:  na.RemoteInboundId,
			Email:      na.Email,
			TotalGb:    na.TotalGB,
			ExpiryTime: na.ExpiryTime,
			UpdateOnly: true,
			UsedUp:     usage[0],
			UsedDown:   usage[1],
			UsedBytes:  usage[0] + usage[1],
		}); serr != nil {
			logNodeRemoteWarning(node, "usage push", serr)
			continue
		}
		// Verify the destination actually raised its counters. A panel
		// older than the seed-on-update change ACCEPTS this POST (200,
		// limits rewritten) and silently ignores UsedUp/UsedDown, so the
		// push retried every poll forever while the destination page kept
		// showing only its local figure and nothing anywhere said why.
		// One bounded re-read per diverged membership turns that silent
		// loop into one actionable warning (throttled like every other
		// node warning); a converged membership never reaches this code.
		if clients, verr := s.RemoteClients(node, na.RemoteInboundId); verr == nil {
			for j := range clients {
				c := &clients[j]
				if accountKey(c.Email) == ek && (c.Uplink < usage[0] || c.Downlink < usage[1]) {
					logNodeRemoteWarning(node, "usage push verify", common.NewError(
						"destination did not apply the usage seed for "+na.Email+
							"; update the destination panel so its counters mirror the hub"))
					break
				}
			}
		}
	}
	return nil
}

// The hub's in-memory liveness for accounts hosted on a node. The local xray
// collector only sees the core on THIS panel, so without this a customer
// connected through a node would read offline on the hub while their node
// shows them online. The node poll writes the node's own lastOnline stamps
// here; the window is the same five minutes the node's own status uses, so
// both panels agree about what "online" means.
//
// Keys are normalised emails, except the account-wide map which is filled
// with the hub client_traffics row's own spelling so the UI's exact-case
// lookup matches; the pair map is compared lowercased by the UI.
var (
	nodeOnlineMu       sync.Mutex
	nodeOnlineLast     = make(map[string]int64) // canonical email -> last online ms
	nodeOnlinePairLast = make(map[string]int64) // "node:<nodeId>:<remoteInboundId>:<email>" -> last online ms
)

// recordNodeOnline folds one node-reported liveness stamp into the hub's
// online sets: the account-wide set when inboundID is 0, and the
// (node, remote inbound, account) pair otherwise. A zero or stale stamp is
// ignored: a poll must not resurrect an account the node has not seen for
// longer than the online window.
func recordNodeOnline(nodeId int, email string, inboundID int, lastOnline int64) {
	if lastOnline <= 0 {
		return
	}
	now := time.Now().UnixMilli()
	if now-lastOnline > nodeOnlineWindow.Milliseconds() {
		// Stale: never the account-wide liveness, and not even the detail
		// timestamp — a poll must not backdate the last-seen moment.
		return
	}
	key := accountKey(email)
	nodeOnlineMu.Lock()
	defer nodeOnlineMu.Unlock()
	if lastOnline > nodeOnlineLast[key] {
		nodeOnlineLast[key] = lastOnline
	}
	if inboundID > 0 {
		// The pair key names the NODE as well as its inbound: remote ids
		// collide across nodes (and with local inbound ids), and a bare
		// "<remoteId>:<email>" lit whichever membership happened to share
		// the number on whichever panel rendered it.
		pairKey := fmt.Sprintf("node:%d:%d:%s", nodeId, inboundID, key)
		if lastOnline > nodeOnlinePairLast[pairKey] {
			nodeOnlinePairLast[pairKey] = lastOnline
		}
	}
}

// nodeOnlineSnapshot returns the emails and membership pairs the nodes have
// reported inside the online window, pruning the expired entries so the maps
// cannot grow without bound.
func nodeOnlineSnapshot() (emails []string, memberships []string) {
	cutoff := time.Now().UnixMilli() - nodeOnlineWindow.Milliseconds()
	nodeOnlineMu.Lock()
	defer nodeOnlineMu.Unlock()
	for k, v := range nodeOnlineLast {
		if v >= cutoff {
			emails = append(emails, k)
		} else {
			delete(nodeOnlineLast, k)
		}
	}
	for k, v := range nodeOnlinePairLast {
		if v >= cutoff {
			memberships = append(memberships, k)
		} else {
			delete(nodeOnlinePairLast, k)
		}
	}
	return emails, memberships
}

// Snapshot returns one node's liveness and membership picture: the accounts
// it hosts, the inbound each rides, and whether each is connected right now.
// All of it comes from the hub's own rows after the last poll, so a briefly
// unreachable node still answers instead of returning an empty list.
func (s *NodeService) Snapshot(nodeId int) (*NodeSnapshot, error) {
	node, err := s.Get(nodeId)
	if err != nil {
		return nil, err
	}
	snap := &NodeSnapshot{Node: *node}

	accounts, err := s.ListNodeAccountsAll()
	if err != nil {
		return nil, err
	}
	cutoff := time.Now().UnixMilli() - nodeOnlineWindow.Milliseconds()
	emailSet := map[string]bool{}
	for i := range accounts {
		na := &accounts[i]
		if na.NodeId != nodeId {
			continue
		}
		key := accountKey(na.Email)
		emailSet[key] = true
		// This membership's own counters and the NODE's own liveness stamp
		// (LastOnline). A poll clock must never stand in for it: a poll must
		// not make a disconnected account look connected.
		online := na.LastOnline > 0 && na.LastOnline >= cutoff
		// A disabled remote inbound serves nobody, so it is offline even when
		// the node's stamp is fresh: the account is connected, the path is not.
		enabled := inboundEnabled(na)
		if online && !enabled {
			online = false
		}
		snap.Memberships = append(snap.Memberships, NodeAccountMembership{
			Email:               na.Email,
			RemoteInboundId:     na.RemoteInboundId,
			RemoteInboundRemark: inboundRemarkOf(accounts, nodeId, na.RemoteInboundId),
			Enable:              enabled,
			Up:                  na.Up,
			Down:                na.Down,
			LastOnline:          na.LastOnline,
			Online:              online,
		})
		if online {
			snap.Online = append(snap.Online, na.Email)
		}
	}
	sort.Strings(snap.Online)
	sort.Slice(snap.Memberships, func(i, j int) bool {
		a, b := snap.Memberships[i], snap.Memberships[j]
		if a.Email != b.Email {
			return a.Email < b.Email
		}
		return a.RemoteInboundId < b.RemoteInboundId
	})

	// The account-wide counters the hub holds per email: the row the
	// subscription and the Clients page read, so a customer's numbers match
	// between the node page and the hub.
	keys := make([]string, 0, len(emailSet))
	for k := range emailSet {
		keys = append(keys, k)
	}
	if len(keys) > 0 {
		var traffic []xray.ClientTraffic
		if err := database.GetDB().Select("email, up, down, enable, last_online").
			Where("LOWER(TRIM(email)) IN ?", keys).Find(&traffic).Error; err != nil {
			return nil, err
		}
		snap.Traffic = make(map[string]NodeUsage, len(traffic))
		for _, t := range traffic {
			snap.Traffic[accountKey(t.Email)] = NodeUsage{
				Up: t.Up, Down: t.Down, Enable: t.Enable, LastOnline: t.LastOnline,
			}
		}
	}
	return snap, nil
}

// inboundEnabled reports whether the remote inbound this row belongs to is
// enabled, from the inbound snapshot the row keeps. A disabled inbound serves
// nobody even when its account is enabled, so the snapshot must not claim
// otherwise. A row without a readable snapshot cannot prove otherwise and is
// treated as enabled (the provision path always writes one).
func inboundEnabled(na *model.NodeAccount) bool {
	if na.InboundSnapshot == "" {
		return true
	}
	var inb struct {
		Enable bool `json:"enable"`
	}
	if json.Unmarshal([]byte(na.InboundSnapshot), &inb) != nil {
		return true
	}
	return inb.Enable
}

// NodeSnapshot is one node with its liveness and membership picture.
type NodeSnapshot struct {
	model.Node
	// Online is every account this node reports connected, de-duplicated,
	// sorted. It is the union of the memberships' Online flags, so it can
	// never say more than the per-membership list does.
	Online []string `json:"online"`
	// Memberships is each of the node's accounts with the inbound it rides
	// and that membership's own counters and liveness.
	Memberships []NodeAccountMembership `json:"memberships"`
	// Traffic is the hub's account-wide counters per email, keyed by the
	// lower-cased email.
	Traffic map[string]NodeUsage `json:"traffic"`
}

// NodeAccountMembership is one (node, inbound, email) account with the
// inbound's identity and that membership's own counters and liveness.
type NodeAccountMembership struct {
	Email               string `json:"email"`
	RemoteInboundId     int    `json:"remoteInboundId"`
	RemoteInboundRemark string `json:"remoteInboundRemark"`
	Enable              bool   `json:"enable"`
	Up                  int64  `json:"up"`
	Down                int64  `json:"down"`
	// LastOnline is the node's own stamp for this membership (0 = never).
	LastOnline int64 `json:"lastOnline"`
	Online     bool  `json:"online"`
}

// NodeUsage is one account's counters as the hub holds them.
type NodeUsage struct {
	Up         int64 `json:"up"`
	Down       int64 `json:"down"`
	Enable     bool  `json:"enable"`
	LastOnline int64 `json:"lastOnline"`
}

// inboundRemarkOf looks up a remote inbound's remark from the inbound
// snapshots the ownership rows keep, so the membership answer names the config
// without a second round trip to the node (the node may be slow right now).
func inboundRemarkOf(accounts []model.NodeAccount, nodeId, inboundId int) string {
	for i := range accounts {
		na := &accounts[i]
		if na.NodeId != nodeId || na.RemoteInboundId != inboundId || na.InboundSnapshot == "" {
			continue
		}
		var snap struct {
			Remark string `json:"remark"`
		}
		if json.Unmarshal([]byte(na.InboundSnapshot), &snap) == nil && snap.Remark != "" {
			return snap.Remark
		}
	}
	return ""
}

// RemoteCreateClient provisions one account on a node inbound through the
// node's own panel API (persistent + live-applied THERE) and returns the
// account plus the inbound it landed on; the caller snapshots that inbound.
func (s *NodeService) RemoteCreateClient(n *model.Node, req NodeClientCreate) (*NodeClientResult, error) {
	if stubRemoteCreateClient != nil {
		return stubRemoteCreateClient(n, req)
	}
	var res NodeClientResult
	if err := nodeAPIRoundTrip(n, http.MethodPost, nodeClientsPath, req, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// stubRemoteDeleteClient replaces the node round trip in tests, so the
// "inbound no longer exists" branch can be exercised without a live node. Nil
// in production and in every other test.
var stubRemoteDeleteClient func(n *model.Node, inboundId int, email string) error

// stubRemoteCreateClient and stubRemoteInbounds do the same for the sync path:
// the vanished-inbound repair reads the node's inbound list and re-provisions
// the account, and both round trips are stubbed in tests. Nil in production.
var (
	stubRemoteCreateClient func(n *model.Node, req NodeClientCreate) (*NodeClientResult, error)
	stubRemoteInbounds     func(n *model.Node) ([]model.Inbound, error)
	// stubRemoteClients replaces the per-inbound client list in tests so the
	// usage sync can be exercised without a live node.
	stubRemoteClients func(n *model.Node, inboundId int) ([]NodeClientInfo, error)
)

// RemoteDeleteClient removes one account (by email) from a node inbound.
func (s *NodeService) RemoteDeleteClient(n *model.Node, inboundId int, email string) error {
	if stubRemoteDeleteClient != nil {
		return stubRemoteDeleteClient(n, inboundId, email)
	}
	body := map[string]any{"inboundId": inboundId, "email": email}
	return nodeAPIRoundTrip(n, http.MethodPost, nodeDelClientPath, body, nil)
}

// RemoteResetClient zeroes one account's traffic on a node. The node resolves
// the account by email across all of its inbounds, because the hub only knows
// the customer exists somewhere on it.
func (s *NodeService) RemoteResetClient(n *model.Node, email string) error {
	body := map[string]any{"email": email}
	return nodeAPIRoundTrip(n, http.MethodPost, nodeResetClientPath, body, nil)
}

// Explicit-reset guard for SyncNodeUsageToHub's monotonic floor. The local
// reset zeroes the hub row BEFORE the node resets are pushed, so a usage sweep
// landing in between would read the node's still-old counters and the floor
// would then hold the hub at that pre-reset value forever (the node's counters
// restart from zero and take a long time to climb past it). Marking the reset
// here opens a short window in which the sweep writes the node's counters
// absolutely — post-reset zeros converge the hub to zero — after which the
// floor is back. Keyed by accountKey(email).
var (
	nodeTrafficResetMu sync.Mutex
	nodeTrafficResetAt = map[string]int64{}
)

const nodeTrafficResetWindowMs = 5 * 60 * 1000

func markNodeTrafficReset(email string) {
	nodeTrafficResetMu.Lock()
	nodeTrafficResetAt[accountKey(email)] = time.Now().UnixMilli()
	nodeTrafficResetMu.Unlock()
}

func nodeTrafficResetActive(emailKey string) bool {
	nodeTrafficResetMu.Lock()
	defer nodeTrafficResetMu.Unlock()
	at, ok := nodeTrafficResetAt[emailKey]
	if !ok {
		return false
	}
	if time.Now().UnixMilli()-at > nodeTrafficResetWindowMs {
		delete(nodeTrafficResetAt, emailKey)
		return false
	}
	return true
}

// ResetClientTrafficOnNodes resets one client's counters on EVERY node it is
// hosted on, one call per node. Returns the nodes that could not be reached;
// those accounts keep their exhausted counters there, which is exactly the state
// that made a hub-side reset look like it did nothing.
func (s *NodeService) ResetClientTrafficOnNodes(email string) []string {
	email = strings.TrimSpace(email)
	if email == "" {
		return nil
	}
	accounts, err := s.ListNodeAccountsByEmail(email)
	if err != nil {
		return []string{"database: " + err.Error()}
	}
	if len(accounts) > 0 {
		markNodeTrafficReset(email)
	}
	var failed []string
	done := map[int]bool{}
	for _, na := range accounts {
		if done[na.NodeId] {
			continue
		}
		done[na.NodeId] = true
		node, gerr := s.Get(na.NodeId)
		if gerr != nil {
			failed = append(failed, fmt.Sprintf("node #%d: %v", na.NodeId, gerr))
			continue
		}
		if rerr := s.RemoteResetClient(node, email); rerr != nil {
			failed = append(failed, node.Name+": "+rerr.Error())
		}
	}
	return failed
}

// RemotePurgeByHub tells the node to drop every account the hub provisioned on
// it, by the set of emails the hub still tracked under this node. Called right
// before the hub deletes its Node row, so the destination stops serving
// orphaned accounts the moment the operator says goodbye to the node. Best
// effort from the hub's view: the node's own inbounds keep running, but the
// accounts that belonged to this hub go away with it.
func (s *NodeService) RemotePurgeByHub(n *model.Node, emails []string) error {
	body := map[string]any{"emails": emails}
	return nodeAPIRoundTrip(n, http.MethodPost, nodePurgePath, body, nil)
}

// TestNode is the "save & verify" round trip: one status poll (which also
// refreshes the snapshot row) plus one inbounds fetch, so a token or url
// mistake surfaces as a concrete error at save time instead of a node that
// silently never comes online.
func (s *NodeService) TestNode(n *model.Node) (int, error) {
	if _, err := s.Poll(n); err != nil {
		return 0, err
	}
	inbounds, err := s.RemoteInbounds(n)
	if err != nil {
		return 0, err
	}
	return len(inbounds), nil
}

// Get loads one node by id, or nil when absent (the handlers 404 it).
func (s *NodeService) Get(id int) (*model.Node, error) {
	var n model.Node
	err := database.GetDB().First(&n, id).Error
	if err != nil {
		return nil, err
	}
	return &n, nil
}

// ListNodeAccounts returns the hub's virtual accounts, optionally scoped to a
// node and/or a subscription, with their nodes preloaded so a caller can
// resolve a node's public host without a second query.
func (s *NodeService) ListNodeAccounts(nodeId int, subId string) ([]model.NodeAccount, error) {
	q := database.GetDB().Model(&model.NodeAccount{}).Preload("Node")
	if nodeId > 0 {
		q = q.Where("node_id = ?", nodeId)
	}
	if subId != "" {
		q = q.Where("sub_id = ?", subId)
	}
	var out []model.NodeAccount
	err := q.Order("id desc").Find(&out).Error
	return out, err
}

// SaveNodeAccount upserts the hub's ownership record for a remote account,
// keyed by (node, remote inbound, email): the same email on two different
// inbounds of one node is two independent accounts with two credentials, so
// keying by (node, email) alone would overwrite one of them. Re-creating the
// same account on the same inbound replaces the snapshot instead of stacking
// rows.
func (s *NodeService) SaveNodeAccount(na *model.NodeAccount) (*model.NodeAccount, error) {
	db := database.GetDB()
	// A node account without a subscription id is unreachable from every
	// subscription URL: the page asks for subId, the row answers with nothing and
	// the customer sees "No inbounds found". Mint one here, once, so the account
	// is fetchable the moment it exists. The hub's account row receives the same
	// id below, which is what the subscription scan reads.
	providedSubId := strings.TrimSpace(na.SubId) != ""
	if !providedSubId {
		na.SubId = uuid.NewString()
	}
	var existing model.NodeAccount
	err := db.Where("node_id = ? AND remote_inbound_id = ? AND email = ?",
		na.NodeId, na.RemoteInboundId, na.Email).First(&existing).Error
	if err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, err
		}
		na.CreatedAt = time.Now().UnixMilli()
		if err := db.Create(na).Error; err != nil {
			return nil, err
		}
		s.hubAccountForNode(na.Email, na.SubId, na.TotalGB, na.ExpiryTime, true)
		s.loadNode(na)
		return na, nil
	}
	existing.ClientId = na.ClientId
	// The plan travels with the row, so a re-provision that carried a new quota
	// (the operator raising a customer's plan, say) leaves the one that matches
	// the node on record.
	if na.TotalGB != 0 {
		existing.TotalGB = na.TotalGB
	}
	if na.ExpiryTime != 0 {
		existing.ExpiryTime = na.ExpiryTime
	}
	// Keep the id that is already on the row when the caller did not bring one:
	// re-provisioning an account must not orphan the subscription URL the
	// customer already has.
	if providedSubId {
		existing.SubId = na.SubId
	} else if strings.TrimSpace(existing.SubId) == "" {
		existing.SubId = na.SubId
	}
	existing.InboundSnapshot = na.InboundSnapshot
	if err := db.Save(&existing).Error; err != nil {
		return nil, err
	}
	s.hubAccountForNode(existing.Email, existing.SubId, existing.TotalGB, existing.ExpiryTime, true)
	s.loadNode(&existing)
	return &existing, nil
}

// hubAccountForNode makes the hub's account-centric layer aware of an account
// that lives on a node. A NodeAccount row alone is invisible to the Clients page,
// to the account search and to every reader that starts from model.Account, so a
// client provisioned through the Nodes API (or before the account layer existed)
// read as "on no inbound" even though its traffic flowed through the node.
//
// The projection row carries the customer's LIMITS, not a neutral zero. It used
// to leave totalGB and expiryTime at 0, and the subscription layer reads that as
// "∞, never expires": the customer's app showed 0.0B / ∞ and no expiry date while
// the panel beside it said 10.00GB and 30 days. subScope.traffic in the sub
// package treats the account row as authoritative for exactly those two fields, so
// a zero projection is a lie the subscriber pays for.
//
// A row that is already populated is left alone: this is the projection of an
// account the hub's own Clients page owns, and the local save path writes its
// quota, expiry and credentials. Only a still-neutral row adopts the values the
// caller just put on the node, so re-provisioning cannot overwrite an edit the
// operator made in the meantime.
//
// Best effort on purpose: a conflicting email must not fail the provision that
// already succeeded on the remote panel.
func (s *NodeService) hubAccountForNode(email, subId string, totalGb, expiryTime int64, enable bool) {
	email = strings.TrimSpace(email)
	key := accountKey(email)
	if key == "" {
		return
	}
	db := database.GetDB()
	var account model.Account
	err := db.Where("LOWER(TRIM(email)) = ?", key).First(&account).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		// float64, not int64: the entry reader (newAccountFromEntry) decodes JSON
		// numbers and reads a Go int64 as an absent key, which would write the very
		// zero this method exists to stop writing.
		if _, serr := (&AccountService{}).SaveAccountWithoutInbound(map[string]any{
			"email": email, "subId": subId, "enable": enable,
			"totalGB": float64(totalGb), "expiryTime": float64(expiryTime),
		}); serr != nil {
			logger.Warning("node account", email, ": could not create the hub account row:", serr)
		}
		return
	}
	if err != nil {
		logger.Warning("node account", email, ": could not read the hub account row:", err)
		return
	}
	// The neutral row described above: nothing on the projection says anything
	// about this customer's plan, while the node now HAS the plan. Write it.
	if account.TotalGB == 0 && account.ExpiryTime == 0 && (totalGb > 0 || expiryTime != 0) {
		if uerr := db.Model(&model.Account{}).Where("id = ?", account.Id).
			Updates(map[string]any{
				"total_gb":    totalGb,
				"expiry_time": expiryTime,
				"enable":      enable,
			}); uerr != nil {
			logger.Warning("node account", email, ": could not record the plan on the hub account row:", uerr)
		}
	}
	if subId == "" || account.SubID == subId {
		return
	}
	// Only fill a BLANK subscription id. An account that already belongs to a
	// subscription keeps it: the node row may carry an id minted for the node's
	// own use, and overwriting the hub's id would move the customer's local
	// subscription URL onto a different account.
	if account.SubID != "" {
		return
	}
	if uerr := db.Model(&model.Account{}).Where("id = ?", account.Id).
		Update("sub_id", subId).Error; uerr != nil {
		logger.Warning("node account", email, ": could not update the hub subId:", uerr)
	}
}

// loadNode fills na.Node so a caller can build the importable link immediately.
// Save is the only place that knows the node id for a row it just wrote; without
// this the linker saw an empty BaseUrl and produced no link until the next
// preloaded read.
func (s *NodeService) loadNode(na *model.NodeAccount) {
	if na == nil || na.NodeId <= 0 || na.Node.Id != 0 {
		return
	}
	var node model.Node
	if err := database.GetDB().First(&node, na.NodeId).Error; err == nil {
		na.Node = node
	}
}

// DelNodeAccount drops one ownership record. The REMOTE account is the
// caller's concern; this only forgets the hub's side.
func (s *NodeService) DelNodeAccount(id int) error {
	return database.GetDB().Delete(&model.NodeAccount{}, "id = ?", id).Error
}

// DelNodeAccountByEmail drops every ownership record for one (node, email)
// pair, across all of that node's inbounds. Used when a whole client is being
// removed and the remote accounts have already been deleted.
func (s *NodeService) DelNodeAccountByEmail(nodeId int, email string) error {
	return database.GetDB().Where("node_id = ? AND email = ?", nodeId, email).Delete(&model.NodeAccount{}).Error
}

// DelNodeAccountByRef drops one ownership record: the exact (node, inbound,
// email) account a "delete this remote client" request names. Deleting by email
// alone would forget a second account with the same email on another inbound of
// the same node while its remote counterpart is still live.
func (s *NodeService) DelNodeAccountByRef(nodeId, remoteInboundId int, email string) error {
	return database.GetDB().
		Where("node_id = ? AND remote_inbound_id = ? AND email = ?", nodeId, remoteInboundId, email).
		Delete(&model.NodeAccount{}).Error
}

// SetNodeAccountEnable records an enable/disable the node has ALREADY accepted.
//
// Callers must write the node first: the 5s usage sweep re-reads every
// node-hosted client and copies its enable flag back onto this row, so a
// hub-side write made before (or without) the remote one would be silently
// reverted on the next tick and the Clients page switch would spring back.
// remoteInboundId of 0 means "whatever inbound on that node hosts this email",
// which is what the Clients page knows when it flips a membership.
func (s *NodeService) SetNodeAccountEnable(nodeId, remoteInboundId int, email string, enable bool) error {
	q := database.GetDB().Model(&model.NodeAccount{}).
		Where("node_id = ? AND LOWER(TRIM(email)) = ?", nodeId, strings.ToLower(strings.TrimSpace(email)))
	if remoteInboundId > 0 {
		q = q.Where("remote_inbound_id = ?", remoteInboundId)
	}
	return q.Update("enable", enable).Error
}

// ---------------------------------------------------------------------------
// Pairing: pointing at a node is not enough — the node's OPERATOR approves the
// connection. The request lands on the node as a pending row the operator
// decides; until the approval the hub only watches, and the federation writes
// (remote inbounds, provisioning, node groups in the client form) are refused
// on both sides.
// ---------------------------------------------------------------------------

// NodeHubIdentity is THIS panel's stable pairing name: the operator's server
// label when set, else the machine's hostname. Nodes key their requests by it,
// so it must stay stable between polls or the approval would not match.
func NodeHubIdentity() string {
	name, err := (&SettingService{}).GetServerName()
	if err == nil && strings.TrimSpace(name) != "" {
		return strings.TrimSpace(name)
	}
	host, herr := os.Hostname()
	if herr == nil && strings.TrimSpace(host) != "" {
		return host
	}
	return "unknown"
}

// UpsertPairingRequest registers a hub's connection request on THIS panel: a
// new hub starts pending, a hub re-asking after a decline reopens the door,
// and an already-approved hub stays approved.
func (s *NodeService) UpsertPairingRequest(hubName, hubUrl string) (*model.NodePairingRequest, error) {
	name := strings.ToLower(strings.TrimSpace(hubName))
	if name == "" {
		return nil, common.NewError("the hub's name is required for a pairing request")
	}
	db := database.GetDB()
	var req model.NodePairingRequest
	err := db.Where("hub_name = ?", name).First(&req).Error
	if err != nil {
		req = model.NodePairingRequest{
			HubName: name, HubUrl: hubUrl, Status: PairingPending,
			CreatedAt: time.Now().UnixMilli(), LastSeen: time.Now().UnixMilli(),
		}
		if cerr := db.Create(&req).Error; cerr != nil {
			return nil, cerr
		}
		return &req, nil
	}
	if req.Status == PairingDeclined {
		// The hub asked again: the decision is up for grabs once more.
		req.Status = PairingPending
		req.DecidedAt = 0
		req.CreatedAt = time.Now().UnixMilli()
	}
	if hubUrl != "" {
		req.HubUrl = hubUrl
	}
	// A re-ask is activity: keep the row safely inside the cleanup window even
	// if the hub has not started polling yet.
	req.LastSeen = time.Now().UnixMilli()
	if uerr := db.Save(&req).Error; uerr != nil {
		return nil, uerr
	}
	return &req, nil
}

// ListPairings is the operator's view: every connection request this panel has
// received, newest first.
func (s *NodeService) ListPairings() ([]model.NodePairingRequest, error) {
	var out []model.NodePairingRequest
	err := database.GetDB().Order("id desc").Find(&out).Error
	return out, err
}

// DecidePairing is the node operator's call on one request.
func (s *NodeService) DecidePairing(id int, approve bool) error {
	db := database.GetDB()
	var req model.NodePairingRequest
	if err := db.First(&req, id).Error; err != nil {
		return err
	}
	req.Status = PairingApproved
	if !approve {
		req.Status = PairingDeclined
	}
	req.DecidedAt = time.Now().UnixMilli()
	return db.Save(&req).Error
}

// DeletePairing removes one incoming connection request outright — the
// node-side disconnect. The hub's status probe answers "none" from the
// next poll on, so an approved pairing loses its trust here exactly as
// the hub loses it when the operator deletes the node there; a declined
// or pending row is simply cleaned off the list.
func (s *NodeService) DeletePairing(id int) error {
	return database.GetDB().Delete(&model.NodePairingRequest{}, id).Error
}

// PairingStatusFor is the node's answer to a hub's status probe: its current
// decision for the named hub, "none" when it never asked.
func (s *NodeService) PairingStatusFor(hubName string) string {
	name := strings.ToLower(strings.TrimSpace(hubName))
	if name == "" {
		return PairingNone
	}
	var req model.NodePairingRequest
	if err := database.GetDB().Where("hub_name = ?", name).First(&req).Error; err != nil {
		return PairingNone
	}
	// This probe runs on every hub poll (and every approved write), so it is the
	// node's one reliable "the hub still exists" signal. Stamp it for the cleanup
	// job, throttled to once a minute so a busy hub does not cost a DB update per
	// write.
	if now := time.Now().UnixMilli(); req.LastSeen < now-60_000 {
		if uerr := database.GetDB().Model(&model.NodePairingRequest{}).
			Where("id = ?", req.Id).Update("last_seen", now).Error; uerr != nil {
			logger.Warning("pairing last-seen update for", name, ":", uerr)
		}
	}
	return req.Status
}

// PairingRetention is how long an incoming connection request may go without
// its hub touching this node before the cleanup sweep treats the hub as gone.
// Hubs poll their nodes every 60s, so anything past a few minutes is already
// suspicious; ten minutes keeps a reboot, a network blip or a paused box from
// losing its approval.
const PairingRetention = 10 * time.Minute

// PruneOrphanPairings removes incoming connection requests whose hub no longer
// exists. A request is orphaned when BOTH are true:
//
//   - no row in this panel's node registry matches it (by name or by endpoint),
//     i.e. there is no node it could correspond to, and
//   - the hub has not touched this node within `grace` (its periodic pairing
//     probe and its approved writes both stamp LastSeen).
//
// The second condition is what keeps a live hub alive even though a node panel
// normally does not register its hubs as nodes: every hub in the fleet polls
// this panel every 60s. Legacy rows carry LastSeen 0; they are adopted once with
// a fresh stamp instead of being deleted, so an upgrade cannot drop an approval
// before the next poll refreshes it. The sweep itself runs every 30s.
func (s *NodeService) PruneOrphanPairings(grace time.Duration) (int, error) {
	if grace <= 0 {
		grace = PairingRetention
	}
	db := database.GetDB()
	var nodes []model.Node
	if err := db.Select("id", "name", "base_url").Find(&nodes).Error; err != nil {
		return 0, err
	}
	var reqs []model.NodePairingRequest
	if err := db.Find(&reqs).Error; err != nil {
		return 0, err
	}
	now := time.Now().UnixMilli()
	cutoff := now - grace.Milliseconds()
	var prune, adopt []int
	for i := range reqs {
		req := &reqs[i]
		if pairingHasNode(req, nodes) {
			// A registry row still names this hub: the relationship is real and
			// the operator can manage it, so leave the request alone.
			continue
		}
		if req.LastSeen <= 0 {
			adopt = append(adopt, req.Id)
			continue
		}
		if req.LastSeen < cutoff {
			prune = append(prune, req.Id)
		}
	}
	if len(adopt) > 0 {
		if err := db.Model(&model.NodePairingRequest{}).
			Where("id IN ?", adopt).Update("last_seen", now).Error; err != nil {
			return 0, err
		}
	}
	if len(prune) == 0 {
		return 0, nil
	}
	// Re-check the stamp at delete time. The list above was read a moment ago,
	// and a hub that has polled since then has already written a FRESH last_seen
	// — deleting on the stale read would throw away a pairing that is alive and
	// approved right now. The condition is repeated in the DELETE so only rows
	// that are still silent go.
	res := db.Where("id IN ? AND last_seen < ?", prune, cutoff).
		Delete(&model.NodePairingRequest{})
	if res.Error != nil {
		return 0, res.Error
	}
	removed := int(res.RowsAffected)
	if removed > 0 {
		logger.Info("pairing cleanup: removed ", removed, " stale incoming connection request(s)")
	}
	return removed, nil
}

// pairingHasNode reports whether a pairing request still corresponds to a node
// in this panel's registry. Name is matched case-insensitively and the endpoint
// by host + effective port, so the hub's name and the operator's node label need
// not agree and a base path (the hub's webBasePath) does not hide the match.
func pairingHasNode(req *model.NodePairingRequest, nodes []model.Node) bool {
	name := strings.TrimSpace(req.HubName)
	for i := range nodes {
		if name != "" && strings.EqualFold(name, strings.TrimSpace(nodes[i].Name)) {
			return true
		}
		if sameNodeEndpoint(req.HubUrl, nodes[i].BaseUrl) {
			return true
		}
	}
	return false
}

// sameNodeEndpoint compares two base URLs by host and effective port. Paths are
// ignored on purpose: HubUrl is the hub's panel base (it may carry a base path
// such as /subs/), while BaseUrl is what the hub stored for the node.
func sameNodeEndpoint(a, b string) bool {
	ua, aerr := url.Parse(strings.TrimSpace(a))
	ub, berr := url.Parse(strings.TrimSpace(b))
	if aerr != nil || berr != nil || ua.Host == "" || ub.Host == "" {
		return false
	}
	if !strings.EqualFold(ua.Hostname(), ub.Hostname()) {
		return false
	}
	return endpointPort(ua) == endpointPort(ub)
}

// endpointPort is the URL's explicit port, or the scheme's default.
func endpointPort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return "443"
	case "http":
		return "80"
	}
	return ""
}

// RemotePairingRequest asks the node's operator to approve THIS panel's
// connection and returns the request's state after the node handled it.
func (s *NodeService) RemotePairingRequest(n *model.Node, hubName, hubUrl string) (string, error) {
	var out struct {
		Status string `json:"status"`
	}
	body := map[string]string{"hubName": hubName, "hubUrl": hubUrl}
	if err := nodeAPIRoundTrip(n, http.MethodPost, nodePairingRequestPath, body, &out); err != nil {
		return "", err
	}
	return out.Status, nil
}

// ForgetPairingRequest removes ONE incoming connection request by hub name, on
// this panel: the node-side half of a hub going away. The hub calls it through
// its delete (RemoteForgetHub, web/controller/node_api.go's pairingForget), so
// the destination's list stops reporting a hub that no longer exists the moment
// it is deleted, rather than when the next silence sweep happens to run.
//
// The match is CASE-INSENSITIVE and trimmed, on both sides of the comparison,
// because a hub's name is free text: SQLite's "=" is binary, so a request
// written by hand (or by an import) as "Iran Hub" would never answer to the
// "iran" the hub does call itself, and the row this method exists to remove
// would simply stay. Only the NAMED hub is dropped: a node federated by several
// hubs keeps every other request. An unknown name removes nothing and reports
// zero rows, which the caller must treat as success — the hub that is deleting
// itself may simply never have been approved here.
func (s *NodeService) ForgetPairingRequest(hubName string) (int64, error) {
	name := strings.ToLower(strings.TrimSpace(hubName))
	if name == "" {
		return 0, common.NewError("the hub's name is required to forget a request")
	}
	res := database.GetDB().
		Where("LOWER(TRIM(hub_name)) = ?", name).
		Delete(&model.NodePairingRequest{})
	if res.Error != nil {
		return 0, res.Error
	}
	return res.RowsAffected, nil
}

// RemoteForgetHub tells a node to DROP its stored connection request for this
// hub. It is the other half of a node delete: without it the destination keeps
// reporting an approval for a hub that no longer has a node row — its
// "Incoming connection requests" list still shows the hub as Connected, and the
// only thing that would ever clear it is the ten-minute silence sweep, which a
// deleted hub cannot trigger because it stops polling the moment it forgets the
// row.
//
// The hub is named, not the request id: this panel is one of possibly several
// hubs a node federates with, and a node shared by two must only lose the one
// that is leaving.
//
// The node's answer is "removed" whether or not a request existed: a hub that
// was never approved has nothing to forget, and the delete must not be reported
// as a failure because of it.
func (s *NodeService) RemoteForgetHub(n *model.Node, hubName string) error {
	var out struct {
		Status string `json:"status"`
	}
	body := map[string]string{"hubName": hubName}
	return nodeAPIRoundTrip(n, http.MethodPost, nodePairingForgetPath, body, &out)
}

// RemotePairingStatus probes the node's decision for THIS panel, by the panel's
// stable name.
func (s *NodeService) RemotePairingStatus(n *model.Node, hubName string) (string, error) {
	var out struct {
		Status string `json:"status"`
	}
	path := nodePairingStatusPath + "?hub=" + url.QueryEscape(hubName)
	if err := nodeAPIRoundTrip(n, http.MethodGet, path, nil, &out); err != nil {
		return "", err
	}
	return out.Status, nil
}

// ---------------------------------------------------------------------------
// Node groups in the client's membership form: the approved nodes and the
// inbounds they serve, and the attach/detach of one client's node-hosted
// accounts.
// ---------------------------------------------------------------------------

// The states a NodeOption can be in. The client form renders EVERY node the
// panel knows and says why one cannot be ticked, instead of dropping it: a
// hidden node is indistinguishable from a node that was never added, and the
// operator's next move is different in each case (approve it, enable it, make
// inbounds, or just retry). Returning only the usable ones is what made "my
// other nodes are missing" a support question.
const (
	NodeOptionReady    = "ready"    // paired, answering, has inbounds to tick
	NodeOptionEmpty    = "empty"    // paired and answering, but no inbound can carry an account
	NodeOptionOffline  = "offline"  // paired, but the panel did not answer just now
	NodeOptionApproval = "approval" // not paired/approved yet (or no token to call it with)
	NodeOptionDisabled = "disabled" // switched off on the Nodes page
)

// NodeOption is one node and the inbounds it is serving, as a
// "Node: <name>" group in the client form. Inbounds is empty unless State is
// ready; State says what the operator has to do to make the node usable.
type NodeOption struct {
	Node     model.Node      `json:"node"`
	Inbounds []model.Inbound `json:"inbounds"`
	State    string          `json:"state"`
	// Error carries the node's own answer when it could not be reached, so the
	// form can show the reason rather than a generic "offline".
	Error string `json:"error,omitempty"`
	// AllInbounds is every enabled inbound on the node, mintable or not. The
	// form can offer an existing mtproxy/wireguard inbound to attach the
	// accounts that already live there; Inbounds stays the mintable subset that
	// can also be given a new credential.
	AllInbounds []NodeInboundOption `json:"allInbounds"`
}

// NodeInboundOption is one inbound in the client form's node list plus the
// answer to "can this panel mint a new account on it?".
type NodeInboundOption struct {
	model.Inbound
	Mintable bool `json:"mintable"`
}

// NodeInboundOptions lists the client form's remote groups: every node the panel
// knows, with the inbounds it can carry accounts on right now. A node that is
// disabled, unapproved, down, or empty is still listed — with State set — so the
// form can offer the next step instead of silently hiding it.
//
// The inbound list comes from the node_inbounds MIRROR, not a live call: the
// 5s CheckNodesJob keeps it aligned with the node, so an inbound the operator
// creates (or deletes) on the destination appears (or disappears) here within
// one tick — the "both sides in sync" contract — and a momentarily unreachable
// node no longer blanks the form's choices. The pre-mirror design dialed every
// node live on every form open AND dropped every protocol nodeMintable refused
// (mtproxy, wireguard, gre, ...), which is exactly the "my destination inbound
// never shows up on the source" report. Every mirrored inbound is offered; a
// protocol the node API cannot provision into answers with its own error when
// actually ticked, which beats hiding it.
//
// A node whose mirror is empty (a fresh boot before the first tick, or a node
// added seconds ago) falls back to one live read so the form is never empty
// purely because the mirror has not caught up yet.
func (s *NodeService) NodeInboundOptions() []NodeOption {
	nodes, err := s.List()
	if err != nil {
		return nil
	}
	options := make([]NodeOption, 0, len(nodes))
	for i := range nodes {
		n := nodes[i]
		// Every node gets an entry, even the ones that cannot be used right now.
		opt := NodeOption{Node: n, Inbounds: []model.Inbound{}}

		switch {
		case !n.Enable:
			opt.State = NodeOptionDisabled
			options = append(options, opt)
			continue
		case !n.PairingApproved || n.Token == "":
			// No token means this panel has nothing to authenticate WITH, which
			// the operator fixes the same way as an unapproved pairing: on the
			// node's own page (approve the request) or on ours (request pairing).
			opt.State = NodeOptionApproval
			options = append(options, opt)
			continue
		}

		var mirrored []model.NodeInbound
		database.GetDB().Where("node_id = ? AND enable = ?", n.Id, true).
			Order("port asc").Find(&mirrored)

		if len(mirrored) == 0 {
			// Mirror not populated yet for this node: one live read, exactly the
			// pre-mirror behaviour, so a just-paired node is usable immediately.
			inbounds, ierr := s.RemoteInbounds(&n)
			if ierr != nil {
				opt.State = NodeOptionOffline
				opt.Error = ierr.Error()
				options = append(options, opt)
				continue
			}
			for j := range inbounds {
				if inbounds[j].Enable {
					opt.Inbounds = append(opt.Inbounds, inbounds[j])
				}
			}
		} else {
			for _, row := range mirrored {
				// Id must be the node's OWN inbound id: the provisioning calls
				// address the node's inbounds by it. The mirror row's other
				// fields are the display surface.
				opt.Inbounds = append(opt.Inbounds, model.Inbound{
					Id:       row.RemoteInboundId,
					Remark:   row.Remark,
					Protocol: model.Protocol(row.Protocol),
					Port:     row.Port,
					Enable:   true,
				})
			}
		}

		// AllInbounds is the same list plus the mintable flag. It answers the
		// OTHER question the form asks: not "can I mint a new credential here"
		// but "which inbounds exist on this node at all", so an operator can
		// attach accounts that already live on an mtproxy/wireguard inbound.
		// Built from whichever source filled Inbounds above, so the two lists
		// never disagree about what the node serves.
		opt.AllInbounds = make([]NodeInboundOption, 0, len(opt.Inbounds))
		for _, in := range opt.Inbounds {
			opt.AllInbounds = append(opt.AllInbounds,
				NodeInboundOption{Inbound: in, Mintable: nodeMintable(in.Protocol)})
		}

		if len(opt.Inbounds) == 0 {
			// Reachable, but nothing on it can hold an account yet. The form
			// offers "prepare this node", which creates the two federation
			// inbounds (EnsureFedInbounds) and reloads this list.
			opt.State = NodeOptionEmpty
		} else {
			opt.State = NodeOptionReady
		}
		options = append(options, opt)
	}
	// SECURITY: this answer reaches every caller who may create a client,
	// which includes resellers. The embedded model.Node carries the node's
	// admin-level API token and its pinned CA — credentials the fleet owner
	// keeps, not the reseller selling a config. The client form uses only
	// name/baseUrl/state and the inbound list, so the secrets are cleared on
	// the way out.
	for i := range options {
		options[i].Node.Token = ""
		options[i].Node.ApiCaPem = ""
	}
	return options
}

// NodeAccountLinker computes the importable link for one hub-owned, node-hosted
// account (the credential and stream settings live in the account's snapshot).
// It is INJECTED at boot (main.go) because the link generators live in the
// subscription package, which this package cannot import without a cycle. Nil
// means "link unavailable": the read models report an empty link rather than
// failing.
var NodeAccountLinker func(na *model.NodeAccount) string

// NodeMembershipRef names one remote inbound on one node: what the client form
// ticks when it attaches an account to a node.
type NodeMembershipRef struct {
	NodeId          int `json:"nodeId"`
	RemoteInboundId int `json:"remoteInboundId"`
}

// NodeRefKey is the "nodeId:remoteInboundId" string the UI carries and the hub's
// NodeAccounts speak.
func NodeRefKey(nodeId, remoteInboundId int) string {
	return strconv.Itoa(nodeId) + ":" + strconv.Itoa(remoteInboundId)
}

// ListNodeAccountsByEmail is the hub's ownership rows for one client: the diff
// input of a membership save.
func (s *NodeService) ListNodeAccountsByEmail(email string) ([]model.NodeAccount, error) {
	var out []model.NodeAccount
	err := database.GetDB().Where("email = ?", email).Order("id asc").Find(&out).Error
	return out, err
}

// ListNodeAccountsAll returns every hub-owned node account, for the usage-sync
// sweep.
func (s *NodeService) ListNodeAccountsAll() ([]model.NodeAccount, error) {
	var out []model.NodeAccount
	err := database.GetDB().Order("node_id asc, id asc").Find(&out).Error
	return out, err
}

// SyncNodeMemberships makes one client's node-hosted accounts match the wanted
// set. The missing ones are created on their node through the node's own panel
// API — the same path as the standalone provision, metered and live-applied
// THERE — and the no-longer-wanted ones are removed there first, then
// forgotten here. A dead node's removal is best-effort: the operator asked for
// the membership gone, and an unreachable panel must not block the bookkeeping.
//
// Local inbounds are the caller's concern — this runs AFTER the local save and
// is keyed by email, not by an inbound, because a client may end up on node
// inbounds only.
//
// totalGb is BYTES (the unit NodeClientCreate and the panel's own client model
// use); expiryTime is the exact deadline in Unix milliseconds, with the same
// negative "days from first use" meaning the local account stores. Passing days
// instead would make a delayed-start account start counting on the node at
// creation time, which is not what the operator picked.
func (s *NodeService) SyncNodeMemberships(email, subId string, totalGb, expiryTime int64, enable bool, refs []NodeMembershipRef) error {
	email = strings.TrimSpace(email)
	if email == "" {
		return common.NewError("email is required")
	}
	subId = strings.TrimSpace(subId)
	if subId == "" && len(refs) > 0 {
		// A node-only client created through an API or an older form can arrive
		// without a subscription id. Without one the account is provisioned on
		// the node but unreachable: the subscription lookup is by subId, so the
		// customer's link answers "no inbounds".
		//
		// The ACCOUNT row is the authority on which subscription this customer
		// owns: when it already carries one, THAT is the id the customer's URL
		// carries, and overwriting it would break the link they already have.
		// Only a genuinely blank id is filled in.
		var account model.Account
		if aerr := database.GetDB().Where("LOWER(TRIM(email)) = ?", accountKey(email)).
			First(&account).Error; aerr == nil {
			subId = strings.TrimSpace(account.SubID)
		}
		if subId == "" {
			subId = uuid.NewString()
			if uerr := database.GetDB().Model(&model.Account{}).
				Where("LOWER(TRIM(email)) = ? AND (sub_id IS NULL OR TRIM(sub_id) = '')", accountKey(email)).
				Update("sub_id", subId).Error; uerr != nil {
				return uerr
			}
		}
	}
	// The plan the node's copy of the account must carry so it reads back as
	// the same account: the credential the hub owns (so the customer's link
	// imports into the node as well as the hub), the subscription key (so the
	// node's own subscription answers) and the limit overrides (so the
	// destination's meters match the hub's). When the hub holds no row for a
	// node-only client yet, the plan is the form's own values: the pre-change
	// shape, which still works, only with the node minting its credential.
	plan := accountPlan(model.Account{SubID: subId})
	if acc, perr := s.resolveAccountPlan(email); perr == nil {
		plan = accountPlan(acc)
		if subId == "" {
			subId = strings.TrimSpace(acc.SubID)
		}
	}
	// The account-wide usage the hub has measured on ITS inbounds. Every
	// node write below carries it as a raise-only seed, so the destination's
	// counters mirror the hub's total instead of starting (or staying) at
	// zero for a customer who did most of their usage on the hub — the
	// destination showed "0 B / 50 GB" for exactly such an account while
	// the hub correctly showed the hundreds of MB already burned.
	var seedUp, seedDown int64
	if db := database.GetDB(); db != nil {
		var ct xray.ClientTraffic
		if terr := db.Where("LOWER(TRIM(email)) = ?", accountKey(email)).First(&ct).Error; terr == nil {
			seedUp, seedDown = ct.Up, ct.Down
		}
	}
	current, err := s.ListNodeAccountsByEmail(email)
	if err != nil {
		return err
	}
	byRef := make(map[string]*model.NodeAccount, len(current))
	for i := range current {
		na := &current[i]
		byRef[NodeRefKey(na.NodeId, na.RemoteInboundId)] = na
	}
	want := make(map[string]bool, len(refs))
	for _, r := range refs {
		want[NodeRefKey(r.NodeId, r.RemoteInboundId)] = true
	}

	done := make(map[string]bool, len(refs))
	for _, r := range refs {
		key := NodeRefKey(r.NodeId, r.RemoteInboundId)
		if done[key] {
			continue
		}
		done[key] = true
		if existing, ok := byRef[key]; ok {
			// The account already lives there. Keeping SubId current is what
			// moves the node-hosted account to the client's new subscription
			// link after an edit.
			if existing.SubId != subId {
				if uerr := database.GetDB().Model(&model.NodeAccount{}).
					Where("node_id = ? AND remote_inbound_id = ? AND email = ?",
						existing.NodeId, existing.RemoteInboundId, existing.Email).
					Update("sub_id", subId).Error; uerr != nil {
					return uerr
				}
			}
			// The LIMITS have to follow the edit too. Skipping this kept the
			// quota/expiry the account had when it was first created: an
			// operator who raised a customer's plan saw the new number on the
			// hub while the node kept cutting the account off at the old cap.
			// The node treats a re-sent email on the same inbound as an update
			// (see InboundService.NodeAddClient), so this rewrites limits
			// without touching the credential or the customer's link.
			node, gerr := s.Get(existing.NodeId)
			if gerr != nil {
				return common.NewError("node", existing.NodeId, "not found")
			}
			if !node.PairingApproved {
				return common.NewError("node", node.Name, "has not approved this panel's connection request")
			}
			res, cerr := s.RemoteCreateClient(node, NodeClientCreate{
				InboundId:  existing.RemoteInboundId,
				Email:      existing.Email,
				TotalGb:    totalGb,
				ExpiryTime: expiryTime,
				Enable:     &enable,
				// The plan the hub owns: a re-provision is an update on the
				// node, so the credential the hub carried at the FIRST
				// provision is not re-minted here, and the limits the hub
				// just saved reach the node's own account row.
				Plan: plan,
				// The hub's measured usage rides along as a raise-only
				// seed: an edit is also the moment the destination's
				// counters catch up with the hub's total.
				UsedUp:    seedUp,
				UsedDown:  seedDown,
				UsedBytes: seedUp + seedDown,
				// UpdateOnly: this membership already exists, so the node may
				// rewrite limits but must never (re)create the account when
				// it is no longer there — see nodeClientAbsent below.
				UpdateOnly: true,
			})
			if cerr != nil {
				// The inbound is there but the account is not: it was
				// deleted on the node panel. Refuse loudly instead of
				// recreating a same-named client on the destination as a
				// side effect of an ordinary edit.
				if nodeClientAbsent(cerr) {
					return fmt.Errorf("node %s: client %s is no longer on inbound %d there; create it on the node panel first, then tick it again to link it (editing a membership never creates a client on the destination)",
						node.Name, existing.Email, existing.RemoteInboundId)
				}
				// The node no longer has the inbound this row names.
				//
				// Found on a live hub, on every edit of a client whose node
				// inbound had been deleted on the node: the hub answered
				// "node NL: ... (inbound not found: 45)" and the operator could
				// not save the client at all — the local account was already
				// written, the error was about an inbound that no longer exists,
				// and it came back on EVERY save forever. A row naming an inbound
				// the node does not have describes an account that cannot exist
				// there, so it is repaired (remapped when the node still serves
				// that port) or dropped — exactly what the delete path already
				// does, and for the same reason.
				if !nodeInboundMissing(cerr) {
					return fmt.Errorf("node %s: %v", node.Name, cerr)
				}
				if rerr := s.repairVanishedNodeInbound(existing, node, totalGb, expiryTime, enable); rerr != nil {
					return rerr
				}
				continue
			}
			// The node answers with the inbound as it now stands; keep the
			// snapshot (and the credential, in case the node re-minted one) in
			// step with it so the generated link is never stale. The plan rides
			// along: the hub's account projection is what the subscription reads
			// for quota and expiry, so leaving the old one here is what makes a
			// raised plan still render as the previous number for the customer.
			snapshot, _ := json.Marshal(res.Inbound)
			if uerr := database.GetDB().Model(&model.NodeAccount{}).Where("id = ?", existing.Id).
				Updates(map[string]any{
					"client_id":        res.Client.ID,
					"inbound_snapshot": string(snapshot),
					"total_gb":         totalGb,
					"expiry_time":      expiryTime,
				}).Error; uerr != nil {
				return uerr
			}
			s.hubAccountForNode(existing.Email, subId, totalGb, expiryTime, enable)
			continue
		}
		node, gerr := s.Get(r.NodeId)
		if gerr != nil {
			return common.NewError("node", r.NodeId, "not found")
		}
		if !node.PairingApproved {
			return common.NewError("node", node.Name, "has not approved this panel's connection request")
		}
		// Ticking a node inbound is the operator's explicit "attach this
		// account here" act, and the client form promises exactly that
		// ("ticked node inbounds are created on that node"). So: adopt
		// the client when the destination already has one (an account the
		// node operator created keeps its own credential and plan), and
		// when it has none, provision one through the node's own API.
		//
		// Provisioning here is safe in a way the pre-v3.2 minting was not:
		// the request carries the hub's plan (its credential verbatim, so
		// the two sides hold the same login) and the account's measured
		// usage as a raise-only seed (so the destination's counters start
		// where the customer left off, never at a fresh zero), and the
		// destination itself is idempotent — an email it already holds
		// takes the limits-update path and keeps its credential (see
		// InboundService.NodeAddClient). The hub's usage sweep is
		// owned-only and monotonic, so a node counter can never drag the
		// account-wide row back down either.
		//
		// This covers only the FIRST attachment (no ownership row yet).
		// An existing membership stays UpdateOnly above: an ordinary edit
		// must not resurrect an account the node operator deleted there.
		// A protocol the node API cannot mint (wireguard and friends)
		// still refuses below with instructions to create the client on
		// the node panel first.
		inbounds, ierr := s.RemoteInbounds(node)
		if ierr != nil {
			return fmt.Errorf("node %s: %v", node.Name, ierr)
		}
		remoteInbound := (*model.Inbound)(nil)
		for i := range inbounds {
			if inbounds[i].Id == r.RemoteInboundId {
				remoteInbound = &inbounds[i]
				break
			}
		}
		if remoteInbound == nil {
			return fmt.Errorf("node %s: inbound %d no longer exists; reopen this form to refresh the node's inbound list", node.Name, r.RemoteInboundId)
		}
		clients, cerr := s.RemoteClients(node, r.RemoteInboundId)
		if cerr != nil {
			return fmt.Errorf("node %s: %v", node.Name, cerr)
		}
		adopted := false
		for _, c := range clients {
			if !strings.EqualFold(strings.TrimSpace(c.Email), email) {
				continue
			}
			snapshot, _ := json.Marshal(remoteInbound)
			na := &model.NodeAccount{
				NodeId:          node.Id,
				RemoteInboundId: r.RemoteInboundId,
				Email:           c.Email,
				ClientId:        c.ID,
				SubId:           subId,
				TotalGB:         c.TotalGB,
				ExpiryTime:      c.ExpiryTime,
				InboundSnapshot: string(snapshot),
			}
			if _, serr := s.SaveNodeAccount(na); serr != nil {
				return serr
			}
			s.hubAccountForNode(c.Email, subId, c.TotalGB, c.ExpiryTime, c.Enable)
			// Adopting links the destination's client but must not leave
			// its counters at whatever they were (typically zero for a
			// client just created there by hand): raise them to the hub's
			// measured usage. The re-send carries the client's OWN current
			// limits, so nothing about the adopted account changes but the
			// counters. Best effort — the membership is linked either way,
			// and the periodic push (PushHubUsageToNodes) retries next poll.
			if seedUp > 0 || seedDown > 0 {
				if _, serr := s.RemoteCreateClient(node, NodeClientCreate{
					InboundId:  r.RemoteInboundId,
					Email:      c.Email,
					TotalGb:    c.TotalGB,
					ExpiryTime: c.ExpiryTime,
					Enable:     &c.Enable,
					UpdateOnly: true,
					UsedUp:     seedUp,
					UsedDown:   seedDown,
					UsedBytes:  seedUp + seedDown,
				}); serr != nil {
					logger.Warning("node", node.Name, "adopted client", c.Email, "usage seed:", serr)
				}
			}
			adopted = true
			break
		}
		if adopted {
			continue
		}
		// Not there yet: provision it (see the comment above), carrying
		// the hub's measured usage as the seed so the destination's
		// counters continue from where the customer left off instead of
		// restarting at zero.
		res, cerr := s.RemoteCreateClient(node, NodeClientCreate{
			InboundId:  r.RemoteInboundId,
			Email:      email,
			TotalGb:    totalGb,
			ExpiryTime: expiryTime,
			Enable:     &enable,
			Plan:       plan,
			UsedUp:     seedUp,
			UsedDown:   seedDown,
			UsedBytes:  seedUp + seedDown,
		})
		if cerr != nil {
			// A protocol the node API cannot mint (no mintable
			// credential) can only be attached when the destination
			// already has the account: say so plainly instead of
			// leaking the minting refusal.
			if strings.Contains(strings.ToLower(cerr.Error()), "cannot be provisioned over the node api") {
				return fmt.Errorf("node %s: inbound %d (%s) has no client %q, and this protocol cannot be created over the node connection; create the client on the node panel first, then tick this inbound to link it",
					node.Name, r.RemoteInboundId, remoteInbound.Protocol, email)
			}
			return fmt.Errorf("node %s: %v", node.Name, cerr)
		}
		if res == nil {
			return fmt.Errorf("node %s: the node answered without provisioning the account", node.Name)
		}
		snapshotInbound := res.Inbound
		if snapshotInbound.Id == 0 {
			snapshotInbound = *remoteInbound
		}
		snapshot, _ := json.Marshal(&snapshotInbound)
		na := &model.NodeAccount{
			NodeId:          node.Id,
			RemoteInboundId: r.RemoteInboundId,
			Email:           email,
			ClientId:        res.Client.ID,
			SubId:           subId,
			TotalGB:         totalGb,
			ExpiryTime:      expiryTime,
			InboundSnapshot: string(snapshot),
		}
		if _, serr := s.SaveNodeAccount(na); serr != nil {
			return serr
		}
		s.hubAccountForNode(email, subId, totalGb, expiryTime, enable)
		continue
	}

	removed := make(map[string]bool, len(current))
	// The nodes whose remote delete failed. Their ownership rows are KEPT on
	// purpose: the account is still live on the node with a still-valid
	// credential, and if the hub forgets it, the account drops out of the
	// subscription and can no longer be deleted, reset or purged from the hub.
	// That is an unbilled service and a permanently orphaned credential.
	var failedNodes []string
	for i := range current {
		na := &current[i]
		key := NodeRefKey(na.NodeId, na.RemoteInboundId)
		if want[key] || removed[key] {
			continue
		}
		removed[key] = true
		if node, gerr := s.Get(na.NodeId); gerr == nil {
			derr := s.RemoteDeleteClient(node, na.RemoteInboundId, na.Email)
			if derr != nil && !nodeInboundMissing(derr) {
				logNodeRemoteWarning(node, "client delete", derr)
				failedNodes = append(failedNodes, node.Name)
				continue
			}
			if derr != nil {
				// The inbound it was on is gone, so there is nothing left to
				// delete: the row is dropped below instead of holding every
				// future save hostage to an inbound that no longer exists.
				logger.Info("node", node.Name, "no longer has inbound", na.RemoteInboundId,
					"for", na.Email, "; the hub row goes without a remote delete")
			}
		}
		if derr := s.DelNodeAccount(na.Id); derr != nil {
			return derr
		}
	}
	if len(failedNodes) > 0 {
		return fmt.Errorf("could not remove the account from node(s) %s; the account is still active there",
			strings.Join(failedNodes, ", "))
	}
	return nil
}

// DeleteNodeMembershipsForEmail removes every remote account this hub owns for
// one client email, then forgets the rows. It returns the nodes whose remote
// delete failed; those rows are KEPT on purpose so a later retry can still name
// the account, rather than orphaning it on the node.
//
// One exception, and it is the whole reason this used to be unusable: an
// inbound that NO LONGER EXISTS on the node is not a failure. The old code
// treated "inbound not found" as a failed delete, kept the ownership row, and
// reported the node — so a client whose node inbound had been deleted could
// never be deleted from the hub either. The operator saw "Some inbounds still
// hold this client: NL, NL, NL" forever, with no account on any of those
// inbounds to delete. A row naming an inbound the node does not have describes
// an account that cannot exist there, so it is dropped.
func (s *NodeService) DeleteNodeMembershipsForEmail(email string) []string {
	email = strings.TrimSpace(email)
	if email == "" {
		return nil
	}
	accounts, err := s.ListNodeAccountsByEmail(email)
	if err != nil {
		return []string{"database: " + err.Error()}
	}
	var failed []string
	done := make(map[string]bool, len(accounts))
	for i := range accounts {
		na := &accounts[i]
		key := NodeRefKey(na.NodeId, na.RemoteInboundId)
		if done[key] {
			// A duplicate ownership row (possible only on a database written by an
			// older build): the remote account is already gone, just drop the row.
			if derr := s.DelNodeAccount(na.Id); derr != nil {
				failed = append(failed, "database")
			}
			continue
		}
		done[key] = true
		node, gerr := s.Get(na.NodeId)
		if gerr == nil {
			if derr := s.RemoteDeleteClient(node, na.RemoteInboundId, na.Email); derr != nil {
				// The inbound is gone from the node: there is nothing left to delete,
				// so this row is bookkeeping that outlived its subject.
				if !nodeInboundMissing(derr) {
					failed = append(failed, node.Name)
					continue
				}
				logger.Info("node", node.Name, "no longer has inbound", na.RemoteInboundId,
					"for", na.Email, "; dropping the ownership row it left behind")
			}
		}
		if derr := s.DelNodeAccount(na.Id); derr != nil {
			failed = append(failed, "database")
		}
	}
	return failed
}

// repairVanishedNodeInbound repairs ONE hub ownership row whose remote inbound
// the node no longer has, during a membership sync.
//
// The row itself says what inbound that WAS: its snapshot carries the port, the
// protocol and the tag the node last reported. Two cases, in the order they are
// checked:
//
//  1. The node still serves that exact port and protocol — the inbound was
//     RE-CREATED, which is what a node whose database was rebuilt, restored or
//     re-paired looks like on this side (its rows are numbered from 1 again, so
//     every stored id is stale at once). The account is re-provisioned there
//     and the row moves to the new id: the customer keeps the service and the
//     hub does not forget an account that is genuinely live.
//  2. Nothing on that port — the inbound is gone for good, so the account cannot
//     exist on the node either. The row is dropped, exactly what
//     DeleteNodeMembershipsForEmail already does for the same answer.
//
// A node whose inbound list cannot be read is NEITHER case: the error is
// returned so the sync fails loudly and the row is kept for a retry, rather than
// dropping an account that may well still be live behind an unreachable node.
func (s *NodeService) repairVanishedNodeInbound(na *model.NodeAccount, node *model.Node, totalGb, expiryTime int64, enable bool) error {
	inbounds, ierr := s.RemoteInbounds(node)
	if ierr != nil {
		return fmt.Errorf("node %s: inbound %d no longer exists, and its inbound list could not be read to repair the account (%v)",
			node.Name, na.RemoteInboundId, ierr)
	}

	var old model.Inbound
	port, protocol := 0, ""
	if err := json.Unmarshal([]byte(na.InboundSnapshot), &old); err == nil {
		port, protocol = old.Port, string(old.Protocol)
	}
	if port != 0 {
		for i := range inbounds {
			if inbounds[i].Port != port || string(inbounds[i].Protocol) != protocol || !inbounds[i].Enable {
				continue
			}
			// Adopt first: when the account already lives on the re-created
			// inbound, link the row to THAT client instead of minting a
			// second one beside it. Only a genuinely absent account is
			// restored by provisioning below — this remap restores a
			// membership that existed before the inbound vanished; it is
			// not the add-a-node path, which never creates.
			if clients, lerr := s.RemoteClients(node, inbounds[i].Id); lerr == nil {
				for _, c := range clients {
					if !strings.EqualFold(strings.TrimSpace(c.Email), na.Email) {
						continue
					}
					snapshot, _ := json.Marshal(inbounds[i])
					newId := inbounds[i].Id
					if uerr := database.GetDB().Model(&model.NodeAccount{}).Where("id = ?", na.Id).
						Updates(map[string]any{
							"remote_inbound_id": newId,
							"client_id":         c.ID,
							"inbound_snapshot":  string(snapshot),
							"total_gb":          totalGb,
							"expiry_time":       expiryTime,
						}).Error; uerr != nil {
						return uerr
					}
					logger.Info("node", node.Name, "re-created inbound", newId, "on port", port,
						"for", na.Email, "; the hub's ownership row adopted the client already there")
					s.hubAccountForNode(na.Email, na.SubId, totalGb, expiryTime, enable)
					return nil
				}
			}
			plan := accountPlan(model.Account{SubID: na.SubId})
			if acc, perr := s.resolveAccountPlan(na.Email); perr == nil {
				plan = accountPlan(acc)
			}
			res, cerr := s.RemoteCreateClient(node, NodeClientCreate{
				InboundId:  inbounds[i].Id,
				Email:      na.Email,
				TotalGb:    totalGb,
				ExpiryTime: expiryTime,
				Enable:     &enable,
				Plan:       plan,
			})
			if cerr != nil {
				return fmt.Errorf("node %s: %v", node.Name, cerr)
			}
			snapshot, _ := json.Marshal(res.Inbound)
			newId := inbounds[i].Id
			if res.Inbound.Id != 0 {
				newId = res.Inbound.Id
			}
			if uerr := database.GetDB().Model(&model.NodeAccount{}).Where("id = ?", na.Id).
				Updates(map[string]any{
					"remote_inbound_id": newId,
					"client_id":         res.Client.ID,
					"inbound_snapshot":  string(snapshot),
					"total_gb":          totalGb,
					"expiry_time":       expiryTime,
				}).Error; uerr != nil {
				return uerr
			}
			logger.Info("node", node.Name, "re-created inbound", newId, "on port", port,
				"for", na.Email, "; the hub's ownership row moved with it")
			s.hubAccountForNode(na.Email, na.SubId, totalGb, expiryTime, enable)
			return nil
		}
	}

	logger.Info("node", node.Name, "no longer has inbound", na.RemoteInboundId,
		"for", na.Email, "; dropping the ownership row it left behind")
	return s.DelNodeAccount(na.Id)
}

// nodeInboundMissing answers "did the node tell us that inbound does not exist".
//
// Both wordings are recognised because the node has grown two: the node API's
// own "inbound not found" for a deleted id, and the settings-path "the account
// is not in the inbound's stored settings" which is the same fact from the
// other side (the inbound exists, the account is not in it) — either way there
// is no remote object left to delete, and treating that as a failure is what
// made an un-deletable client.
//
// A node that still answers "no client <email> on inbound <id>" (an older build
// whose delete was not idempotent) reports the same fact: the account is absent,
// so there is nothing left to remove. Recognising it keeps the hub from
// resurrecting the stale ownership row on every retry.
func nodeInboundMissing(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "inbound not found") ||
		strings.Contains(msg, "is not in the inbound's stored settings") ||
		strings.Contains(msg, "no client")
}

// nodeClientAbsent answers "the inbound answered, but the account is not on
// it". It is the UpdateOnly refusal's wording (and its older siblings): the
// destination still has the inbound, so the repair/remap path must NOT run —
// recreating the account there would silently undo the node operator's own
// deletion. The caller refuses with instructions instead.
func nodeClientAbsent(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "is not in the inbound's stored settings") ||
		strings.Contains(msg, "no client")
}
