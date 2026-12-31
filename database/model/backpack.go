package model

// ---------------------------------------------------------------------------
// BackPack tunnel nodes (the Zefira model, replacing the native tunnel
// engine as the panel's Tunnels section in 3.3.6).
//
// A BackpackTunnel is a RECORD, not a running engine: the panel mints the
// shared token, stores the two ends (Iran ⇄ Kharej), the tunnel port, the
// forwarded ports in BackPack's own "iran:kharej" text form, the v2.0.0
// options (preset, traffic cap, restart schedule, backup hosts) and hands
// the operator a setup guide. The tunnel itself is run by the external
// BackPack binary (pinned v2.0.0) on both servers, exactly as Zefira does
// it — the panel never dials or listens for the data plane. Its only
// network act is the "Check now" probe of iran_ip:tunnel_port.
//
// The table is "backpack_tunnels", purely additive: the retired native
// engine's "tunnel_pairs" rows are left untouched in the database (an old
// binary rolled back keeps reading them), they are simply no longer
// started or shown.
// ---------------------------------------------------------------------------

// BackpackTunnel is one BackPack tunnel record, field-for-field the
// Zefira TunnelNode shape (snake_case there, camelCase here per this
// panel's JSON convention).
type BackpackTunnel struct {
	Id       int    `json:"id" form:"id" gorm:"primaryKey;autoIncrement"`
	Name     string `json:"name" form:"name" gorm:"not null;uniqueIndex;default:''"`
	Transport string `json:"transport" form:"transport" gorm:"default:'tcp'"`
	IranIp   string `json:"iranIp" form:"iranIp" gorm:"not null;default:''"`
	KharejIp string `json:"kharejIp" form:"kharejIp" gorm:"not null;default:''"`
	// TunnelPort is the BackPack control port on the Iran side.
	TunnelPort int `json:"tunnelPort" form:"tunnelPort" gorm:"default:0"`
	// ForwardedPorts is BackPack's own text form: "443:8000, 80:8080"
	// (iran:kharej pairs), never a JSON blob.
	ForwardedPorts string `json:"forwardedPorts" form:"forwardedPorts" gorm:"default:''"`
	UdpForward     bool   `json:"udpForward" form:"udpForward" gorm:"default:false"`
	// Token is the shared BackPack secret. It never rides a list/read
	// response (the service scrubs it); only create (token_once), the
	// reveal/regen answers and the guide download carry it — the same
	// disclosure shape Zefira uses.
	Token string `json:"-" form:"token" gorm:"type:text;default:''"`
	// Status is the last Check result: "unknown" | "online" | "offline".
	Status string `json:"status" gorm:"default:'unknown'"`
	// BackPack v2.0.0 options. Defaults match upstream's own defaults.
	Preset         string `json:"preset" form:"preset" gorm:"default:'turbo'"`
	TrafficLimitGb int    `json:"trafficLimitGb" form:"trafficLimitGb" gorm:"default:0"`
	RestartHours   int    `json:"restartHours" form:"restartHours" gorm:"default:0"`
	BackupHosts    string `json:"backupHosts" form:"backupHosts" gorm:"type:text;default:''"`
	// LastCheck is UnixMilli of the last probe (0 = never checked).
	LastCheck int64 `json:"lastCheck" gorm:"default:0"`
	CreatedAt int64 `json:"createdAt" gorm:"default:0"`
}

// TableName pins the table name.
func (BackpackTunnel) TableName() string { return "backpack_tunnels" }

// BackpackTransports is the exact transport list Zefira offers for a
// BackPack v2.0.0 node, in the form's order.
var BackpackTransports = []string{
	"tcp", "tcp-mux", "tcp-stealth", "tcp-pck", "udp", "kcp", "quic",
	"ws", "ws-mux", "wss", "wss-mux", "icmp", "ip-spoof", "sni", "gre",
}

// BackpackPresets are the live v2.0.0 presets. "conservative"/"custom"
// are accepted on stored rows only (retired upstream), never offered new.
var BackpackPresets = []string{"balance", "turbo", "aggressive", "throughput"}

// BackpackDirectCarriers are set up from the Iran server and carried by
// the setup link: Iran dials OUT, so no Iran inbound port is needed.
var BackpackDirectCarriers = map[string]bool{
	"xdi": true, "pck": true, "gre": true, "ip-spoof": true, "sni": true,
	"icmp": true,
}
