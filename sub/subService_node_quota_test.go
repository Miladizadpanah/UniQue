package sub

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
)

// The federation path appended a node account's LINK and never folded its
// FIGURES in, so a customer whose account lived only on a node read "∞ Unlimited,
// no expiry" on the subscriber page while the panel beside it showed the real
// plan. The header and the page are both built from the same aggregation.
func TestNodeAccountContributesItsQuotaToTheSubscription(t *testing.T) {
	newSubTestDB(t)

	quota := 10 * gb
	expiry := int64(1800000000000)

	// The hub's account projection: what the subscription layer reads.
	seedAccount(t, "node-only@example.com", quota, expiry)

	// The hub's ownership row, with the plan the hub put on the node.
	snapshot, err := json.Marshal(model.Inbound{
		Tag: "inbound-40191", Port: 40191, Remark: "Germany",
		Protocol: model.VMESS, Enable: true,
		Settings:       string(mustJSON(map[string]any{"clients": []map[string]any{subClient("node-only@example.com", "sub-node-only")}})),
		StreamSettings: `{"network":"tcp","security":"none"}`,
	})
	if err != nil {
		t.Fatalf("marshal snapshot: %v", err)
	}
	node := &model.Node{Name: "NL", Enable: true, BaseUrl: "https://node.example.com:2053/subs/"}
	if err := database.GetDB().Create(node).Error; err != nil {
		t.Fatalf("create node: %v", err)
	}
	na := &model.NodeAccount{
		NodeId: node.Id, RemoteInboundId: 40191, Email: "node-only@example.com",
		ClientId: "3d7a2519-d2f3-4d4e-b1f4-dc398adfa430", SubId: "sub-node-only",
		TotalGB: quota, ExpiryTime: expiry, InboundSnapshot: string(snapshot),
	}
	if err := database.GetDB().Create(na).Error; err != nil {
		t.Fatalf("create node account: %v", err)
	}

	s := subSvc()
	links, _, traffic, err := s.GetSubs("sub-node-only", "subscription.example.com", "")
	if err != nil {
		t.Fatalf("GetSubs: %v", err)
	}
	if len(links) != 1 {
		t.Fatalf("links = %d, want the node-hosted one", len(links))
	}
	if traffic.Total != quota {
		t.Errorf("header total = %d, want %d — a node-only account read as unlimited", traffic.Total, quota)
	}
	if traffic.ExpiryTime != expiry {
		t.Errorf("header expire = %d, want %d", traffic.ExpiryTime, expiry)
	}
}

// The Clash and JSON subscriptions fold the same node figures, because their
// Subscription-Userinfo header is what a client app bills against.
func TestNodeAccountContributesToTheStructuredSubscriptions(t *testing.T) {
	newSubTestDB(t)
	quota := 10 * gb
	expiry := int64(1800000000000)
	seedAccount(t, "node-only@example.com", quota, expiry)

	snapshot, err := json.Marshal(model.Inbound{
		Tag: "inbound-40191", Port: 40191, Remark: "Germany",
		Protocol: model.VMESS, Enable: true,
		Settings:       string(mustJSON(map[string]any{"clients": []map[string]any{subClient("node-only@example.com", "sub-node-only")}})),
		StreamSettings: `{"network":"tcp","security":"none"}`,
	})
	if err != nil {
		t.Fatalf("marshal snapshot: %v", err)
	}
	node := &model.Node{Name: "NL", Enable: true, BaseUrl: "https://node.example.com:2053/subs/"}
	if err := database.GetDB().Create(node).Error; err != nil {
		t.Fatalf("create node: %v", err)
	}
	na := &model.NodeAccount{
		NodeId: node.Id, RemoteInboundId: 40191, Email: "node-only@example.com",
		// The subscription id the customer's URL carries: without it the
		// subscription cannot find this row at all.
		SubId:           "sub-node-only",
		ClientId:        "3d7a2519-d2f3-4d4e-b1f4-dc398adfa430",
		TotalGB:         quota,
		ExpiryTime:      expiry,
		InboundSnapshot: string(snapshot),
	}
	if err := database.GetDB().Create(na).Error; err != nil {
		t.Fatalf("create node account: %v", err)
	}

	clash := NewSubClashService(subSvc())
	body, header, err := clash.GetClash("sub-node-only", "subscription.example.com")
	if err != nil {
		t.Fatalf("GetClash: %v", err)
	}
	if body == "" {
		t.Fatal("the Clash subscription is empty for a live node account")
	}
	// The header carries total in BYTES and expire in SECONDS.
	if want := "total=" + strconv.FormatInt(quota, 10); !strings.Contains(header, want) {
		t.Errorf("clash header %q does not carry %q", header, want)
	}
	if want := "expire=" + strconv.FormatInt(expiry/1000, 10); !strings.Contains(header, want) {
		t.Errorf("clash header %q does not carry %q", header, want)
	}
}

// mustJSON marshals a test fixture, and panics on failure: a fixture that cannot
// be marshalled is a broken test, not a runtime condition to report.
func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}