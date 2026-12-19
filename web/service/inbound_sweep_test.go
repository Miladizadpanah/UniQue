package service

import (
	"encoding/json"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	xray "github.com/mhsanaei/3x-ui/v2/xray"
)

// The sweep converges a poisoned panel in one pass:
//
//   - inbound 1's blob carries 'bob' twice under two credentials (the fed
//     provisioning bug) → collapses to the LAST copy,
//   - bob's traffic row names inbound 2, whose blob never carried him →
//     repointed to the first inbound that does,
//   - dave's traffic row claims inbound 1, but no blob names dave anymore
//     (deleted everywhere) → parked, so he stops riding the list,
//   - erin's row is parked, but inbound 2's blob serves her → adopted with
//     her counters intact.
func TestSweepInboundClientConsistency(t *testing.T) {
	newFederationDB(t)
	db := database.GetDB()

	ib1 := &model.Inbound{Remark: "one", Tag: "sweep-one", Protocol: "vmess", Port: 10001, Enable: true,
		Settings: `{"clients": [
			{"email": "bob", "id": "old-uuid", "created_at": 1},
			{"email": "bob", "id": "new-uuid", "created_at": 2},
			{"email": "alice", "id": "a-uuid"}
		]}`}
	ib2 := &model.Inbound{Remark: "two", Tag: "sweep-two", Protocol: "vmess", Port: 10002, Enable: true,
		Settings: `{"clients": [{"email": "erin", "id": "e-uuid"}]}`}
	for _, ib := range []*model.Inbound{ib1, ib2} {
		if err := db.Create(ib).Error; err != nil {
			t.Fatalf("create inbound: %v", err)
		}
	}

	rows := []*xray.ClientTraffic{
		// bob: attached to inbound 2 — an inbound whose blob never named him.
		{InboundId: ib2.Id, Email: "bob", Enable: true},
		// dave: claims inbound 1, but no blob names him (deleted everywhere).
		{InboundId: ib1.Id, Email: "dave", Enable: true, Down: 4242},
		// erin: parked, but served again by inbound 2.
		{InboundId: 0, Email: "erin", Enable: true, Down: 77},
	}
	for _, row := range rows {
		if err := db.Create(row).Error; err != nil {
			t.Fatalf("create traffic row %q: %v", row.Email, err)
		}
	}

	var sweep InboundService
	sweep.SweepInboundClientConsistency()

	// Inbound 1's blob: bob once, and the survivor is the LAST copy.
	var got1 model.Inbound
	if err := db.First(&got1, ib1.Id).Error; err != nil {
		t.Fatalf("read inbound 1: %v", err)
	}
	var st struct {
		Clients []map[string]any `json:"clients"`
	}
	if err := json.Unmarshal([]byte(got1.Settings), &st); err != nil {
		t.Fatalf("inbound 1 settings: %v", err)
	}
	var bobs []map[string]any
	var alice bool
	for _, c := range st.Clients {
		if c["email"] == "bob" {
			bobs = append(bobs, c)
		}
		if c["email"] == "alice" {
			alice = true
		}
	}
	if len(bobs) != 1 || bobs[0]["id"] != "new-uuid" {
		t.Fatalf("bob copies = %+v, want exactly the newest copy (new-uuid)", bobs)
	}
	if !alice {
		t.Fatal("alice was dropped by the sweep")
	}

	// bob's row: repointed to inbound 1 (the first inbound that names him).
	var bobRow xray.ClientTraffic
	if err := db.Where("email = ?", "bob").First(&bobRow).Error; err != nil {
		t.Fatalf("bob row: %v", err)
	}
	if bobRow.InboundId != ib1.Id {
		t.Fatalf("bob row inbound_id = %d, want %d (first naming inbound)", bobRow.InboundId, ib1.Id)
	}

	// dave's row: parked with counters kept.
	var daveRow xray.ClientTraffic
	if err := db.Where("email = ?", "dave").First(&daveRow).Error; err != nil {
		t.Fatalf("dave row: %v", err)
	}
	if daveRow.InboundId != 0 {
		t.Fatalf("dave row inbound_id = %d, want 0 (parked): he is named by no blob", daveRow.InboundId)
	}
	if daveRow.Down != 4242 {
		t.Fatalf("dave's counters were touched: down = %d, want 4242", daveRow.Down)
	}

	// erin's row: adopted into inbound 2 with counters intact.
	var erinRow xray.ClientTraffic
	if err := db.Where("email = ?", "erin").First(&erinRow).Error; err != nil {
		t.Fatalf("erin row: %v", err)
	}
	if erinRow.InboundId != ib2.Id {
		t.Fatalf("erin row inbound_id = %d, want %d (adopted by her inbound)", erinRow.InboundId, ib2.Id)
	}
	if erinRow.Down != 77 {
		t.Fatalf("erin's counters were touched: down = %d, want 77", erinRow.Down)
	}

	// Idempotent: a second sweep changes nothing.
	var before []xray.ClientTraffic
	db.Find(&before)
	sweep.SweepInboundClientConsistency()
	var after []xray.ClientTraffic
	db.Find(&after)
	if len(before) != len(after) {
		t.Fatalf("a second sweep changed the row set: %d -> %d", len(before), len(after))
	}
	for i := range before {
		if before[i].InboundId != after[i].InboundId {
			t.Fatalf("a second sweep moved %q: %d -> %d", after[i].Email, before[i].InboundId, after[i].InboundId)
		}
	}
}
