package sub

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"maps"
	"net"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/goccy/go-json"
	"gorm.io/gorm/clause"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/logger"
	"github.com/mhsanaei/3x-ui/v2/util/common"
	"github.com/mhsanaei/3x-ui/v2/util/random"
	"github.com/mhsanaei/3x-ui/v2/web/service"
	"github.com/mhsanaei/3x-ui/v2/xray"
)

// SubService provides business logic for generating subscription links and managing subscription data.
type SubService struct {
	address     string
	hwid        string
	showInfo    bool
	remarkModel string
	datepicker  string
	// scope is the state of the ONE response being rendered: which identities it
	// spans, what each one's real quota is, and which node names have been handed
	// out. Nil on the shared instance the router builds, and set on the per-response
	// copy forResponse returns; every reader of it is nil-safe, so a caller that
	// generates a single link without going through GetSubs (the tests, the panel's
	// own link buttons) keeps working unchanged.
	scope          *subScope
	inboundService service.InboundService
	settingService service.SettingService
	sshService     service.SshService
	wgcService     service.WgcService
	awgService     service.AwgService
	greService     service.GreService
	openvpnService service.OpenVpnService
}

// NewSubService creates a new subscription service with the given configuration.
func NewSubService(showInfo bool, remarkModel string) *SubService {
	return &SubService{
		showInfo:    showInfo,
		remarkModel: remarkModel,
	}
}

// forResponse returns a service scoped to ONE subscription response.
//
// The router builds a single SubService at start-up and every request is served by
// it, while GetSubs writes the caller's host onto it before generating links: two
// subscribers fetching at once can already be handed each other's address. This
// closes that for the request-scoped fields, and more importantly keeps the
// per-response maps in subScope off the shared instance, where a concurrent write
// would panic the process rather than merely return the wrong host.
//
// The protocol services are rebuilt as zero values rather than copied across, and
// that is not a shortcut: nothing ever assigns them (NewSubService sets the two
// display settings and nothing else), so a fresh one is the same object, while
// WgcService, AwgService and GreService each carry a sync.Mutex that must not be
// copied at all. If one of them ever does need configuring, it has to be carried
// here BY POINTER, or the response will quietly render against an unconfigured one.
func (s *SubService) forResponse() *SubService {
	return &SubService{
		address:     s.address,
		hwid:        s.hwid,
		showInfo:    s.showInfo,
		remarkModel: s.remarkModel,
		datepicker:  s.datepicker,
		scope:       newSubScope(),
	}
}

// resolveDatepicker returns the calendar the subscriber page renders dates in.
//
// It reads the setting rather than trusting s.datepicker alone because the two
// halves of a page render run on DIFFERENT service instances: the controller calls
// GetSubs (which works on the per-response copy forResponse returns) and then
// BuildPageData on the shared one, so a value stashed on the copy is not there to
// be read back. Answering "gregorian" for a panel configured on the Jalali calendar
// is a silent wrong answer, not a missing one.
func (s *SubService) resolveDatepicker() string {
	if s.datepicker != "" {
		return s.datepicker
	}
	datepicker, err := s.settingService.GetDatepicker()
	if err != nil || datepicker == "" {
		return "gregorian"
	}
	return datepicker
}

// resolveTraffic answers with the traffic figures one membership reports, and says
// whether there are any at all.
//
// fallback is the settings entry THIS membership is served by: the quota and expiry
// to report for an identity that has never been counted (no client_traffics row
// exists for it yet). Callers holding only an email (genRemark) pass nil and get an
// answer only when the identity is genuinely resolvable.
//
// With a response scope the answer is IDENTITY-WIDE — email is the panel's global
// account key, so every membership of one account gets the SAME figures and the
// aggregation over them counts that account once instead of folding one member's
// missing row in as a zero. That zero was what rendered a 10GB account as "∞" while
// the panel beside it said 0 of 10 GB.
//
// Without a scope (a single-link caller that never went through GetSubs) this stays
// the legacy read of this inbound's own preload, so nothing about one-off link
// generation changes.
func (s *SubService) resolveTraffic(inbound *model.Inbound, email string, fallback *xray.ClientTraffic) (traffic xray.ClientTraffic, exists bool) {
	if s.scope != nil {
		return s.scope.traffic(email, fallback)
	}
	if row, ok := s.getClientTraffics(inbound.ClientStats, email); ok {
		return row, true
	}
	if fallback != nil {
		return *fallback, true
	}
	return xray.ClientTraffic{}, false
}

// entryTraffic is the never-counted fallback: what the settings entry itself says
// about this membership, with no usage behind it. Quota, expiry and the enable flag
// are the entry's own; up/down stay zero because nothing has been counted yet.
func entryTraffic(client *model.Client) xray.ClientTraffic {
	return xray.ClientTraffic{
		Enable:     client.Enable,
		Total:      client.TotalGB,
		ExpiryTime: client.ExpiryTime,
	}
}

// subsResult is everything one subscription render needs.
//
// delayedStartMs is carried SEPARATELY from the folded traffic on purpose. The fold
// deliberately reports a negative expiry as 0 - it has to, because the
// Subscription-Userinfo header is a Unix timestamp and a client reads a negative
// "expire" as 1970 - but the subscriber PAGE has to describe the account's real
// state. Dropping the sign entirely made a "30 days after first use" account read
// "No expiry" here while the panel beside it showed the countdown.
type subsResult struct {
	links          []string
	lastOnline     int64
	traffic        xray.ClientTraffic
	delayedStartMs int64
}

// GetSubs retrieves subscription links for a given subscription ID and host.
func (s *SubService) GetSubs(subId string, host string, hwid string) ([]string, int64, xray.ClientTraffic, error) {
	result, err := s.getSubs(subId, host, hwid)
	if err != nil {
		return nil, 0, xray.ClientTraffic{}, err
	}
	return result.links, result.lastOnline, result.traffic, nil
}

// getSubs is GetSubs plus the fields the page needs but the header does not. The
// controller uses it directly so the delayed-start deadline survives the fold.
func (s *SubService) getSubs(subId string, host string, hwid string) (subsResult, error) {
	s = s.forResponse()
	s.address = host
	s.hwid = hwid
	var out subsResult
	usage := newSubUsage()
	inbounds, err := s.getInboundsBySubId(subId)
	if err != nil {
		return out, err
	}

	// Node-hosted accounts: the hub's virtual clients living on remote nodes'
	// inbounds (federation). They carry no LOCAL membership, so the scan above
	// never sees them; they are pulled by subscription id instead. A lookup
	// failure degrades to no node links, never to a broken subscription.
	nodeAccounts, nodeAccountsErr := s.nodeAccountsBySubId(subId)

	if len(inbounds) == 0 && len(nodeAccounts) == 0 {
		return out, common.NewError("No inbounds found with ", subId)
	}

	s.datepicker = s.resolveDatepicker()
	fetchedEmails := []string{}
	for _, inbound := range inbounds {
		clients, err := s.inboundService.GetClients(inbound)
		if err != nil {
			logger.Error("SubService - GetClients: Unable to get clients from inbound")
		}
		if clients == nil {
			continue
		}
		if len(inbound.Listen) > 0 && inbound.Listen[0] == '@' {
			listen, port, streamSettings, err := s.getFallbackMaster(inbound.Listen, inbound.StreamSettings)
			if err == nil {
				inbound.Listen = listen
				inbound.Port = port
				inbound.StreamSettings = streamSettings
			}
		}
		for _, client := range clients {
			if client.Enable && client.SubID == subId {
				fetchedEmails = append(fetchedEmails, client.Email)
				// Count every matching client's usage so the subscriber page shows the
				// account's remaining traffic/days for ALL protocols, including ones with
				// no raw link (wg-c/awg deliver via the Clash sub and gre via the page's
				// config downloads; the credential VPNs add a connection-info line via
				// getLink).
				// The settings entry doubles as the never-counted fallback, so a client
				// nobody has metered yet still reports its quota instead of ∞.
				entry := entryTraffic(&client)
				if ct, exists := s.resolveTraffic(inbound, client.Email, &entry); exists {
					usage.add(client.Email, ct)
					// First negative deadline wins, so the answer is stable across polls
					// (inbounds are ordered by id). It is the account's own value, read
					// before the fold clamps it.
					if ct.ExpiryTime < 0 && out.delayedStartMs == 0 {
						out.delayedStartMs = ct.ExpiryTime
					}
				}
				// Over the account's HWID device cap (when the fetching
				// app sent an X-Hwid): the usage above still counts for
				// the header, but this device receives no links.
				if s.hwidBlocked(&client) {
					continue
				}
				if link := s.getLink(inbound, client.Email); link != "" {
					out.links = append(out.links, link)
				}
			}
		}
	}

	// Node-hosted accounts: their links point at the node's public host, so
	// one subscription spans every connected panel. Disabled nodes are
	// skipped: their links would dial a panel the operator took offline.
	if nodeAccountsErr == nil {
		for i := range nodeAccounts {
			na := &nodeAccounts[i]
			if !na.Node.Enable {
				continue
			}
			// The figures, not just the link. This loop used to append links and
			// nothing else, and the aggregation below is then folded from an empty
			// set: total 0 reads "unlimited" and expiry 0 reads "No expiry" for a
			// customer paying for 10GB a month, which is exactly what the subscriber
			// page showed while the panel beside it showed the real plan.
			if ct, ok := s.nodeAccountTraffic(na); ok {
				usage.add(na.Email, ct)
				if ct.ExpiryTime < 0 && out.delayedStartMs == 0 {
					out.delayedStartMs = ct.ExpiryTime
				}
			}
			if link := s.NodeAccountLink(na); link != "" {
				out.links = append(out.links, link)
			}
		}
	}

	s.recordSubFetch(fetchedEmails)
	out.lastOnline = usage.lastOnline
	out.traffic = usage.result()
	return out, nil
}

// settingsClientsMap parses an inbound settings blob's clients array without
// interpreting it: each entry as the raw JSON object. Malformed settings (or a
// missing clients array) yield nil — the inbound simply carries no clients,
// which is also how the SQL this replaced read them behind its JSON_VALID
// guard. A non-object entry becomes a nil map, so positions still line up.
func settingsClientsMap(settings string) []map[string]any {
	var decoded map[string]any
	if err := json.Unmarshal([]byte(settings), &decoded); err != nil {
		return nil
	}
	raw, _ := decoded["clients"].([]any)
	out := make([]map[string]any, 0, len(raw))
	for _, entry := range raw {
		client, _ := entry.(map[string]any)
		out = append(out, client)
	}
	return out
}

// getInboundsBySubId returns every enabled inbound holding a client with this subId.
//
// The protocol list is load-bearing: an inbound on a protocol missing here is
// invisible to the whole subscription layer (no link, no quota, no page entry)
// with nothing logged, and there is no compile-time tie to model's protocol
// constants to catch the omission.
//
// The subId match runs in Go over the parsed settings, not in SQL JSON
// functions. JSON_VALID / JSON_EACH / JSON_EXTRACT are SQLite-only: on
// PostgreSQL they error outright, and one failed query took EVERY subscription
// down with it (the panel answered a bare "Error!"), subscriptions resolved by
// subId being exactly the ones a reseller hands to their customers. Parsing in
// Go also keeps the old guard's promise for free: a settings blob that is not
// valid JSON (an ImportDB of a hand-edited backup is the realistic way in)
// yields no clients and is skipped, instead of failing the whole lookup.
func (s *SubService) getInboundsBySubId(subId string) ([]*model.Inbound, error) {
	db := database.GetDB()
	var candidates []*model.Inbound
	// allow "hysteria2" so imports stored with the literal v2 protocol
	// string still surface here (#4081)
	//
	// Ordered by id so the response is stable across refreshes: an account served on
	// several inbounds is rendered in membership order, and the node-name
	// disambiguation in subScope.uniqueName leaves the FIRST claimant's name alone,
	// so an unspecified order would let a subscriber's node names shuffle between
	// polls. SQLite already returns rowid order for this shape; this pins it.
	err := db.Model(model.Inbound{}).Preload("ClientStats").
		Where("protocol IN (?) AND enable = ?", []string{
			"vmess", "vless", "trojan", "shadowsocks", "hysteria", "hysteria2",
			"anytls", "tuic", "naive", "mtproto", "ssh", "wg-c", "awg", "wireguard",
			"gre", "openvpn", "l2tp", "pptp", "openconnect", "sstp", "ikev2",
		}, true).
		Order("id ASC").Find(&candidates).Error
	if err != nil {
		return nil, err
	}
	var inbounds []*model.Inbound
	for _, inbound := range candidates {
		for _, client := range settingsClientsMap(inbound.Settings) {
			if client == nil {
				continue
			}
			if value, ok := client["subId"].(string); ok && value == subId {
				inbounds = append(inbounds, inbound)
				break
			}
		}
	}
	// ExcludeFromSub inbounds are invisible to subscriptions (no links, no
	// usage contribution), and the rest render in SubSortIndex order. This
	// is the one collection point every subscription format flows through
	// (raw links, Clash, sing-box JSON), so the rule lives here once.
	inbounds = excludeSubInbounds(inbounds)
	sortSubInbounds(inbounds)
	return inbounds, nil
}

// getClientTraffics finds an email's row among an inbound's preloaded stats. The
// second return distinguishes "no row" from a row that is genuinely all zeroes,
// which is what decides whether a remark gets a Show Info suffix at all.
func (s *SubService) getClientTraffics(traffics []xray.ClientTraffic, email string) (xray.ClientTraffic, bool) {
	for _, traffic := range traffics {
		if traffic.Email == email {
			return traffic, true
		}
	}
	return xray.ClientTraffic{}, false
}

func (s *SubService) getFallbackMaster(dest string, streamSettings string) (string, int, string, error) {
	db := database.GetDB()
	var candidates []*model.Inbound
	// Ordered by id: the SQL this replaced (JSON_TYPE + EXISTS json_each)
	// took Find's first match with no ORDER BY — rowid order on SQLite, but
	// unspecified anywhere else. Pinning it keeps the choice stable and the
	// query dialect-free (those JSON functions error on PostgreSQL).
	err := db.Model(model.Inbound{}).Order("id ASC").Find(&candidates).Error
	if err != nil {
		return "", 0, "", err
	}
	var inbound *model.Inbound
	for _, candidate := range candidates {
		if inboundHasFallbackDest(candidate.Settings, dest) {
			inbound = candidate
			break
		}
	}
	if inbound == nil {
		// No master carries this dest. Hand back the same zero result the
		// empty Find used to produce: empty listen/port, and the nil master
		// fields merged into the caller's stream below.
		inbound = &model.Inbound{}
	}

	var stream map[string]any
	json.Unmarshal([]byte(streamSettings), &stream)
	var masterStream map[string]any
	json.Unmarshal([]byte(inbound.StreamSettings), &masterStream)
	stream["security"] = masterStream["security"]
	stream["tlsSettings"] = masterStream["tlsSettings"]
	stream["externalProxy"] = masterStream["externalProxy"]
	modifiedStream, _ := json.MarshalIndent(stream, "", "  ")

	return inbound.Listen, inbound.Port, string(modifiedStream), nil
}

// inboundHasFallbackDest reports whether an inbound's settings carry a
// fallbacks entry whose dest is this one. A malformed blob, a missing or
// non-array fallbacks key, or a non-string dest simply does not match — the
// rows the old JSON_TYPE / json_each predicates filtered out.
func inboundHasFallbackDest(settings string, dest string) bool {
	var decoded map[string]any
	if err := json.Unmarshal([]byte(settings), &decoded); err != nil {
		return false
	}
	raw, _ := decoded["fallbacks"].([]any)
	for _, entry := range raw {
		fallback, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		if value, ok := fallback["dest"].(string); ok && value == dest {
			return true
		}
	}
	return false
}

// linkNeedsClientEntry reports whether this protocol's link generator reads
// the credential from the inbound's clients list and therefore needs the
// account to be IN it.
//
// The list is deliberately short. vmess, vless, trojan, shadowsocks and the
// two hysterias index the slice with the result of their own lookup; the rest
// either guard the lookup themselves (anytls, tuic, naive, mtproto, the
// connection card) or read their credential from somewhere else entirely
// (wireguard's renderer, the ssh gateway).
func linkNeedsClientEntry(protocol model.Protocol) bool {
	switch string(protocol) {
	case "vmess", "vless", "trojan", "shadowsocks", "hysteria", "hysteria2":
		return true
	}
	return false
}

func (s *SubService) getLink(inbound *model.Inbound, email string) string {
	// Guard once, for every protocol below: each generator looks its client up
	// by email and then indexes the clients slice with the result. An inbound
	// that does not carry that client — a node account whose snapshot was
	// captured BEFORE the account was created, an email that was renamed — made
	// the index -1, and clients[-1] is a PANIC, not an empty link. The whole
	// request (the Clients page, the subscription) died with it.
	//
	// The protocols whose generators read the clients list themselves are
	// listed here; the rest either read their credential from somewhere else
	// (wireguard, ssh) or already guard their own lookup.
	if linkNeedsClientEntry(inbound.Protocol) {
		clients, _ := s.inboundService.GetClients(inbound)
		if findClientIndex(clients, email) < 0 {
			return ""
		}
	}
	switch inbound.Protocol {
	case "vmess":
		return s.genVmessLink(inbound, email)
	case "vless":
		return s.genVlessLink(inbound, email)
	case "trojan":
		return s.genTrojanLink(inbound, email)
	case "shadowsocks":
		return s.genShadowsocksLink(inbound, email)
	case "hysteria", "hysteria2":
		return s.genHysteriaLink(inbound, email)
	case "anytls":
		return s.genAnytlsLink(inbound, email)
	case "tuic":
		return s.genTuicLink(inbound, email)
	case "naive":
		return s.genNaiveLink(inbound, email)
	case "mtproto":
		// tg:// is the link Telegram itself imports, but no proxy client can parse it,
		// so the account would contribute nothing a subscription importer recognises.
		// The card is what makes the account appear (with its usage) in those clients.
		return joinLinks(s.genMtprotoLink(inbound, email), s.genConnectionCard(inbound, email))
	case "ssh":
		// Same split: ssh:// here is the Shadowrocket/base64 form (service.sshShareLink),
		// which subscription importers do not read either.
		return joinLinks(s.genSshLink(inbound, email), s.genConnectionCard(inbound, email))
	case "wg-c", "awg", "wireguard":
		// A real, importable link rather than a card: Xray/sing-box clients speak
		// WireGuard, so these accounts get a working entry. The full-fidelity .conf
		// still comes from the Clash sub and the per-client modal.
		return s.genWireguardLink(inbound, email)
	case "openvpn", "l2tp", "pptp", "openconnect", "sstp", "ikev2":
		// Username/password VPNs have no importable proxy URI at all, so the entry is
		// a connection card: parseable enough for a client to accept the account and
		// show its quota, with the credentials in the name.
		return s.genConnectionCard(inbound, email)
	case "gre":
		// No entry at all, deliberately. GRE's peer is a ROUTER: there is no app to paste
		// a URI into, and there is no port for one to name either, since GRE is IP protocol
		// 47 and the inbound's port column only holds a synthetic unique value nothing
		// binds. A card here was therefore a trojan:// link to a dead port, which every
		// client then offered as a connectable node. The account reaches the subscriber
		// through the config-file downloads instead, and its usage still counts towards the
		// page and the Subscription-Userinfo header, which GetSubs accumulates whether or
		// not a link comes out.
		return ""
	}
	return ""
}

// joinLinks joins the per-protocol entries of one account with "\n", the same
// convention genHysteriaLink uses for its external-proxy fan-out (the raw sub endpoint
// splits them back apart), skipping the ones that came out empty.
func joinLinks(links ...string) string {
	out := make([]string, 0, len(links))
	for _, l := range links {
		if l != "" {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}

// --- New-protocol raw links: MTProto tg:// and SSH ssh:// ---

// mtprotoModeOrder mirrors MtprotoUser.enabledModes() (web/assets/js/model/inbound.js)
// so the Go and JS links come out in the same order.
var mtprotoModeOrder = []string{"classic", "secure", "tls"}

// mtprotoSecretFor mirrors MtprotoUser.secretFor() byte for byte. The default domain
// is applied BEFORE the trim (JS: (this.tlsDomain||"www.google.com").trim()), so a
// whitespace-only domain yields an empty hex suffix; replicated deliberately.
func mtprotoSecretFor(secret, mode, tlsDomain string) string {
	switch mode {
	case "secure":
		return "dd" + secret
	case "tls":
		domain := tlsDomain
		if domain == "" {
			domain = "www.google.com"
		}
		domain = strings.TrimSpace(domain)
		return "ee" + secret + hex.EncodeToString([]byte(domain)) // lowercase hex == JS padStart(2,"0")
	default:
		return secret
	}
}

// encodeURIComponentGo replicates JS encodeURIComponent. url.QueryEscape is NOT a
// substitute: it escapes ! * ' ( ) and encodes space as '+' rather than %20. Each
// UTF-8 byte is percent-encoded, so walk bytes.
func encodeURIComponentGo(s string) string {
	const keep = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_.!~*'()"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if strings.IndexByte(keep, s[i]) >= 0 {
			b.WriteByte(s[i])
		} else {
			fmt.Fprintf(&b, "%%%02X", s[i])
		}
	}
	return b.String()
}

// genMtprotoLink emits one tg://proxy link per enabled mode per endpoint, identical to
// MtprotoUser.links(). The links are "\n"-joined (the same convention genHysteriaLink
// uses for its external-proxy fan-out); the raw sub endpoint splits them back apart.
func (s *SubService) genMtprotoLink(inbound *model.Inbound, email string) string {
	if inbound.Protocol != model.MTPROTO {
		return ""
	}
	clients, _ := s.inboundService.GetClients(inbound)
	idx := findClientIndex(clients, email)
	if idx < 0 {
		return ""
	}
	c := clients[idx]

	// The modes and the FakeTLS domain belong to the INBOUND, not the subscriber's client
	// entry: telemt applies one FakeTLS domain per process and writes its mode map from
	// the inbound's set, so a link built off the old per-client keys would offer
	// transports the proxy refuses. Resolved through the panel's own reader rather than a
	// local struct so an inbound still in the pre-move shape (a restored backup, an API
	// write, the window before the startup lift runs) yields the same links here as the
	// config the daemon is given. Unparseable settings resolve to no mode and no link,
	// which is what a decode error produced before.
	proxy := service.MtprotoInboundPolicyOf(inbound.Settings)

	type endpoint struct {
		host string
		port int
	}
	var endpoints []endpoint
	// Mirror links() EXACTLY: no empty-dest filter, no port fallback. Diverging here
	// would break byte-for-byte parity with the JS-generated links.
	//
	// Three tiers, most specific first. The account's own list wins outright over the
	// inbound's rather than adding to it: both answer "where do this account's links
	// point", so merging would keep handing out the endpoint the operator overrode.
	switch {
	case len(c.ExternalProxy) > 0:
		for _, ep := range c.ExternalProxy {
			endpoints = append(endpoints, endpoint{host: ep.Dest, port: ep.Port})
		}
	case len(proxy.ExternalProxy) > 0:
		for _, ep := range proxy.ExternalProxy {
			endpoints = append(endpoints, endpoint{host: ep.Dest, port: ep.Port})
		}
	default:
		host, port := s.address, inbound.Port
		if addr, p, routed := s.routedShare(inbound); routed {
			host, port = addr, p
		}
		endpoints = append(endpoints, endpoint{host: host, port: port})
	}

	var links []string
	for _, ep := range endpoints {
		for _, mode := range mtprotoModeOrder {
			if !proxy.ModeEnabled(mode) {
				continue
			}
			links = append(links, "tg://proxy?server="+encodeURIComponentGo(ep.host)+
				"&port="+strconv.Itoa(ep.port)+
				"&secret="+mtprotoSecretFor(c.Secret, mode, proxy.TlsDomain))
		}
	}
	return strings.Join(links, "\n")
}

// genSshLink reuses the SSH service's own config renderer so a subscription entry is
// identical to the per-client config modal by construction (SSH external proxies are
// inbound-level, not on model.Client, so the link cannot be rebuilt from the client).
func (s *SubService) genSshLink(inbound *model.Inbound, email string) string {
	if inbound.Protocol != model.SSH {
		return ""
	}
	// A tunnel-routed SSH inbound is dialled on the peer panel at the
	// forwarded port, like every other protocol: render from a copy whose
	// port is the route port and whose Listen no longer overrides the peer
	// host. Explicit SSH external proxies inside the settings still win
	// over both, exactly as they do for the Xray protocols.
	host := s.address
	if addr, _, routed := s.routedShare(inbound); routed {
		cp := *inbound
		cp.Port = inbound.TunnelRoutePort
		cp.Listen = ""
		inbound = &cp
		host = addr
	}
	cfgs, err := s.sshService.RenderClientConfigs(inbound, email, host)
	if err != nil {
		return ""
	}
	links := make([]string, 0, len(cfgs))
	for _, cfg := range cfgs {
		if cfg.Link != "" {
			links = append(links, cfg.Link)
		}
	}
	return strings.Join(links, "\n")
}

// genConnectionCard produces the subscription entry for the protocols Xray-core has no
// outbound for: the username/password VPNs (l2tp, pptp, openvpn, openconnect, sstp,
// ikev2) plus mtproto and ssh, whose own links (tg://, the base64 ssh://) no
// subscription importer reads.
//
// It is deliberately a `trojan://` URI rather than the plain-text summary this used to
// emit. A subscription client keeps only the lines it can parse, so a plain-text line
// left the account with NO entry: the group imported as empty and the quota/expiry the
// Subscription-Userinfo header carries had nothing to attach to. The card is that entry.
// Its host:port is the real VPN endpoint and its password field the real credential, so
// nothing about it is invented; it simply cannot be dialled by a proxy client, which is
// true of the protocol either way.
//
// The name comes from genRemark, so it carries the same remaining-traffic and
// remaining-days suffixes an Xray node's name gets when Show Info is on, and the
// credentials ride along in it, since the name is all a client displays.
func (s *SubService) genConnectionCard(inbound *model.Inbound, email string) string {
	clients, _ := s.inboundService.GetClients(inbound)
	idx := findClientIndex(clients, email)
	if idx < 0 {
		return ""
	}
	c := clients[idx]

	server := s.address
	sharePort := inbound.Port
	if addr, p, routed := s.routedShare(inbound); routed {
		server, sharePort = addr, p
	}
	if l := strings.TrimSpace(inbound.Listen); l != "" && l != "0.0.0.0" {
		server = l
	}

	// What goes in the URI's credential slot: the account's own secret, so the card
	// carries no filler. ikev2 in psk/eap-tls mode has an email-only account with no
	// password, hence the fallback.
	secret := c.Password
	if inbound.Protocol == model.MTPROTO {
		secret = c.Secret
	}
	if secret == "" {
		secret = email
	}

	// The login name is NOT always the account email. The RADIUS protocols accept
	// either (radius.go matches client.ID or client.Email), but the SSH gateway compares
	// the client id alone (SshService.lookupAccount), so showing the email there would
	// hand the subscriber a username that cannot log in. mtproto has no username at all:
	// the secret IS the credential.
	details := []string{protocolLabel(inbound.Protocol)}
	switch inbound.Protocol {
	case model.MTPROTO:
		if c.Secret != "" {
			details = append(details, "secret="+c.Secret)
		}
	case model.SSH:
		details = append(details, "user="+c.ID)
		if c.Password != "" {
			details = append(details, "pass="+c.Password)
		}
	default:
		details = append(details, "user="+email)
		if c.Password != "" {
			details = append(details, "pass="+c.Password)
		}
	}

	// The pre-shared key lives at the inbound level for the protocols that use one.
	var settings map[string]any
	_ = json.Unmarshal([]byte(inbound.Settings), &settings)
	switch inbound.Protocol {
	case model.L2TP:
		if en, _ := settings["ipsecEnable"].(bool); en {
			if psk, _ := settings["ipsecPsk"].(string); strings.TrimSpace(psk) != "" {
				details = append(details, "psk="+psk)
			}
		}
	case model.IKEV2:
		if mode, _ := settings["authMode"].(string); mode == "psk" {
			if psk, _ := settings["psk"].(string); strings.TrimSpace(psk) != "" {
				details = append(details, "psk="+psk)
			}
		}
	}

	// No query params on purpose: `trojan://secret@host:port#name` is the shape every
	// importer handles, and each extra parameter is one more thing a strict parser can
	// reject. url.URL escapes the credential and the fragment (spaces as %20, not '+',
	// which a fragment must have).
	u := url.URL{
		Scheme:   "trojan",
		User:     url.User(secret),
		Host:     net.JoinHostPort(server, strconv.Itoa(sharePort)),
		Fragment: s.genRemark(inbound, email, strings.Join(details, " ")),
	}
	return u.String()
}

// genWireguardLink emits an importable wireguard:// link per device x endpoint for a wg-c
// or awg account, in the same shape the panel already hands out for native WireGuard
// inbounds (Inbound.getWireguardLink in web/assets/js/model/inbound.js): the client
// private key as the userinfo, the server key/address/mtu as query params. The keys come
// from the protocol service, which is the only thing that holds them.
//
// awg's obfuscation parameters have no place in this URI shape, so an awg link imports as
// plain WireGuard; the Clash sub carries the amnezia-wg-option block for clients that
// support it.
func (s *SubService) genWireguardLink(inbound *model.Inbound, email string) string {
	var params []service.WgcClientParams
	var err error
	switch inbound.Protocol {
	case model.WGC:
		params, err = s.wgcService.RenderClientParams(inbound, email, s.address)
	case model.AWG:
		var awgParams []service.AwgClientParams
		awgParams, err = s.awgService.RenderClientParams(inbound, email, s.address)
		for _, p := range awgParams {
			params = append(params, p.WgcClientParams)
		}
	case model.WireGuard:
		// Xray-native wireguard stores its device keys in the inbound settings, so
		// there is no per-client param renderer: reuse the .conf renderer and pull
		// the private key back out of its text (the only place it is kept).
		var cfgs []service.WgxrayClientConfig
		cfgs, err = service.RenderWireguardXrayConfigs(inbound, email, s.address)
		if err == nil {
			for _, c := range cfgs {
				// parse the "PrivateKey = " line out of the config text
				pi := strings.Index(c.Config, "PrivateKey = ")
				if pi < 0 {
					continue
				}
				rest := c.Config[pi+len("PrivateKey = "):]
				if nl := strings.IndexByte(rest, '\n'); nl >= 0 {
					rest = rest[:nl]
				}
				params = append(params, service.WgcClientParams{
					Name:         c.Remark,
					PrivateKey:   strings.TrimSpace(rest),
					Address:      c.IP,
					PublicKey:    c.PublicKey,
					PreSharedKey: "",
					Host:         c.Host,
					Port:         c.Port,
					MTU:          1420,
					AllowedIPs:   []string{"0.0.0.0/0"},
				})
			}
		}
	default:
		return ""
	}
	if err != nil {
		logger.Error("SubService - wireguard RenderClientParams:", err)
		return ""
	}

	links := make([]string, 0, len(params))
	for _, p := range params {
		q := url.Values{}
		q.Set("publickey", p.PublicKey)
		if p.Address != "" {
			q.Set("address", p.Address)
		}
		if p.MTU > 0 {
			q.Set("mtu", strconv.Itoa(p.MTU))
		}
		if p.PreSharedKey != "" {
			q.Set("presharedkey", p.PreSharedKey)
		}
		u := url.URL{
			Scheme:   "wireguard",
			User:     url.User(p.PrivateKey),
			Host:     net.JoinHostPort(p.Host, strconv.Itoa(p.Port)),
			RawQuery: q.Encode(),
			Fragment: s.genRemark(inbound, email, p.Name),
		}
		links = append(links, u.String())
	}
	return strings.Join(links, "\n")
}

// protocolLabel is the human-facing name shown on a connection card.
func protocolLabel(p model.Protocol) string {
	switch p {
	case model.OPENVPN:
		return "OpenVPN"
	case model.L2TP:
		return "L2TP/IPsec"
	case model.PPTP:
		return "PPTP"
	case model.IKEV2:
		return "IKEv2"
	case model.OPENCONNECT:
		return "OpenConnect"
	case model.SSTP:
		return "SSTP"
	case model.MTPROTO:
		return "MTProto"
	case model.SSH:
		return "SSH"
	case model.ANYTLS:
		return "AnyTLS"
	case model.TUIC:
		return "TUIC"
	case model.NAIVE:
		return "NaiveProxy"
	}
	return string(p)
}

// Protocol link generators are intentionally ordered as:
// vmess -> vless -> trojan -> shadowsocks -> hysteria.
func (s *SubService) genVmessLink(inbound *model.Inbound, email string) string {
	if inbound.Protocol != model.VMESS {
		return ""
	}
	address, sharePort := s.resolveInboundShare(inbound)
	obj := map[string]any{
		"v":    "2",
		"add":  address,
		"port": sharePort,
		"type": "none",
	}
	stream := unmarshalStreamSettings(inbound.StreamSettings)
	network, _ := stream["network"].(string)
	applyVmessNetworkParams(stream, network, obj)
	if finalmask, ok := stream["finalmask"].(map[string]any); ok {
		applyFinalMaskObj(finalmask, obj)
	}
	security, _ := stream["security"].(string)
	obj["tls"] = security
	if security == "tls" {
		applyVmessTLSParams(stream, obj)
	}

	clients, _ := s.inboundService.GetClients(inbound)
	clientIndex := findClientIndex(clients, email)
	obj["id"] = clients[clientIndex].ID
	obj["scy"] = clients[clientIndex].Security

	externalProxies, _ := stream["externalProxy"].([]any)

	if len(externalProxies) > 0 {
		return s.buildVmessExternalProxyLinks(externalProxies, obj, inbound, email)
	}

	obj["ps"] = s.genRemark(inbound, email, "")
	return buildVmessLink(obj)
}

func (s *SubService) genVlessLink(inbound *model.Inbound, email string) string {
	if inbound.Protocol != model.VLESS {
		return ""
	}
	address, port := s.resolveInboundShare(inbound)
	stream := unmarshalStreamSettings(inbound.StreamSettings)
	clients, _ := s.inboundService.GetClients(inbound)
	clientIndex := findClientIndex(clients, email)
	uuid := clients[clientIndex].ID
	// A snapshot that does not carry the network (a node inbound captured from
	// an older panel, a hand-written settings blob) used to panic here on the
	// type assertion, taking the whole request with it.
	streamNetwork, _ := stream["network"].(string)
	params := make(map[string]string)
	params["type"] = streamNetwork

	// Add encryption parameter for VLESS from inbound settings
	var settings map[string]any
	json.Unmarshal([]byte(inbound.Settings), &settings)
	if encryption, ok := settings["encryption"].(string); ok {
		params["encryption"] = encryption
	}

	applyShareNetworkParams(stream, streamNetwork, params)
	if finalmask, ok := stream["finalmask"].(map[string]any); ok {
		applyFinalMaskParams(finalmask, params)
	}
	security, _ := stream["security"].(string)
	switch security {
	case "tls":
		applyShareTLSParams(stream, params)
		if streamNetwork == "tcp" && len(clients[clientIndex].Flow) > 0 && !inbound.DisableFlow {
			params["flow"] = clients[clientIndex].Flow
		}
	case "reality":
		applyShareRealityParams(stream, params)
		if streamNetwork == "tcp" && len(clients[clientIndex].Flow) > 0 && !inbound.DisableFlow {
			params["flow"] = clients[clientIndex].Flow
		}
	default:
		params["security"] = "none"
	}

	externalProxies, _ := stream["externalProxy"].([]any)

	if len(externalProxies) > 0 {
		return s.buildExternalProxyURLLinks(
			externalProxies,
			params,
			security,
			func(dest string, port int) string {
				return fmt.Sprintf("vless://%s@%s:%d", uuid, dest, port)
			},
			func(ep map[string]any) string {
				return s.genRemark(inbound, email, ep["remark"].(string))
			},
		)
	}

	link := fmt.Sprintf("vless://%s@%s:%d", uuid, address, port)
	return buildLinkWithParams(link, params, s.genRemark(inbound, email, ""))
}

func (s *SubService) genTrojanLink(inbound *model.Inbound, email string) string {
	if inbound.Protocol != model.Trojan {
		return ""
	}
	address, port := s.resolveInboundShare(inbound)
	stream := unmarshalStreamSettings(inbound.StreamSettings)
	clients, _ := s.inboundService.GetClients(inbound)
	clientIndex := findClientIndex(clients, email)
	password := clients[clientIndex].Password
	// A snapshot that does not carry the network (a node inbound captured from
	// an older panel, a hand-written settings blob) used to panic here on the
	// type assertion, taking the whole request with it.
	streamNetwork, _ := stream["network"].(string)
	params := make(map[string]string)
	params["type"] = streamNetwork

	applyShareNetworkParams(stream, streamNetwork, params)
	if finalmask, ok := stream["finalmask"].(map[string]any); ok {
		applyFinalMaskParams(finalmask, params)
	}
	security, _ := stream["security"].(string)
	switch security {
	case "tls":
		applyShareTLSParams(stream, params)
	case "reality":
		applyShareRealityParams(stream, params)
		if streamNetwork == "tcp" && len(clients[clientIndex].Flow) > 0 && !inbound.DisableFlow {
			params["flow"] = clients[clientIndex].Flow
		}
	default:
		params["security"] = "none"
	}

	externalProxies, _ := stream["externalProxy"].([]any)

	if len(externalProxies) > 0 {
		return s.buildExternalProxyURLLinks(
			externalProxies,
			params,
			security,
			func(dest string, port int) string {
				return fmt.Sprintf("trojan://%s@%s:%d", password, dest, port)
			},
			func(ep map[string]any) string {
				return s.genRemark(inbound, email, ep["remark"].(string))
			},
		)
	}

	link := fmt.Sprintf("trojan://%s@%s:%d", password, address, port)
	return buildLinkWithParams(link, params, s.genRemark(inbound, email, ""))
}

func (s *SubService) genShadowsocksLink(inbound *model.Inbound, email string) string {
	if inbound.Protocol != model.Shadowsocks {
		return ""
	}
	address, sharePort := s.resolveInboundShare(inbound)
	stream := unmarshalStreamSettings(inbound.StreamSettings)
	clients, _ := s.inboundService.GetClients(inbound)

	var settings map[string]any
	json.Unmarshal([]byte(inbound.Settings), &settings)
	inboundPassword := settings["password"].(string)
	method := settings["method"].(string)
	clientIndex := findClientIndex(clients, email)
	// A snapshot that does not carry the network (a node inbound captured from
	// an older panel, a hand-written settings blob) used to panic here on the
	// type assertion, taking the whole request with it.
	streamNetwork, _ := stream["network"].(string)
	params := make(map[string]string)
	params["type"] = streamNetwork

	applyShareNetworkParams(stream, streamNetwork, params)
	if finalmask, ok := stream["finalmask"].(map[string]any); ok {
		applyFinalMaskParams(finalmask, params)
	}

	security, _ := stream["security"].(string)
	if security == "tls" {
		applyShareTLSParams(stream, params)
	}

	encPart := fmt.Sprintf("%s:%s", method, clients[clientIndex].Password)
	if method[0] == '2' {
		encPart = fmt.Sprintf("%s:%s:%s", method, inboundPassword, clients[clientIndex].Password)
	}

	externalProxies, _ := stream["externalProxy"].([]any)

	if len(externalProxies) > 0 {
		proxyParams := cloneStringMap(params)
		proxyParams["security"] = security
		return s.buildExternalProxyURLLinks(
			externalProxies,
			proxyParams,
			security,
			func(dest string, port int) string {
				return fmt.Sprintf("ss://%s@%s:%d", base64.StdEncoding.EncodeToString([]byte(encPart)), dest, port)
			},
			func(ep map[string]any) string {
				return s.genRemark(inbound, email, ep["remark"].(string))
			},
		)
	}

	link := fmt.Sprintf("ss://%s@%s:%d", base64.StdEncoding.EncodeToString([]byte(encPart)), address, sharePort)
	return buildLinkWithParams(link, params, s.genRemark(inbound, email, ""))
}

func (s *SubService) genHysteriaLink(inbound *model.Inbound, email string) string {
	if !model.IsHysteria(inbound.Protocol) {
		return ""
	}
	var stream map[string]any
	json.Unmarshal([]byte(inbound.StreamSettings), &stream)
	clients, _ := s.inboundService.GetClients(inbound)
	clientIndex := -1
	for i, client := range clients {
		if client.Email == email {
			clientIndex = i
			break
		}
	}
	auth := clients[clientIndex].Auth
	params := make(map[string]string)

	params["security"] = "tls"
	tlsSetting, _ := stream["tlsSettings"].(map[string]any)
	alpns, _ := tlsSetting["alpn"].([]any)
	var alpn []string
	for _, a := range alpns {
		alpn = append(alpn, a.(string))
	}
	if len(alpn) > 0 {
		params["alpn"] = strings.Join(alpn, ",")
	}
	if sniValue, ok := searchKey(tlsSetting, "serverName"); ok {
		params["sni"], _ = sniValue.(string)
	}

	tlsSettings, _ := searchKey(tlsSetting, "settings")
	if tlsSetting != nil {
		if fpValue, ok := searchKey(tlsSettings, "fingerprint"); ok {
			params["fp"], _ = fpValue.(string)
		}
		if insecure, ok := searchKey(tlsSettings, "allowInsecure"); ok {
			if insecure.(bool) {
				params["insecure"] = "1"
			}
		}
	}

	// salamander obfs (Hysteria2). The panel-side link generator already
	// emits these; keep the subscription output in sync so a client has
	// the obfs password to match the server.
	if finalmask, ok := stream["finalmask"].(map[string]any); ok {
		applyFinalMaskParams(finalmask, params)
		if udpMasks, ok := finalmask["udp"].([]any); ok {
			for _, m := range udpMasks {
				mask, _ := m.(map[string]any)
				if mask == nil || mask["type"] != "salamander" {
					continue
				}
				settings, _ := mask["settings"].(map[string]any)
				if pw, ok := settings["password"].(string); ok && pw != "" {
					params["obfs"] = "salamander"
					params["obfs-password"] = pw
					break
				}
			}
		}
	}

	var settings map[string]any
	json.Unmarshal([]byte(inbound.Settings), &settings)
	version, _ := settings["version"].(float64)
	protocol := "hysteria2"
	if int(version) == 1 {
		protocol = "hysteria"
	}

	// Fan out one link per External Proxy entry if any. Previously this
	// generator ignored `externalProxy` entirely, so the link kept the
	// server's own IP/port even when the admin configured an alternate
	// endpoint (e.g. a CDN hostname + port that forwards to the node).
	// Matches the behaviour of genVlessLink / genTrojanLink / ….
	externalProxies, _ := stream["externalProxy"].([]any)
	if len(externalProxies) > 0 {
		links := make([]string, 0, len(externalProxies))
		for _, externalProxy := range externalProxies {
			ep, ok := externalProxy.(map[string]any)
			if !ok {
				continue
			}
			dest, _ := ep["dest"].(string)
			portF, okPort := ep["port"].(float64)
			if dest == "" || !okPort {
				continue
			}
			epRemark, _ := ep["remark"].(string)

			link := fmt.Sprintf("%s://%s@%s:%d", protocol, auth, dest, int(portF))
			u, _ := url.Parse(link)
			q := u.Query()
			for k, v := range params {
				q.Add(k, v)
			}
			u.RawQuery = q.Encode()
			u.Fragment = s.genRemark(inbound, email, epRemark)
			links = append(links, u.String())
		}
		return strings.Join(links, "\n")
	}

	// No external proxy configured — fall back to the request host.
	linkHost, linkPort := s.address, inbound.Port
	if addr, p, routed := s.routedShare(inbound); routed {
		linkHost, linkPort = addr, p
	}
	link := fmt.Sprintf("%s://%s@%s:%d", protocol, auth, linkHost, linkPort)
	url, _ := url.Parse(link)
	q := url.Query()
	for k, v := range params {
		q.Add(k, v)
	}
	url.RawQuery = q.Encode()
	url.Fragment = s.genRemark(inbound, email, "")
	return url.String()
}

// genAnytlsLink emits `anytls://<password>@host:port?<stream params>#<remark>`, the URI
// sing-box, mihomo and the NekoBox family import.
//
// AnyTLS rides Xray's ordinary transport layer, so its query parameters are exactly the
// ones genTrojanLink emits and the External Proxy fan-out behaves identically.
//
// A REALITY inbound still renders `security=reality` here even though mihomo refuses
// that combination outright: the link describes what the server actually runs, and one
// that quietly claimed plain TLS would fail in the handshake with nothing to go on.
func (s *SubService) genAnytlsLink(inbound *model.Inbound, email string) string {
	if inbound.Protocol != model.ANYTLS {
		return ""
	}
	clients, _ := s.inboundService.GetClients(inbound)
	clientIndex := findClientIndex(clients, email)
	if clientIndex < 0 {
		return ""
	}
	address, sharePort := s.resolveInboundShare(inbound)
	stream := unmarshalStreamSettings(inbound.StreamSettings)
	// url.User pre-escapes, so a hand-typed password holding a '@' or a ':' still
	// parses. Left raw it would make url.Parse fail, and every caller here ignores
	// that error and dereferences the nil URL.
	userinfo := url.User(clients[clientIndex].Password).String()
	streamNetwork, _ := stream["network"].(string)
	params := make(map[string]string)
	params["type"] = streamNetwork

	applyShareNetworkParams(stream, streamNetwork, params)
	if finalmask, ok := stream["finalmask"].(map[string]any); ok {
		applyFinalMaskParams(finalmask, params)
	}
	security, _ := stream["security"].(string)
	switch security {
	case "tls":
		applyShareTLSParams(stream, params)
	case "reality":
		applyShareRealityParams(stream, params)
	default:
		params["security"] = "none"
	}

	externalProxies, _ := stream["externalProxy"].([]any)
	if len(externalProxies) > 0 {
		return s.buildExternalProxyURLLinks(
			externalProxies,
			params,
			security,
			func(dest string, port int) string {
				return fmt.Sprintf("anytls://%s@%s", userinfo, net.JoinHostPort(dest, strconv.Itoa(port)))
			},
			func(ep map[string]any) string {
				return s.genRemark(inbound, email, ep["remark"].(string))
			},
		)
	}

	link := fmt.Sprintf("anytls://%s@%s", userinfo, net.JoinHostPort(address, strconv.Itoa(sharePort)))
	return buildLinkWithParams(link, params, s.genRemark(inbound, email, ""))
}

// genTuicLink emits `tuic://<uuid>:<password>@host:port?...#<remark>`, the URI v2rayN,
// NekoBox and the Rust tuic-client family import.
//
// `alpn=h3` is NOT decoration. The server pins h3, while sing-box, mihomo AND
// tuic-client all default to an EMPTY ALPN list, so a link without it fails the
// handshake with nothing but "tls: no application protocol" to go on.
func (s *SubService) genTuicLink(inbound *model.Inbound, email string) string {
	if inbound.Protocol != model.TUIC {
		return ""
	}
	clients, _ := s.inboundService.GetClients(inbound)
	clientIndex := findClientIndex(clients, email)
	if clientIndex < 0 {
		return ""
	}
	client := clients[clientIndex]
	stream := unmarshalStreamSettings(inbound.StreamSettings)

	var settings map[string]any
	json.Unmarshal([]byte(inbound.Settings), &settings)

	params := map[string]string{
		"alpn":           "h3",
		"udp_relay_mode": "native",
	}
	congestion, _ := settings["congestionControl"].(string)
	if congestion == "" {
		congestion = "cubic"
	}
	params["congestion_control"] = congestion
	applyFixedTLSParams(stream, params)

	userinfo := url.UserPassword(client.ID, client.Password).String()
	return s.buildEndpointLinks(inbound, email, stream, params, func(dest string, port int) string {
		return fmt.Sprintf("tuic://%s@%s", userinfo, net.JoinHostPort(dest, strconv.Itoa(port)))
	})
}

// genNaiveLink emits `naive+https://<username>:<password>@host:port#<remark>`, the
// `--proxy=` string naiveproxy itself takes, prefixed the way NekoBox/NekoRay import it.
//
// naive authenticates with a single `Proxy-Authorization: Basic` header, and the
// username half is the account's `username` when it has one and its EMAIL when it does
// not, matching the core's Validator. url.UserPassword escapes the '@' an email brings,
// without which the URI has two of them and every parser splits it in the wrong place.
//
// The JS twin is genNaiveLink in web/assets/js/model/inbound.js and the two must agree
// byte for byte; TestGenNaiveLinkParity pins it.
//
// The scheme follows the inbound's `network`: tcp is HTTP/2 over TLS, udp is HTTP/3
// over QUIC. An inbound serving both advertises https, which every naive client speaks;
// quic-only is the one case that has to say so.
func (s *SubService) genNaiveLink(inbound *model.Inbound, email string) string {
	if inbound.Protocol != model.NAIVE {
		return ""
	}
	clients, _ := s.inboundService.GetClients(inbound)
	clientIndex := findClientIndex(clients, email)
	if clientIndex < 0 {
		return ""
	}
	stream := unmarshalStreamSettings(inbound.StreamSettings)

	var settings map[string]any
	json.Unmarshal([]byte(inbound.Settings), &settings)
	scheme := "naive+https"
	if network, _ := settings["network"].(string); strings.TrimSpace(network) == "udp" {
		scheme = "naive+quic"
	}

	params := make(map[string]string)
	applyFixedTLSParams(stream, params)

	username := clients[clientIndex].Username
	if username == "" {
		username = email
	}
	userinfo := url.UserPassword(username, clients[clientIndex].Password).String()
	return s.buildEndpointLinks(inbound, email, stream, params, func(dest string, port int) string {
		return fmt.Sprintf("%s://%s@%s", scheme, userinfo, net.JoinHostPort(dest, strconv.Itoa(port)))
	})
}

// applyFixedTLSParams fills in `sni` for the protocols whose TLS is not optional (tuic,
// naive). It deliberately does not emit `security=tls`: there is no other mode for these.
//
// There is deliberately no skip-verification parameter either (tuic's `allow_insecure`,
// naive's `insecure`), and its absence is not an oversight. The panel can no longer
// express it: TlsStreamSettings.Settings in web/assets/js/model/inbound.js carries only
// `fingerprint` and `echConfigList`, and its fromJson rebuilds the object from exactly
// those two, so `allowInsecure` is dropped from any inbound the panel loads and saves.
// The core dropped it too: infra/conf/transport_internet.go hard-errors on it past
// 2026-06-01 and points at pinnedPeerCertSha256 (it never reaches the core from an
// inbound anyway, since web/service/xray.go deletes tlsSettings.settings). Digging it
// out of a legacy DB row here would emit a parameter the browser's generator cannot
// produce, breaking the byte-for-byte agreement between the two generators for exactly
// the operators least equipped to explain the difference.
//
// The consequence worth knowing: a self-signed cert cannot be made to work from the
// panel side. The subscriber must trust or pin it, or the inbound needs a real
// certificate from the bundled acme.sh.
func applyFixedTLSParams(stream map[string]any, params map[string]string) {
	tlsSetting, _ := stream["tlsSettings"].(map[string]any)
	if tlsSetting == nil {
		return
	}
	if sniValue, ok := searchKey(tlsSetting, "serverName"); ok {
		if sni, _ := sniValue.(string); sni != "" {
			params["sni"] = sni
		}
	}
}

// buildEndpointLinks emits one link per External Proxy entry, or a single link for the
// inbound's own address when none is configured, carrying the same query parameters on
// each.
//
// This is deliberately not buildExternalProxyURLLinks. That helper rewrites `security`
// from the entry's forceTls and strips alpn/sni/fp when an entry says "none". TUIC and
// naive have no plaintext mode to force, so honouring forceTls there would drop the
// mandatory alpn=h3 and hand out a link that cannot connect.
func (s *SubService) buildEndpointLinks(
	inbound *model.Inbound,
	email string,
	stream map[string]any,
	params map[string]string,
	makeLink func(dest string, port int) string,
) string {
	externalProxies, _ := stream["externalProxy"].([]any)
	if len(externalProxies) == 0 {
		shareAddr, sharePort := s.resolveInboundShare(inbound)
		return buildLinkWithParams(
			makeLink(shareAddr, sharePort),
			params,
			s.genRemark(inbound, email, ""),
		)
	}

	links := make([]string, 0, len(externalProxies))
	for _, externalProxy := range externalProxies {
		ep, ok := externalProxy.(map[string]any)
		if !ok {
			continue
		}
		dest, _ := ep["dest"].(string)
		port, okPort := ep["port"].(float64)
		if dest == "" || !okPort {
			continue
		}
		remark, _ := ep["remark"].(string)
		links = append(links, buildLinkWithParams(
			makeLink(dest, int(port)),
			params,
			s.genRemark(inbound, email, remark),
		))
	}
	return strings.Join(links, "\n")
}

// subSortKey is an inbound's position in subscription output: its
// configured SubSortIndex, with 0 (unset - and every row written before
// the column existed) reading as 1.
func subSortKey(ib *model.Inbound) int {
	if ib.SubSortIndex == 0 {
		return 1
	}
	return ib.SubSortIndex
}

// sortSubInbounds orders inbounds for subscription output: SubSortIndex
// ascending, ties by id - the same order on every poll.
func sortSubInbounds(inbounds []*model.Inbound) {
	slices.SortStableFunc(inbounds, func(a, b *model.Inbound) int {
		if ka, kb := subSortKey(a), subSortKey(b); ka != kb {
			return ka - kb
		}
		return a.Id - b.Id
	})
}

// excludeSubInbounds drops ExcludeFromSub inbounds from a subscription's
// inbound set: no links and no usage contribution, as if the inbound did
// not serve this subscription at all.
func excludeSubInbounds(inbounds []*model.Inbound) []*model.Inbound {
	out := make([]*model.Inbound, 0, len(inbounds))
	for _, ib := range inbounds {
		if !ib.ExcludeFromSub {
			out = append(out, ib)
		}
	}
	return out
}

// hwidBlocked reports whether this fetch's device puts the account over
// its LimitHwid. No X-Hwid header, no limit configured, or a device that
// is already recorded: never blocked. A brand-new device is recorded
// only while within the limit - an over-cap record is withdrawn again,
// so a rejected device never inflates the count it was rejected by.
func (s *SubService) hwidBlocked(client *model.Client) bool {
	hwid := strings.TrimSpace(s.hwid)
	if hwid == "" || client.LimitHwid <= 0 {
		return false
	}
	db := database.GetDB()
	if db == nil {
		return false
	}
	now := time.Now().UnixMilli()
	res := db.Clauses(clause.OnConflict{DoNothing: true}).Create(&xray.ClientHwid{
		Email: client.Email, Hwid: hwid, FirstSeen: now, LastSeen: now,
	})
	if res.Error != nil {
		// A write failure must not break subscriptions; it only weakens
		// the cap for this fetch.
		logger.Warning("hwid record failed:", res.Error)
		return false
	}
	if res.RowsAffected > 0 {
		var count int64
		db.Model(&xray.ClientHwid{}).Where("email = ?", client.Email).Count(&count)
		if count > int64(client.LimitHwid) {
			db.Delete(&xray.ClientHwid{}, "email = ? AND hwid = ?", client.Email, hwid)
			return true
		}
		return false
	}
	// Known device: refresh its last-seen stamp.
	db.Model(&xray.ClientHwid{}).Where("email = ? AND hwid = ?", client.Email, hwid).Update("last_seen", now)
	return false
}

// recordSubFetch stamps LastSubFetch on every account this fetch matched,
// in one UPDATE: the fetch happened, whatever links it produced.
func (s *SubService) recordSubFetch(emails []string) {
	if len(emails) == 0 {
		return
	}
	db := database.GetDB()
	if db == nil {
		return
	}
	if err := db.Model(&xray.ClientTraffic{}).Where("email IN ?", emails).
		Update("last_sub_fetch", time.Now().UnixMilli()).Error; err != nil {
		logger.Warning("subscription fetch stamp failed:", err)
	}
}

func (s *SubService) resolveInboundAddress(inbound *model.Inbound) string {
	if inbound.Listen == "" || inbound.Listen == "0.0.0.0" || inbound.Listen == "::" || inbound.Listen == "::0" {
		return s.address
	}
	return inbound.Listen
}

// resolveInboundShare is the (address, port) a share link must advertise.
// Identical to (resolveInboundAddress, inbound.Port) unless the inbound is
// routed via a tunnel, in which case clients connect to the peer panel on
// the tunnel's forwarded port and the tunnel streams them to this inbound.
// Mirrored by Inbound.shareTarget in web/assets/js/model/inbound.js — the
// copy-link button and the subscription URL must not disagree.
func (s *SubService) resolveInboundShare(inbound *model.Inbound) (string, int) {
	address := s.resolveInboundAddress(inbound)
	port := inbound.Port
	routed := false
	if tunnel, ok := s.tunnelRoute(inbound); ok {
		port = inbound.TunnelRoutePort
		routed = true
		if host := service.TunnelShareHost(tunnel); host != "" {
			address = host
		}
	}
	if !routed {
		address = applyShareAddrStrategy(inbound, address)
	}
	return address, port
}

// tunnelRoute returns the enabled tunnel this inbound routes via, if any.
// It is the single place the route's existence is decided, so the share
// resolvers cannot disagree about what "routed" means — in particular a
// route whose forwarded port happens to equal the inbound's own port is
// still a route: the HOST changes even when the number does not.
func (s *SubService) tunnelRoute(inbound *model.Inbound) (*model.TunnelPair, bool) {
	if inbound.TunnelRouteId <= 0 || inbound.TunnelRoutePort <= 0 {
		return nil, false
	}
	var tunnel model.TunnelPair
	if err := database.GetDB().First(&tunnel, inbound.TunnelRouteId).Error; err != nil || !tunnel.Enable {
		return nil, false
	}
	return &tunnel, true
}

// validBareShareHost reports whether addr is usable verbatim as a link
// authority host: no scheme, port, path or whitespace; bracketed IPv6
// passes, an unbracketed colon (a port, or bare IPv6) does not.
func validBareShareHost(addr string) bool {
	if addr == "" || strings.ContainsAny(addr, ":///?#@ \t") {
		return false
	}
	if strings.HasPrefix(addr, "[") {
		return strings.HasSuffix(addr, "]")
	}
	return !strings.Contains(addr, ":")
}

// applyShareAddrStrategy resolves the non-tunnel share host for an inbound:
// "custom" advertises ShareAddr, "listen" pins the inbound's concrete
// Listen, and "node" (plus anything unrecognized, and every row written
// before the strategy column existed) keeps the legacy resolution the
// caller computed. A tunnel route outranks the strategy entirely: its
// whole point is that clients enter through the peer, not this panel.
func applyShareAddrStrategy(inbound *model.Inbound, fallback string) string {
	switch inbound.ShareAddrStrategy {
	case "custom":
		// Bare-host guard for rows written before save-time validation
		// existed: a stored scheme/port/path would corrupt the link
		// authority, so an unusable custom value falls back instead.
		if addr := strings.TrimSpace(inbound.ShareAddr); validBareShareHost(addr) {
			return addr
		}
	case "listen":
		host := inbound.Listen
		if host != "" && host != "0.0.0.0" && host != "::" && host != "::0" {
			return host
		}
	}
	return fallback
}

// routedShare is resolveInboundShare for the generators that address by the
// request host (s.address) rather than the listen IP: it reports a share
// target only when a tunnel route actually changes the answer, so those
// generators stay byte-identical for direct inbounds.
func (s *SubService) routedShare(inbound *model.Inbound) (string, int, bool) {
	if _, ok := s.tunnelRoute(inbound); !ok {
		return "", 0, false
	}
	addr, port := s.resolveInboundShare(inbound)
	return addr, port, true
}

func findClientIndex(clients []model.Client, email string) int {
	for i, client := range clients {
		if client.Email == email {
			return i
		}
	}
	return -1
}

func unmarshalStreamSettings(streamSettings string) map[string]any {
	var stream map[string]any
	json.Unmarshal([]byte(streamSettings), &stream)
	return stream
}

func applyPathAndHostParams(settings map[string]any, params map[string]string) {
	params["path"] = settings["path"].(string)
	if host, ok := settings["host"].(string); ok && len(host) > 0 {
		params["host"] = host
	} else {
		headers, _ := settings["headers"].(map[string]any)
		params["host"] = searchHost(headers)
	}
}

func applyPathAndHostObj(settings map[string]any, obj map[string]any) {
	obj["path"] = settings["path"].(string)
	if host, ok := settings["host"].(string); ok && len(host) > 0 {
		obj["host"] = host
	} else {
		headers, _ := settings["headers"].(map[string]any)
		obj["host"] = searchHost(headers)
	}
}

func applyShareNetworkParams(stream map[string]any, streamNetwork string, params map[string]string) {
	switch streamNetwork {
	case "tcp":
		tcp, _ := stream["tcpSettings"].(map[string]any)
		header, _ := tcp["header"].(map[string]any)
		typeStr, _ := header["type"].(string)
		if typeStr == "http" {
			request := header["request"].(map[string]any)
			requestPath, _ := request["path"].([]any)
			params["path"] = requestPath[0].(string)
			headers, _ := request["headers"].(map[string]any)
			params["host"] = searchHost(headers)
			params["headerType"] = "http"
		}
	case "kcp":
		applyKcpShareParams(stream, params)
	case "ws":
		ws, _ := stream["wsSettings"].(map[string]any)
		applyPathAndHostParams(ws, params)
	case "grpc":
		grpc, _ := stream["grpcSettings"].(map[string]any)
		params["serviceName"] = grpc["serviceName"].(string)
		params["authority"], _ = grpc["authority"].(string)
		if grpc["multiMode"].(bool) {
			params["mode"] = "multi"
		}
	case "httpupgrade":
		httpupgrade, _ := stream["httpupgradeSettings"].(map[string]any)
		applyPathAndHostParams(httpupgrade, params)
	case "xhttp":
		xhttp, _ := stream["xhttpSettings"].(map[string]any)
		applyPathAndHostParams(xhttp, params)
		params["mode"], _ = xhttp["mode"].(string)
		applyXhttpShareParams(xhttp, params)
	}
}

// applyXhttpShareObj is the VMess variant of applyXhttpShareParams: VMess
// links are a base64-encoded JSON object, so the fields go straight into that
// JSON instead of into a query string.
func applyXhttpShareObj(xhttp map[string]any, obj map[string]any) {
	for field, value := range collectXhttpShareFields(xhttp) {
		if field == "xPaddingBytes" {
			// The padding range has always ridden along under the flat
			// sing-box style name here; keep it so clients already in the
			// field keep reading it.
			obj["x_padding_bytes"] = value
			continue
		}
		obj[field] = value
	}
}

func applyVmessNetworkParams(stream map[string]any, network string, obj map[string]any) {
	obj["net"] = network
	switch network {
	case "tcp":
		tcp, _ := stream["tcpSettings"].(map[string]any)
		header, _ := tcp["header"].(map[string]any)
		typeStr, _ := header["type"].(string)
		obj["type"] = typeStr
		if typeStr == "http" {
			request := header["request"].(map[string]any)
			requestPath, _ := request["path"].([]any)
			obj["path"] = requestPath[0].(string)
			headers, _ := request["headers"].(map[string]any)
			obj["host"] = searchHost(headers)
		}
	case "kcp":
		applyKcpShareObj(stream, obj)
	case "ws":
		ws, _ := stream["wsSettings"].(map[string]any)
		applyPathAndHostObj(ws, obj)
	case "grpc":
		grpc, _ := stream["grpcSettings"].(map[string]any)
		obj["path"] = grpc["serviceName"].(string)
		obj["authority"] = grpc["authority"].(string)
		if grpc["multiMode"].(bool) {
			obj["type"] = "multi"
		}
	case "httpupgrade":
		httpupgrade, _ := stream["httpupgradeSettings"].(map[string]any)
		applyPathAndHostObj(httpupgrade, obj)
	case "xhttp":
		xhttp, _ := stream["xhttpSettings"].(map[string]any)
		applyPathAndHostObj(xhttp, obj)
		mode, _ := xhttp["mode"].(string)
		obj["mode"] = mode
		// The mode goes out under both names on purpose. This generator has
		// always written it as `mode` (which is also the only name our own
		// vmess importer, Outbound.fromVmessLink, reads), while the panel's
		// copy-link button has always written it as `type` (where v2rayN-family
		// clients read the per-network sub-type). Emitting both is the union of
		// the two shipped behaviours, so the two links finally agree without
		// regressing either client. Left as "none" when the blob carries no
		// mode at all, so a mode-less inbound keeps the link it had.
		if mode != "" {
			obj["type"] = mode
		}
		applyXhttpShareObj(xhttp, obj)
	}
}

func applyShareTLSParams(stream map[string]any, params map[string]string) {
	params["security"] = "tls"
	tlsSetting, _ := stream["tlsSettings"].(map[string]any)
	alpns, _ := tlsSetting["alpn"].([]any)
	var alpn []string
	for _, a := range alpns {
		alpn = append(alpn, a.(string))
	}
	if len(alpn) > 0 {
		params["alpn"] = strings.Join(alpn, ",")
	}
	if sniValue, ok := searchKey(tlsSetting, "serverName"); ok {
		params["sni"], _ = sniValue.(string)
	}

	tlsSettings, _ := searchKey(tlsSetting, "settings")
	if tlsSetting != nil {
		if fpValue, ok := searchKey(tlsSettings, "fingerprint"); ok {
			params["fp"], _ = fpValue.(string)
		}
	}
}

func applyVmessTLSParams(stream map[string]any, obj map[string]any) {
	tlsSetting, _ := stream["tlsSettings"].(map[string]any)
	alpns, _ := tlsSetting["alpn"].([]any)
	if len(alpns) > 0 {
		var alpn []string
		for _, a := range alpns {
			alpn = append(alpn, a.(string))
		}
		obj["alpn"] = strings.Join(alpn, ",")
	}
	if sniValue, ok := searchKey(tlsSetting, "serverName"); ok {
		obj["sni"], _ = sniValue.(string)
	}

	tlsSettings, _ := searchKey(tlsSetting, "settings")
	if tlsSetting != nil {
		if fpValue, ok := searchKey(tlsSettings, "fingerprint"); ok {
			obj["fp"], _ = fpValue.(string)
		}
	}
}

func applyShareRealityParams(stream map[string]any, params map[string]string) {
	params["security"] = "reality"
	realitySetting, _ := stream["realitySettings"].(map[string]any)
	realitySettings, _ := searchKey(realitySetting, "settings")
	if realitySetting != nil {
		if sniValue, ok := searchKey(realitySetting, "serverNames"); ok {
			sNames, _ := sniValue.([]any)
			params["sni"] = sNames[random.Num(len(sNames))].(string)
		}
		if pbkValue, ok := searchKey(realitySettings, "publicKey"); ok {
			params["pbk"], _ = pbkValue.(string)
		}
		if sidValue, ok := searchKey(realitySetting, "shortIds"); ok {
			shortIds, _ := sidValue.([]any)
			params["sid"] = shortIds[random.Num(len(shortIds))].(string)
		}
		if fpValue, ok := searchKey(realitySettings, "fingerprint"); ok {
			if fp, ok := fpValue.(string); ok && len(fp) > 0 {
				params["fp"] = fp
			}
		}
		if pqvValue, ok := searchKey(realitySettings, "mldsa65Verify"); ok {
			if pqv, ok := pqvValue.(string); ok && len(pqv) > 0 {
				params["pqv"] = pqv
			}
		}
		params["spx"] = "/" + random.Seq(15)
	}
}

func buildVmessLink(obj map[string]any) string {
	jsonStr, _ := json.MarshalIndent(obj, "", "  ")
	return "vmess://" + base64.StdEncoding.EncodeToString(jsonStr)
}

func cloneVmessShareObj(baseObj map[string]any, newSecurity string) map[string]any {
	newObj := map[string]any{}
	for key, value := range baseObj {
		if !(newSecurity == "none" && (key == "alpn" || key == "sni" || key == "fp")) {
			newObj[key] = value
		}
	}
	return newObj
}

func (s *SubService) buildVmessExternalProxyLinks(externalProxies []any, baseObj map[string]any, inbound *model.Inbound, email string) string {
	var links strings.Builder
	for index, externalProxy := range externalProxies {
		ep, _ := externalProxy.(map[string]any)
		newSecurity, _ := ep["forceTls"].(string)
		newObj := cloneVmessShareObj(baseObj, newSecurity)
		newObj["ps"] = s.genRemark(inbound, email, ep["remark"].(string))
		newObj["add"] = ep["dest"].(string)
		newObj["port"] = int(ep["port"].(float64))

		if newSecurity != "same" {
			newObj["tls"] = newSecurity
		}
		if index > 0 {
			links.WriteString("\n")
		}
		links.WriteString(buildVmessLink(newObj))
	}
	return links.String()
}

func buildLinkWithParams(link string, params map[string]string, fragment string) string {
	parsedURL, _ := url.Parse(link)
	q := parsedURL.Query()
	for k, v := range params {
		q.Add(k, v)
	}
	parsedURL.RawQuery = q.Encode()
	parsedURL.Fragment = fragment
	return parsedURL.String()
}

func buildLinkWithParamsAndSecurity(link string, params map[string]string, fragment, security string, omitTLSFields bool) string {
	parsedURL, _ := url.Parse(link)
	q := parsedURL.Query()
	for k, v := range params {
		if k == "security" {
			v = security
		}
		if omitTLSFields && (k == "alpn" || k == "sni" || k == "fp") {
			continue
		}
		q.Add(k, v)
	}
	parsedURL.RawQuery = q.Encode()
	parsedURL.Fragment = fragment
	return parsedURL.String()
}

func (s *SubService) buildExternalProxyURLLinks(
	externalProxies []any,
	params map[string]string,
	baseSecurity string,
	makeLink func(dest string, port int) string,
	makeRemark func(ep map[string]any) string,
) string {
	links := make([]string, 0, len(externalProxies))
	for _, externalProxy := range externalProxies {
		ep, _ := externalProxy.(map[string]any)
		newSecurity, _ := ep["forceTls"].(string)
		dest, _ := ep["dest"].(string)
		port := int(ep["port"].(float64))

		securityToApply := baseSecurity
		if newSecurity != "same" {
			securityToApply = newSecurity
		}

		links = append(
			links,
			buildLinkWithParamsAndSecurity(
				makeLink(dest, port),
				params,
				makeRemark(ep),
				securityToApply,
				newSecurity == "none",
			),
		)
	}
	return strings.Join(links, "\n")
}

func cloneStringMap(source map[string]string) map[string]string {
	cloned := make(map[string]string, len(source))
	maps.Copy(cloned, source)
	return cloned
}

// genRemark composes the node name a client displays: the inbound remark, the
// email and a per-protocol extra, in the operator's configured order, plus the
// remaining traffic and days when Show Info is on.
//
// Any of the three parts can be empty and the order is configurable (the panel lets
// the inbound remark be dropped entirely), so the name is NOT guaranteed to
// distinguish two memberships of one account on its own. That is why every exit
// runs through subScope.uniqueName rather than the composition trying to be unique
// by construction.
func (s *SubService) genRemark(inbound *model.Inbound, email string, extra string) string {
	separationChar := string(s.remarkModel[0])
	orderChars := s.remarkModel[1:]
	orders := map[byte]string{
		'i': "",
		'e': "",
		'o': "",
	}
	if len(email) > 0 {
		orders['e'] = email
	}
	if len(inbound.Remark) > 0 {
		orders['i'] = inbound.Remark
	}
	// "Other" is the per-protocol detail an exit carries: an external proxy's
	// remark, a transport marker, the fake-TLS label. It is also the slot that
	// carries the inbound's NAME for an operator who left the inbound out of the
	// model, because that operator named the inbound for exactly this reason —
	// renaming an inbound to "Germany" and finding the customer's configs still
	// reading "#Email" says the name went nowhere.
	//
	// Only when nothing else fills the slot, and only when the inbound is not
	// ALREADY part of the model: a model that names it once must not name it
	// twice ("Germany-Email-Germany" on a client whose inbound never changed).
	if len(extra) == 0 && !strings.ContainsRune(orderChars, 'i') && len(inbound.Remark) > 0 {
		extra = inbound.Remark
	}
	if len(extra) > 0 {
		orders['o'] = extra
	}

	var remark []string
	for i := 0; i < len(orderChars); i++ {
		char := orderChars[i]
		order, exists := orders[char]
		if exists && order != "" {
			remark = append(remark, order)
		}
	}

	if s.showInfo {
		// The account's own figures when it has an account, this inbound's preloaded
		// row otherwise. Reading the preload alone is what left an account served on
		// three inbounds showing its remaining traffic and days on ONE node and
		// nothing on the other two, since its single client_traffics row can only
		// name one of them.
		stats, statsExist := s.resolveTraffic(inbound, email, nil)

		// Get remained days
		if statsExist {
			if !stats.Enable {
				return s.scope.uniqueName(fmt.Sprintf("⛔️N/A%s%s", separationChar, strings.Join(remark, separationChar)), inbound, separationChar)
			}
			if vol := stats.Total - (stats.Up + stats.Down); vol > 0 {
				remark = append(remark, fmt.Sprintf("%s%s", common.FormatTraffic(vol), "📊"))
			}
			now := time.Now().Unix()
			switch exp := stats.ExpiryTime / 1000; {
			case exp > 0:
				remainingSeconds := exp - now
				days := remainingSeconds / 86400
				hours := (remainingSeconds % 86400) / 3600
				minutes := (remainingSeconds % 3600) / 60
				if days > 0 {
					if hours > 0 {
						remark = append(remark, fmt.Sprintf("%dD,%dH⏳", days, hours))
					} else {
						remark = append(remark, fmt.Sprintf("%dD⏳", days))
					}
				} else if hours > 0 {
					remark = append(remark, fmt.Sprintf("%dH⏳", hours))
				} else {
					remark = append(remark, fmt.Sprintf("%dM⏳", minutes))
				}
			case exp < 0:
				days := exp / -86400
				hours := (exp % -86400) / 3600
				minutes := (exp % -3600) / 60
				if days > 0 {
					if hours > 0 {
						remark = append(remark, fmt.Sprintf("%dD,%dH⏳", days, hours))
					} else {
						remark = append(remark, fmt.Sprintf("%dD⏳", days))
					}
				} else if hours > 0 {
					remark = append(remark, fmt.Sprintf("%dH⏳", hours))
				} else {
					remark = append(remark, fmt.Sprintf("%dM⏳", minutes))
				}
			}
		}
	}
	// Every exit goes through the namer: a node name that collides with one already
	// handed out in this response would REPLACE it in the client. See uniqueName.
	return s.scope.uniqueName(strings.Join(remark, separationChar), inbound, separationChar)
}

func searchKey(data any, key string) (any, bool) {
	switch val := data.(type) {
	case map[string]any:
		for k, v := range val {
			if k == key {
				return v, true
			}
			if result, ok := searchKey(v, key); ok {
				return result, true
			}
		}
	case []any:
		for _, v := range val {
			if result, ok := searchKey(v, key); ok {
				return result, true
			}
		}
	}
	return nil, false
}

// xhttpModeledKeys are the xhttpSettings keys the panel form models
// structurally. Anything else in the blob (a hand edit, xray's own nested
// `extra` object, a key from a newer core) is passed through to the client
// verbatim. Mirrors xHTTPStreamSettings.STRUCTURED_KEYS in
// web/assets/js/model/inbound.js.
var xhttpModeledKeys = map[string]struct{}{
	"path": {}, "host": {}, "headers": {}, "scMaxBufferedPosts": {},
	"scMaxEachPostBytes": {}, "scStreamUpServerSecs": {}, "noSSEHeader": {},
	"xPaddingBytes": {}, "mode": {}, "xPaddingObfsMode": {}, "xPaddingKey": {},
	"xPaddingHeader": {}, "xPaddingPlacement": {}, "xPaddingMethod": {},
	"uplinkHTTPMethod": {}, "sessionPlacement": {}, "sessionKey": {},
	"seqPlacement": {}, "seqKey": {}, "uplinkDataPlacement": {},
	"uplinkDataKey": {}, "uplinkChunkSize": {}, "noGRPCHeader": {},
	"scMinPostsIntervalMs": {}, "serverMaxHeaderBytes": {}, "xmux": {},
	"downloadSettings": {},
}

// xhttpShareDefaults is the value the xhttp form starts each field on. A share
// link only carries a field once the admin has actually moved it off this
// default: a stock xhttp inbound has to keep producing a short link (QR codes
// stop being scannable fast) and links handed out before this existed must not
// change.
//
// Numbers are float64 because these come out of encoding/json, so a value that
// is a string in the stored blob never compares equal to a numeric default and
// is (correctly) shared. Mirrors XHTTP_SHARE_DEFAULTS in inbound.js.
//
// SCALARS ONLY. The values here are compared against whatever the stored blob
// holds, and comparing two `any` values that both carry the same uncomparable
// dynamic type (a map, a slice) panics at runtime, which would take the whole
// subscription endpoint down. xmux and downloadSettings are objects and are
// therefore handled explicitly in collectXhttpShareFields, not from this table.
var xhttpShareDefaults = map[string]any{
	"scMaxBufferedPosts":   float64(30),
	"scMaxEachPostBytes":   "1000000",
	"scStreamUpServerSecs": "20-80",
	"uplinkChunkSize":      float64(0),
	"scMinPostsIntervalMs": "30",
	"serverMaxHeaderBytes": float64(0),
}

// xhttpShareFields are the plain scalar xhttp settings copied through as-is
// once they differ from xhttpShareDefaults (no default means "skip when
// empty"). The xPadding* / headers / noSSEHeader / noGRPCHeader fields need
// shaping and xmux / downloadSettings are objects, so collectXhttpShareFields
// handles all of those explicitly instead.
var xhttpShareFields = []string{
	"scMaxBufferedPosts", "scMaxEachPostBytes", "scStreamUpServerSecs",
	"uplinkHTTPMethod", "sessionPlacement", "sessionKey", "seqPlacement",
	"seqKey", "uplinkDataPlacement", "uplinkDataKey", "uplinkChunkSize",
	"scMinPostsIntervalMs", "serverMaxHeaderBytes",
}

// xhttpXmuxDefaults are xray's own xmux defaults, which are also what both
// panel forms start on. Mirrors XHTTP_XMUX_DEFAULTS in
// web/assets/js/model/inbound.js; the numbers are float64 for the same reason
// as in xhttpShareDefaults (they arrive through encoding/json).
var xhttpXmuxDefaults = map[string]any{
	"maxConcurrency":   "16-32",
	"maxConnections":   float64(0),
	"cMaxReuseTimes":   float64(0),
	"hMaxRequestTimes": "600-900",
	"hMaxReusableSecs": "1800-3000",
	"hKeepAlivePeriod": float64(0),
}

// normalizeXhttpXmux fills in every xmux key the stored blob left out, so the
// client is handed the same six values the panel form shows.
//
// A key that is PRESENT but empty is kept as-is rather than pushed back to the
// default. The core reads an empty Int32Range as 0 (ParseRangeString treats ""
// as zero, it does not reject it), and 0 is the only way to say "this strategy
// is off": clearing maxConcurrency is exactly how an admin switches to the
// maxConnections strategy, and the two settings are mutually exclusive. Unknown
// sub-keys (a newer core's cMaxLifetimeMs, a hand edit) ride along untouched.
//
// Mirrors xHTTPStreamSettings.normalizeXmux in web/assets/js/model/inbound.js.
func normalizeXhttpXmux(raw any) map[string]any {
	out := make(map[string]any, len(xhttpXmuxDefaults))
	for key, value := range xhttpXmuxDefaults {
		out[key] = value
	}
	src, ok := raw.(map[string]any)
	if !ok {
		return out
	}
	for key, value := range src {
		if value == nil {
			continue
		}
		out[key] = value
	}
	return out
}

// normalizeXhttpDownloadSettings reduces downloadSettings to "a non-empty JSON
// object, or nothing". A null, a scalar, an array or an empty object all mean
// not set, and the key then has to be omitted entirely rather than shared
// empty: xray builds a whole StreamConfig out of whatever is there, and an
// empty one is not the same thing as none. Mirrors
// xHTTPStreamSettings.normalizeDownloadSettings in inbound.js.
func normalizeXhttpDownloadSettings(raw any) map[string]any {
	obj, ok := raw.(map[string]any)
	if !ok || len(obj) == 0 {
		return nil
	}
	return obj
}

// collectXhttpShareFields gathers every xhttp setting a client has to match
// the server on, minus path / host / mode which the link already carries as
// its own top-level params.
//
// An xhttp client that guesses any of these wrong does not degrade, it fails.
// Before this existed only path / host / mode plus the xPadding* subset were
// propagated, so a server configured with a custom session/seq/uplink
// placement, an uplink HTTP method or extra headers silently diverged from the
// client: the client kept xray's defaults, hit the server and was rejected
// (the padding case logs "invalid padding" on the inbound; the client-visible
// symptom was "xhttp doesn't connect").
//
// Mirrored on the JS side by Inbound.collectXhttpShareFields in
// web/assets/js/model/inbound.js. The two generators have to agree key for
// key, because the panel's copy-link button and the subscription URL must not
// hand out two different configs for one inbound.
func collectXhttpShareFields(xhttp map[string]any) map[string]any {
	out := map[string]any{}
	if xhttp == nil {
		return out
	}

	// Unmodeled keys ride through verbatim.
	for key, value := range xhttp {
		if _, modeled := xhttpModeledKeys[key]; modeled {
			continue
		}
		out[key] = value
	}

	// xPaddingBytes is emitted even when it still holds the panel default,
	// which is what this generator has always done. Clients already in the
	// field read it, so narrowing it now would break working links.
	if xpb, ok := xhttp["xPaddingBytes"].(string); ok && len(xpb) > 0 {
		out["xPaddingBytes"] = xpb
	}
	if obfs, ok := xhttp["xPaddingObfsMode"].(bool); ok && obfs {
		out["xPaddingObfsMode"] = true
		// The obfs-mode-only fields: only populate the ones the admin
		// actually set, so xray-core falls back to its own defaults for
		// the rest instead of seeing spurious empty strings.
		for _, field := range []string{"xPaddingKey", "xPaddingHeader", "xPaddingPlacement", "xPaddingMethod"} {
			if v, ok := xhttp[field].(string); ok && len(v) > 0 {
				out[field] = v
			}
		}
	}

	if headers := normalizeXhttpHeaders(xhttp["headers"]); len(headers) > 0 {
		out["headers"] = headers
	}
	if noSSE, ok := xhttp["noSSEHeader"].(bool); ok && noSSE {
		out["noSSEHeader"] = true
	}
	if noGRPC, ok := xhttp["noGRPCHeader"].(bool); ok && noGRPC {
		out["noGRPCHeader"] = true
	}

	for _, field := range xhttpShareFields {
		value, present := xhttp[field]
		if !present || value == nil {
			continue
		}
		if s, isStr := value.(string); isStr && s == "" {
			continue
		}
		// reflect.DeepEqual and not ==: comparing two `any` values panics at
		// runtime when both hold the same uncomparable dynamic type, and the
		// values on the left come straight out of a stored blob that anyone
		// with panel access can hand-edit into a map or a slice. A panic here
		// takes the subscription endpoint down for every client, not just the
		// one inbound, so the comparison has to be one that cannot panic.
		if def, hasDefault := xhttpShareDefaults[field]; hasDefault && reflect.DeepEqual(value, def) {
			continue
		}
		out[field] = value
	}

	// xmux and downloadSettings are objects, so they stay out of the scalar
	// loop above and out of xhttpShareDefaults entirely (see the note there).
	//
	// xmux goes on the wire only once the admin has moved a knob off the stock
	// set, and then it goes whole: a partial xmux would leave the client
	// filling the gaps from its own defaults, which is the exact kind of silent
	// server/client divergence this function exists to prevent.
	if xmux := normalizeXhttpXmux(xhttp["xmux"]); !reflect.DeepEqual(xmux, xhttpXmuxDefaults) {
		out["xmux"] = xmux
	}

	// downloadSettings has no default at all, so it rides verbatim whenever it
	// is set. Except in stream-one mode, where the core rejects it outright
	// (transport_internet.go: `Can not use "downloadSettings" in "stream-one"
	// mode.`) and rejects the entire config with it. The panel will not save
	// that combination, but a blob hand-edited outside the panel can still hold
	// it, and a link no client can build is worse than a link that quietly
	// drops one key.
	if download := normalizeXhttpDownloadSettings(xhttp["downloadSettings"]); download != nil {
		if mode, _ := xhttp["mode"].(string); mode != "stream-one" {
			out["downloadSettings"] = download
		}
	}

	return out
}

// normalizeXhttpHeaders flattens a stored headers map to the name -> single
// string shape xray expects on the client side. The panel always writes that
// shape, but an imported or hand-edited inbound can carry the multi-value
// name -> [v1, v2] form; the panel form collapses that to the last value when
// it loads (XrayCommonClass.toV2Headers), so do the same here rather than let
// the two generators disagree. Entries with an empty name or value are
// dropped, again matching toV2Headers.
func normalizeXhttpHeaders(raw any) map[string]any {
	headers, ok := raw.(map[string]any)
	if !ok {
		return nil
	}
	out := make(map[string]any, len(headers))
	for name, value := range headers {
		if name == "" {
			continue
		}
		switch v := value.(type) {
		case string:
			if v != "" {
				out[name] = v
			}
		case []any:
			if len(v) == 0 {
				continue
			}
			if last, isStr := v[len(v)-1].(string); isStr && last != "" {
				out[name] = last
			}
		}
	}
	return out
}

// applyXhttpShareParams writes the xhttp settings into the URL query params of
// a vless:// / trojan:// / ss:// link. Two encodings are used so every popular
// client can read at least one:
//
//   - x_padding_bytes=<range>  flat param, understood by sing-box and its
//     derivatives (Podkop, OpenWRT sing-box, Karing, NekoBox) which never
//     look inside `extra`.
//   - extra=<url-encoded-json> the whole xhttp object, which is how xray-core
//     clients (v2rayNG, Happ, Furious, Exclave) pick it up.
func applyXhttpShareParams(xhttp map[string]any, params map[string]string) {
	if xhttp == nil {
		return
	}

	if xpb, ok := xhttp["xPaddingBytes"].(string); ok && len(xpb) > 0 {
		params["x_padding_bytes"] = xpb
	}

	extra := collectXhttpShareFields(xhttp)
	if len(extra) > 0 {
		if b, err := marshalShareJSON(extra); err == nil {
			params["extra"] = string(b)
		}
	}
}

// marshalShareJSON writes JSON the way JavaScript's JSON.stringify does.
// encoding/json escapes the three HTML-significant characters (less-than,
// greater-than, ampersand) into their \u form by default, which would make
// this blob differ byte for byte from the one the panel's copy-link button
// builds for the very same inbound. One header value carrying an ampersand
// is enough to trigger it.
func marshalShareJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

var kcpMaskToHeaderType = map[string]string{
	"header-dns":       "dns",
	"header-dtls":      "dtls",
	"header-srtp":      "srtp",
	"header-utp":       "utp",
	"header-wechat":    "wechat-video",
	"header-wireguard": "wireguard",
}

var validFinalMaskUDPTypes = map[string]struct{}{
	"salamander":       {},
	"mkcp-aes128gcm":   {},
	"header-dns":       {},
	"header-dtls":      {},
	"header-srtp":      {},
	"header-utp":       {},
	"header-wechat":    {},
	"header-wireguard": {},
	"mkcp-original":    {},
	"xdns":             {},
	"xicmp":            {},
	"noise":            {},
	"header-custom":    {},
}

var validFinalMaskTCPTypes = map[string]struct{}{
	"header-custom": {},
	"fragment":      {},
	"sudoku":        {},
}

// applyKcpShareParams reconstructs legacy KCP share-link fields from either
// the historical kcpSettings.header/seed shape or the current finalmask model.
// This keeps subscription output compatible while avoiding panics when older
// keys are absent from modern inbounds.
func applyKcpShareParams(stream map[string]any, params map[string]string) {
	extractKcpShareFields(stream).applyToParams(params)
}

func applyKcpShareObj(stream map[string]any, obj map[string]any) {
	extractKcpShareFields(stream).applyToObj(obj)
}

type kcpShareFields struct {
	headerType string
	seed       string
	mtu        int
	tti        int
}

func (f kcpShareFields) applyToParams(params map[string]string) {
	if f.headerType != "" && f.headerType != "none" {
		params["headerType"] = f.headerType
	}
	setStringParam(params, "seed", f.seed)
	setIntParam(params, "mtu", f.mtu)
	setIntParam(params, "tti", f.tti)
}

func (f kcpShareFields) applyToObj(obj map[string]any) {
	if f.headerType != "" && f.headerType != "none" {
		obj["type"] = f.headerType
	}
	setStringField(obj, "path", f.seed)
	setIntField(obj, "mtu", f.mtu)
	setIntField(obj, "tti", f.tti)
}

func extractKcpShareFields(stream map[string]any) kcpShareFields {
	fields := kcpShareFields{headerType: "none"}

	if kcp, ok := stream["kcpSettings"].(map[string]any); ok {
		if header, ok := kcp["header"].(map[string]any); ok {
			if value, ok := header["type"].(string); ok && value != "" {
				fields.headerType = value
			}
		}
		if value, ok := kcp["seed"].(string); ok && value != "" {
			fields.seed = value
		}
		if value, ok := readPositiveInt(kcp["mtu"]); ok {
			fields.mtu = value
		}
		if value, ok := readPositiveInt(kcp["tti"]); ok {
			fields.tti = value
		}
	}

	for _, rawMask := range normalizedFinalMaskUDPMasks(stream["finalmask"]) {
		mask, _ := rawMask.(map[string]any)
		if mask == nil {
			continue
		}
		maskType, _ := mask["type"].(string)
		if mapped, ok := kcpMaskToHeaderType[maskType]; ok {
			fields.headerType = mapped
			continue
		}

		switch maskType {
		case "mkcp-original":
			fields.seed = ""
		case "mkcp-aes128gcm":
			fields.seed = ""
			settings, _ := mask["settings"].(map[string]any)
			if value, ok := settings["password"].(string); ok && value != "" {
				fields.seed = value
			}
		}
	}

	return fields
}

func readPositiveInt(value any) (int, bool) {
	switch number := value.(type) {
	case int:
		return number, number > 0
	case int32:
		return int(number), number > 0
	case int64:
		return int(number), number > 0
	case float32:
		parsed := int(number)
		return parsed, parsed > 0
	case float64:
		parsed := int(number)
		return parsed, parsed > 0
	default:
		return 0, false
	}
}

func setStringParam(params map[string]string, key, value string) {
	if value == "" {
		delete(params, key)
		return
	}
	params[key] = value
}

func setIntParam(params map[string]string, key string, value int) {
	if value <= 0 {
		delete(params, key)
		return
	}
	params[key] = fmt.Sprintf("%d", value)
}

func setStringField(obj map[string]any, key, value string) {
	if value == "" {
		delete(obj, key)
		return
	}
	obj[key] = value
}

func setIntField(obj map[string]any, key string, value int) {
	if value <= 0 {
		delete(obj, key)
		return
	}
	obj[key] = value
}

// applyFinalMaskParams exports the finalmask payload as the compact
// `fm=<json>` share-link field used by v2rayN-compatible clients.
func applyFinalMaskParams(finalmask map[string]any, params map[string]string) {
	if fm, ok := marshalFinalMask(finalmask); ok {
		params["fm"] = fm
	}
}

func applyFinalMaskObj(finalmask map[string]any, obj map[string]any) {
	if fm, ok := marshalFinalMask(finalmask); ok {
		obj["fm"] = fm
	}
}

func marshalFinalMask(finalmask map[string]any) (string, bool) {
	normalized := normalizeFinalMask(finalmask)
	if !hasFinalMaskContent(normalized) {
		return "", false
	}
	b, err := json.Marshal(normalized)
	if err != nil || len(b) == 0 || string(b) == "null" {
		return "", false
	}
	return string(b), true
}

func normalizeFinalMask(finalmask map[string]any) map[string]any {
	tcpMasks := normalizedFinalMaskTCPMasks(finalmask)
	udpMasks := normalizedFinalMaskUDPMasks(finalmask)
	quicParams, hasQuicParams := finalmask["quicParams"].(map[string]any)

	if len(tcpMasks) == 0 && len(udpMasks) == 0 && !hasQuicParams {
		return nil
	}

	result := map[string]any{}
	if len(tcpMasks) > 0 {
		result["tcp"] = tcpMasks
	}
	if len(udpMasks) > 0 {
		result["udp"] = udpMasks
	}
	if hasQuicParams && len(quicParams) > 0 {
		result["quicParams"] = quicParams
	}
	return result
}

func normalizedFinalMaskTCPMasks(value any) []any {
	finalmask, _ := value.(map[string]any)
	if finalmask == nil {
		return nil
	}
	rawMasks, _ := finalmask["tcp"].([]any)
	if len(rawMasks) == 0 {
		return nil
	}

	normalized := make([]any, 0, len(rawMasks))
	for _, rawMask := range rawMasks {
		mask, _ := rawMask.(map[string]any)
		if mask == nil {
			continue
		}
		maskType, _ := mask["type"].(string)
		if _, ok := validFinalMaskTCPTypes[maskType]; !ok || maskType == "" {
			continue
		}

		normalizedMask := map[string]any{"type": maskType}
		if settings, ok := mask["settings"].(map[string]any); ok && len(settings) > 0 {
			normalizedMask["settings"] = settings
		}
		normalized = append(normalized, normalizedMask)
	}

	if len(normalized) == 0 {
		return nil
	}
	return normalized
}

func normalizedFinalMaskUDPMasks(value any) []any {
	finalmask, _ := value.(map[string]any)
	if finalmask == nil {
		return nil
	}
	rawMasks, _ := finalmask["udp"].([]any)
	if len(rawMasks) == 0 {
		return nil
	}

	normalized := make([]any, 0, len(rawMasks))
	for _, rawMask := range rawMasks {
		mask, _ := rawMask.(map[string]any)
		if mask == nil {
			continue
		}
		maskType, _ := mask["type"].(string)
		if _, ok := validFinalMaskUDPTypes[maskType]; !ok || maskType == "" {
			continue
		}

		normalizedMask := map[string]any{"type": maskType}
		if settings, ok := mask["settings"].(map[string]any); ok && len(settings) > 0 {
			normalizedMask["settings"] = settings
		}
		normalized = append(normalized, normalizedMask)
	}

	if len(normalized) == 0 {
		return nil
	}
	return normalized
}

func hasFinalMaskContent(value any) bool {
	switch v := value.(type) {
	case nil:
		return false
	case string:
		return len(v) > 0
	case map[string]any:
		for _, item := range v {
			if hasFinalMaskContent(item) {
				return true
			}
		}
		return false
	case []any:
		return slices.ContainsFunc(v, hasFinalMaskContent)
	default:
		return true
	}
}

func searchHost(headers any) string {
	data, _ := headers.(map[string]any)
	for k, v := range data {
		if strings.EqualFold(k, "host") {
			switch v.(type) {
			case []any:
				hosts, _ := v.([]any)
				if len(hosts) > 0 {
					return hosts[0].(string)
				} else {
					return ""
				}
			case any:
				return v.(string)
			}
		}
	}

	return ""
}

// PageData is a view model for subpage.html
// PageData contains data for rendering the subscription information page.
type PageData struct {
	Host     string
	BasePath string
	SId      string
	Download string
	Upload   string
	Total    string
	Used     string
	Remained string
	Expire   int64
	// ExpireDelayDays is "N days from first use" for an account whose deadline is
	// stored as a NEGATIVE expiry (the clock has not started), and 0 when Expire is
	// a real deadline or the account never expires. The template renders it in place
	// of "No expiry" so the page agrees with the panel.
	ExpireDelayDays int64
	LastOnline      int64
	Datepicker      string
	DownloadByte    int64
	UploadByte      int64
	TotalByte       int64
	SubUrl          string
	SubJsonUrl      string
	SubClashUrl     string
	Result          []string
	Configs         []SubConfigLink
}

// ResolveRequest extracts scheme and host info from request/headers consistently.
// ResolveRequest extracts scheme, host, and header information from an HTTP request.
func (s *SubService) ResolveRequest(c *gin.Context) (scheme string, host string, hostWithPort string, hostHeader string) {
	// scheme
	scheme = "http"
	if c.Request.TLS != nil || strings.EqualFold(c.GetHeader("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}

	// base host (no port)
	if h, err := getHostFromXFH(c.GetHeader("X-Forwarded-Host")); err == nil && h != "" {
		host = h
	}
	if host == "" {
		host = c.GetHeader("X-Real-IP")
	}
	if host == "" {
		var err error
		host, _, err = net.SplitHostPort(c.Request.Host)
		if err != nil {
			host = c.Request.Host
		}
	}

	// host:port for URLs
	hostWithPort = c.GetHeader("X-Forwarded-Host")
	if hostWithPort == "" {
		hostWithPort = c.Request.Host
	}
	if hostWithPort == "" {
		hostWithPort = host
	}

	// header display host
	hostHeader = c.GetHeader("X-Forwarded-Host")
	if hostHeader == "" {
		hostHeader = c.GetHeader("X-Real-IP")
	}
	if hostHeader == "" {
		hostHeader = host
	}
	return
}

// BuildURLs constructs absolute subscription and JSON subscription URLs for a given subscription ID.
// It prioritizes configured URIs, then individual settings, and finally falls back to request-derived components.
func (s *SubService) BuildURLs(scheme, hostWithPort, subPath, subJsonPath, subClashPath, subId string) (subURL, subJsonURL, subClashURL string) {
	if subId == "" {
		return "", "", ""
	}

	configuredSubURI, _ := s.settingService.GetSubURI()
	configuredSubJsonURI, _ := s.settingService.GetSubJsonURI()
	configuredSubClashURI, _ := s.settingService.GetSubClashURI()

	var baseScheme, baseHostWithPort string
	if configuredSubURI == "" || configuredSubJsonURI == "" || configuredSubClashURI == "" {
		baseScheme, baseHostWithPort = s.getBaseSchemeAndHost(scheme, hostWithPort)
	}

	subURL = s.buildSingleURL(configuredSubURI, baseScheme, baseHostWithPort, subPath, subId)
	subJsonURL = s.buildSingleURL(configuredSubJsonURI, baseScheme, baseHostWithPort, subJsonPath, subId)
	subClashURL = s.buildSingleURL(configuredSubClashURI, baseScheme, baseHostWithPort, subClashPath, subId)

	return subURL, subJsonURL, subClashURL
}

// getBaseSchemeAndHost determines the base scheme and host from settings or falls back to request values
func (s *SubService) getBaseSchemeAndHost(requestScheme, requestHostWithPort string) (string, string) {
	subDomain, err := s.settingService.GetSubDomain()
	if err != nil || subDomain == "" {
		return requestScheme, requestHostWithPort
	}

	// Get port and TLS settings
	subPort, _ := s.settingService.GetSubPort()
	subKeyFile, _ := s.settingService.GetSubKeyFile()
	subCertFile, _ := s.settingService.GetSubCertFile()

	// Determine scheme from TLS configuration
	scheme := "http"
	if subKeyFile != "" && subCertFile != "" {
		scheme = "https"
	}

	// Build host:port, always include port for clarity
	hostWithPort := fmt.Sprintf("%s:%d", subDomain, subPort)

	return scheme, hostWithPort
}

// buildSingleURL constructs a single URL using configured URI or base components
func (s *SubService) buildSingleURL(configuredURI, baseScheme, baseHostWithPort, basePath, subId string) string {
	if configuredURI != "" {
		return s.joinPathWithID(configuredURI, subId)
	}

	baseURL := fmt.Sprintf("%s://%s", baseScheme, baseHostWithPort)
	return s.joinPathWithID(baseURL+basePath, subId)
}

// joinPathWithID safely joins a base path with a subscription ID
func (s *SubService) joinPathWithID(basePath, subId string) string {
	if strings.HasSuffix(basePath, "/") {
		return basePath + subId
	}
	return basePath + "/" + subId
}

// BuildPageData parses header and prepares the template view model.
// BuildPageData constructs page data for rendering the subscription information page.
func (s *SubService) BuildPageData(subId string, hostHeader string, traffic xray.ClientTraffic, lastOnline int64, subs []string, subURL, subJsonURL, subClashURL string, basePath string) PageData {
	download := common.FormatTraffic(traffic.Down)
	upload := common.FormatTraffic(traffic.Up)
	total := "∞"
	used := common.FormatTraffic(traffic.Up + traffic.Down)
	remained := ""
	if traffic.Total > 0 {
		total = common.FormatTraffic(traffic.Total)
		left := max(traffic.Total-(traffic.Up+traffic.Down), 0)
		remained = common.FormatTraffic(left)
	}

	return PageData{
		Host:         hostHeader,
		BasePath:     basePath,
		SId:          subId,
		Download:     download,
		Upload:       upload,
		Total:        total,
		Used:         used,
		Remained:     remained,
		Expire:       traffic.ExpiryTime / 1000,
		LastOnline:   lastOnline,
		Datepicker:   s.resolveDatepicker(),
		DownloadByte: traffic.Down,
		UploadByte:   traffic.Up,
		TotalByte:    traffic.Total,
		SubUrl:       subURL,
		SubJsonUrl:   subJsonURL,
		SubClashUrl:  subClashURL,
		Result:       subs,
	}
}

func getHostFromXFH(s string) (string, error) {
	if strings.Contains(s, ":") {
		realHost, _, err := net.SplitHostPort(s)
		if err != nil {
			return "", err
		}
		return realHost, nil
	}
	return s, nil
}

// ---------------------------------------------------------------------------
// Node federation: links for accounts the hub provisioned on REMOTE nodes'
// inbounds. The account's credential and stream settings come from the
// snapshot the hub captured at creation (a full remote inbound row); the dial
// address is rewritten to the node's public host, which is what makes the
// customer's app reach the node instead of this panel.
// ---------------------------------------------------------------------------

// NewSubServiceForFederation builds a SubService for one-off link generation
// against inbounds owned by remote nodes: it dials publicHost and uses the
// provided inbound service only to parse credential entries out of the
// settings blobs.
//
// The remark model is NOT optional here. genRemark reads its FIRST BYTE as the
// separator between the parts of a node's name, so an empty model panics the
// request instead of composing a name. The panel's own subscription service gets
// the model from the settings at start-up; the federation service has to do the
// same, or every node link is a crash. The default matches the panel's own
// fallback ("-ieo": inbound remark, email, extra).
func NewSubServiceForFederation(inboundSvc service.InboundService, publicHost string) *SubService {
	s := &SubService{
		inboundService: inboundSvc,
		settingService: service.SettingService{},
		address:        publicHost,
	}
	remarkModel, err := s.settingService.GetRemarkModel()
	if err != nil || strings.TrimSpace(remarkModel) == "" {
		remarkModel = "-ieo"
	}
	s.remarkModel = remarkModel
	if showInfo, err := s.settingService.GetSubShowInfo(); err == nil {
		s.showInfo = showInfo
	}
	return s
}

// nodeHostFromBaseUrl answers the address a customer's app dials for a node's
// inbounds: the host of the node's panel base url (a domain like
// pro.uniqueme.ir or a bare IP like 141.0.11.200), with no scheme or port —
// the port is the inbound's own, carried in the snapshot.
func nodeHostFromBaseUrl(baseUrl string) string {
	baseUrl = strings.TrimSpace(baseUrl)
	if baseUrl == "" {
		return ""
	}
	// The stored value is documented as a scheme-ful base, but an operator (or an
	// auto-discovery that stored a bare IP) can hand us "1.2.3.4" or
	// "1.2.3.4:2053". url.Parse reads the first form as a path and the second as
	// scheme "1.2.3.4", both with an empty Hostname — so the link fell back to the
	// snapshot's own listen and shipped nothing. Prefixing "//" makes both parse
	// as an authority, which is what they are.
	if !strings.Contains(baseUrl, "://") {
		baseUrl = "//" + baseUrl
	}
	u, err := url.Parse(baseUrl)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// NodeAccountLink builds the importable link for one hub-owned account hosted
// on a remote node's inbound, from the snapshot captured when the hub created
// it. The snapshot's listen address is whatever the node binds locally, so it
// is rewritten to the node's public host before the panel's own link
// generator runs — one code path for every protocol, local and remote alike.
//
// The node's public host comes from the Node row's BaseUrl. When that is blank
// (a node added before BaseUrl auto-discovery, or one whose poll has not yet
// filled it in), the link would dial nothing and the subscription would show
// "No inbounds" even though the account exists on the node. Fall back to the
// snapshot's own listen address so the account still produces a working link
// the moment the node's IP is reachable; the poller's auto-discovery then
// upgrades the BaseUrl on the next cycle.
func (s *SubService) NodeAccountLink(na *model.NodeAccount) string {
	var inb model.Inbound
	if err := json.Unmarshal([]byte(na.InboundSnapshot), &inb); err != nil {
		return ""
	}
	// The caller may hand us a row saved a moment ago, before any Preload ran
	// (the Nodes page's provision route does exactly that). Without the node row
	// there is no BaseUrl, and the fallback below would either use a local bind
	// address or refuse — which is how a freshly provisioned account answered
	// "No inbounds" until the page was reloaded. Load it here rather than relying
	// on every caller to preload.
	node := na.Node
	if node.Id == 0 && na.NodeId > 0 {
		if err := database.GetDB().First(&node, na.NodeId).Error; err != nil {
			node = na.Node
		}
	}
	host := nodeHostFromBaseUrl(node.BaseUrl)
	if host == "" {
		// No discovered BaseUrl yet. The snapshot's listen is the node's LOCAL
		// bind address, NOT a dial target the customer can reach: it is either
		// a private address (10.0.0.5), a loopback (127.0.0.1), or a
		// wildcard bind (0.0.0.0) that means "all interfaces" and names no
		// address at all.
		//
		// Falling back to it shipped links the customer's app could not
		// connect to, and disclosed the node's internal address. So the link
		// is omitted until the node's public host is known: the poll
		// auto-discovers it (web/service/node.go), and the account appears in
		// the subscription on the next refresh.
		//
		// A node whose operator only typed a name and a token has no BaseUrl
		// until the first successful poll, so this is a transient state, not a
		// permanent loss.
		if inb.Listen == "" || inb.Listen == "0.0.0.0" || inb.Listen == "::" || inb.Listen == "::0" {
			return ""
		}
		logger.Warning("node account", na.Email, ": the node has no known public address yet, so no link was generated")
		return ""
	}
	// A per-call service: the dial-address override must never touch a shared
	// instance (the subscriber router builds one SubService at start-up and
	// serves every poll from it).
	//
	// The scope is per-CALL as well, because it holds maps: a shared instance
	// would race two concurrent link requests into a "concurrent map write"
	// panic. A fresh scope per link also gives the link its own name registry
	// and its own identity-wide traffic read, which is what puts the account's
	// remaining quota on a node-hosted node name.
	svc := &SubService{
		inboundService: s.inboundService,
		settingService: s.settingService,
		showInfo:       s.showInfo,
		remarkModel:    s.remarkModel,
		address:        host,
		scope:          newSubScope(),
	}
	inb.Listen = host
	return svc.getLink(&inb, na.Email)
}

// nodeAccountTraffic resolves the figures a node-hosted membership contributes
// to the response's aggregation.
//
// The federation path appended a node account's LINK and nothing else, so a
// customer whose account lived only on a node read "∞ Unlimited, no expiry" on
// the subscriber page — the one screen the quota is a promise on — while the
// panel beside it showed 10.00GB in 30 days. The figures are resolved through
// the same identity path every local membership uses (the hub's account, then
// the hub's traffic row), with the node-account row's stored plan as the last
// word: that row is written at provisioning time from what the hub sent the
// node, so it still answers for a hub whose projection the previous build left
// neutral.
func (s *SubService) nodeAccountTraffic(na *model.NodeAccount) (xray.ClientTraffic, bool) {
	if na == nil {
		return xray.ClientTraffic{}, false
	}
	fallback := xray.ClientTraffic{
		Email:      na.Email,
		Total:      na.TotalGB,
		ExpiryTime: na.ExpiryTime,
	}
	row, ok := s.scope.traffic(na.Email, &fallback)
	if !ok {
		// scope.traffic answers false only for no scope at all, which a
		// subscription response never has. The stored plan stands.
		return fallback, true
	}
	return row, true
}

// nodeSubEntry is one node-hosted account prepared for a STRUCTURED
// subscription (Clash / JSON): the inbound snapshot with its listen rewritten
// to the node's public host, plus the client that carries the account, plus the
// ownership row the figures are resolved from.
type nodeSubEntry struct {
	inbound *model.Inbound
	client  model.Client
	account *model.NodeAccount
}

// nodeSubscriptionEntries returns the node-hosted accounts of a subscription,
// prepared for the Clash and JSON subscriptions.
//
// Those two subscriptions are built from getInboundsBySubId, which only sees
// LOCAL inbounds. A node-only account therefore got an EMPTY Clash/JSON
// subscription — a 400 "Error!" for a customer whose account is live — and a
// mixed local+node account silently lost every node proxy. Only the raw link
// subscription carried node entries.
//
// The node's public host comes from the Node row's BaseUrl. The snapshot's own
// listen is the node's LOCAL bind address, which the customer cannot dial, so
// it is never used here.
func (s *SubService) nodeSubscriptionEntries(subId string) []nodeSubEntry {
	nodeAccounts, err := s.nodeAccountsBySubId(subId)
	if err != nil || len(nodeAccounts) == 0 {
		return nil
	}
	out := make([]nodeSubEntry, 0, len(nodeAccounts))
	for i := range nodeAccounts {
		na := &nodeAccounts[i]
		// A disabled node's links would dial a panel the operator took offline.
		if !na.Node.Enable {
			continue
		}
		var inb model.Inbound
		if err := json.Unmarshal([]byte(na.InboundSnapshot), &inb); err != nil {
			continue
		}
		host := nodeHostFromBaseUrl(na.Node.BaseUrl)
		if host == "" {
			// The node's public address is not known yet (the poll
			// auto-discovers it). There is nothing honest to dial, so the entry
			// is left out until the next refresh.
			continue
		}
		clients, cerr := s.inboundService.GetClients(&inb)
		if cerr != nil {
			continue
		}
		idx := findClientIndex(clients, na.Email)
		if idx < 0 {
			continue
		}
		inb.Listen = host
		// The snapshot's stream settings may carry the node's OWN external
		// endpoints, which are addresses on the node's side of the link. The
		// structured subscriptions emit one entry per external endpoint, so
		// keeping them would publish the node's internal addresses; the node's
		// public host is the one dial target the customer has.
		var stream map[string]any
		if err := json.Unmarshal([]byte(inb.StreamSettings), &stream); err == nil {
			delete(stream, "externalProxy")
			if raw, err := json.Marshal(stream); err == nil {
				inb.StreamSettings = string(raw)
			}
		}
		out = append(out, nodeSubEntry{inbound: &inb, client: clients[idx], account: na})
	}
	return out
}

// nodeAccountsBySubId returns this subscription's node-hosted accounts with
// their nodes preloaded. A lookup error degrades to no node links, never to a
// broken subscription: the local inbounds are what the sub is about.
func (s *SubService) nodeAccountsBySubId(subId string) ([]model.NodeAccount, error) {
	subId = strings.TrimSpace(subId)
	if subId == "" {
		return nil, nil
	}
	db := database.GetDB()
	// The row's own sub_id is the fast path, but it cannot be the ONLY path: a
	// node account provisioned before the mint-on-save fix (or by a caller that
	// posted no subId) carries an empty one, and the subscription then answered
	// "No inbounds found with <subId>" while the account was live on the node. The
	// hub account row already stores the customer's subId, so resolve through the
	// account's email too. That also keeps a node account attached after an edit
	// rotated the client's subId, which is a legitimate state the old sub_id match
	// silently dropped.
	var exact, folded []string
	var accts []model.Account
	if err := db.Model(&model.Account{}).Select("email").Where("sub_id = ?", subId).Find(&accts).Error; err == nil {
		for i := range accts {
			e := strings.TrimSpace(accts[i].Email)
			if e == "" {
				continue
			}
			exact = append(exact, e)
			// The folded form is what SQLite's LOWER() can match. It folds ASCII
			// only, so the exact list is matched as well: a mixed-case email whose
			// non-ASCII part survives the fold is still found by its own spelling.
			folded = append(folded, strings.ToLower(e))
		}
	}
	q := db.Model(&model.NodeAccount{}).Preload("Node")
	switch {
	case len(exact) > 0:
		q = q.Where("sub_id = ? OR TRIM(email) IN ? OR LOWER(TRIM(email)) IN ?", subId, exact, folded)
	default:
		q = q.Where("sub_id = ?", subId)
	}
	var out []model.NodeAccount
	err := q.Order("id asc").Find(&out).Error
	return out, err
}
