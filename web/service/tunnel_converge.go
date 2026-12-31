package service

// Pairing convergence: two panels, one tunnel, one authoritative spec.
//
// BackPack's rule for "I edited the Iran half" is that Iran is the source of
// truth and the kharej is brought into step. Here that happens on its own:
//
//   - the SERVER half publishes a revision-stamped spec over the live control
//     channel (frameControl) and answers the token-gated /tunnels/spec read;
//   - the CLIENT half pulls that spec on a 5s beat and on every Refresh, and
//     applies it only when the revision actually moved;
//   - a delete on either half tears down the other half too, so no stale row
//     and no stale listener survives a tunnel the operator removed.
//
// A content hash (tunnel.SpecRev) decides "changed": status/gauge writes move
// updated_at every 5s, so a timestamp would restart the peer's engine on
// every beat and flap a healthy link forever.

import (
	"encoding/json"
	"sync"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/logger"
	"github.com/mhsanaei/3x-ui/v2/util/common"
	"github.com/mhsanaei/3x-ui/v2/web/service/tunnel"
)

const tunnelSpecPath = "/panel/tunnelpeer/tunnels/spec"

var (
	convergeMu       sync.Mutex
	lastPushedRev    = map[int]string{}
	lastSpecPull     = map[int]time.Time{}
	lastPeerProbe    = map[int]time.Time{}
	cachedPeerBase   = map[int]string{}
	missedSpec       = map[int]int{}
)

// TunnelSpecForToken answers a peer's spec pull. Only a SERVER (listening)
// half is authoritative — a client asking another client for a spec would
// make the pair fight over whose settings win.
func (s *TunnelService) TunnelSpecForToken(token string) (*tunnel.TunnelSpec, error) {
	row, err := s.tunnelByToken(token)
	if err != nil {
		return nil, common.NewError("no tunnel with this token")
	}
	if row.Role != model.TunnelRoleServer {
		return nil, common.NewError("this panel's half is not the authoritative side")
	}
	spec := tunnel.SpecFromRow(row)
	return &spec, nil
}

// ApplySpec converges THIS panel's client half to the authoritative spec.
// Returns whether anything changed. Idempotent by revision, so Refresh and
// the 5s beat can both call it without restarting the engine.
func (s *TunnelService) ApplySpec(token string, spec tunnel.TunnelSpec) (bool, error) {
	if spec.Rev == "" || spec.Rev != tunnel.SpecRev(spec) {
		return false, common.NewError("the peer's tunnel spec has an invalid revision")
	}
	row, err := s.tunnelByToken(token)
	if err != nil || row == nil {
		return false, common.NewError("no local tunnel holds this token")
	}
	if row.Role == model.TunnelRoleServer {
		return false, nil // server halves are authoritative, never overwritten
	}
	if row.PeerSpecRev == spec.Rev {
		return false, nil
	}
	tr, err := mapBackpackTransport(spec.Transport)
	if err != nil {
		return false, err
	}
	if spec.Tuning == "" {
		spec.Tuning = "turbo"
	}
	switch spec.Tuning {
	case "balance", "turbo", "aggressive", "throughput":
	default:
		return false, common.NewError("the peer's tunnel spec names an unknown preset")
	}
	if spec.Port <= 0 || spec.Port > 65535 {
		return false, common.NewError("the peer's tunnel spec has an invalid port")
	}
	ports := model.ForwardedPortsSet(spec.Ports)
	addr := row.ServerAddr
	addr.Port = spec.Port
	if h := spec.Host; h != "" && h != "0.0.0.0" && h != "::" {
		addr.Host = h
	}
	addrJSON, err := json.Marshal(addr)
	if err != nil {
		return false, err
	}
	name := spec.Name
	if name == "" {
		name = row.Name
	}
	// Compare the WIRE, not the revision: the first pull after a boot has
	// an empty PeerSpecRev, and a name-only edit also moves the rev.
	// Restarting the engine on either of those drops the control link
	// for nothing — on a 5s beat that reads as "no ping, not connected".
	// Canonicalise the port maps so JSON whitespace/key order is not a
	// phantom "change" either.
	existingMaps, _ := row.ForwardedPortsJSON()
	wireChanged := row.Transport != tr || row.Tuning != spec.Tuning ||
		row.ServerAddr.Port != addr.Port || row.ServerAddr.Host != addr.Host ||
		model.ForwardedPortsSet(existingMaps) != ports || row.Enable != spec.Enable
	updates := map[string]any{
		"name":            name,
		"transport":       string(tr),
		"tuning":          spec.Tuning,
		"forwarded_ports": ports,
		"server_addr":     string(addrJSON),
		"enable":          spec.Enable,
		"peer_spec_rev":   spec.Rev,
		"updated_at":      time.Now().UnixMilli(),
	}
	if err := database.GetDB().Model(&model.TunnelPair{}).Where("id = ?", row.Id).Updates(updates).Error; err != nil {
		return false, err
	}
	row.Name, row.Transport, row.Tuning = name, tr, spec.Tuning
	row.ForwardedPorts, row.ServerAddr, row.Enable, row.PeerSpecRev = ports, addr, spec.Enable, spec.Rev
	if !wireChanged {
		// Already in step: stamp the revision and go on serving the live
		// link. No StopOne, no handshake gap, no ping loss.
		logger.Info("tunnel", row.Name, ": in step with peer spec", spec.Rev)
		return true, nil
	}
	// A changed WIRE needs a new engine. StopOne waits for every listener
	// to close before returning, so the restart cannot race a port the old
	// engine still held.
	tunnel.DefaultManager().StopOne(row.Id)
	if row.Enable {
		if err := startOne(row); err != nil {
			logger.Warning("tunnel", row.Name, ": restart after peer convergence failed:", err)
		}
	}
	logger.Info("tunnel", row.Name, ": converged to peer spec", spec.Rev)
	return true, nil
}

// ApplyPeerDelete removes THIS panel's half when the peer deleted the tunnel:
// no stale row, no stale listener, no stale inbound route reference.
func (s *TunnelService) ApplyPeerDelete(name, token string) error {
	row, err := s.tunnelByToken(token)
	if err != nil || row == nil {
		return nil // already gone: idempotent
	}
	_, err = s.deleteLocal(row.Id)
	return err
}

// publishSpec sends the server half's spec over the live control channel when
// its revision moved. The bh-* wire has no JSON control frames, so this is an
// instant path for native carriers only; client halves pull over HTTP below.
func publishSpec(t *model.TunnelPair) {
	spec := tunnel.SpecFromRow(t)
	convergeMu.Lock()
	last := lastPushedRev[t.Id]
	convergeMu.Unlock()
	if last == spec.Rev {
		return
	}
	if tunnel.DefaultManager().SendTunnelDelta(t.Id, tunnel.PortDelta{Spec: &spec}) {
		convergeMu.Lock()
		lastPushedRev[t.Id] = spec.Rev
		convergeMu.Unlock()
	}
}

// pullSpec is the client half's side: ask the authoritative panel for its
// spec and converge locally. Discovery is cached (its probe is a parallel
// sweep of candidate panel ports), and every call is rate-limited so a
// 5s beat cannot turn into a network sweep every 5s on a dead peer.
func (s *TunnelService) pullSpec(t *model.TunnelPair) {
	convergeMu.Lock()
	if time.Since(lastSpecPull[t.Id]) < 5*time.Second {
		convergeMu.Unlock()
		return
	}
	lastSpecPull[t.Id] = time.Now()
	base := cachedPeerBase[t.Id]
	convergeMu.Unlock()

	peer := s.resolveTunnelPeer(t)
	if peer == nil && base != "" {
		peer = &tunnelPeer{BaseUrl: base, Token: t.Token, Label: base}
	}
	if peer == nil {
		convergeMu.Lock()
		canProbe := time.Since(lastPeerProbe[t.Id]) > time.Minute
		if canProbe {
			lastPeerProbe[t.Id] = time.Now()
		}
		convergeMu.Unlock()
		if !canProbe {
			return
		}
		peer = s.discoverTunnelPeer(t)
		if peer != nil {
			convergeMu.Lock()
			cachedPeerBase[t.Id] = peer.BaseUrl
			convergeMu.Unlock()
		}
	}
	if peer == nil {
		return
	}
	var spec tunnel.TunnelSpec
	if err := tunnelPeerRoundTrip(peer, "GET", tunnelSpecPath, nil, &spec); err != nil {
		// "The peer no longer has a row with this token" means the other
		// operator deleted the tunnel. Three consecutive refusals (not one
		// transient 401 during a panel restart) tear down this half too.
		if isTunnelPeerCredentialRefused(err) {
			convergeMu.Lock()
			missedSpec[t.Id]++
			n := missedSpec[t.Id]
			convergeMu.Unlock()
			if n >= 3 {
				if _, derr := s.deleteLocal(t.Id); derr != nil {
					logger.Warning("tunnel", t.Name, ": removing the deleted peer's half failed:", derr)
				}
			}
		}
		return // peer down / not upgraded yet: converge on the next beat
	}
	convergeMu.Lock()
	delete(missedSpec, t.Id)
	convergeMu.Unlock()
	if _, err := s.ApplySpec(t.Token, spec); err != nil {
		logger.Warning("tunnel", t.Name, ": applying peer spec failed:", err)
	}
}

// pushPeerDelta is the HTTP fallback for a control-channel delta (native or
// bh-*): the /tunnels/ports route already carries name+token in its body,
// so a spec/delete rides along in the same authenticated envelope.
func (s *TunnelService) pushPeerDelta(t *model.TunnelPair, d tunnel.PortDelta) bool {
	peer := s.discoverTunnelPeer(t)
	if peer == nil {
		return false
	}
	body := map[string]any{
		"name":    t.Name,
		"token":   t.Token,
		"upserts": d.Upserts,
		"removes": d.Removes,
		"spec":    d.Spec,
		"delete":  d.Delete,
	}
	return tunnelPeerRoundTrip(peer, "POST", tunnelPeerPortsPath, body, nil) == nil
}

// ConvergePeers runs on a short beat (and on the Tunnels page's Refresh), so
// an edit on one panel shows on the other without the operator re-pasting a
// link. Each half only does its own job: servers publish, clients pull.
func (s *TunnelService) ConvergePeers() {
	db := database.GetDB()
	if db == nil {
		return
	}
	var rows []model.TunnelPair
	if err := db.Where("enable = ?", true).Find(&rows).Error; err != nil {
		return
	}
	for i := range rows {
		t := &rows[i]
		if t.Role == model.TunnelRoleServer {
			publishSpec(t)
		} else {
			s.pullSpec(t)
		}
	}
}
