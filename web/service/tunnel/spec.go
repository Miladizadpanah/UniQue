package tunnel

// The pairing convergence protocol.
//
// A tunnel is two rows on two panels that have to agree on the wire settings.
// BackPack's answer to "I edited Iran, what happens to Kharej?" is that the
// Iran (server) half is authoritative and re-applying the setup link brings
// the kharej into step. UniQue does the same automatically: the server half
// publishes a revision-stamped spec, the client half pulls it on a short beat
// and on Refresh, and only a CHANGED revision touches the local row.
//
// The spec rides the existing authenticated control channel (frameControl)
// when the native engine owns it, and the token-gated peer API otherwise
// (the bh-* wire has no room for JSON control frames). Both paths converge
// through the same ApplySpec logic on the destination panel.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"

	"github.com/mhsanaei/3x-ui/v2/database/model"
)

// TunnelSpec is the authoritative half's paired configuration. It deliberately
// carries NOTHING local to one panel: no id, no token, no bind addresses, no
// request state. Rev is a content hash so a pull is a no-op unless something
// actually changed (no engine restart, no status flapping, no DB writes).
type TunnelSpec struct {
	Rev       string                `json:"rev"`
	Name      string                `json:"name"`
	Transport string                `json:"transport"`
	Tuning    string                `json:"tuning"`
	Host      string                `json:"host"`
	Port      int                   `json:"port"`
	Ports     []model.TunnelPortMap `json:"ports"`
	Enable    bool                  `json:"enable"`
}

// PortDelta is the payload of a frameControl frame (and of the peer API's
// /tunnels/ports call): forwarded-port changes, an optional whole spec, or
// the "this tunnel was deleted" signal. Older fields keep their names so a
// 3.3 peer reads the port half of a newer delta unchanged.
type PortDelta struct {
	// Token identifies the tunnel on the RECEIVING panel. The two halves
	// have independent row IDs, so a delta keyed by the sender's id could
	// restart (or delete!) an unrelated tunnel on the peer. The manager
	// stamps it from the authenticated handle; HTTP deltas carry the same
	// value in their own envelope.
	Token   string                `json:"token,omitempty"`
	Upserts []model.TunnelPortMap `json:"upserts,omitempty"`
	Removes []model.TunnelPortMap `json:"removes,omitempty"`
	Spec    *TunnelSpec           `json:"spec,omitempty"`
	Delete  bool                  `json:"delete,omitempty"`
}

// SpecFromRow renders the SERVER half's authoritative spec. Host is the
// address the client dials, taken from the row's own control endpoint; on
// the client half that is ServerAddr.Host, on the server half it is its
// local/public endpoint. The receiver only ever applies Rev/Ports/wire
// settings, so Host is informational (shown on the review pane).
func SpecFromRow(t *model.TunnelPair) TunnelSpec {
	s := TunnelSpec{
		Name:      strings.TrimSpace(t.Name),
		Transport: string(t.Transport),
		Tuning:    strings.TrimSpace(t.Tuning),
		Host:      strings.TrimSpace(t.ServerAddr.Host),
		Port:      t.ServerAddr.Port,
		Enable:    t.Enable,
	}
	maps, _ := t.ForwardedPortsJSON()
	s.Ports = maps
	if s.Ports == nil {
		s.Ports = []model.TunnelPortMap{}
	}
	s.Rev = SpecRev(s)
	return s
}

// SpecRev is a stable hash of the paired settings. Status/gauge writes and
// updated_at are excluded on purpose: those move every 5s and would make a
// spec look "edited" forever, restarting the peer's engine on every beat.
func SpecRev(s TunnelSpec) string {
	b, _ := json.Marshal(struct {
		Name      string                `json:"name"`
		Transport string                `json:"transport"`
		Tuning    string                `json:"tuning"`
		Port      int                   `json:"port"`
		Ports     []model.TunnelPortMap `json:"ports"`
		Enable    bool                  `json:"enable"`
	}{s.Name, s.Transport, s.Tuning, s.Port, s.Ports, s.Enable})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}
