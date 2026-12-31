package model

import (
	"database/sql/driver"
	"encoding/json"
	"strconv"
)

// WebhookDelivery is one webhook POST attempt: what was sent, where it went,
// and whether the receiving endpoint accepted it. The outbox table is bounded
// (the retention pruner keeps the most recent N per URL); a failed delivery
// that the operator has not retried yet still shows up in the log so they can
// see WHY their client did not get the notification.
type WebhookDelivery struct {
	Id        int    `json:"id" gorm:"primaryKey;autoIncrement"`
	Url       string `json:"url" gorm:"index"`
	EventType string `json:"eventType" gorm:"index"`
	Source    string `json:"source"`
	// Status is "ok" when the receiving endpoint answered <400, or the
	// receiver's own error string otherwise. A retry of the same event gets
	// a fresh row (the table is an append-only log, not a queue), so the
	// operator's view is "N attempts, the last one said M".
	Status       string `json:"status" gorm:"type:text;default:''"`
	ResponseCode int    `json:"responseCode" gorm:"default:0"`
	// At is the UnixMilli of the attempt itself.
	At int64 `json:"at" gorm:"index"`
}

// TableName pins the table name: "webhook_deliveries".
func (WebhookDelivery) TableName() string { return "webhook_deliveries" }

// WebhookDeliveryRetention is how many delivery attempts per URL the
// retention pruner keeps. 500 attempts covers roughly two weeks of 30s
// cadence (500 * 30s = 4.17h); a longer window costs nothing until the
// operator actually runs hundreds of webhook URLs, which is not the case
// yet. The pruner drops the oldest rows beyond the cap per URL.
const WebhookDeliveryRetention = 500

// UserSession is one active session the panel is aware of: who logged in,
// where they logged in from, when, and whether they have been revoked. The
// panel's session store is a cookie (gin-contrib/sessions), which it cannot
// enumerate server-side, so the active-sessions surface is a SHADOW LOG:
// the login path records each session here, and the revoke path marks the
// row revoked. The next request from a revoked session loads its user row,
// sees the flag, and logs out. The log is bounded (the retention pruner
// keeps the most recent N per user, and prunes revoked rows older than the
// max session age).
type UserSession struct {
	Id     int `json:"id" gorm:"primaryKey;autoIncrement"`
	UserId int `json:"userId" gorm:"index"`
	// Fingerprint is the session's identifying token: a random 32-hex value
	// minted at login and stored in the session cookie's session store
	// (a separate key from the user id), so a session the operator revokes
	// cannot be identified by the cookie alone (which every request from
	// the same browser carries).
	Fingerprint string `json:"fingerprint" gorm:"uniqueIndex"`
	Ip          string `json:"ip" gorm:"index"`
	UserAgent   string `json:"userAgent" gorm:"type:text;default:''"`
	// CreatedAt/RevokedAt are UnixMilli; 0 means never revoked.
	CreatedAt int64 `json:"createdAt" gorm:"default:0"`
	RevokedAt int64 `json:"revokedAt" gorm:"default:0"`
}

// TableName pins the table name: "user_sessions".
func (UserSession) TableName() string { return "user_sessions" }

// ApiToken is one scoped API credential the panel's operator mints: a
// random 64-hex secret, a scope bitmask (which classes of the node API the
// holder may use), and an optional expiry. The shared nodeApiToken (the
// settings-table value the status endpoint has always read) remains the
// "full access" credential; an ApiToken row is the granular version, the
// same shape as the admin's own permission bitmask, so the operator can
// hand a hub a READ-ONLY token for monitoring and a separate token that
// may also provision, without the read-only holder being able to write.
//
// The gate (web/controller/node_api.go) accepts EITHER credential: the
// shared node token (full access, the legacy path) or one of the panel's
// own scoped tokens (the scope restricts the routes it may open). The two
// paths coexist, and a panel that has never minted a scoped token behaves
// exactly as before — the shared token is the only answer, and it is still
// the default.
type ApiToken struct {
	Id     int    `json:"id" gorm:"primaryKey;autoIncrement"`
	Name   string `json:"name" gorm:"not null;default:''"`      // the operator's label, e.g. "hub-nl-1"
	Secret string `json:"secret" gorm:"uniqueIndex"` // 64 hex chars, the credential
	// Scope is the capability bitmask, the same reading as model.Permission's
	// position: a scope of 0 is "no scoped routes at all" (the token still
	// answers the shared-token path it rides on, so 0 is "read-only on the
	// shared token's own read routes", not "no access").
	Scope     int64  `json:"scope" gorm:"default:0"`
	ExpiresAt int64  `json:"expiresAt" gorm:"default:0"` // UnixMilli, 0 = no expiry
	Remark    string `json:"remark" gorm:"default:''"`
	CreatedAt int64  `json:"createdAt" gorm:"default:0"`
}

// TableName pins the table name: "api_tokens".
func (ApiToken) TableName() string { return "api_tokens" }

// The scope bits, the same class as model.Permission (a capability bitmask
// read on every request by the gate). Appended, never inserted: the values
// are positional, so inserting a bit would shift every scope already stored
// in the database by one.
const (
	// ScopeNodeRead opens the node API's read routes: /inbounds, /clients,
	// /pairing/status, /mtls/ca. The hub's "show me what this node serves"
	// case, no write capability.
	ScopeNodeRead int64 = 1 << iota
	// ScopeNodeWrite opens the node API's write routes: /inbounds (create),
	// /clients, /delClient, /purge, the mTLS sign route, and the pairing
	// request. The "hub provisions accounts on this node" case.
	ScopeNodeWrite
	// ScopeHeartbeat opens the node API's telemetry route: /heartbeat, the
	// push side of the hub<->node 30s beat. A token that only carries this
	// bit is the "this panel reports its gauges" credential — no read, no
	// write, just the telemetry channel.
	ScopeHeartbeat
)

// AllApiTokenScopes is the canonical list, in the order the UI renders it.
var AllApiTokenScopes = []struct {
	Bit  int64
	Slug string
}{
	{ScopeNodeRead, "nodeRead"},
	{ScopeNodeWrite, "nodeWrite"},
	{ScopeHeartbeat, "heartbeat"},
}

// NodeMetrics is one sampled gauge reading the hub records against a node's row
// when it learns the gauges: push beats, pull polls, and its own local
// heartbeat. The table is purely additive — an old binary ignores it — and the
// retention policy (drop readings older than the retention window) keeps it
// bounded: a 30s beat pruned at 24h is 288 rows per node, a 60s poll at 24h
// is 144; both are trivial next to the inbounds table they summarize.
type NodeMetrics struct {
	Id      int     `json:"id" gorm:"primaryKey;autoIncrement"`
	NodeId  int     `json:"nodeId" gorm:"index"`
	Source  string  `json:"source" gorm:"index"` // "heartbeat" | "poll" | "local"
	CpuPct  float64 `json:"cpuPct"`
	MemPct  float64 `json:"memPct"`
	NetUp   uint64  `json:"netUp"`
	NetDown uint64  `json:"netDown"`
	Ts      int64   `json:"ts" gorm:"index"` // UnixMilli
}

// TableName pins the table name: "node_metrics".
func (NodeMetrics) TableName() string { return "node_metrics" }

// TunnelHealthEvent is one health transition of a tunnel row: the moment a
// tunnel moved between states (up -> stalled, stalled -> up, ...) or failed
// a link-test, the watchdog records a row here. The table is a bounded log
// (pruned to the most recent N per tunnel by the retention job), not a
// history table — it answers "when did this tunnel last stall, and what did
// the engine say" rather than "show me every transition since January".
//
// The event's State is the NEW state (the one the row now carries); the
// detail field is the engine's own reason (the LastError the watchdog copied
// into the row on the transition, or a link-test latency measurement). An
// empty detail means "no reason recorded" (a clean up, say), which the UI
// renders as just the state flip.
type TunnelHealthEvent struct {
	Id       int `json:"id" gorm:"primaryKey;autoIncrement"`
	TunnelId int `json:"tunnelId" gorm:"index"`
	// State is the NEW state the tunnel row carries after the event.
	State string `json:"state"`
	// Detail is the engine's reason for the transition: the LastError text on
	// a failure, a latency measurement on a link-test, or "" on a clean flip.
	Detail string `json:"detail" gorm:"type:text;default:''"`
	// Ts is the UnixMilli of the transition itself.
	Ts int64 `json:"ts" gorm:"index"`
}

// TableName pins the table name: "tunnel_health_events".
func (TunnelHealthEvent) TableName() string { return "tunnel_health_events" }

// TunnelHealthRetention is how many health events per tunnel the retention
// job keeps. 200 events covers a full week of 30s watchdog beats (7 * 24 *
// 120 = 20,160 beats, but the retention is PER TUNNEL, so a 200-row cap means
// a 200-row window, roughly 16h of stalls at the 30s cadence). A shorter
// cap still covers the operator's "what just happened" question; a longer cap
// costs nothing until the operator actually runs hundreds of tunnels, which
// is not the case yet.
const TunnelHealthRetention = 200

// ---------------------------------------------------------------------------
// Native tunnel engine (BackPack-style): a panel-owned point-to-point tunnel
// between two panel instances. The server ROLE listens on a port and exposes
// forwarded ports to the local network; the client ROLE dials the server and
// carries local port traffic through it. Both roles run on panels, so the
// whole thing is managed from this panel's own UI — no external binary.
//
// Named TunnelPair (not Tunnel) because this table stores the NEW native
// point-to-point engine; the panel already has a TunnelMesh type (the
// hub/spoke Xray mesh) on the "tunnels" table. The pair's table is
// "tunnel_pairs" so the two never collide.
//
// The transports are stdlib-only (TCP, optional TLS, WebSocket, UDP) so they
// build on every platform the panel does. The heavier carriers KCP/QUIC/Noise/
// ICMP live behind build tags or as follow-up phases; a plain encrypted
// tunnel already covers the "Iran ⇄ abroad" reverse case, which is the point.
// ---------------------------------------------------------------------------

// TunnelRole is which end of a tunnel this panel plays. The operator picks it
// per tunnel: "server" is the side that listens (the Iran box, where the port
// must be reachable), "client" is the side that dials (the abroad box).
//
// The role is DERIVED from Direction (see RoleFor) and kept as a stored field
// only so a row read by an older binary still describes itself. New code reads
// Direction, which is what the operator actually chooses: Reverse (Iran
// listens, abroad dials) or Direct (Iran dials, abroad listens).
type TunnelRole string

const (
	TunnelRoleServer TunnelRole = "server"
	TunnelRoleClient TunnelRole = "client"
)

// TunnelDirection is the operator's choice of which way the tunnel is built,
// and it is the one that decides who listens and who dials:
//
//	Reverse — the IRAN panel listens and the ABROAD panel dials in. The classic
//	          "expose an Iranian port through an abroad box" case.
//	Direct  — the IRAN panel dials out and the ABROAD panel listens. Used when
//	          the Iranian side has no reachable inbound port.
//
// The two are not symmetric in one respect: on an Iranian panel Direct never
// needs an inbound port, which is what makes it survive a filtering path.
type TunnelDirection string

const (
	// TunnelDirectionReverse: this panel listens if it is the Iran side.
	TunnelDirectionReverse TunnelDirection = "reverse"
	// TunnelDirectionDirect: this panel dials if it is the Iran side.
	TunnelDirectionDirect TunnelDirection = "direct"
)

// RoleFor derives the wire role from a direction: the Iran side listens on a
// Reverse tunnel and dials on a Direct one; the peer does the opposite. On
// this panel "this side" is always the operator's own box, so the answer is:
// reverse → server (listen), direct → client (dial).
func RoleFor(d TunnelDirection) TunnelRole {
	if d == TunnelDirectionDirect {
		return TunnelRoleClient
	}
	return TunnelRoleServer
}

// TunnelStatus is the live state the engine reports to the dashboard.
type TunnelStatus string

const (
	TunnelUp    TunnelStatus = "up"
	TunnelDown  TunnelStatus = "down"
	TunnelStall TunnelStatus = "stalled"
	TunnelError TunnelStatus = "error"
)

// TunnelTransport names the wire carrier. Every one is available; the UI
// shows which are appropriate for the route (link-test recommends one).
type TunnelTransport string

const (
	TunnelTransportTCP     TunnelTransport = "tcp"
	TunnelTransportTCPTLS  TunnelTransport = "tcp-tls" // TLS 1.3 over TCP
	TunnelTransportStealth TunnelTransport = "stealth" // TCP under Noise NNpsk0 (BackPack)
	TunnelTransportTCPMux  TunnelTransport = "tcpmux"  // smux over TCP (BackPack)
	TunnelTransportWS      TunnelTransport = "ws"
	TunnelTransportWSS     TunnelTransport = "wss"     // TLS 1.3 over WebSocket
	TunnelTransportWSMux   TunnelTransport = "wsmux"   // smux over WebSocket (BackPack)
	TunnelTransportWSSMux  TunnelTransport = "wssmux"  // smux over WSS (BackPack)
	TunnelTransportKCP     TunnelTransport = "kcp"     // KCP ARQ+FEC over UDP (BackPack)
	TunnelTransportQUIC    TunnelTransport = "quic"    // QUIC TLS 1.3 streams over UDP (BackPack)
	TunnelTransportUDP     TunnelTransport = "udp"     // forwarded-port mode, not a carrier

	// Backhaul-wire transports (Musixal/Backhaul protocol): a control
	// connection plus a pool of data connections, addressed by the
	// length-prefixed binary framing the Backhaul binary speaks. The
	// "bh-" prefix keeps them distinct from the native carriers above:
	// they run the pool/control engine (web/service/tunnel/backhaul.go),
	// not the frame pump, and they interoperate with a stock Backhaul
	// binary whose token is this row's token. bh-tcp and bh-ws are
	// byte-compatible with upstream Backhaul; the mux variants follow
	// the same token handshake and stream layout.
	TunnelTransportBHTCP     TunnelTransport = "bh-tcp"
	TunnelTransportBHWS      TunnelTransport = "bh-ws"
	TunnelTransportBHWSS     TunnelTransport = "bh-wss"     // TLS over bh-ws
	TunnelTransportBHTCPMux  TunnelTransport = "bh-tcpmux"  // smux over the bh-tcp physical conn
	TunnelTransportBHWSMux   TunnelTransport = "bh-wsmux"   // smux over the bh-ws physical conn
	TunnelTransportBHWSSMux  TunnelTransport = "bh-wssmux"  // smux over bh-wss
)

// IsBackhaulTransport reports whether t runs on the Backhaul control/pool
// wire protocol instead of the native frame pump.
func IsBackhaulTransport(t TunnelTransport) bool {
	switch t {
	case TunnelTransportBHTCP, TunnelTransportBHWS, TunnelTransportBHWSS,
		TunnelTransportBHTCPMux, TunnelTransportBHWSMux, TunnelTransportBHWSSMux:
		return true
	}
	return false
}

// TunnelAddr is one endpoint of the tunnel: the server's listen host:port or
// the client's dial target. A tunnel may list several (failover).
type TunnelAddr struct {
	Host string `json:"host" form:"host"`
	Port int    `json:"port" form:"port"`
}

// String renders host:port (IPv6 bracketed).
func (a TunnelAddr) String() string {
	if a.Port <= 0 {
		return a.Host
	}
	if a.Host != "" && (a.Host[0] == '[' || containsColon(a.Host)) {
		return "[" + a.Host + "]:" + strconv.Itoa(a.Port)
	}
	if a.Host == "" {
		return ":" + strconv.Itoa(a.Port)
	}
	return a.Host + ":" + strconv.Itoa(a.Port)
}

// Value implements driver.Valuer so GORM can persist a TunnelAddr column as a
// JSON string. Without this, a plain struct field fails at the DB layer with
// "unsupported type model.TunnelAddr, a struct" the moment a row is created.
func (a TunnelAddr) Value() (driver.Value, error) {
	return json.Marshal(a)
}

// Scan implements sql.Scanner: the inverse of Value, so a stored JSON string
// rehydrates into the struct. A blank/absent value leaves the zero TunnelAddr,
// which the service layer treats as "no address set".
func (a *TunnelAddr) Scan(v any) error {
	if v == nil {
		*a = TunnelAddr{}
		return nil
	}
	var raw []byte
	switch t := v.(type) {
	case []byte:
		raw = t
	case string:
		raw = []byte(t)
	default:
		// A value we don't know how to parse is left empty rather than
		// failing the whole row: a bad cell is a no-address, not a crash.
		*a = TunnelAddr{}
		return nil
	}
	if len(raw) == 0 || string(raw) == "null" {
		*a = TunnelAddr{}
		return nil
	}
	return json.Unmarshal(raw, a)
}

func containsColon(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] == ':' {
			return true
		}
	}
	return false
}

// TunnelPortMap is one forwarded port: the server (or local, on the client)
// listens on Local and connects to Backend over the tunnel. UDP forwarding is
// a separate per-map flag so a tunnel can carry TCP-only services.
type TunnelPortMap struct {
	Local   int    `json:"local" form:"local"`
	Backend string `json:"backend" form:"backend"` // host:port behind the tunnel
	UDP     bool   `json:"udp" form:"udp"`
}

// String renders "443" or "443=127.0.0.1:2096" or "443/udp=...".
func (p TunnelPortMap) String() string {
	s := strconv.Itoa(p.Local)
	if p.Backend != "" {
		s += "=" + p.Backend
	}
	if p.UDP {
		s += "/udp"
	}
	return s
}

// TunnelPair is one panel-managed point-to-point tunnel.
type TunnelPair struct {
	Id int `json:"id" form:"id" gorm:"primaryKey;autoIncrement"`
	// Name is the operator label, e.g. "nl-1 reverse". Unique per panel.
	Name   string `json:"name" form:"name" gorm:"not null;uniqueIndex;default:''"`
	Remark string `json:"remark" form:"remark" gorm:"default:''"`

	// Direction is the operator's choice and the source of truth: Reverse (this
	// panel listens, the peer dials in) or Direct (this panel dials out, the
	// peer listens). Role is derived from it — see RoleFor — and is persisted
	// only for older binaries reading the same row.
	// type:text is pinned on purpose: Direction is a named string type, and
	// without it GORM's SQLite migrator treats the column type as changed and
	// REBUILDS the table (copy out, drop, recreate) — which is how an upgrade
	// silently lost tunnel rows on a live panel. Pinning the column type keeps
	// AutoMigrate to an ADD COLUMN at worst, never a rebuild.
	Direction TunnelDirection `json:"direction" form:"direction" gorm:"type:text;default:'reverse'"`
	// Role is which end THIS panel plays on the wire. It is kept in sync with
	// Direction on every save (Direction is what a caller should set); a row
	// from an older binary arrives with only Role filled, which the service
	// normalises back into Direction via Normalize.
	Role TunnelRole `json:"role" form:"role" gorm:"default:'client'"`
	// Transport is the active wire carrier.
	Transport TunnelTransport `json:"transport" form:"transport" gorm:"default:'tcp'"`
	// ServerAddr is where the server ROLE listens (or, on a client row, where
	// to dial). Port: the tunnel's own control port.
	ServerAddr TunnelAddr `json:"serverAddr" form:"serverAddr" gorm:"type:json"`
	// LocalAddr is this panel's own control endpoint (the source address):
	// the address the peer dials when this half is the listener, and what
	// the approval request carries as the requester's source. ServerAddr
	// stays the peer/destination endpoint (what this half dials when it is
	// the client). Keeping the two explicit lets the operator enter
	// ans.uniqueme.ir or an IP for each end instead of overloading one
	// field; a zero LocalAddr means "this panel's wildcard/legacy" and the
	// engine falls back to ServerAddr's host for the bind.
	LocalAddr TunnelAddr `json:"localAddr" form:"localAddr" gorm:"type:json"`
	// ForwardedPorts is the JSON array of TunnelPortMap rows this tunnel
	// exposes/uses.
	ForwardedPorts string `json:"forwardedPorts" form:"forwardedPorts" gorm:"default:'[]'"`

	// Token is the shared pre-shared key, 64 hex chars, that both ends must
	// hold for the handshake to complete. The server ROLE's operator mints it
	// and hands it to the client ROLE's operator (or both panels are in the
	// same operator's hands, which is the normal case).
	Token string `json:"token" form:"token" gorm:"default:''"`
	// TLSFingerprint is the SNI/ALPN the client presents on -tls carriers;
	// blank = none. A real site name (e.g. "www.microsoft.com") on a
	// CDN-fronted WSS tunnel is what makes the traffic look like ordinary
	// HTTPS browsing.
	TLSFingerprint string `json:"tlsFingerprint" form:"tlsFingerprint" gorm:"default:''"`
	// Tuning: BackPack's presets — "balance" | "turbo" | "aggressive" |
	// "throughput" — socket buffers, relay batch sizes and the KCP/smux
	// windows. The preset travels in the setup link so both ends derive
	// the same wire settings.
	Tuning string `json:"tuning" form:"tuning" gorm:"default:'turbo'"`

	// ProxyProtoV2 stamps the tunnel's PROXY-protocol v2 header on accepted
	// connections so a service behind the tunnel (xray, sshd...) sees the
	// real client address instead of the tunnel's own.
	ProxyProtoV2 bool `json:"proxyProtoV2" form:"proxyProtoV2" gorm:"default:false"`

	Enable bool `json:"enable" form:"enable" gorm:"default:true"`
	// PeerSpecRev is the last authoritative spec revision this half applied
	// (tunnel.SpecRev). The server half publishes a revision-stamped spec;
	// a client half pulls it and only writes when the revision moved, so
	// "edit on Iran" converges on Kharej without restarting the engine on
	// every refresh. Local to one row, never carried in a setup link.
	PeerSpecRev string `json:"peerSpecRev" gorm:"default:''"`
	// Status is the engine's last report. The row's LastError carries the
	// reason when Status is error.
	Status    TunnelStatus `json:"status" gorm:"default:'down'"`
	LastError string       `json:"lastError" gorm:"type:text;default:''"`
	// Connections is the current open-connection count the engine reports.
	Connections int `json:"connections" gorm:"default:0"`
	// The engine's live gauges, pushed into the row by the watchdog job:
	// how long the tunnel has stayed in its current up state, and the last
	// byte rates, so the dashboard shows "up 2h · 12 MB/s" without a poll.
	UpSince   int64 `json:"upSince" gorm:"default:0"`
	BytesUp   int64 `json:"bytesUp" gorm:"default:0"`
	BytesDown int64 `json:"bytesDown" gorm:"default:0"`
	// RTTMs is the real round trip measured on the tunnel's control channel
	// (BackPack's "real ping"): a ping/pong frame on the native wire, the
	// SG_RTT echo on the BackHaul wire. Zero means "no measurement yet".
	RTTMs int64 `json:"rttMs" gorm:"default:0"`
	// CreatedAt/UpdatedAt in UnixMilli, the panel's own convention.
	CreatedAt int64 `json:"createdAt" gorm:"default:0"`
	UpdatedAt int64 `json:"updatedAt" gorm:"default:0"`

	// PeerRequestId is the id of the tunnel request this panel sent to the
	// peer panel for approval (0 = none sent). PeerRequestState is where
	// that request stands: "pending" (waiting for the peer's operator),
	// "approved", "denied" or "unreachable" (the peer panel could not be
	// asked at all). The dashboard shows it next to the row so the operator
	// sees WHY a tunnel is not up yet instead of guessing.
	PeerRequestId    int    `json:"peerRequestId" form:"peerRequestId" gorm:"default:0"`
	PeerRequestState string `json:"peerRequestState" form:"peerRequestState" gorm:"default:''"`

	// PeerApiUrl / PeerApiToken are the OTHER panel's node-API endpoint and
	// credential, held by the tunnel itself.
	//
	// A tunnel is not a node: the two features answer different questions
	// (a node is a fleet member the hub provisions onto; a tunnel is a bare
	// point-to-point link between two panels that may share nothing else).
	// Deriving the peer from the node registry meant a tunnel could not be
	// created at all between two panels that had never been paired as
	// nodes — the request came back "no-peer-node" and nothing was ever sent,
	// which is exactly the empty approval inbox an operator saw after saving
	// a tunnel. These two columns make the handshake self-contained: the
	// operator (or the wizard, from the address they typed) fills them in and
	// the request goes straight to that panel's tunnel API.
	//
	// Stored in the clear like Node.Token: the panel needs the plaintext to
	// authenticate its calls, and both live in the same database file.
	PeerApiUrl   string `json:"peerApiUrl" form:"peerApiUrl" gorm:"type:text;default:''"`
	PeerApiToken string `json:"peerApiToken" form:"peerApiToken" gorm:"type:text;default:''"`
}

// TableName pins the table name: "tunnel_pairs", distinct from the legacy
// hub/spoke mesh's "tunnels" table.
func (TunnelPair) TableName() string { return "tunnel_pairs" }

// Normalize settles Direction and Role against each other so the row always
// describes one coherent tunnel, whichever field the caller filled in:
//
//   - a caller that set Direction (the current UI) gets Role derived from it;
//   - a row written by an older binary carries only Role, and Direction is
//     recovered from it (client ⇒ direct, server ⇒ reverse) so an upgraded
//     panel does not silently reinterpret an existing tunnel;
//   - an unknown/blank pair falls back to Reverse, the historical default
//     (the Iran box listening), which is what every pre-Direction row meant.
func (t *TunnelPair) Normalize() {
	// Direction decides what the tunnel MEANS; Role decides which half THIS
	// row is. They are not the same question, and conflating them broke every
	// reverse tunnel: RoleFor(reverse) is always "server", so both ends of a
	// reverse pair resolved to server, neither dialed, and the tunnel sat at
	// "up" with 0 bytes forever.
	//
	// A row that already carries a role keeps it — one side of a pair is the
	// listener and the other is the dialer regardless of direction. Only an
	// unset role falls back to the direction's default, which is what keeps
	// rows written by older binaries working.
	if t.Role == TunnelRoleClient || t.Role == TunnelRoleServer {
		switch t.Direction {
		case TunnelDirectionDirect, TunnelDirectionReverse:
			return
		}
		switch t.Role {
		case TunnelRoleClient:
			t.Direction = TunnelDirectionDirect
		case TunnelRoleServer:
			t.Direction = TunnelDirectionReverse
		}
		return
	}
	switch t.Direction {
	case TunnelDirectionDirect, TunnelDirectionReverse:
		t.Role = RoleFor(t.Direction)
		return
	}
	// Direction unset: recover it from the legacy Role field.
	switch t.Role {
	case TunnelRoleClient:
		t.Direction = TunnelDirectionDirect
	case TunnelRoleServer:
		t.Direction = TunnelDirectionReverse
	default:
		t.Direction = TunnelDirectionReverse
	}
	t.Role = RoleFor(t.Direction)
}

// TunnelRequest is an INCOMING tunnel request on this panel: the peer panel
// asked to open a tunnel to us, and this panel's operator has to approve it
// before the tunnel comes up.
//
// The request carries the shared tunnel token so that approving it can
// create the server-role half on this panel without the operator retyping
// the secret. The token is never returned by the read routes (json:"-") — the
// list only needs the metadata.
type TunnelRequest struct {
	Id int `json:"id" form:"id" gorm:"primaryKey;autoIncrement"`

	// Requester is who asked: the hub panel's name, so two hubs can ask for
	// tunnels on the same panel without colliding.
	Requester string `json:"requester" form:"requester"`
	// RequesterUrl is that hub's base url, for the operator's context.
	RequesterUrl string `json:"requesterUrl" form:"requesterUrl"`

	// Name is the tunnel label the requester wants on this side.
	Name string `json:"name" form:"name"`
	// Token is the shared pre-shared key for the tunnel (64 hex chars).
	// It MUST bind from the request body (the requester carries it so an
	// approval can build the destination's half without retyping the
	// secret) and MUST NOT ride the responses: every read path scrubs it
	// with ScrubToken before answering, so the secret never leaves the
	// panel that already knows it.
	Token string `json:"token" form:"token"`
	// PeerHost/PeerPort is where the requester's client dials THIS panel:
	// the port this panel's server-role half has to listen on.
	PeerHost string `json:"peerHost" form:"peerHost"`
	PeerPort int    `json:"peerPort" form:"peerPort"`

	// Transport/Tuning/ForwardedPorts are the tunnel's own settings, copied
	// from the requester so the two halves match.
	Transport      string `json:"transport" form:"transport"`
	Tuning         string `json:"tuning" form:"tuning"`
	ForwardedPorts string `json:"forwardedPorts" form:"forwardedPorts"`
	// Direction is which way the tunnel runs, as the requester set it:
	// "reverse" (this panel listens, the requester dials) or "direct" (the
	// requester dials out, this panel listens). The destination needs it to
	// build its half with the same meaning the requester has; blank is
	// treated as reverse, the historical default.
	Direction string `json:"direction" form:"direction" gorm:"default:'reverse'"`

	// Role is the requester's wire role (client/server): the side this row
	// is. The destination builds the opposite role. Direction alone is
	// Iran-relative and identical on both rows, so it cannot tell the
	// destination which half it is; without this both ends were derived to
	// the same role — both listeners on a reverse pair, both dialers on a
	// direct one — and neither side could complete the handshake.
	Role string `json:"role" form:"role"`

	// LocalHost/LocalPort is the requester's OWN control endpoint (the
	// source address): where the destination dials when the requester is the
	// listener. It is deliberately separate from PeerHost/PeerPort, which is
	// where the requester dials THIS panel (the destination's listen port)
	// when the requester is the client.
	LocalHost string `json:"localHost" form:"localHost"`
	LocalPort int    `json:"localPort" form:"localPort"`

	// Status: "pending" | "approved" | "denied".
	Status string `json:"status" form:"status" gorm:"default:'pending'"`
	// TunnelId is the server-role tunnel this panel created when the
	// request was approved (0 while it is still pending).
	TunnelId int `json:"tunnelId" form:"tunnelId" gorm:"default:0"`
	// Note is the operator's own words with the decision.
	Note string `json:"note" form:"note" gorm:"type:text;default:''"`

	CreatedAt int64 `json:"createdAt" gorm:"default:0"`
	DecidedAt int64 `json:"decidedAt" gorm:"default:0"`
}

// TableName pins the table name.
func (TunnelRequest) TableName() string { return "tunnel_requests" }

// ScrubToken clears the shared secret in place, so a request row can be
// answered over the API without the token leaving the panel that holds it.
// Every read path (the operator's inbox, the hub's status poll, a decision's
// answer) calls this last, right before the row is serialised.
func (r *TunnelRequest) ScrubToken() *TunnelRequest {
	r.Token = ""
	return r
}

// ForwardedPortsJSON parses the ForwardedPorts blob; a malformed row degrades
// to an empty list (the engine treats "nothing forwarded" as a valid tunnel,
// it just carries no user traffic yet).
func (t *TunnelPair) ForwardedPortsJSON() ([]TunnelPortMap, error) {
	var out []TunnelPortMap
	if t.ForwardedPorts == "" {
		return out, nil
	}
	err := json.Unmarshal([]byte(t.ForwardedPorts), &out)
	return out, err
}

// ForwardedPortsSet marshals one list into the blob shape ForwardedPortsJSON
// parses: the two halves of the row's own round trip.
func ForwardedPortsSet(maps []TunnelPortMap) string {
	b, err := json.Marshal(maps)
	if err != nil {
		return "[]"
	}
	return string(b)
}

