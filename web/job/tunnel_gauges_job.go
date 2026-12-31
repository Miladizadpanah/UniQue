package job

// TunnelGaugesJob pushes the engine's live numbers onto the tunnel rows.
//
// BackPack's dashboard shows a tunnel's real ping next to its state, and the
// numbers have to move while the operator is looking at them. The engine
// keeps them as atomics on its handles (RTT from the control channel's
// ping/pong, traffic from the relay pipes); this job is the only writer of
// the row columns, on its own 5s beat, so the Tunnels page's 15s refresh
// always reads a fresh ping without a separate poll endpoint.
//
// Only changed values are written: a quiet tunnel costs no DB work at all.

import (
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/web/service"
	"github.com/mhsanaei/3x-ui/v2/web/service/tunnel"
)

// NewTunnelGaugesJob creates the job. The interval is set at registration
// time in web/web.go (@every 5s); this type carries no state.
func NewTunnelGaugesJob() *TunnelGaugesJob {
	return &TunnelGaugesJob{}
}

type TunnelGaugesJob struct{}

// Run is one beat: read the gauges of every enabled row and write the ones
// that moved. A stopped tunnel's gauges go back to zero so a card cannot
// keep showing the ping of a link that died.
func (j *TunnelGaugesJob) Run() {
	db := database.GetDB()
	if db == nil {
		return
	}
	var rows []model.TunnelPair
	if err := db.Where("enable = ?", true).Find(&rows).Error; err != nil {
		return
	}
	mgr := tunnel.DefaultManager()
	// The two halves converge on the same beat as the gauges: an edit on
	// the authoritative panel shows on the other within seconds, without
	// the operator re-pasting a link or restarting anything.
	(&service.TunnelService{}).ConvergePeers()
	for i := range rows {
		t := &rows[i]
		_, running := mgr.IsRunning(t.Id)
		rtt, conns := int64(0), 0
		up, down := int64(0), int64(0)
		if running {
			rtt = mgr.RTTMs(t.Id)
			conns = mgr.Connections(t.Id)
			up = mgr.BytesUp(t.Id)
			down = mgr.BytesDown(t.Id)
		}
		updates := map[string]any{}
		if t.RTTMs != rtt {
			updates["rtt_ms"] = rtt
		}
		if t.Connections != conns {
			updates["connections"] = conns
		}
		if t.BytesUp != up {
			updates["bytes_up"] = up
		}
		if t.BytesDown != down {
			updates["bytes_down"] = down
		}
		if len(updates) == 0 {
			continue
		}
		updates["updated_at"] = time.Now().UnixMilli()
		_ = db.Model(&model.TunnelPair{}).Where("id = ?", t.Id).Updates(updates).Error
	}
}
