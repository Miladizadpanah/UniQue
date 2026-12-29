package service

import (
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/logger"
	"github.com/mhsanaei/3x-ui/v2/xray"
)

// The account-centric view behind the Clients page.
//
// Everything else in the panel is organised by INBOUND: an account is found by
// opening the inbound that serves it. That made sense while an account lived on
// exactly one, and stopped making sense the moment one account could be on
// several, because there was then no page that showed the account itself.
//
// This is a read model and nothing more. Every mutation the page performs goes
// back through the existing addClient / updateClient / delClientByEmail /
// bulkUpdateClients routes with an inboundIds set, so there is ONE write path for
// clients and not two to keep in step.

// AccountMembershipView is one inbound an account is served on, named the way an
// operator recognises it rather than by id alone.
type AccountMembershipView struct {
	InboundId int    `json:"inboundId"`
	Protocol  string `json:"protocol"`
	Remark    string `json:"remark"`
	Port      int    `json:"port"`
	Enable    bool   `json:"enable"`
	Slot      *int   `json:"slot"`
	// Method is the shadowsocks cipher, and empty for every other protocol. It is
	// reported because a 2022-blake3 cipher refuses a user password that is not
	// base64 of its exact key length, so a form offering ONE password for an
	// account spanning several protocols has to generate it in the strict shape
	// whenever one of these is in the set. Every other protocol takes any string,
	// so the strict shape satisfies all of them at once.
	Method string `json:"method,omitempty"`
	// ClientId is the value THIS protocol addresses the account by, which is the
	// path parameter /updateClient/:clientId and /delClient/:clientId take.
	//
	// It is protocol-dependent (a uuid for vmess and vless, the password for
	// trojan and the credential VPNs, the auth for hysteria, the email only for
	// shadowsocks), so a caller cannot derive it from the email. Without it the
	// Clients page sent the email and every edit came back "empty client ID" for
	// all but one protocol.
	ClientId string `json:"clientId"`
}

// AccountCredentials is the account's own credential columns, reported ONLY for an
// account no inbound serves.
//
// Every other row leaves them out and the page reads them off the stored client
// entries instead (see loadCredentialsFrom in modals/client_membership_modal.html),
// because those entries are what the daemon actually authenticates and the two can
// legitimately differ - a 2022-blake3 membership holds a PSK minted for itself
// alone. An account on no inbound has no stored entry anywhere, so the columns are
// the only copy there is, and without them the edit form opens with every credential
// box blank. That is not cosmetic: ticking an inbound then mints a fresh credential
// for a field that only LOOKED empty, and every config the customer already
// installed stops authenticating.
//
// No new exposure. The same page already loads every inbound's settings blob to
// render the credentials in its expander, so this is the same data for the one kind
// of account that is in no blob.
type AccountCredentials struct {
	UUID        string `json:"uuid,omitempty"`
	Password    string `json:"password,omitempty"`
	VpnUsername string `json:"vpnUsername,omitempty"`
	Auth        string `json:"auth,omitempty"`
	Secret      string `json:"secret,omitempty"`
	NaiveUser   string `json:"naiveUsername,omitempty"`
	Security    string `json:"security,omitempty"`
}

// NodeMembershipView is one membership of an account on a REMOTE node's
// inbound. It is reported beside the local memberships so the Clients page can
// answer "where is this account served" for a client that lives only on nodes —
// before this, such an account read "not on any inbound" while its traffic
// flowed through the node. Link is precomputed server-side through the injected
// subscription builder, because the browser cannot turn a remote inbound
// snapshot plus a node host into an importable config.
type NodeMembershipView struct {
	NodeAccountId int    `json:"nodeAccountId"`
	NodeId        int    `json:"nodeId"`
	NodeName      string `json:"nodeName"`
	// InboundId is the inbound's id ON THE NODE, not a local inbound. It must
	// never be matched against the panel's own inbound ids.
	InboundId int    `json:"inboundId"`
	Protocol  string `json:"protocol"`
	Remark    string `json:"remark"`
	Port      int    `json:"port"`
	Enable    bool   `json:"enable"`
	ClientId  string `json:"clientId"`
	Link      string `json:"link"`
	// Server/Port/Username/Password/PSK describe the connection for the
	// username/password VPNs, which have no importable link. Link is empty for
	// exactly those; Linkable says which shape this row carries. See
	// NodeAccountConnection.
	Server       string `json:"server,omitempty"`
	Username     string `json:"username,omitempty"`
	Password     string `json:"password,omitempty"`
	PSK          string `json:"psk,omitempty"`
	HideUserPass bool   `json:"hideUserPass,omitempty"`
	Linkable     bool   `json:"linkable"`
	// Network is the transport half of the protocol label ("ws/TLS",
	// "tcp/Reality", ...), read out of the inbound snapshot. The local rows
	// print it inside their INFO block, and a node row that omitted it looked
	// like a different, poorer card for the same account.
	Network string `json:"network,omitempty"`
	// Up/Down/TotalGB/ExpiryTime are this membership's own counters and the
	// plan the hub provisioned it with. The Clients page prints per-membership
	// usage beside each local row; node rows need the same figures to match,
	// and the export card needs the quota to fill its Traffic line.
	Up         int64 `json:"up"`
	Down       int64 `json:"down"`
	TotalGB    int64 `json:"totalGB"`
	ExpiryTime int64 `json:"expiryTime"`
	// LastOnline is the node's own stamp for this membership (0 = never),
	// INCLUDING a stamp older than the online window: the Clients page needs
	// the real "11d" while Online stays windowed.
	// Online is that stamp inside the same window the node's status uses.
	LastOnline int64 `json:"lastOnline"`
	Online     bool  `json:"online"`
}

// AccountRow is one line of the Clients table.
type AccountRow struct {
	Id         int    `json:"id"`
	Email      string `json:"email"`
	Enable     bool   `json:"enable"`
	SubID      string `json:"subId"`
	Comment    string `json:"comment"`
	TotalGB    int64  `json:"totalGB"`    // bytes, despite the name
	ExpiryTime int64  `json:"expiryTime"` // ms; negative = delayed start
	Reset      int    `json:"reset"`
	LimitIP    int    `json:"limitIp"`
	// Upstream-parity account options (see model.Account), reported so the
	// client form edits them without a second read. ResetCount and
	// LastSubFetch are traffic-row state, filled from client_traffics below.
	LimitHwid       int    `json:"limitHwid"`
	TrafficReset    string `json:"trafficReset"`
	TrafficResetDay int    `json:"trafficResetDay"`
	ResetWeekday    int    `json:"resetWeekday"`
	ResetMax        int    `json:"resetMax"`
	ResetCount      int    `json:"resetCount"`
	Group           string `json:"group"`
	ForwardedPorts  string `json:"forwardedPorts"`
	WgDeviceLimit   int    `json:"wgDeviceLimit"`
	AdTag           string `json:"adTag"`
	LastSubFetch    int64  `json:"lastSubFetch"`
	// TgID is the Telegram chat the bot notifies. Reported so the Clients form can
	// edit it without a second read; 0 means the account is not linked.
	TgID int64 `json:"tgId"`
	// The three per-account limit OVERRIDES, reported so the client form can show
	// what is actually set without a second read.
	//
	// Pointers all the way out to the browser, and NOT omitempty. The form has to
	// tell "this account overrides the inbound with 0, meaning unlimited" from "this
	// account inherits whatever the inbound says", and those are the same value once
	// a nil becomes a 0. omitempty would collapse an explicit 0 into an absent key
	// and lose exactly that distinction; null on the wire is what the empty box in
	// the Limits tab reads back as.
	//
	// LimitIP above is the IP-limit override and is deliberately NOT one of these: it
	// is a plain int that predates the feature, where 0 already means "inherit" (see
	// resolveIPLimit).
	SpeedLimitDown    *int                    `json:"speedLimitDown"`
	SpeedLimitUp      *int                    `json:"speedLimitUp"`
	UserLimitOverride *int                    `json:"userLimitOverride"`
	Up                int64                   `json:"up"`
	Down              int64                   `json:"down"`
	Memberships       []AccountMembershipView `json:"memberships"`
	// NodeMemberships is the remote half of the same question: the node-hosted
	// accounts this hub owns for this email. Empty for a client that lives only
	// on local inbounds, which is still the common case.
	NodeMemberships []NodeMembershipView `json:"nodeMemberships"`
	// Credentials is set only when Memberships is empty. See AccountCredentials.
	Credentials *AccountCredentials `json:"credentials,omitempty"`
	// OwnedByReseller is the reseller's user id, or 0 for a house account. Shown
	// only to whoever may already see resellers.
	OwnedByReseller int `json:"ownedByReseller"`
}

// AccountListResult is one page of the Clients table.
type AccountListResult struct {
	Rows  []AccountRow `json:"rows"`
	Total int          `json:"total"` // rows matching the search, before paging
	Page  int          `json:"page"`
	Size  int          `json:"size"`
	// Sort echoes back the ordering that was actually applied, normalised. The menu
	// ticks its selected item from THIS rather than from what it asked for, so a key
	// the server does not know falls back visibly instead of leaving the menu
	// pointing at an ordering the list is not in.
	Sort string `json:"sort"`
}

// The orderings the Clients table offers. Each one is a COMPLETE ordering, not a
// field to be combined with a direction: "newest" already says which way it runs.
// That is why there is no dir parameter and no ascending/descending toggle - an
// operator picks an answer, not a column plus an arrow.
//
// Named constants because they cross the wire; clients.html uses these exact
// strings as its menu keys.
const (
	AccountSortNewest   = "newest"
	AccountSortOldest   = "oldest"
	AccountSortOnline   = "online"
	AccountSortEnabled  = "enable"
	AccountSortDisabled = "disable"
)

// ListAccounts returns the accounts the caller may see, filtered and paged.
//
// SCOPING IS THE WHOLE SECURITY SURFACE OF THIS ENDPOINT, and it fails closed.
// The underlying tables are panel-wide, so an unscoped list would hand every
// admin every other admin's customers and every reseller every other seller's:
//
//   - a super admin sees everything;
//   - a reseller sees ONLY the accounts they own (the ledger's OwnedEmails), which
//     is narrower than their inbound grants, because a shared inbound carries
//     other sellers' customers too;
//   - an ordinary admin sees accounts with at least one membership on an inbound
//     they hold, which is exactly what the Inbounds page already shows them.
func (s *AccountService) ListAccounts(user *model.User, page, size int, search, sortKey string, groupId int) (*AccountListResult, error) {
	if user == nil {
		// No identity, no rows. Never an unscoped list.
		return &AccountListResult{Rows: []AccountRow{}, Sort: AccountSortNewest}, nil
	}
	if page < 1 {
		page = 1
	}
	if size < 1 || size > 500 {
		size = 50
	}

	db := database.GetDB()

	var accounts []model.Account
	if err := db.Order("email ASC").Find(&accounts).Error; err != nil {
		return nil, err
	}

	memberships, err := s.membershipViews()
	if err != nil {
		return nil, err
	}
	// The node-hosted half of "where is this account served". One read for the
	// whole table, like membershipViews, so the page does not fan out per row.
	nodeMemberships, err := s.nodeMembershipViews()
	if err != nil {
		return nil, err
	}

	// Usage comes from client_traffics, which is one row per account panel-wide.
	usage := map[string]*xray.ClientTraffic{}
	var traffics []xray.ClientTraffic
	if err := db.Find(&traffics).Error; err != nil {
		return nil, err
	}
	for i := range traffics {
		usage[accountKey(traffics[i].Email)] = &traffics[i]
	}

	owner := map[string]int{}
	var ledger []model.ResellerClient
	if err := db.Find(&ledger).Error; err != nil {
		return nil, err
	}
	for _, rc := range ledger {
		owner[accountKey(rc.Email)] = rc.UserId
	}

	visible, err := s.visibilityFilter(user)
	if err != nil {
		return nil, err
	}

	needle := strings.ToLower(strings.TrimSpace(search))

	// A group is a saved VIEW the caller built over their own client list:
	// narrowing to it keeps the same ownership check (a caller may only open a
	// group they own) and hides every account that is not one of its members.
	// A deleted or foreign id silently shows the unfiltered list rather than
	// erroring - a filter is a view, and a dead view is just "no filter".
	groupMembers := map[int]bool{}
	if groupId > 0 {
		var group model.ClientGroup
		if err := db.Where("id = ? AND owner_id = ?", groupId, user.Id).First(&group).Error; err == nil {
			var members []model.ClientGroupMember
			if err := db.Where("group_id = ?", groupId).Find(&members).Error; err == nil {
				for _, m := range members {
					groupMembers[m.AccountId] = true
				}
			}
		}
	}

	rows := make([]AccountRow, 0, len(accounts))
	// When each account was created, for the newest/oldest orderings. Kept beside
	// the rows rather than added to AccountRow because nothing on the page renders
	// it: the table has no created column, and a field the browser never reads is a
	// field that goes stale without anyone noticing.
	createdAt := make(map[int]int64, len(accounts))
	for i := range accounts {
		account := &accounts[i]
		key := accountKey(account.Email)
		mine := memberships[account.Id]
		nodeMine := nodeMemberships[key]
		if !visible(account, mine, nodeMine) {
			continue
		}
		if needle != "" && !accountMatches(account, mine, nodeMine, needle) {
			continue
		}
		if len(groupMembers) > 0 && !groupMembers[account.Id] {
			continue
		}
		row := AccountRow{
			Id: account.Id, Email: account.Email, Enable: account.Enable,
			SubID: account.SubID, Comment: account.Comment,
			TotalGB: account.TotalGB, ExpiryTime: account.ExpiryTime,
			Reset: account.Reset, LimitIP: account.LimitIP, TgID: account.TgID,
			LimitHwid: account.LimitHwid, TrafficReset: account.TrafficReset,
			TrafficResetDay: account.TrafficResetDay, ResetWeekday: account.ResetWeekday,
			ResetMax: account.ResetMax, Group: account.Group,
			ForwardedPorts: account.ForwardedPorts, WgDeviceLimit: account.WgDeviceLimit,
			AdTag: account.AdTag,
			SpeedLimitDown: account.SpeedLimitDown, SpeedLimitUp: account.SpeedLimitUp,
			UserLimitOverride: account.UserLimitOverride,
			Memberships:       mine, NodeMemberships: nodeMine,
			OwnedByReseller: owner[key],
		}
		if len(mine) == 0 {
			// Nothing LOCAL serves it, so no settings blob carries its credentials
			// and this row is the only place the edit form can read them from. A
			// node-hosted account is in the same position: its credential lives in
			// the node's inbound, not in a local one, so the account row's columns
			// are still what the form must show.
			row.Credentials = &AccountCredentials{
				UUID: account.UUID, Password: account.Password,
				VpnUsername: account.VpnUsername, Auth: account.Auth,
				Secret: account.Secret, NaiveUser: account.NaiveUser,
				Security: account.Security,
			}
		}
		// client_traffics is one row per account panel-wide, and it is what the
		// enforcement paths actually read, so it wins over the account row for the
		// three fields both carry.
		//
		// Not belt-and-braces: several paths write settings.clients and
		// client_traffics without going through the accounts layer at all, the
		// depletion sweep in disableInvalidClients most of all. Reading enable off
		// the account row showed a depleted account as still on, days after the
		// data plane had cut it off.
		if t := usage[key]; t != nil {
			row.Up, row.Down = t.Up, t.Down
			row.Enable = t.Enable
			row.TotalGB = t.Total
			row.ExpiryTime = t.ExpiryTime
			row.ResetCount = t.ResetCount
			row.LastSubFetch = t.LastSubFetch
		}
		createdAt[account.Id] = account.CreatedAt
		rows = append(rows, row)
	}

	// Ordered BEFORE paging, which is the whole reason this is server-side. The
	// page only ever holds one slice of the list, so sorting in the browser would
	// order fifty rows out of two hundred and call it a sort.
	// The online set is fetched only when it is the ordering being asked for. It
	// reads the running core's in-memory session list, which is cheap but not free
	// of meaning: on a box where Xray never started it is empty, and every account
	// then sorts as offline rather than the call failing.
	online := map[string]bool{}
	if sortKey == AccountSortOnline {
		var inboundService InboundService
		for _, email := range inboundService.GetOnlineClients() {
			online[accountKey(email)] = true
		}
	}
	sortKey = sortAccountRows(rows, createdAt, online, sortKey)

	total := len(rows)
	start := (page - 1) * size
	if start > total {
		start = total
	}
	end := start + size
	if end > total {
		end = total
	}
	return &AccountListResult{
		Rows: rows[start:end], Total: total, Page: page, Size: size,
		Sort: sortKey,
	}, nil
}

// sortAccountRows orders the whole filtered list in place and returns the ordering
// it actually applied, which is what the caller echoes back.
//
// An unknown or empty key falls back to "newest" rather than erroring. A sort is a
// view preference, and refusing the request would leave an operator with an error
// toast instead of a list; the echoed key is how the menu learns which item to tick.
//
// EVERY comparison falls through to a unique tie-break, and that is load-bearing
// rather than tidy. Paging is applied to this slice immediately afterwards, so with
// an unstable order two accounts comparing equal could swap between the request for
// page 1 and the request for page 2, and the operator would see one of them twice
// and the other not at all. The three status orderings tie-break on email because
// that is the useful reading inside a group; the two age orderings tie-break on id,
// which is monotonic, so accounts created in the same millisecond still come back in
// the order they were made.
func sortAccountRows(rows []AccountRow, createdAt map[int]int64, online map[string]bool, sortKey string) string {
	switch sortKey {
	case AccountSortNewest, AccountSortOldest, AccountSortOnline,
		AccountSortEnabled, AccountSortDisabled:
	default:
		sortKey = AccountSortNewest
	}

	// Each case returns "is a before b" outright. Written as a full comparison per
	// ordering rather than a shared key function plus a direction flag, because these
	// are five different questions and only two of them are about the same value.
	less := func(a, b *AccountRow) bool {
		switch sortKey {
		case AccountSortOldest:
			if createdAt[a.Id] != createdAt[b.Id] {
				return createdAt[a.Id] < createdAt[b.Id]
			}
			return a.Id < b.Id
		case AccountSortOnline:
			// Connected right now first. Not a health question: an account can be
			// online AND nearly out of data, and this ordering answers only the
			// first half.
			ao, bo := online[accountKey(a.Email)], online[accountKey(b.Email)]
			if ao != bo {
				return ao
			}
			return accountKey(a.Email) < accountKey(b.Email)
		case AccountSortEnabled:
			if a.Enable != b.Enable {
				return a.Enable
			}
			return accountKey(a.Email) < accountKey(b.Email)
		case AccountSortDisabled:
			// The mirror of the one above, and the more useful of the pair: a
			// disabled account is the one an operator is looking for, because the
			// panel switches accounts off by itself when they expire or run out.
			if a.Enable != b.Enable {
				return b.Enable
			}
			return accountKey(a.Email) < accountKey(b.Email)
		default: // AccountSortNewest
			if createdAt[a.Id] != createdAt[b.Id] {
				return createdAt[a.Id] > createdAt[b.Id]
			}
			return a.Id > b.Id
		}
	}

	sort.SliceStable(rows, func(i, j int) bool { return less(&rows[i], &rows[j]) })
	return sortKey
}

// membershipViews maps every account id to the inbounds serving it, named.
func (s *AccountService) membershipViews() (map[int][]AccountMembershipView, error) {
	db := database.GetDB()

	var inbounds []model.Inbound
	if err := db.Model(&model.Inbound{}).
		Select("id", "protocol", "remark", "port", "enable").Find(&inbounds).Error; err != nil {
		return nil, err
	}
	byId := make(map[int]*model.Inbound, len(inbounds))
	for i := range inbounds {
		byId[inbounds[i].Id] = &inbounds[i]
	}

	// The settings blob of each inbound, so the protocol-correct identity can be
	// read off the stored entry rather than guessed.
	var full []model.Inbound
	if err := db.Model(&model.Inbound{}).Select("id", "protocol", "settings").Find(&full).Error; err != nil {
		return nil, err
	}
	identityByInbound := make(map[int]map[string]string, len(full))
	for i := range full {
		clients, ok := parseSettingsClients(full[i].Settings)
		if !ok {
			continue
		}
		m := map[string]string{}
		for _, entry := range clients {
			email, _ := entry["email"].(string)
			if accountKey(email) == "" {
				continue
			}
			key := clientIdentityKey(full[i].Protocol)
			if v, isStr := entry[key].(string); isStr {
				m[accountKey(email)] = v
			}
		}
		identityByInbound[full[i].Id] = m
	}

	var rows []model.AccountInbound
	if err := db.Order("inbound_id ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	emailById := map[int]string{}
	var accts []model.Account
	if err := db.Select("id", "email").Find(&accts).Error; err != nil {
		return nil, err
	}
	for i := range accts {
		emailById[accts[i].Id] = accts[i].Email
	}
	out := make(map[int][]AccountMembershipView, len(rows))
	for i := range rows {
		m := &rows[i]
		inbound, ok := byId[m.InboundId]
		if !ok {
			// A membership whose inbound is gone. Skipped rather than shown as a
			// blank row: nothing serves it, so it is not somewhere the account is.
			continue
		}
		view := AccountMembershipView{
			InboundId: inbound.Id, Protocol: string(inbound.Protocol),
			Remark: inbound.Remark, Port: inbound.Port, Enable: inbound.Enable,
			Slot: m.Slot,
		}
		if ids := identityByInbound[inbound.Id]; ids != nil {
			view.ClientId = ids[accountKey(emailById[m.AccountId])]
		}
		out[m.AccountId] = append(out[m.AccountId], view)
	}
	return out, nil
}

// inboundSnapshotNetwork renders the transport label a local membership prints
// in its INFO block ("ws/TLS", "tcp/Reality", ...) from the node's captured
// inbound snapshot. Plain transports carry no security suffix; an empty or
// non-JSON blob answers "" so the row simply omits the line, exactly as a local
// row without stream settings does.
func inboundSnapshotNetwork(inb *model.Inbound) string {
	if inb == nil || strings.TrimSpace(inb.StreamSettings) == "" {
		return ""
	}
	var ss struct {
		Network  string `json:"network"`
		Security string `json:"security"`
	}
	if json.Unmarshal([]byte(inb.StreamSettings), &ss) != nil {
		return ""
	}
	parts := make([]string, 0, 2)
	if net := strings.TrimSpace(ss.Network); net != "" {
		parts = append(parts, net)
	}
	switch strings.ToLower(strings.TrimSpace(ss.Security)) {
	case "tls":
		parts = append(parts, "TLS")
	case "reality":
		parts = append(parts, "Reality")
	}
	return strings.Join(parts, "/")
}

// nodeMembershipViews maps every account email to the node-hosted accounts the
// hub owns for it. The remote inbound's own details (protocol, remark, port)
// come from InboundSnapshot — the full inbound row captured when the account was
// provisioned — because the node's inbound has no local row to join against.
// The importable link is precomputed with the injected builder; a panel that
// never wired it simply reports an empty link.
func (s *AccountService) nodeMembershipViews() (map[string][]NodeMembershipView, error) {
	db := database.GetDB()
	var rows []model.NodeAccount
	if err := db.Preload("Node").Order("id asc").Find(&rows).Error; err != nil {
		return nil, err
	}
	// A node account that was provisioned before the hub kept an account row for
	// it is INVISIBLE to every account-centric reader: the Clients page walks
	// model.Account, so a client living only on a node never appeared at all.
	// The row is created here, on the way to the answer, because that is the
	// moment the hub learns the account exists. Best effort per row: one
	// conflicting email must not take the whole list down.
	missing := map[string]bool{}
	for i := range rows {
		key := accountKey(rows[i].Email)
		if key == "" {
			continue
		}
		var account model.Account
		err := db.Where("LOWER(TRIM(email)) = ?", key).First(&account).Error
		if err == nil {
			continue
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			continue
		}
		if missing[key] {
			continue
		}
		missing[key] = true
		if _, serr := (&AccountService{}).SaveAccountWithoutInbound(map[string]any{
			"email": rows[i].Email, "subId": rows[i].SubId, "enable": true,
		}); serr != nil {
			logger.Warning("node account", rows[i].Email, ": could not create the hub account row:", serr)
		}
	}
	out := make(map[string][]NodeMembershipView, len(rows))
	for i := range rows {
		na := &rows[i]
		view := NodeMembershipView{
			NodeAccountId: na.Id,
			NodeId:        na.NodeId,
			NodeName:      na.Node.Name,
			InboundId:     na.RemoteInboundId,
			ClientId:      na.ClientId,
			Enable:        na.Node.Enable,
			Link:          "",
		}
		var inb model.Inbound
		if json.Unmarshal([]byte(na.InboundSnapshot), &inb) == nil {
			view.Protocol = string(inb.Protocol)
			view.Remark = inb.Remark
			view.Port = inb.Port
			view.Network = inboundSnapshotNetwork(&inb)
			// A disabled node or a disabled remote inbound serves nobody; the
			// page shows the row dimmed rather than claiming it is live.
			view.Enable = view.Enable && inb.Enable
		}
		view.Up = na.Up
		view.Down = na.Down
		view.TotalGB = na.TotalGB
		view.ExpiryTime = na.ExpiryTime
		// The node's own liveness stamp for THIS membership (never the poll
		// clock), so the Clients page and the node's page agree about who is
		// connected. The age shown is the node's own stamp, including a stale
		// one ("11d"); only the ONLINE flag is windowed.
		view.LastOnline = na.LastOnline
		view.Online = na.LastOnline > 0 && na.LastOnline >= time.Now().UnixMilli()-nodeOnlineWindow.Milliseconds()
		// One description for every protocol: the importable link where there is
		// one, and the fields a VPN client actually asks for where there is not.
		// The subscription still carries the quota card for the credential VPNs;
		// this is only what the operator and customer read.
		conn := DescribeNodeAccount(na)
		view.Server = conn.Server
		view.Port = conn.Port
		view.Username = conn.Username
		view.Password = conn.Password
		view.PSK = conn.PSK
		view.HideUserPass = conn.HideUserPass
		view.Linkable = conn.Linkable
		if conn.Linkable && NodeAccountLinker != nil {
			view.Link = NodeAccountLinker(na)
		}
		key := accountKey(na.Email)
		out[key] = append(out[key], view)
	}
	return out, nil
}

// visibilityFilter returns the predicate deciding whether one account is the
// caller's to see. Built once per request rather than per row.
func (s *AccountService) visibilityFilter(user *model.User) (func(*model.Account, []AccountMembershipView, []NodeMembershipView) bool, error) {
	if user.IsSuperAdmin {
		return func(*model.Account, []AccountMembershipView, []NodeMembershipView) bool { return true }, nil
	}

	if user.IsReseller {
		// Narrower than their inbound grants on purpose: a reseller is legitimately
		// given a SHARED inbound, and that inbound carries other sellers' customers.
		// Scoping by grant would show them those.
		var resellerService ResellerService
		owned, err := resellerService.OwnedEmails(user.Id)
		if err != nil {
			return nil, err
		}
		return func(a *model.Account, _ []AccountMembershipView, _ []NodeMembershipView) bool {
			return owned[strings.ToLower(a.Email)]
		}, nil
	}

	var adminService AdminService
	ids, err := adminService.AccessibleInboundIds(user.Id)
	if err != nil {
		return nil, err
	}
	granted := make(map[int]bool, len(ids))
	for _, id := range ids {
		granted[id] = true
	}
	// A node-hosted membership has no local inbound to grant against. The node
	// API itself is gated by the Xray-settings bit (see the nodes routes), so an
	// operator who may not manage nodes must not learn about their accounts
	// either; whoever holds that bit sees the account through its node rows.
	seesNodes := user.Can(model.PermXraySettings)
	return func(_ *model.Account, memberships []AccountMembershipView, nodeMemberships []NodeMembershipView) bool {
		for _, m := range memberships {
			if granted[m.InboundId] {
				return true
			}
		}
		return seesNodes && len(nodeMemberships) > 0
	}, nil
}

// VisibleAccountIDs returns the set of account ids the caller may see - the same
// scoping ListAccounts applies, as a set instead of a per-row predicate. It is
// the guard any write path that must only touch the caller's own rows needs:
// group membership, bulk edits, "you may only address these" checks.
func (s *AccountService) VisibleAccountIDs(user *model.User) (map[int]bool, error) {
	if user == nil {
		return map[int]bool{}, nil
	}
	db := database.GetDB()
	var accounts []model.Account
	if err := db.Select("id", "email").Find(&accounts).Error; err != nil {
		return nil, err
	}
	memberships, err := s.membershipViews()
	if err != nil {
		return nil, err
	}
	nodeMemberships, err := s.nodeMembershipViews()
	if err != nil {
		return nil, err
	}
	visible, err := s.visibilityFilter(user)
	if err != nil {
		return nil, err
	}
	out := make(map[int]bool, len(accounts))
	for i := range accounts {
		if visible(&accounts[i], memberships[accounts[i].Id], nodeMemberships[accountKey(accounts[i].Email)]) {
			out[accounts[i].Id] = true
		}
	}
	return out, nil
}

// accountMatches is the search predicate: email, comment, subId, or the name of
// any inbound it is served on.
func accountMatches(account *model.Account, memberships []AccountMembershipView, nodeMemberships []NodeMembershipView, needle string) bool {
	if strings.Contains(strings.ToLower(account.Email), needle) ||
		strings.Contains(strings.ToLower(account.Comment), needle) ||
		strings.Contains(strings.ToLower(account.SubID), needle) {
		return true
	}
	for _, m := range memberships {
		if strings.Contains(strings.ToLower(m.Remark), needle) ||
			strings.Contains(strings.ToLower(m.Protocol), needle) {
			return true
		}
	}
	// The remote half: searching the node's name, the remote inbound's remark or
	// its protocol must find the account that lives there, exactly as the local
	// chips do.
	for _, m := range nodeMemberships {
		if strings.Contains(strings.ToLower(m.NodeName), needle) ||
			strings.Contains(strings.ToLower(m.Remark), needle) ||
			strings.Contains(strings.ToLower(m.Protocol), needle) {
			return true
		}
	}
	return false
}

// AssignableInboundsFor returns the inbounds the caller may put an account on,
// for the page's inbound picker. Same grant the write path enforces, so the
// picker cannot offer something the save would then refuse.
// settingsHoldClients reports whether an inbound's settings carry a clients array
// at all. dokodemo-door, socks, http and single-user shadowsocks legitimately do
// not, and parseSettingsClients cannot answer this: it returns ok=true for them,
// because "no clients array" and "unparseable" have to stay distinguishable there
// (treating the first as the second would delete every membership).
// inboundMethod reads settings.method, which only shadowsocks carries.
func inboundMethod(settings string) string {
	var root map[string]any
	if err := json.Unmarshal([]byte(settings), &root); err != nil || root == nil {
		return ""
	}
	m, _ := root["method"].(string)
	return m
}

func settingsHoldClients(protocol model.Protocol, settings string) bool {
	// The Xray-native wireguard inbound stores `peers`, not `clients`, so on this
	// test alone it looked like an inbound nothing could be a member of: the picker
	// never offered it, and an operator could create one and then had no way at all
	// to put an account on it. It holds clients now (see web/service/wgxray.go); the
	// array is created by the reconcile, so answer for the protocol rather than
	// waiting for the first reconcile to make the inbound assignable.
	if protocol == model.WireGuard {
		return true
	}
	var root map[string]any
	if err := json.Unmarshal([]byte(settings), &root); err != nil || root == nil {
		return false
	}
	raw, ok := root["clients"]
	if !ok {
		return false
	}
	// `"clients": null` is an empty client list, not the absence of one: the panel's
	// own JSON encoder writes null for a nil slice, and an inbound created with an
	// empty client list therefore looked like a protocol that cannot hold accounts
	// at all. It was dropped from the picker, so a server-side inbound the operator
	// had just made was missing from the client form while the node groups below it
	// were listed — the exact "my own inbounds do not show up" report.
	if raw == nil {
		return true
	}
	_, ok = raw.([]any)
	return ok
}

func (s *AccountService) AssignableInboundsFor(user *model.User) ([]AccountMembershipView, error) {
	if user == nil {
		return nil, nil
	}
	db := database.GetDB()
	var inbounds []model.Inbound
	if err := db.Model(&model.Inbound{}).
		Select("id", "protocol", "remark", "port", "enable", "settings").
		Order("id ASC").Find(&inbounds).Error; err != nil {
		return nil, err
	}

	allowed := func(int) bool { return true }
	if !user.IsSuperAdmin {
		var adminService AdminService
		ids, err := adminService.AccessibleInboundIds(user.Id)
		if err != nil {
			return nil, err
		}
		granted := make(map[int]bool, len(ids))
		for _, id := range ids {
			granted[id] = true
		}
		allowed = func(id int) bool { return granted[id] }
	}

	out := make([]AccountMembershipView, 0, len(inbounds))
	for i := range inbounds {
		in := &inbounds[i]
		if !allowed(in.Id) {
			continue
		}
		// An inbound with no client list has nothing to be a member OF, and
		// offering it only produces a save the server refuses. Same rule the
		// client form's own checklist applies (modals/client_modal.html).
		if !settingsHoldClients(in.Protocol, in.Settings) {
			continue
		}
		out = append(out, AccountMembershipView{
			InboundId: in.Id, Protocol: string(in.Protocol),
			Remark: in.Remark, Port: in.Port, Enable: in.Enable,
			Method: inboundMethod(in.Settings),
		})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].InboundId < out[j].InboundId })
	return out, nil
}
