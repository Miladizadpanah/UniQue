package controller

import (
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/web/locale"
)

type nodeMembershipOwnershipFixture struct {
	controller *NodeController
	admin      *model.User
	superAdmin *model.User
	owner      *model.User
	other      *model.User
}

func newNodeMembershipOwnershipFixture(t *testing.T) *nodeMembershipOwnershipFixture {
	t.Helper()
	initTestLogger(t)
	if err := database.InitDB(filepath.Join(t.TempDir(), "node-membership-ownership.db")); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	db := database.GetDB()

	admin := &model.User{Username: "node-admin", Password: "x", Enable: true}
	superAdmin := &model.User{Username: "node-super", Password: "x", Enable: true, IsSuperAdmin: true}
	owner := &model.User{Username: "node-owner", Password: "x", Enable: true, IsReseller: true}
	other := &model.User{Username: "node-other", Password: "x", Enable: true, IsReseller: true}
	for _, user := range []*model.User{admin, superAdmin, owner, other} {
		if err := db.Create(user).Error; err != nil {
			t.Fatalf("create user %q: %v", user.Username, err)
		}
	}

	if err := db.Create(&model.ResellerClient{
		Email:     "owner-client@example.com",
		InboundId: 0,
		UserId:    owner.Id,
	}).Error; err != nil {
		t.Fatalf("create reseller ownership row: %v", err)
	}

	return &nodeMembershipOwnershipFixture{
		controller: &NodeController{},
		admin:      admin,
		superAdmin: superAdmin,
		owner:      owner,
		other:      other,
	}
}

func nodeMembershipContext(user *model.User) (*gin.Context, *httptest.ResponseRecorder) {
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Set("LOGIN_USER_ROW", user)
	c.Set("base_path", "/")
	c.Set("I18n", func(i18nType locale.I18nType, key string, keyParams ...string) string { return key })
	return c, recorder
}

func TestNodeMembershipClientOwnership(t *testing.T) {
	gin.SetMode(gin.TestMode)
	f := newNodeMembershipOwnershipFixture(t)

	t.Run("missing caller is refused", func(t *testing.T) {
		c, _ := nodeMembershipContext(nil)
		if f.controller.callerMayTouchNodeMembershipClient(c, "owner-client@example.com") {
			t.Fatal("a request without a logged-in user was allowed to touch a client")
		}
	})

	t.Run("super admin is allowed", func(t *testing.T) {
		c, _ := nodeMembershipContext(f.superAdmin)
		if !f.controller.callerMayTouchNodeMembershipClient(c, "someone-else@example.com") {
			t.Fatal("a super admin was refused client membership access")
		}
	})

	t.Run("ordinary admin is allowed", func(t *testing.T) {
		c, _ := nodeMembershipContext(f.admin)
		if !f.controller.callerMayTouchNodeMembershipClient(c, "someone-else@example.com") {
			t.Fatal("an ordinary admin was refused client membership access")
		}
	})

	t.Run("reseller may touch only its own client", func(t *testing.T) {
		c, _ := nodeMembershipContext(f.owner)
		if !f.controller.callerMayTouchNodeMembershipClient(c, "owner-client@example.com") {
			t.Fatal("a reseller was refused access to its own client")
		}
		if f.controller.callerMayTouchNodeMembershipClient(c, "other-client@example.com") {
			t.Fatal("a reseller was allowed to touch another reseller's client")
		}
		if f.controller.callerMayTouchNodeMembershipClient(c, "") {
			t.Fatal("a reseller was allowed to touch a client with no email")
		}
	})
}

func TestNodeMembershipEndpointsRefuseAnotherResellersClient(t *testing.T) {
	gin.SetMode(gin.TestMode)
	f := newNodeMembershipOwnershipFixture(t)

	t.Run("list refuses another client's memberships", func(t *testing.T) {
		c, recorder := nodeMembershipContext(f.other)
		c.Request = httptest.NewRequest("GET", "/panel/api/nodes/nodeMemberships?email=owner-client@example.com", nil)
		f.controller.listNodeMemberships(c)

		var response struct {
			Success bool   `json:"success"`
			Msg     string `json:"msg"`
		}
		if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
			t.Fatalf("decode response: %v; body=%s", err, recorder.Body.String())
		}
		if response.Success {
			t.Fatalf("a reseller read another reseller's node memberships: %s", recorder.Body.String())
		}
		if !strings.Contains(response.Msg, "pages.inbounds.notFound") {
			t.Fatalf("list refused for the wrong reason: %s", recorder.Body.String())
		}
	})

	t.Run("sync refuses another client's memberships", func(t *testing.T) {
		c, recorder := nodeMembershipContext(f.other)
		c.Request = httptest.NewRequest("POST", "/panel/api/nodes/nodeMemberships", strings.NewReader(
			"email=owner-client@example.com&refsJson=%5B%5D"))
		c.Request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		f.controller.syncNodeMemberships(c)

		var response struct {
			Success bool   `json:"success"`
			Msg     string `json:"msg"`
		}
		if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
			t.Fatalf("decode response: %v; body=%s", err, recorder.Body.String())
		}
		if response.Success {
			t.Fatalf("a reseller synced another reseller's node memberships: %s", recorder.Body.String())
		}
		if !strings.Contains(response.Msg, "pages.inbounds.notFound") {
			t.Fatalf("sync refused for the wrong reason: %s", recorder.Body.String())
		}
	})

	t.Run("reseller may still read and sync its own client", func(t *testing.T) {
		c, recorder := nodeMembershipContext(f.owner)
		c.Request = httptest.NewRequest("GET", "/panel/api/nodes/nodeMemberships?email=owner-client@example.com", nil)
		f.controller.listNodeMemberships(c)

		var response struct {
			Success bool `json:"success"`
		}
		if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
			t.Fatalf("decode list response: %v; body=%s", err, recorder.Body.String())
		}
		if !response.Success {
			t.Fatalf("a reseller could not read its own node memberships: %s", recorder.Body.String())
		}

		c, recorder = nodeMembershipContext(f.owner)
		c.Request = httptest.NewRequest("POST", "/panel/api/nodes/nodeMemberships", strings.NewReader(
			"email=owner-client@example.com&refsJson=%5B%5D"))
		c.Request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		f.controller.syncNodeMemberships(c)

		if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
			t.Fatalf("decode sync response: %v; body=%s", err, recorder.Body.String())
		}
		if !response.Success {
			t.Fatalf("a reseller could not sync its own node memberships: %s", recorder.Body.String())
		}
	})
}
