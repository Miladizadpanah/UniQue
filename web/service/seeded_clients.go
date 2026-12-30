package service

import (
	"encoding/json"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
)

// starterClientEmail is the one shared seeded account the presets attach to
// every inbound they create (see presetAccountEmail).
const starterClientEmail = "starter"

// starterLoginEmail names the per-inbound seeded account of a credential
// VPN, whose login namespace forces it to be a separate account.
func starterLoginEmail() string {
	return starterClientEmail + "-" + presetRandomID(6)
}

// BindSeededClientsToAccounts rewrites every seeded client entry from the stored
// account of the same email.
//
// A seeded account is ONE account across inbounds, and an account carries ONE uuid (or
// password, or secret). A freshly minted entry for a second inbound would carry a
// NEW credential, the sync would lift it onto the account — rotating the uuid —
// and every OTHER membership of that account would keep serving the old one. So
// the entry is rendered from the account that already exists, exactly as a
// membership projection would render it.
//
// A preset calls this after building its own seeded account. An email with no
// account yet (the first inbound) is left as minted.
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
