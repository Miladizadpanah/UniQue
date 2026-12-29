package service

import (
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/logger"
	"github.com/mhsanaei/3x-ui/v2/xray"

	"gorm.io/gorm"
)

// Finishing the attribution Xray leaves unfinished.
//
// Xray's per-account counter is named "user>>><email>>>>traffic>>>{up,down}" with no
// inbound in it, so a record collected from the core says how much an account moved
// and nothing about where. Everything downstream of that - the per-inbound usage
// figure on the Clients page, which membership's lamp lights up, which inbound's
// traffic multiplier bills the bytes - then has nothing to work with, and an account
// on ten inbounds was reported as using, and being online on, all ten of them.
//
// The core cannot be made to say it (the stat name is the core's, not the panel's),
// but it does not have to: the answer is usually forced by what else is true in the
// same tick.
//
//  1. Only an inbound Xray TERMINATES can produce a user stat at all. The nine pool
//     VPN protocols reach the core through a dokodemo-door with no user identity on
//     it, so bytes on that record cannot be theirs, however busy those inbounds are.
//     That leaves the account's Xray-native inbounds plus the two relays, whose
//     paired socks inbound authenticates by email.
//
//  2. When exactly ONE of those is left, the record belongs to it. That is not a
//     guess: no other inbound of that account is capable of having produced it.
//
//  3. When several are left, the SAME tick's per-inbound totals decide. An inbound
//     that moved no bytes at all this tick moved none of this account's, so a
//     candidate whose tag is quiet is out. One candidate still standing is the
//     answer; two or more stays unattributed, and the page goes on saying "shared"
//     rather than picking one.
//
//  4. Rule 3 alone abstains in the common busy-panel case: the customer connects
//     over one inbound while the other inbound is busy carrying OTHER customers,
//     so both tags are active and "quiet" eliminates nobody. The same totals
//     still decide it, by subtraction. An inbound's REMAINDER this tick is its
//     total minus the accounts that had nowhere else to be (rule 2's), and an
//     account's bytes cannot be sitting on a tag whose remainder is zero, is
//     smaller than the account's own bytes, or is exactly filled by the accounts
//     that must be there. Eliminating on those grounds, repeatedly until nothing
//     moves, names the carrying inbound in the cases rule 3 could not; what is
//     still ambiguous after the arithmetic stays pooled rather than guessed.
//     Every elimination is sound under the one assumption the whole model
//     already makes: an account's core-counted bytes in one tick came through
//     one inbound (the assumption rules 2-3 rest on too).
//
// What stays unattributed still reaches the account total, exactly as before: this
// only decides whether the bytes ALSO land in the per-inbound breakdown. The failure
// mode is a figure that reads "shared", never a lost byte.

// coreCandidate is one inbound an account's core-counted bytes could have come
// through.
type coreCandidate struct {
	Id       int
	Tag      string
	Protocol model.Protocol
	Email    string
}

// attributeCoreRecords stamps the source inbound onto the core-counted records that
// arrived without one, in place.
//
// inboundTraffics is the same tick's per-inbound totals (the other half of the one
// QueryStats call these records came from), and is what makes rule 3 above possible.
// A nil one is fine: the caller may have collected client traffic without it, and
// then only the unambiguous rules 1-2 apply.
//
// Best-effort by design. Every failure path leaves the records exactly as they
// arrived, which is the behaviour that shipped before any of this existed.
func attributeCoreRecords(tx *gorm.DB, inboundTraffics []*xray.Traffic, records []*xray.ClientTraffic) {
	if tx == nil {
		return
	}

	// Only records that (a) came from the core, so their bytes really did enter
	// through an Xray-terminated inbound, and (b) name no inbound yet. A collector
	// that already knows its source is never second-guessed.
	pending := map[string][]*xray.ClientTraffic{}
	for _, record := range records {
		if record == nil || !record.CoreCounted || record.InboundId != 0 {
			continue
		}
		if record.Up+record.Down <= 0 {
			// Nothing to attribute, and stamping it would light a membership's lamp
			// for an account that moved no bytes.
			continue
		}
		key := accountKey(record.Email)
		if key == "" {
			continue
		}
		pending[key] = append(pending[key], record)
	}
	if len(pending) == 0 {
		return
	}

	keys := make([]string, 0, len(pending))
	for key := range pending {
		keys = append(keys, key)
	}

	// The memberships, straight off account_inbounds rather than by scanning every
	// inbound's settings JSON: this runs on every traffic tick, and the join is two
	// indexed lookups where the scan is the whole table.
	var rows []coreCandidate
	err := tx.Table("account_inbounds").
		Select("inbounds.id AS id, inbounds.tag AS tag, inbounds.protocol AS protocol, "+
			"LOWER(TRIM(accounts.email)) AS email").
		Joins("JOIN accounts ON accounts.id = account_inbounds.account_id").
		Joins("JOIN inbounds ON inbounds.id = account_inbounds.inbound_id").
		Where("LOWER(TRIM(accounts.email)) IN (?)", keys).
		Scan(&rows).Error
	if err != nil {
		logger.Warning("per-inbound attribution: cannot resolve memberships, leaving this tick's core traffic unattributed: ", err)
		return
	}

	candidates := map[string][]coreCandidate{}
	for _, row := range rows {
		// Rule 1: a pool VPN inbound cannot have produced a user stat, so it is not a
		// candidate no matter what its own counters say.
		if isVpnProtocol(row.Protocol) {
			continue
		}
		candidates[row.Email] = append(candidates[row.Email], row)
	}

	// Rules 3-4's evidence: the same tick's per-inbound totals, the other half
	// of the one QueryStats call these records came from. A tag absent here is
	// a tag this tick knows nothing about (the caller collected without inbound
	// totals), and the solver treats it that way rather than as a quiet inbound.
	bytesByEmail := make(map[string]int64, len(pending))
	for key, pendingRecords := range pending {
		var total int64
		for _, record := range pendingRecords {
			total += record.Up + record.Down
		}
		bytesByEmail[key] = total
	}
	tagTotals := make(map[string]int64, len(inboundTraffics))
	for _, traffic := range inboundTraffics {
		if traffic != nil && traffic.IsInbound {
			tagTotals[traffic.Tag] = traffic.Up + traffic.Down
		}
	}

	for key, inboundId := range attributeByElimination(bytesByEmail, candidates, tagTotals) {
		for _, record := range pending[key] {
			record.InboundId = inboundId
		}
	}
}

// attributeByElimination applies rules 2-4 across the whole tick at once and
// returns email -> inboundId for every account whose bytes can be placed.
// Accounts missing from the result stay unattributed (InboundId 0), exactly as
// they arrived.
//
// The arithmetic is over remainders: tagTotals is what each inbound tag moved
// this tick, and every account placed on a tag spends from that tag's
// remainder. Rule 2's accounts (one candidate) are placed first and spend
// first — they had nowhere else to be. Then, until nothing moves:
//
//   - an account whose bytes do not fit inside a candidate tag's remainder
//     (the remainder is zero, or smaller than the account's own bytes) cannot
//     have come through that tag, so the tag leaves its candidate list; an
//     account left with one candidate is placed there and spends;
//   - if every still-unplaced account that could have used a tag exactly
//     fills that tag's remainder between them, all of them were there. This
//     sum rule is only sound while no bytes float outside the solver: an
//     account with no candidates at all also spends from some tag's remainder,
//     and an exact fit computed over a polluted remainder is coincidence, not
//     proof. It therefore refuses to run while any account is candidate-less.
//
// A tag whose total this tick does not know — absent from tagTotals, or already
// over-spent by forced placements, meaning the two halves of the collection
// disagree (a counter reset between the reads) — eliminates nothing: silence
// about a tag is not evidence it carried nothing, and arithmetic on a broken
// remainder would be fiction. Rule 2 placements do not consult remainders at
// all, as before.
func attributeByElimination(bytesByEmail map[string]int64, candidates map[string][]coreCandidate, tagTotals map[string]int64) map[string]int {
	assigned := make(map[string]int, len(bytesByEmail))
	residual := make(map[string]int64, len(tagTotals))
	for tag, total := range tagTotals {
		residual[tag] = total
	}
	tainted := map[string]bool{}
	tagKnown := func(tag string) bool {
		_, ok := tagTotals[tag]
		return ok && !tainted[tag]
	}
	spend := func(tag string, n int64) {
		if _, ok := tagTotals[tag]; !ok {
			return
		}
		residual[tag] -= n
		if residual[tag] < 0 {
			tainted[tag] = true
			residual[tag] = 0
		}
	}

	live := map[string][]coreCandidate{}
	var unexplained int64
	for email, total := range bytesByEmail {
		if total <= 0 {
			continue
		}
		switch cands := candidates[email]; len(cands) {
		case 0:
			// No memberships to attribute with. Either the accounts layer
			// has not been migrated on this panel, or the client lives in
			// an inbound's settings without a membership row; both are the
			// pre-existing unattributed case. Their bytes still sit in
			// some tag's total, which bars the sum rule below.
			unexplained += total
		case 1:
			// Rule 2: nowhere else it could be. Deliberately no remainder
			// check (see the doc above): a tick collected without inbound
			// totals must not undo an answer already forced.
			assigned[email] = cands[0].Id
			spend(cands[0].Tag, total)
		default:
			live[email] = append([]coreCandidate(nil), cands...)
		}
	}

	for len(live) > 0 {
		progressed := false
		for email, cands := range live {
			total := bytesByEmail[email]
			kept := make([]coreCandidate, 0, len(cands))
			for _, c := range cands {
				if tagKnown(c.Tag) && (residual[c.Tag] == 0 || total > residual[c.Tag]) {
					continue
				}
				kept = append(kept, c)
			}
			switch len(kept) {
			case 0:
				// The tick's evidence contradicts every candidate — the
				// account moved more than its tags together claim. Pooled
				// is honest; an invented inbound is not. Its bytes stay in
				// the remainders they were never spent from, which also
				// bars the sum rule below (unexplained).
				unexplained += total
				delete(live, email)
				progressed = true
			case 1:
				assigned[email] = kept[0].Id
				spend(kept[0].Tag, total)
				delete(live, email)
				progressed = true
			default:
				live[email] = kept
			}
		}
		if progressed {
			continue
		}
		if unexplained == 0 {
			progressed = attributeByExactFill(live, bytesByEmail, residual, tagKnown, spend, assigned)
		}
		if !progressed {
			break
		}
	}
	return assigned
}

// attributeByExactFill is rule 4's sum step: one tag whose remainder is exactly
// filled by the still-unplaced accounts that could have used it places all of
// them there. One tag per call, so the caller re-runs elimination on the new
// remainders before trusting the next tag's arithmetic. Reports whether it
// placed anyone.
func attributeByExactFill(live map[string][]coreCandidate, bytesByEmail map[string]int64, residual map[string]int64, tagKnown func(string) bool, spend func(string, int64), assigned map[string]int) bool {
	byTag := map[string][]string{}
	for email, cands := range live {
		for _, c := range cands {
			byTag[c.Tag] = append(byTag[c.Tag], email)
		}
	}
	for tag, emails := range byTag {
		if !tagKnown(tag) || residual[tag] <= 0 {
			continue
		}
		var sum int64
		for _, email := range emails {
			sum += bytesByEmail[email]
		}
		if sum != residual[tag] {
			continue
		}
		for _, email := range emails {
			for _, c := range live[email] {
				if c.Tag == tag {
					assigned[email] = c.Id
					break
				}
			}
			spend(tag, bytesByEmail[email])
			delete(live, email)
		}
		return true
	}
	return false
}
