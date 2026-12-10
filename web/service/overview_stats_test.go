package service

import (
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/xray"
)

// onlineClient is the fixture the online count needs: an ENABLED entry. The
// package's usual testClient seeds enable=false, which the online figure by
// design ignores, so this test would have read zero no matter what the fix did.
func onlineClient(email string) map[string]any {
	c := testClient(email)
	c["enable"] = true
	return c
}

// The overview's customers tile used to count CLIENT ENTRIES, not accounts. One
// account served on several inbounds is one customer, so a panel with 28
// customers on 157 entries read "157 users, 28 online" — and a panel where every
// connected customer was on many inbounds read MORE online users than it had
// customers at all. Both figures are account counts now.
func TestOverviewStatsCountAccountsNotEntries(t *testing.T) {
	svc := newInboundDB(t)
	db := database.GetDB()

	// One account on three inbounds, plus a second account on one, and one
	// caller-visible inbound with no accounts. Different protocols, because
	// inbounds.tag is UNIQUE and the seed helper derives it from the protocol —
	// three VLESS rows would collide before the count could be wrong.
	var inbounds []*model.Inbound
	protocols := []model.Protocol{model.VLESS, model.Trojan, model.Shadowsocks}
	for i := 0; i < 3; i++ {
		inb := seedInboundWithClients(t, protocols[i], 47000+i, []map[string]any{
			onlineClient("multi@example.com"),
		})
		inbounds = append(inbounds, inb)
	}
	seedInboundWithClients(t, model.Hysteria, 47100, []map[string]any{
		onlineClient("solo@example.com"),
	})
	// A fifth protocol, because inbounds.tag is unique and the seed helper
	// derives it from the protocol: a second VLESS row would collide here. It
	// carries no accounts at all, which the total below must ignore.
	seedInboundWithClients(t, model.VMESS, 47200, []map[string]any{})

	user := &model.User{Id: 1, Username: "admin", IsSuperAdmin: true}
	stats, err := svc.GetClientStatsFor(user)
	if err != nil {
		t.Fatalf("GetClientStatsFor: %v", err)
	}
	if stats.Total != 2 {
		t.Errorf("total = %d, want 2 accounts (one on three inbounds, one on one)", stats.Total)
	}

	// One traffic row per ACCOUNT: client_traffics is unique panel-wide, which
	// is the whole reason the entry count and the account count can differ.
	for _, email := range []string{"multi@example.com", "solo@example.com"} {
		if err := db.Create(&xray.ClientTraffic{
			Email: email, Enable: true, Total: 10 << 30,
		}).Error; err != nil {
			t.Fatalf("create traffic row for %s: %v", email, err)
		}
	}

	// Now make exactly one account connected. The online set is the running
	// core's in-memory session list, so it is set on the process rather than
	// inferred from the traffic row: the figure must stay ONE however many
	// inbound entries serve that account, which is the whole point of the test.
	p.SetOnlineClients([]string{"multi@example.com"})
	if err := db.Model(&xray.ClientTraffic{}).
		Where("email = ?", "multi@example.com").
		Updates(map[string]any{"up": 1024, "down": 2048}).Error; err != nil {
		t.Fatalf("mark the account connected: %v", err)
	}

	stats, err = svc.GetClientStatsFor(user)
	if err != nil {
		t.Fatalf("GetClientStatsFor: %v", err)
	}
	if stats.Online != 1 {
		t.Errorf("online = %d, want 1 account (not one per inbound entry)", stats.Online)
	}
	_ = inbounds
}