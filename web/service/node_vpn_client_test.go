package service

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
)

// An inbound created on a NODE used to be invisible in the hub's client form for
// every protocol that is not Xray-native: an operator built an L2TP inbound on
// the destination panel and then had no way to give anyone an account on it from
// the panel they actually work in. nodeMintable governs both halves of that —
// what the form offers and what NodeAddClient accepts.
func TestNodeMintableCoversTheCredentialVpnProtocols(t *testing.T) {
	mintable := []model.Protocol{
		model.L2TP, model.PPTP, model.OPENVPN, model.OPENCONNECT,
		model.SSTP, model.IKEV2, model.SSH,
		// and the Xray-native ones it already covered
		model.VLESS, model.VMESS, model.Trojan,
	}
	for _, p := range mintable {
		if !nodeMintable(p) {
			t.Errorf("%s is not mintable, so an %s inbound on a node never appears in the client form", p, p)
		}
	}
	for _, p := range []model.Protocol{model.WireGuard, model.AWG, model.WGC, model.GRE, model.MTPROTO, model.Mixed, model.HTTP} {
		if nodeMintable(p) {
			t.Errorf("%s is mintable, which it must not be: it needs an operator decision the node API cannot make", p)
		}
	}
}

// The login name of a credential-VPN account is the customer's email and the
// password is minted, so the account the hub provisioned is one the node's
// RADIUS server can actually authenticate.
func TestNodeAddClientMintsALoginNameForACredentialVpnInbound(t *testing.T) {
	svc := newInboundDB(t)
	inbound := seedInboundWithClients(t, model.L2TP, 47001, []map[string]any{})

	client, err := svc.NodeAddClient(NodeClientCreate{
		InboundId: inbound.Id,
		Email:     "vpn-customer@example.com",
		// Disabled: the gRPC half is skipped in the harness (see newInboundDB).
		Enable: nodeClientEnabled(false),
	})
	if err != nil {
		t.Fatalf("provision on an l2tp inbound was refused: %v", err)
	}
	if client.ID != "vpn-customer@example.com" {
		t.Errorf("login name = %q, want the account's email: it is what the RADIUS record carries", client.ID)
	}
	if client.Password == "" {
		t.Error("no password was minted, so the account cannot authenticate")
	}

	entries := readClients(t, inbound.Id)
	if len(entries) != 1 {
		t.Fatalf("inbound holds %d clients, want the one provisioned account", len(entries))
	}
	got := entries[0]
	if got["id"] != "vpn-customer@example.com" {
		t.Errorf("stored id = %v, want the login name", got["id"])
	}
	if pw, _ := got["password"].(string); strings.TrimSpace(pw) == "" {
		t.Error("stored entry has no password")
	}
}

// A PSK or EAP-TLS IKEv2 inbound serves exactly one account: the daemon's config
// cannot describe more, so the node must refuse a second provision instead of
// writing a config that only half-loads.
func TestNodeAddClientRefusesASecondAccountOnAPskIkev2Inbound(t *testing.T) {
	svc := newInboundDB(t)
	settings, err := json.Marshal(map[string]any{
		"authMode": "psk",
		"clients": []map[string]any{
			{"email": "first@example.com", "id": "first@example.com", "password": "p1", "enable": false},
		},
	})
	if err != nil {
		t.Fatalf("marshal settings: %v", err)
	}
	inbound := &model.Inbound{
		UserId: 1, Tag: "ikev2-inbound", Port: 47002,
		Protocol: model.IKEV2, Enable: true, Settings: string(settings),
	}
	if err := database.GetDB().Create(inbound).Error; err != nil {
		t.Fatalf("create inbound: %v", err)
	}

	if _, err := svc.NodeAddClient(NodeClientCreate{
		InboundId: inbound.Id,
		Email:     "second@example.com",
		Enable:    nodeClientEnabled(false),
	}); err == nil {
		t.Fatal("a second account on a PSK/EAP-TLS IKEv2 inbound was accepted")
	} else if !strings.Contains(strings.ToLower(err.Error()), "only one") {
		t.Fatalf("error = %v, want the one-account rule (the daemon config cannot hold more)", err)
	}
}

// An empty certificate on a TLS inbound used to make the core refuse the WHOLE
// config, so every other inbound on the box was down with it — the core never
// started, and the panel kept offering the listener that caused it.
func TestInboundConfigRejectsTLSWithNoCertificate(t *testing.T) {
	svc := newInboundDB(t)

	cases := []struct {
		name    string
		stream  string
		refused bool
	}{
		{"tls with an empty certificates list", `{"network":"tcp","security":"tls","tlsSettings":{"certificates":[]}}`, true},
		{"tls with no tlsSettings at all", `{"network":"tcp","security":"tls"}`, true},
		{"tls with a certificateFile that does not exist", `{"network":"tcp","security":"tls","tlsSettings":{"certificates":[{"certificateFile":"/nonexistent/cert.pem","keyFile":"/nonexistent/key.pem"}]}}`, true},
		{"tls with a blank certificateFile", `{"network":"tcp","security":"tls","tlsSettings":{"certificates":[{"certificateFile":"  ","certificate":"  "}]}}`, true},
		{"reality needs no certificate", `{"network":"tcp","security":"reality","realitySettings":{"show":false}}`, false},
		{"plain tcp needs no certificate", `{"network":"tcp","security":"none"}`, false},
		{"tls with an inline certificate", `{"network":"tcp","security":"tls","tlsSettings":{"certificates":[{"certificate":["-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----"]}]}}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := svc.validateInboundConfig(&model.Inbound{
				Port:           443,
				StreamSettings: tc.stream,
			})
			if tc.refused && err == nil {
				t.Error("accepted a TLS inbound with nothing to present: the core would refuse the whole config")
			}
			if !tc.refused && err != nil {
				t.Errorf("refused a usable stream: %v", err)
			}
		})
	}
}

// A certificate FILE the host actually has is enough — that is what the
// "bind the panel's certificate" flow writes.
func TestStreamTLSWithoutCertificateAcceptsARealFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cert.pem")
	if err := os.WriteFile(path, []byte("cert"), 0o600); err != nil {
		t.Fatalf("write temp cert: %v", err)
	}
	if streamTLSWithoutCertificate(`{"network":"tcp","security":"tls","tlsSettings":{"certificates":[{"certificateFile":"` + path + `","keyFile":"` + path + `"}]}}`) {
		t.Error("a certificate file that exists reads as no certificate")
	}
}
