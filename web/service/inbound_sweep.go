package service

// SweepInboundClientConsistency converges every stored inbound's settings blob
// with the client_traffics rows the panel's pages read, in BOTH directions, so
// no view can stay stale after a delete, a move or a re-provision:
//
//   - A blob that carries the same email twice collapses to the LAST copy (the
//     operator's newest edit) at the first copy's position — the same heal the
//     write paths run. A twin copy with a different credential is one account
//     stored twice, and it is what made a delete look like it did not happen.
//   - A traffic row whose email NO blob names is parked (inbound_id = 0): the
//     Inbounds page preloads these rows by inbound_id, so a deleted client
//     kept riding the inbound's list it no longer serves. Counters are kept —
//     re-adding the account adopts the row and its usage back.
//   - A parked row whose account is served again somewhere is adopted by the
//     first inbound that names it, counters intact.
//   - A row naming an inbound whose blob no longer carries the email is
//     repointed to the first inbound that does.
//
// The blob is the truth for existence and placement; enable/plan/quota state
// is deliberately NOT touched here — those are the edit flows' business.
//
// Called on every start (next to the other convergence passes) and idempotent:
// a panel it already converged writes nothing on the next run.

import (
	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/logger"
	xray "github.com/mhsanaei/3x-ui/v2/xray"
)

func (s *InboundService) SweepInboundClientConsistency() {
	db := database.GetDB()
	if db == nil {
		return
	}
	var inbounds []model.Inbound
	if err := db.Model(&model.Inbound{}).Order("id ASC").Find(&inbounds).Error; err != nil {
		logger.Warning("client consistency sweep: could not read the inbounds:", err)
		return
	}

	// Pass 1: dedupe every blob, and collect where every email is named.
	// homeInbound holds, per email, the FIRST inbound (lowest id) whose blob
	// carries it — the same first-wins rule the accounts layer uses.
	healed := 0
	homeInbound := map[string]int{}
	namedBy := map[string]map[int]bool{}
	for i := range inbounds {
		ib := &inbounds[i]
		clean := dedupeStoredClientEntries(ib.Settings)
		if clean != ib.Settings {
			if err := db.Model(&model.Inbound{}).Where("id = ?", ib.Id).
				Update("settings", clean).Error; err != nil {
				logger.Warning("client consistency sweep: could not heal inbound", ib.Id, ":", err)
			} else {
				healed++
			}
		}
		ib.Settings = clean
		clients, _ := parseSettingsClients(ib.Settings)
		for _, entry := range clients {
			email, _ := entry["email"].(string)
			key := accountKey(email)
			if key == "" {
				continue
			}
			if _, seen := homeInbound[key]; !seen {
				homeInbound[key] = ib.Id
			}
			if namedBy[key] == nil {
				namedBy[key] = map[int]bool{}
			}
			namedBy[key][ib.Id] = true
		}
	}

	// Pass 2: converge the traffic rows onto the blobs.
	var rows []xray.ClientTraffic
	if err := db.Find(&rows).Error; err != nil {
		logger.Warning("client consistency sweep: could not read the traffic rows:", err)
		return
	}
	parked, repointed, adopted := 0, 0, 0
	for i := range rows {
		row := &rows[i]
		key := accountKey(row.Email)
		if key == "" {
			continue
		}
		home, named := homeInbound[key]
		switch {
		case !named && row.InboundId != 0:
			// Deleted from every blob: park it, so it disappears from the
			// inbound list it no longer serves.
			if err := db.Model(&xray.ClientTraffic{}).Where("id = ?", row.Id).
				Update("inbound_id", 0).Error; err != nil {
				logger.Warning("client consistency sweep: could not park the row for", row.Email, ":", err)
				continue
			}
			parked++
		case named && row.InboundId == 0:
			// A parked row whose account is served again somewhere: adopt it
			// into the first naming inbound, counters intact (the same
			// adoption AddClientStat performs on a re-add).
			if err := db.Model(&xray.ClientTraffic{}).Where("id = ?", row.Id).
				Update("inbound_id", home).Error; err != nil {
				logger.Warning("client consistency sweep: could not adopt the row for", row.Email, ":", err)
				continue
			}
			adopted++
		case named && row.InboundId != home && !namedBy[key][row.InboundId]:
			// The row names an inbound whose blob no longer carries the email
			// (a stale membership from a move or a re-provision): repoint it
			// to the first inbound that DOES name it. named is true here, so
			// home is always a real inbound.
			if err := db.Model(&xray.ClientTraffic{}).Where("id = ?", row.Id).
				Update("inbound_id", home).Error; err != nil {
				logger.Warning("client consistency sweep: could not repoint the row for", row.Email, ":", err)
				continue
			}
			repointed++
		}
	}
	if healed > 0 || parked > 0 || repointed > 0 || adopted > 0 {
		logger.Infof("client consistency sweep: %d blob(s) deduped, %d row(s) parked, %d repointed, %d adopted",
			healed, parked, repointed, adopted)
	}
}
