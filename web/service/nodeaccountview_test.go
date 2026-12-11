package service

import (
	"encoding/json"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database/model"
)

// A node-hosted L2TP account has no importable proxy URI. The Nodes page and the
// Clients page must render the fields the customer types into their VPN client —
// address, username, password and the inbound's IPsec PSK — rather than a
// synthetic trojan:// card that names the wrong protocol.
func TestDescribeNodeAccountProjectsL2TPCredentials(t *testing.T) {
	settings, _ := json.Marshal(map[string]any{
		"ipsecEnable": true,
		"ipsecPsk":    "shared-psk",
		"clients": []model.Client{
			{ID: "milad", Email: "MILAD", Password: "pw-1"},
		},
	})
	na := &model.NodeAccount{
		Email:           "MILAD",
		ClientId:        "milad",
		RemoteInboundId: 55,
		Node:            model.Node{BaseUrl: "https://pro.uniqueme.ir:2053/subs"},
		InboundSnapshot: mustSnapshot(t, &model.Inbound{
			Id: 55, Protocol: model.L2TP, Port: 1701, Remark: "NL-L2TP",
			Settings: string(settings),
		}),
	}
	got := DescribeNodeAccount(na)
	if got.Linkable {
		t.Fatal("l2tp must not be linkable: it has no importable URI")
	}
	if got.Server != "pro.uniqueme.ir" || got.Port != 1701 {
		t.Errorf("endpoint = %q:%d, want pro.uniqueme.ir:1701", got.Server, got.Port)
	}
	if got.Username != "milad" || got.Password != "pw-1" {
		t.Errorf("credentials = %q / %q, want milad / pw-1", got.Username, got.Password)
	}
	if got.PSK != "shared-psk" {
		t.Errorf("psk = %q, want shared-psk", got.PSK)
	}
	if got.HideUserPass {
		t.Error("l2tp keeps its username/password rows")
	}
}

// An L2TP inbound with IPsec off must not advertise a stale key.
func TestDescribeNodeAccountOmitsL2TPPSKWhenIPsecIsOff(t *testing.T) {
	settings, _ := json.Marshal(map[string]any{
		"ipsecEnable": false,
		"ipsecPsk":    "stale",
		"clients":     []model.Client{{ID: "c", Email: "c", Password: "p"}},
	})
	na := &model.NodeAccount{
		Email: "c", ClientId: "c",
		Node:            model.Node{BaseUrl: "pro.uniqueme.ir"},
		InboundSnapshot: mustSnapshot(t, &model.Inbound{Protocol: model.L2TP, Port: 1701, Settings: string(settings)}),
	}
	if got := DescribeNodeAccount(na).PSK; got != "" {
		t.Errorf("psk = %q, want empty when ipsec is off", got)
	}
}

// IKEv2 psk/eap-tls authenticate with the key or a client certificate, not the
// account id/password, so those rows are hidden — the same rule the export uses.
func TestDescribeNodeAccountHidesUserPassForIKEv2PSK(t *testing.T) {
	settings, _ := json.Marshal(map[string]any{
		"authMode": "psk",
		"psk":      "ike-key",
		"clients":  []model.Client{{ID: "u", Email: "u", Password: "p"}},
	})
	na := &model.NodeAccount{
		Email: "u", ClientId: "u",
		Node:            model.Node{BaseUrl: "pro.uniqueme.ir"},
		InboundSnapshot: mustSnapshot(t, &model.Inbound{Protocol: model.IKEV2, Port: 500, Settings: string(settings)}),
	}
	got := DescribeNodeAccount(na)
	if !got.HideUserPass {
		t.Error("ikev2 psk must hide the username/password rows")
	}
	if got.PSK != "ike-key" {
		t.Errorf("psk = %q, want ike-key", got.PSK)
	}
}

// An importable protocol keeps its real link and reports no VPN credential
// fields; Linkable is what tells the UI which shape to render.
func TestDescribeNodeAccountKeepsImportableLink(t *testing.T) {
	settings := `{"clients":[{"id":"11111111-1111-1111-1111-111111111111","email":"v"}]}`
	na := &model.NodeAccount{
		Email: "v", ClientId: "11111111-1111-1111-1111-111111111111",
		Node:            model.Node{BaseUrl: "https://pro.uniqueme.ir:2053/subs"},
		InboundSnapshot: mustSnapshot(t, &model.Inbound{Protocol: model.VLESS, Port: 443, Settings: settings}),
	}
	got := DescribeNodeAccount(na)
	if !got.Linkable {
		t.Fatal("vless must stay linkable")
	}
	if got.Username != "" || got.Password != "" || got.PSK != "" {
		t.Errorf("vless grew VPN credential fields: %+v", got)
	}
}

func mustSnapshot(t *testing.T, inb *model.Inbound) string {
	t.Helper()
	b, err := json.Marshal(inb)
	if err != nil {
		t.Fatalf("marshal snapshot: %v", err)
	}
	return string(b)
}
