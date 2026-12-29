package service

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
)

// newPairingDB gives each test its own empty panel database. It is the same
// bootstrap the other service tests use.
func newPairingDB(t *testing.T) *NodeService {
	t.Helper()
	if err := database.InitDB(filepath.Join(t.TempDir(), "test.db")); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	return &NodeService{}
}

// A pairing request survives only while it corresponds to something: either a
// registry row that names the hub, or the hub itself still polling this panel.
// Everything else is what accumulated in the incoming table forever.
func TestPruneOrphanPairingsKeepsLiveHubsAndDropsSilentOnes(t *testing.T) {
	svc := newPairingDB(t)
	db := database.GetDB()
	now := time.Now().UnixMilli()

	if err := db.Create(&model.Node{
		Name: "Iran Hub", BaseUrl: "https://ans.example.com:2053", Token: "t",
	}).Error; err != nil {
		t.Fatalf("create node: %v", err)
	}

	rows := []model.NodePairingRequest{
		// Matched by name (case-insensitive), although the URL differs.
		{HubName: "iran hub", HubUrl: "https://elsewhere.example.com:2053", Status: PairingApproved, LastSeen: now - 60_000},
		// Matched by endpoint (the base path must not hide the match).
		{HubName: "renamed", HubUrl: "https://ans.example.com:2053/subs/", Status: PairingApproved, LastSeen: now - 60_000},
		// Unmatched but still polling: a live hub that this node does not list.
		{HubName: "live-unlisted", HubUrl: "https://live.example.com:2096", Status: PairingApproved, LastSeen: now - 60_000},
		// Unmatched and silent past the window: the orphan.
		{HubName: "gone", HubUrl: "https://gone.example.com:2096", Status: PairingApproved, LastSeen: now - (20 * 60_000)},
		// Legacy row without a stamp: adopted, not deleted, so an upgrade cannot
		// drop an approval before the hub's next poll.
		{HubName: "legacy", HubUrl: "https://legacy.example.com:2096", Status: PairingApproved, LastSeen: 0},
	}
	for i := range rows {
		if err := db.Create(&rows[i]).Error; err != nil {
			t.Fatalf("create pairing %d: %v", i, err)
		}
	}

	removed, err := svc.PruneOrphanPairings(10 * time.Minute)
	if err != nil {
		t.Fatalf("PruneOrphanPairings: %v", err)
	}
	if removed != 1 {
		t.Fatalf("removed = %d, want 1", removed)
	}

	var names []string
	if err := db.Model(&model.NodePairingRequest{}).Order("id asc").Pluck("hub_name", &names).Error; err != nil {
		t.Fatalf("read back: %v", err)
	}
	want := []string{"iran hub", "renamed", "live-unlisted", "legacy"}
	if len(names) != len(want) {
		t.Fatalf("kept = %v, want %v", names, want)
	}
	for i := range want {
		if names[i] != want[i] {
			t.Fatalf("kept = %v, want %v", names, want)
		}
	}

	// The legacy row was adopted, so the NEXT sweep can judge it on activity
	// instead of deleting it blindly.
	var legacy model.NodePairingRequest
	if err := db.Where("hub_name = ?", "legacy").First(&legacy).Error; err != nil {
		t.Fatalf("legacy row: %v", err)
	}
	if legacy.LastSeen <= 0 {
		t.Fatalf("legacy row was not adopted: lastSeen = %d", legacy.LastSeen)
	}
}

// The node-side disconnect: deleting an approved pairing severs the hub's
// trust — its status probe answers "none" from then on, exactly as if it
// had never asked.
func TestDeletePairingSeversHubTrust(t *testing.T) {
	svc := newPairingDB(t)
	req, err := svc.UpsertPairingRequest("Some Hub", "https://hub.example.com:2053")
	if err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if err := svc.DecidePairing(req.Id, true); err != nil {
		t.Fatalf("approve: %v", err)
	}
	if got := svc.PairingStatusFor("some hub"); got != PairingApproved {
		t.Fatalf("status after approve = %q, want %q", got, PairingApproved)
	}
	if err := svc.DeletePairing(req.Id); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if got := svc.PairingStatusFor("some hub"); got != PairingNone {
		t.Fatalf("status after delete = %q, want %q", got, PairingNone)
	}
	rows, err := svc.ListPairings()
	if err != nil || len(rows) != 0 {
		t.Fatalf("pairings after delete = %v, err %v; want empty", rows, err)
	}
}
