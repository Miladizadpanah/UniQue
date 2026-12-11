package service

import (
	"encoding/json"
	"strings"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/logger"
)

// The starter account.
//
// Every inbound the operator creates is a working service the moment it exists,
// or it is a port that listens and authenticates nobody. The panel's presets
// solved that by seeding an account, but the plain Add Inbound form did not: an
// inbound created there came back with an empty client list, no subscription
// link to hand out and nothing to connect with until the operator had also
// opened the client form — and on a node-joined panel the inbound sat on the
// node with no account the hub could project onto it.
//
// So every client-capable inbound is created with ONE starter account.
//
// ONE, and the same one: the accounts layer is "one email, one quota, N
// inbounds", so a single `starter` account attached to every inbound the
// operator creates is one row in the client list and one subscription link —
// not the `preset-xxxxxxxx` crowd the presets used to produce, one per inbound,
// which read as junk to whoever had to scroll past it.
//
// The credential VPNs are the exception: they authenticate by a LOGIN NAME that
// is unique PANEL-WIDE, so two of those inbounds cannot serve the same account
// (the panel refuses the duplicate login). They keep a per-inbound starter,
// which is a genuine second account and is named as one.
const starterClientEmail = "starter"

// starterLoginEmail names the per-inbound starter of a credential VPN, whose
// login namespace forces it to be a separate account.
func starterLoginEmail() string {
	return starterClientEmail + "-" + presetRandomID(6)
}

// seedStarterClient gives a freshly created inbound its starter account, unless
// the caller already supplied accounts (an import, a preset, an API body that
// names its clients) or the protocol holds no accounts at all.
//
// Called by the Add Inbound controller, i.e. only for an interactive create:
// imports and the node API keep exactly the client list they were handed.
func (s *InboundService) SeedStarterClient(inbound *model.Inbound) {
	if inbound == nil || !starterClientProtocol(inbound.Protocol) {
		return
	}
	settings := map[string]any{}
	if raw := strings.TrimSpace(inbound.Settings); raw != "" {
		if err := json.Unmarshal([]byte(raw), &settings); err != nil {
			// An unparsable blob is AddInbound's failure to report, not ours to
			// paper over: leaving it alone keeps the error the operator sees.
			return
		}
	}
	// A body with no settings at all is a bare API call, not the Add form: the
	// protocol's defaults have not been chosen yet, and a starter credential
	// minted against a cipher or shape nobody has named yet would be wrong (a
	// shadowsocks PSK of the wrong length, most visibly). AddInbound fills those
	// defaults; this only decorates a fully-described inbound.
	if len(settings) == 0 {
		return
	}
	if existing, ok := settings["clients"].([]any); ok && len(existing) > 0 {
		return
	}

	entry, err := s.starterClientEntry(inbound)
	if err != nil {
		logger.Warning("seeding the starter account on inbound port", inbound.Port, ":", err)
		return
	}
	settings["clients"] = []any{entry}
	blob, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		logger.Warning("marshalling the starter account on inbound port", inbound.Port, ":", err)
		return
	}
	inbound.Settings = string(blob)
	s.BindSeededClientsToAccounts(inbound)
}

// BindSeededClientsToAccounts rewrites every seeded client entry from the stored
// account of the same email.
//
// The starter is ONE account across inbounds, and an account carries ONE uuid (or
// password, or secret). A freshly minted entry for a second inbound would carry a
// NEW credential, the sync would lift it onto the account — rotating the uuid —
// and every OTHER membership of that account would keep serving the old one. So
// the entry is rendered from the account that already exists, exactly as a
// membership projection would render it.
//
// A preset calls this after building its own seeded account; SeedStarterClient
// calls it too. An email with no account yet (the first inbound) is left as
// minted.
func (s *InboundService) BindSeededClientsToAccounts(inbound *model.Inbound) {
	db := database.GetDB()
	if db == nil || inbound == nil {
		return
	}
	settings := map[string]any{}
	if err := json.Unmarshal([]byte(inbound.Settings), &settings); err != nil {
		return
	}
	clients, ok := settings["clients"].([]any)
	if !ok || len(clients) == 0 {
		return
	}
	changed := false
	for i, raw := range clients {
		entry, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		email, _ := entry["email"].(string)
		if accountKey(email) == "" {
			continue
		}
		var account model.Account
		if err := db.Where("LOWER(TRIM(email)) = ?", accountKey(email)).First(&account).Error; err != nil {
			continue
		}
		clients[i] = renderClientEntry(&account, &model.AccountInbound{InboundId: inbound.Id, AccountId: account.Id}, inbound, entry)
		changed = true
	}
	if !changed {
		return
	}
	settings["clients"] = clients
	if blob, err := json.MarshalIndent(settings, "", "  "); err == nil {
		inbound.Settings = string(blob)
	}
}

// starterClientProtocol reports whether the protocol holds accounts at all.
//
// WireGuard (the Xray-native one) is deliberately out: its settings carry
// per-device keypairs under wgClients, which the account layer mints per
// membership, so a hand-written entry here would be a peer with no keypair. It
// keeps the panel's own key reconciliation instead of a broken starter.
func starterClientProtocol(protocol model.Protocol) bool {
	switch protocol {
	case model.VMESS, model.VLESS, model.Trojan, model.Shadowsocks,
		model.Hysteria, model.Hysteria2, model.TUIC, model.ANYTLS, model.NAIVE,
		model.L2TP, model.PPTP, model.OPENVPN, model.OPENCONNECT,
		model.SSTP, model.IKEV2, model.SSH,
		model.WGC, model.AWG, model.GRE, model.MTPROTO:
		return true
	default:
		return false
	}
}

// starterClientEntry builds the settings entry the panel's own client form would
// have written, for the protocol's credential shape.
func (s *InboundService) starterClientEntry(inbound *model.Inbound) (map[string]any, error) {
	email := starterClientEmail
	// The credential VPNs cannot share one account: their login name is unique
	// panel-wide, so a second inbound would be refused the same account.
	switch inbound.Protocol {
	case model.L2TP, model.PPTP, model.OPENVPN, model.OPENCONNECT,
		model.SSTP, model.IKEV2, model.SSH:
		email = starterLoginEmail()
	}

	entry := map[string]any{
		"email":      email,
		"enable":     true,
		"limitIp":    0,
		"totalGB":    0,
		"expiryTime": 0,
		"tgId":       "",
		"subId":      presetRandomID(16),
		"comment":    "",
		"reset":      0,
	}

	switch inbound.Protocol {
	case model.VMESS:
		entry["id"] = s.generateRandomCredential(model.VMESS)
		entry["security"] = "auto"
	case model.VLESS:
		entry["id"] = s.generateRandomCredential(model.VLESS)
		// The vision flow is only meaningful on REALITY at the inbound level, and
		// the panel's own VLESS settings decide it; a client that names a flow the
		// inbound does not carry fails to connect, so it is left to the operator.
	case model.Trojan:
		entry["password"] = s.generateRandomCredential(model.Trojan)
	case model.Shadowsocks:
		// The key has to fit the inbound cipher (2022 ciphers take a base64 PSK of
		// an exact length); the panel's own minter is the only thing that knows it.
		entry["password"] = shadowsocksUserKey(inbound)
		if iv := s.shadowsocksIV(inbound); iv != "" {
			entry["iv"] = iv
		}
	case model.Hysteria, model.Hysteria2:
		entry["auth"] = s.generateRandomCredential(model.Hysteria2)
	case model.TUIC:
		entry["id"] = s.generateRandomCredential(model.TUIC)
		entry["password"] = s.generateRandomCredential(model.TUIC)
	case model.ANYTLS, model.NAIVE:
		entry["password"] = s.generateRandomCredential(inbound.Protocol)
	case model.L2TP, model.PPTP, model.OPENVPN, model.OPENCONNECT,
		model.SSTP, model.IKEV2, model.SSH:
		// The login name is what RADIUS/SSHD reads; a dashless uuid is the shape
		// the presets already use and it cannot collide with the operator's names.
		entry["id"] = "starter" + presetRandomID(6)
		entry["password"] = presetRandomID(16)
	case model.MTPROTO:
		// Email-identity: the secret IS the credential.
		entry["id"] = email
		entry["secret"] = s.generateRandomCredential(model.MTPROTO)
	case model.WGC, model.AWG, model.GRE:
		// Email-identity; devices/peers are minted by each protocol's reconcile.
		entry["id"] = email
	default:
		entry["id"] = s.generateRandomCredential(inbound.Protocol)
	}

	return entry, nil
}
