package sub

import (
	"encoding/json"
	"net/url"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/web/service"
)

// The federation link builder used to build a SubService with NO remark model.
// genRemark reads the model's FIRST BYTE as the separator, so the empty string
// panicked the whole request the moment a node-hosted account was rendered:
// the Clients page (which shows the link beside the account) and the
// subscription (which lists it as a server) both crashed instead of answering.
//
// The test builds the service the way main.go does and renders one node link.
// Before the fix this panicked on remarkModel[0].
func TestFederationLinkRendersWithoutPanicking(t *testing.T) {
	newSubTestDB(t)

	// A node-hosted account: the hub's snapshot of the REMOTE inbound, with the
	// client it provisioned there.
	settings, err := json.Marshal(map[string]any{
		"clients": []map[string]any{
			{
				"id":       "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
				"email":    "nodeclient@example.com",
				"password": "pw-nodeclient",
				"enable":   true,
				"subId":    "sub-node-1",
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal settings: %v", err)
	}
	snapshot := model.Inbound{
		UserId:         1,
		Tag:            "inbound-39478",
		Port:           39478,
		Remark:         "Node Inbound Name",
		Protocol:       model.VLESS,
		Enable:         true,
		Listen:         "10.0.0.7",
		Settings:       string(settings),
		StreamSettings: `{"network":"tcp","security":"none"}`,
	}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatalf("marshal snapshot: %v", err)
	}

	// The node row carries the PUBLIC base the link must dial. Without a known
	// public host the link is omitted on purpose (see the dedicated test below),
	// so this renders the normal case: host from BaseUrl, port from the inbound.
	node := &model.Node{Name: "node-a", Enable: true, BaseUrl: "https://node.example.com:2053/subs/"}
	if err := database.GetDB().Create(node).Error; err != nil {
		t.Fatalf("create node: %v", err)
	}

	na := &model.NodeAccount{
		NodeId:          node.Id,
		RemoteInboundId: 7,
		Email:           "nodeclient@example.com",
		ClientId:        "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
		SubId:           "sub-node-1",
		InboundSnapshot: string(raw),
	}

	svc := NewSubServiceForFederation(service.InboundService{}, "")
	link := svc.NodeAccountLink(na)
	if link == "" {
		t.Fatalf("node link is empty: the account on the node produced no importable config")
	}
	if !strings.Contains(link, "39478") {
		t.Fatalf("node link does not carry the node inbound's port: %s", link)
	}
	// The inbound's own NAME is what the customer reads in their app, so the
	// node name must carry it rather than the port-derived tag. The name rides
	// in the link's fragment, which is percent-encoded.
	parsed, err := url.Parse(link)
	if err != nil {
		t.Fatalf("parse the generated link: %v", err)
	}
	if !strings.Contains(parsed.Fragment, "Node Inbound Name") {
		t.Fatalf("node link does not carry the inbound name: %s", link)
	}
}

// A snapshot that does not carry the account is not a reason to crash the
// request. The link generators index the clients slice with the result of
// their own lookup, so a missing client used to be clients[-1] — a panic that
// took the whole Clients page (and the subscription) down.
func TestFederationLinkWithoutTheClientDoesNotPanic(t *testing.T) {
	newSubTestDB(t)

	// The inbound as it was BEFORE the account was created: no client in it.
	settings, err := json.Marshal(map[string]any{"clients": []map[string]any{}})
	if err != nil {
		t.Fatalf("marshal settings: %v", err)
	}
	snapshot := model.Inbound{
		UserId:         1,
		Tag:            "inbound-39478",
		Port:           39478,
		Remark:         "Node Inbound Name",
		Protocol:       model.VLESS,
		Enable:         true,
		Listen:         "10.0.0.7",
		Settings:       string(settings),
		StreamSettings: `{"network":"tcp","security":"none"}`,
	}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatalf("marshal snapshot: %v", err)
	}
	na := &model.NodeAccount{
		NodeId:          1,
		RemoteInboundId: 7,
		Email:           "notthere@example.com",
		SubId:           "sub-node-2",
		InboundSnapshot: string(raw),
	}

	svc := NewSubServiceForFederation(service.InboundService{}, "")
	link := svc.NodeAccountLink(na)
	if link != "" {
		t.Fatalf("a snapshot without the account produced a link: %s", link)
	}
}

// A node account whose subscription id is missing (or was rotated away) is
// still reachable: the account row carries the customer's real subId, and the
// lookup bridges the two through the email.
func TestNodeAccountsBySubIdFindsTheAccountByEmail(t *testing.T) {
	newSubTestDB(t)

	db := database.GetDB()
	account := &model.Account{Email: "mixed@example.com", SubID: "sub-42", Enable: true}
	if err := db.Create(account).Error; err != nil {
		t.Fatalf("create account: %v", err)
	}
	// The node row knows nothing about the subscription: it was provisioned
	// before the id was minted, or the id was rotated after it was written.
	nodeAccount := &model.NodeAccount{
		NodeId:          1,
		RemoteInboundId: 7,
		Email:           "mixed@example.com",
		SubId:           "",
		InboundSnapshot: `{}`,
	}
	if err := db.Create(nodeAccount).Error; err != nil {
		t.Fatalf("create node account: %v", err)
	}

	svc := NewSubService(false, "-ieo")
	out, err := svc.nodeAccountsBySubId("sub-42")
	if err != nil {
		t.Fatalf("nodeAccountsBySubId: %v", err)
	}
	if len(out) != 1 {
		t.Fatalf("node accounts found = %d, want 1: the account with a blank sub id was dropped", len(out))
	}
	if out[0].Email != "mixed@example.com" {
		t.Fatalf("found the wrong node account: %s", out[0].Email)
	}
}

// A node account whose node has no known PUBLIC address must not produce a
// link pointing at the node's private bind address.
//
// The snapshot's Listen is what the remote inbound binds LOCALLY: a private
// address, a loopback, or a wildcard. Falling back to it shipped links the
// customer's app could not connect to, and disclosed the node's internal
// address. The link is omitted until the poll discovers the node's public
// host.
func TestNodeLinkWithoutAKnownPublicHostIsOmitted(t *testing.T) {
	newSubTestDB(t)

	settings, err := json.Marshal(map[string]any{
		"clients": []map[string]any{
			{
				"id":       "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
				"email":    "private@example.com",
				"password": "pw-private",
				"enable":   true,
				"subId":    "sub-private",
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal settings: %v", err)
	}
	snapshot := model.Inbound{
		UserId:         1,
		Tag:            "inbound-39478",
		Port:           39478,
		Remark:         "Node Inbound Name",
		Protocol:       model.VLESS,
		Enable:         true,
		Listen:         "10.0.0.7", // the node's PRIVATE bind address
		Settings:       string(settings),
		StreamSettings: `{"network":"tcp","security":"none"}`,
	}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatalf("marshal snapshot: %v", err)
	}

	// The node row exists but has no BaseUrl yet: the poll has not discovered
	// its public address.
	db := database.GetDB()
	node := &model.Node{Name: "node-a", Enable: true, BaseUrl: ""}
	if err := db.Create(node).Error; err != nil {
		t.Fatalf("create node: %v", err)
	}
	na := &model.NodeAccount{
		NodeId:          node.Id,
		RemoteInboundId: 7,
		Email:           "private@example.com",
		SubId:           "sub-private",
		InboundSnapshot: string(raw),
	}

	svc := NewSubServiceForFederation(service.InboundService{}, "")
	link := svc.NodeAccountLink(na)
	if link != "" {
		t.Fatalf("a node with no known public address produced a link to its private address: %s", link)
	}
}

// A node-hosted account must appear in the CLASH and JSON subscriptions, not
// only in the raw link subscription.
//
// Those two are built from the LOCAL inbounds, so a node-only account's Clash
// URL answered 400 "Error!" and a mixed local+node account silently lost
// every node proxy.
func TestNodeAccountAppearsInTheStructuredSubscriptions(t *testing.T) {
	newSubTestDB(t)

	settings, err := json.Marshal(map[string]any{
		"clients": []map[string]any{
			{
				"id":       "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
				"email":    "clash@example.com",
				"password": "pw-clash",
				"enable":   true,
				"subId":    "sub-clash",
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal settings: %v", err)
	}
	snapshot := model.Inbound{
		UserId:         1,
		Tag:            "inbound-39478",
		Port:           39478,
		Remark:         "Node Inbound Name",
		Protocol:       model.VLESS,
		Enable:         true,
		Listen:         "10.0.0.7",
		Settings:       string(settings),
		StreamSettings: `{"network":"tcp","security":"none"}`,
	}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatalf("marshal snapshot: %v", err)
	}

	db := database.GetDB()
	node := &model.Node{Name: "node-a", Enable: true, BaseUrl: "https://node.example.com:2053/subs/"}
	if err := db.Create(node).Error; err != nil {
		t.Fatalf("create node: %v", err)
	}
	na := &model.NodeAccount{
		NodeId:          node.Id,
		RemoteInboundId: 7,
		Email:           "clash@example.com",
		SubId:           "sub-clash",
		InboundSnapshot: string(raw),
	}
	if err := db.Create(na).Error; err != nil {
		t.Fatalf("create node account: %v", err)
	}

	// The Clash subscription.
	clashSvc := NewSubClashService(NewSubService(false, "-ieo"))
	clash, _, err := clashSvc.GetClash("sub-clash", "hub.example.com")
	if err != nil {
		t.Fatalf("GetClash: %v", err)
	}
	if !strings.Contains(clash, "node.example.com") {
		t.Fatalf("the Clash subscription does not carry the node's proxies:\n%s", clash)
	}
	// It must point at the node's PUBLIC host, not at its private bind address.
	if strings.Contains(clash, "10.0.0.7") {
		t.Fatalf("the Clash subscription publishes the node's private address:\n%s", clash)
	}

	// The JSON subscription.
	jsonSvc := NewSubJsonService("", "", "", "", NewSubService(false, "-ieo"))
	js, _, err := jsonSvc.GetJson("sub-clash", "hub.example.com")
	if err != nil {
		t.Fatalf("GetJson: %v", err)
	}
	if !strings.Contains(js, "node.example.com") {
		t.Fatalf("the JSON subscription does not carry the node's configs:\n%s", js)
	}
	if strings.Contains(js, "10.0.0.7") {
		t.Fatalf("the JSON subscription publishes the node's private address:\n%s", js)
	}
}
