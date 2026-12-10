package service

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
)

// newFederationDB gives each test its own empty panel database, the same
// bootstrap the other service tests use.
func newFederationDB(t *testing.T) *NodeService {
	t.Helper()
	if err := database.InitDB(filepath.Join(t.TempDir(), "test.db")); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	return &NodeService{}
}

// The hub's account row is what the subscription layer resolves quota and
// expiry from. A node-hosted client projected with neither value read as
// "∞, never expires" for a customer paying for 10GB a month, which is exactly
// the report that started this: the panel said 10.00GB / 30 days and the
// customer's app said 0.0B / ∞.
func TestHubAccountForNodeRecordsThePlanItJustProvisioned(t *testing.T) {
	svc := newFederationDB(t)
	quota := int64(10 * 1024 * 1024 * 1024)
	expiry := time.Now().Add(30 * 24 * time.Hour).UnixMilli()

	svc.hubAccountForNode("node@example.com", "sub-one", quota, expiry, true)

	var account model.Account
	if err := database.GetDB().Where("LOWER(TRIM(email)) = ?", "node@example.com").First(&account).Error; err != nil {
		t.Fatalf("account row: %v", err)
	}
	if account.SubID != "sub-one" {
		t.Errorf("subId = %q, want sub-one", account.SubID)
	}
	if account.TotalGB != quota {
		t.Errorf("totalGB = %d, want %d", account.TotalGB, quota)
	}
	if account.ExpiryTime != expiry {
		t.Errorf("expiryTime = %d, want %d", account.ExpiryTime, expiry)
	}

	// An account that ALREADY carries the operator's plan must not be rewritten
	// by a re-provision: the local save path owns quota and expiry, and the hub's
	// subscription is the thing an edit there is meant to move.
	database.GetDB().Model(&model.Account{}).Where("id = ?", account.Id).
		Update("total_gb", int64(20*1024*1024*1024))
	svc.hubAccountForNode("node@example.com", "sub-one", quota, expiry, true)
	var after model.Account
	if err := database.GetDB().First(&after, account.Id).Error; err != nil {
		t.Fatalf("re-read: %v", err)
	}
	if after.TotalGB != 20*1024*1024*1024 {
		t.Errorf("a populated account was overwritten: totalGB = %d", after.TotalGB)
	}

	// The other half: a row written by the OLD projection (both fields zero)
	// adopts the plan it was missing, which is the repair for panels that
	// already ran the broken build.
	database.GetDB().Model(&model.Account{}).Where("id = ?", account.Id).
		Updates(map[string]any{"total_gb": 0, "expiry_time": 0})
	svc.hubAccountForNode("node@example.com", "sub-one", quota, expiry, true)
	if err := database.GetDB().First(&after, account.Id).Error; err != nil {
		t.Fatalf("re-read: %v", err)
	}
	if after.TotalGB != quota || after.ExpiryTime != expiry {
		t.Errorf("neutral row kept its zeroes: totalGB = %d, expiry = %d", after.TotalGB, after.ExpiryTime)
	}
}

// A hub that is DELETED must tell its node to drop the pairing request, or the
// node's "Incoming connection requests" list keeps showing a hub that no longer
// exists — and it reads "Connected" until a silence sweep eventually gets to it.
func TestRemoteForgetHubAsksTheNodeToDropTheRequest(t *testing.T) {
	newFederationDB(t)

	var gotPath, gotBody, gotHubName string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotHubName = r.Header.Get("X-Hub-Name")
		raw, _ := io.ReadAll(r.Body)
		gotBody = string(raw)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":true,"msg":"","obj":{"status":"removed","count":1}}`))
	}))
	defer srv.Close()

	svc := &NodeService{}
	node := &model.Node{Name: "NL", BaseUrl: srv.URL, Token: "tok"}
	if err := svc.RemoteForgetHub(node, hubNameForTest(t)); err != nil {
		t.Fatalf("RemoteForgetHub: %v", err)
	}
	if gotPath != "/panel/node/pairing/forget" {
		t.Errorf("path = %q, want /panel/node/pairing/forget", gotPath)
	}
	if gotHubName == "" {
		t.Error("the hub named itself on no header, so the node cannot know whose request to drop")
	}
	var body map[string]string
	if err := json.Unmarshal([]byte(gotBody), &body); err != nil {
		t.Fatalf("body %q: %v", gotBody, err)
	}
	if body["hubName"] == "" {
		t.Errorf("body %q carries no hubName", gotBody)
	}
}

// The node-side half: only the named hub's request goes, and a request that was
// never made is not an error (the hub deleting itself may simply never have
// been approved here).
func TestForgetPairingRequestDropsOnlyTheNamedHub(t *testing.T) {
	svc := newFederationDB(t)
	db := database.GetDB()
	rows := []model.NodePairingRequest{
		{HubName: "Iran Hub", HubUrl: "https://ans.example.com:2053/", Status: PairingApproved, CreatedAt: 1},
		{HubName: "other", HubUrl: "https://other.example.com:2053/", Status: PairingApproved, CreatedAt: 2},
	}
	for i := range rows {
		if err := db.Create(&rows[i]).Error; err != nil {
			t.Fatalf("create pairing %d: %v", i, err)
		}
	}

	removed, err := svc.ForgetPairingRequest("iran hub")
	if err != nil {
		t.Fatalf("ForgetPairingRequest: %v", err)
	}
	if removed != 1 {
		t.Fatalf("removed = %d, want 1", removed)
	}
	var names []string
	if err := db.Model(&model.NodePairingRequest{}).Order("id asc").Pluck("hub_name", &names).Error; err != nil {
		t.Fatalf("read back: %v", err)
	}
	if len(names) != 1 || names[0] != "other" {
		t.Fatalf("kept = %v, want [other]", names)
	}

	// A hub that never asked: nothing removed, and no error.
	if _, err := svc.ForgetPairingRequest("never-asked"); err != nil {
		t.Errorf("forgetting an unknown hub should not fail: %v", err)
	}
	// And no name at all is refused rather than "forgetting everybody".
	if _, err := svc.ForgetPairingRequest("   "); err == nil {
		t.Error("a blank hub name must be refused")
	}
}

// hubNameForTest reads the panel's own pairing identity, which is what the hub
// sends on every node API call. It is taken from the same function the client
// uses, so the test cannot assert a name the hub would never send.
func hubNameForTest(t *testing.T) string {
	t.Helper()
	name := NodeHubIdentity()
	if name == "" {
		t.Fatal("NodeHubIdentity() returned nothing")
	}
	return name
}
