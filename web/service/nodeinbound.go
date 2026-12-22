package service

import (
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/logger"
	"github.com/mhsanaei/3x-ui/v2/util/common"
)

// NodeInboundView is one mirrored remote inbound as the hub renders it.
//
// Id is the HUB-side mirror row; RemoteInboundId is the id ON THE NODE and must
// never be used as a local inbound id.
type NodeInboundView struct {
	Id              int    `json:"id"`
	NodeId          int    `json:"nodeId"`
	NodeName        string `json:"nodeName"`
	RemoteInboundId int    `json:"remoteInboundId"`
	Remark          string `json:"remark"`
	Tag             string `json:"tag"`
	Protocol        string `json:"protocol"`
	Port            int    `json:"port"`
	Enable          bool   `json:"enable"`
	// OnlineCount is how many of the node's accounts on this inbound are inside
	// the online window. It is what the row's lamp shows — the same question the
	// local inbounds' lamp answers, asked of the ones that live on another panel.
	OnlineCount int   `json:"onlineCount"`
	LastSeen    int64 `json:"lastSeen"`
}

// SyncNodeInbounds mirrors one node's inbounds into node_inbounds.
//
// It is a reconciliation against the node's own answer, not a diff of memory:
// whatever the node lists is what the hub shows. An insert/update for every id
// returned, and a delete for every mirrored id it does not — which is the
// "deleted on the destination ⇒ removed on the source" half.
//
// Every inbound is mirrored, including the ones the federation API cannot
// provision (mtproxy, wireguard, …). Refusing to mirror those is what made an
// operator-built inbound on the destination invisible on the source.
//
// A node that cannot be reached is an error and leaves the mirror untouched: a
// failed read must never look like "the node has no inbounds" and wipe the
// list. An empty list from a REACHABLE node is a real answer and does clear the
// mirror.
//
// A node's own `enable` column is deliberately ignored: a disabled node is
// still a node whose inbounds the operator wants to see (dimmed), and hiding
// them made a temporarily disabled node look like it had been wiped.
func (s *NodeService) SyncNodeInbounds(n *model.Node) (int, error) {
	remote, err := s.RemoteInbounds(n)
	if err != nil {
		return 0, err
	}
	now := time.Now().UnixMilli()
	db := database.GetDB()

	seen := make(map[int]model.Inbound, len(remote))
	for i := range remote {
		seen[remote[i].Id] = remote[i]
	}

	if len(seen) == 0 {
		if err := db.Where("node_id = ?", n.Id).Delete(&model.NodeInbound{}).Error; err != nil {
			return 0, err
		}
		return 0, nil
	}

	ids := make([]int, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}

	var existing []model.NodeInbound
	if err := db.Where("node_id = ? AND remote_inbound_id IN ?", n.Id, ids).
		Find(&existing).Error; err != nil {
		return 0, err
	}
	byKey := make(map[int]*model.NodeInbound, len(existing))
	for i := range existing {
		byKey[existing[i].RemoteInboundId] = &existing[i]
	}

	for id, ib := range seen {
		row, ok := byKey[id]
		if !ok {
			if err := db.Create(&model.NodeInbound{
				NodeId:          n.Id,
				RemoteInboundId: id,
				Tag:             ib.Tag,
				Remark:          ib.Remark,
				Protocol:        string(ib.Protocol),
				Port:            ib.Port,
				Enable:          ib.Enable,
				LastSeen:        now,
			}).Error; err != nil {
				return 0, err
			}
			continue
		}
		changed := map[string]any{}
		if row.Tag != ib.Tag {
			changed["tag"] = ib.Tag
		}
		if row.Remark != ib.Remark {
			changed["remark"] = ib.Remark
		}
		if row.Protocol != string(ib.Protocol) {
			changed["protocol"] = string(ib.Protocol)
		}
		if row.Port != ib.Port {
			changed["port"] = ib.Port
		}
		if row.Enable != ib.Enable {
			changed["enable"] = ib.Enable
		}
		changed["last_seen"] = now
		if err := db.Model(&model.NodeInbound{}).Where("id = ?", row.Id).
			Updates(changed).Error; err != nil {
			return 0, err
		}
	}

	// Anything the node no longer reports is gone from it, so it is gone here.
	if err := db.Where("node_id = ? AND remote_inbound_id NOT IN ?", n.Id, ids).
		Delete(&model.NodeInbound{}).Error; err != nil {
		return 0, err
	}
	return len(seen), nil
}

// SyncAllNodeInbounds refreshes the mirror for every usable node, and reports
// how many answered. One unreachable node never stops the others: the mirror of
// a node that did not answer is left exactly as it was.
func (s *NodeService) SyncAllNodeInbounds() (synced int, failed int) {
	nodes, err := s.List()
	if err != nil {
		return 0, 0
	}
	for i := range nodes {
		n := &nodes[i]
		if !n.Enable || !n.PairingApproved || n.Token == "" {
			continue
		}
		if _, err := s.SyncNodeInbounds(n); err != nil {
			failed++
			logger.Warning("node inbound mirror:", n.Name, "failed:", err)
			continue
		}
		synced++
	}
	return synced, failed
}

// ListNodeInbounds returns the whole mirror, node name resolved and the live
// online count per inbound, which is what the Inbounds page renders.
func (s *NodeService) ListNodeInbounds() []NodeInboundView {
	db := database.GetDB()
	var rows []model.NodeInbound
	if err := db.Order("node_id asc, port asc").Find(&rows).Error; err != nil {
		return nil
	}
	if len(rows) == 0 {
		return []NodeInboundView{}
	}

	names := map[int]string{}
	var nodes []model.Node
	if err := db.Find(&nodes).Error; err == nil {
		for i := range nodes {
			names[nodes[i].Id] = nodes[i].Name
		}
	}

	type key struct{ nodeId, remoteId int }
	counts := map[key]int{}
	type rollup struct {
		NodeId          int `gorm:"column:node_id"`
		RemoteInboundId int `gorm:"column:remote_inbound_id"`
		OnlineCount     int `gorm:"column:n"`
	}
	cutoff := time.Now().Add(-nodeOnlineWindow)
	var rollups []rollup
	if err := db.Model(&model.NodeAccount{}).
		Select("node_id, remote_inbound_id, COUNT(*) as n").
		Where("last_online > ?", cutoff.UnixMilli()).
		Group("node_id, remote_inbound_id").
		Scan(&rollups).Error; err == nil {
		for _, r := range rollups {
			counts[key{r.NodeId, r.RemoteInboundId}] = r.OnlineCount
		}
	}

	out := make([]NodeInboundView, 0, len(rows))
	for i := range rows {
		r := &rows[i]
		out = append(out, NodeInboundView{
			Id:              r.Id,
			NodeId:          r.NodeId,
			NodeName:        names[r.NodeId],
			RemoteInboundId: r.RemoteInboundId,
			Remark:          r.Remark,
			Tag:             r.Tag,
			Protocol:        r.Protocol,
			Port:            r.Port,
			Enable:          r.Enable,
			OnlineCount:     counts[key{r.NodeId, r.RemoteInboundId}],
			LastSeen:        r.LastSeen,
		})
	}
	return out
}

// NodeInboundKey resolves (nodeId, remoteInboundId) to whether that remote
// inbound is enabled, so a membership pill can be dimmed when the destination
// inbound itself is switched off. A miss means the mirror has not synced it yet
// and the caller should treat it as enabled rather than hiding the row.
func NodeInboundEnabled(nodeId, remoteInboundId int) (enable bool, known bool) {
	var row model.NodeInbound
	err := database.GetDB().
		Where("node_id = ? AND remote_inbound_id = ?", nodeId, remoteInboundId).
		First(&row).Error
	if err != nil {
		return true, false
	}
	return row.Enable, true
}

// SyncNodeInboundsManual is the handler-side wrapper, kept separate so the job
// and the HTTP action share one implementation and one error surface.
func (s *NodeService) SyncNodeInboundsManual(nodeId int) (int, error) {
	n, err := s.Get(nodeId)
	if err != nil {
		return 0, err
	}
	if n == nil {
		return 0, common.NewError("node ", nodeId, " not found")
	}
	return s.SyncNodeInbounds(n)
}
