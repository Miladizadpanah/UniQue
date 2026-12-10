package controller

import (
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

// bindNodeMembershipForm feeds a body through the SAME binder the handler uses
// and returns the resolved refs.
func bindNodeMembershipForm(t *testing.T, body string) ([]int, error) {
	t.Helper()
	req := httptest.NewRequest("POST", "/panel/api/nodes/nodeMemberships", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = req

	var parsed nodeMembershipSyncBody
	if err := c.ShouldBind(&parsed); err != nil {
		return nil, err
	}
	refs, err := parsed.membershipRefs(req.PostForm)
	if err != nil {
		return nil, err
	}
	out := make([]int, 0, len(refs))
	for _, r := range refs {
		out = append(out, r.NodeId*1000+r.RemoteInboundId)
	}
	return out, nil
}

// The form the browser actually sends.
//
// Every panel POST is `application/x-www-form-urlencoded` (axios-init.js), and
// that encoding cannot carry an array of structs. Posting `refs` directly
// produced `refs[nodeId]=..&refs[remoteInboundId]=..`, which Gin's form binder
// drops: the handler then ran with an EMPTY list, created nothing on the node
// and answered success. That is exactly the reported bug — a client ticked onto
// a node inbound came back with "Not on any inbound". The list now travels as
// JSON text under refsJson.
func TestNodeMembershipRefsSurviveTheBrowserFormPost(t *testing.T) {
	gin.SetMode(gin.TestMode)

	refs := `[{"nodeId":2,"remoteInboundId":7},{"nodeId":2,"remoteInboundId":9}]`
	body := "email=customer@example.com" +
		"&subId=sub-1" +
		"&totalGb=0" +
		"&expiryTime=0" +
		"&enable=true" +
		"&refsJson=" + url.QueryEscape(refs)

	got, err := bindNodeMembershipForm(t, body)
	if err != nil {
		t.Fatalf("bind: %v", err)
	}
	if len(got) != 2 || got[0] != 2007 || got[1] != 2009 {
		t.Fatalf("refs after the browser form post = %v, want [2007 2009]: the node memberships were dropped again", got)
	}
}

// A JSON client that posts the array itself must keep working.
func TestNodeMembershipRefsStillBindFromJSONBody(t *testing.T) {
	gin.SetMode(gin.TestMode)

	req := httptest.NewRequest("POST", "/panel/api/nodes/nodeMemberships", strings.NewReader(
		`{"email":"customer@example.com","refs":[{"nodeId":3,"remoteInboundId":4}]}`))
	req.Header.Set("Content-Type", "application/json")
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = req

	var parsed nodeMembershipSyncBody
	if err := c.ShouldBind(&parsed); err != nil {
		t.Fatalf("bind: %v", err)
	}
	refs, err := parsed.membershipRefs(req.PostForm)
	if err != nil {
		t.Fatalf("membershipRefs: %v", err)
	}
	if len(refs) != 1 || refs[0].NodeId != 3 || refs[0].RemoteInboundId != 4 {
		t.Fatalf("refs = %+v, want one ref to node 3 inbound 4", refs)
	}
}

// Malformed text must fail loudly. A silent empty list is what made the broken
// payload look like a successful save.
func TestNodeMembershipRefsRejectMalformedJSON(t *testing.T) {
	gin.SetMode(gin.TestMode)

	body := "email=customer@example.com&refsJson=" + url.QueryEscape(`[{"nodeId":`)
	if _, err := bindNodeMembershipForm(t, body); err == nil {
		t.Fatal("malformed refsJson was accepted as an empty list")
	}
}

// An explicitly empty list is a real answer ("remove every node membership")
// and must not be confused with "the carrier was absent".
func TestNodeMembershipRefsAcceptAnExplicitEmptyList(t *testing.T) {
	gin.SetMode(gin.TestMode)

	body := "email=customer@example.com&refsJson=" + url.QueryEscape(`[]`)
	got, err := bindNodeMembershipForm(t, body)
	if err != nil {
		t.Fatalf("bind: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("refs = %v, want an empty set", got)
	}
}

// A tab opened BEFORE the upgrade still posts the old bracket form. It must be
// read as that tab's ticks, not as "remove every membership": the fallback is
// the difference between a stale tab doing nothing harmful and it deleting
// accounts the customer is actively using.
func TestNodeMembershipRefsStillReadTheLegacyBracketForm(t *testing.T) {
	gin.SetMode(gin.TestMode)

	body := "email=customer@example.com" +
		"&refs%5BnodeId%5D=4&refs%5BremoteInboundId%5D=8" +
		"&refs%5BnodeId%5D=4&refs%5BremoteInboundId%5D=12"

	got, err := bindNodeMembershipForm(t, body)
	if err != nil {
		t.Fatalf("bind: %v", err)
	}
	if len(got) != 2 || got[0] != 4008 || got[1] != 4012 {
		t.Fatalf("legacy refs = %v, want [4008 4012]", got)
	}
}
