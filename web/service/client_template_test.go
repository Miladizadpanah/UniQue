package service

import (
	"fmt"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
)

func templateClientByEmail(t *testing.T, inboundId int, email string) map[string]any {
	t.Helper()
	for _, c := range readClients(t, inboundId) {
		if e, _ := c["email"].(string); e == email {
			return c
		}
	}
	t.Fatalf("client %s not on inbound %d", email, inboundId)
	return nil
}

// The template lifecycle end to end: define a preset (volume + duration),
// mint a client from it onto its default inbounds, apply a different
// preset onto that client, and bulk-mint numbered usernames — all landing
// on the same stored settings and accounts mirror the ordinary client
// writes maintain.
func TestClientTemplateMintApplyBulk(t *testing.T) {
	newAccountsDB(t)
	svc := &ClientTemplateService{}
	ib := seedInboundWithClients(t, model.VLESS, 46231, []map[string]any{})
	ib2 := seedInboundWithClients(t, model.VMESS, 46232, []map[string]any{})

	tpl := &model.ClientTemplate{
		Name:           "Monthly 50",
		UsernamePrefix: "user_",
		DataLimit:      50 << 30,
		ExpireDuration: 30 * 86400,
		LimitIP:        2,
		Enable:         true,
		InboundIds:     fmt.Sprintf("[%d,%d]", ib.Id, ib2.Id),
	}
	if err := svc.Create(tpl); err != nil {
		t.Fatalf("create template: %v", err)
	}
	dup := &model.ClientTemplate{Name: "Monthly 50", Enable: true}
	if err := svc.Create(dup); err == nil {
		t.Fatal("duplicate template name accepted")
	}

	before := time.Now().UnixMilli()
	res, err := svc.CreateClientFromTemplate(tpl.Id, "", nil)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	if res.Email != "user_" {
		t.Fatalf("generated email = %q, want user_", res.Email)
	}
	if len(res.Created) != 2 {
		t.Fatalf("created on %v inbounds, failed %v", res.Created, res.Failed)
	}

	entry := templateClientByEmail(t, ib.Id, "user_")
	if entry["id"] == nil || entry["id"] == "" {
		t.Fatal("minted entry has no credential id")
	}
	if got := entry["totalGB"]; got != float64(50<<30) {
		t.Fatalf("totalGB = %v, want %v", got, float64(50<<30))
	}
	exp, _ := entry["expiryTime"].(float64)
	wantLo := before + 29*86400*1000
	wantHi := time.Now().UnixMilli() + 31*86400*1000
	if int64(exp) < wantLo || int64(exp) > wantHi {
		t.Fatalf("expiryTime %v outside [%d, %d]", exp, wantLo, wantHi)
	}
	if entry["limitIp"] != float64(2) {
		t.Fatalf("limitIp = %v, want 2", entry["limitIp"])
	}
	templateClientByEmail(t, ib2.Id, "user_")

	ids, err := svc.InboundIdsForEmail("user_")
	if err != nil || len(ids) != 2 {
		t.Fatalf("account memberships = %v, err %v; want both inbounds", ids, err)
	}

	// Apply a smaller preset onto the existing client, on every inbound.
	small := &model.ClientTemplate{Name: "Small", DataLimit: 1 << 30, ExpireDuration: 86400, Enable: true}
	if err := svc.Create(small); err != nil {
		t.Fatal(err)
	}
	updated, err := svc.ApplyToClient(small.Id, "user_")
	if err != nil || updated != 2 {
		t.Fatalf("apply updated=%d err=%v, want 2 inbounds", updated, err)
	}
	after := templateClientByEmail(t, ib.Id, "user_")
	if after["totalGB"] != float64(1<<30) {
		t.Fatalf("after apply totalGB = %v, want %v", after["totalGB"], float64(1<<30))
	}
	if after["id"] != entry["id"] {
		t.Fatal("apply changed the client's credential id")
	}

	// Bulk mint numbered usernames from the prefix.
	bulk := &model.ClientTemplate{Name: "Bulk", UsernamePrefix: "bulk_", DataLimit: 5 << 30, Enable: true}
	if err := svc.Create(bulk); err != nil {
		t.Fatal(err)
	}
	bres, err := svc.BulkCreateFromTemplate(bulk.Id, 3, 5, []int{ib.Id})
	if err != nil {
		t.Fatalf("bulk: %v", err)
	}
	if len(bres.Created) != 3 {
		t.Fatalf("bulk created %v, failed %v", bres.Created, bres.Failed)
	}
	for _, want := range []string{"bulk_5", "bulk_6", "bulk_7"} {
		templateClientByEmail(t, ib.Id, want)
	}
}
