package service

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/logger"
	"github.com/op/go-logging"
)

// newTunnelTestDB mirrors the inbound harness: the tunnel service reaches
// database.GetDB() directly, so the test points the global at a temp file.
func newTunnelTestDB(t *testing.T) {
	t.Helper()
	emailTestLoggerOnce.Do(func() { logger.InitLogger(logging.ERROR) })
	if err := database.InitDB(filepath.Join(t.TempDir(), "test.db")); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
}

func validSetupPayload() *tunnelSetupPayload {
	return &tunnelSetupPayload{
		V:              1,
		Name:           "Coming",
		Direction:      "direct",
		Role:           "server",
		Transport:      "bh-tcp",
		Tuning:         "turbo",
		ServerHost:     "127.0.0.1",
		ServerPort:     65099,
		LocalHost:      "127.0.0.1",
		LocalPort:      65098,
		ForwardedPorts: `[{"local":8443,"backend":"","udp":false}]`,
		Token:          strings.Repeat("0123456789abcdef", 4),
		Requester:      "peer-hub",
	}
}

func TestTunnelSetupLinkRoundTrip(t *testing.T) {
	want := validSetupPayload()
	link, err := encodeTunnelSetupLink(want)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if !strings.HasPrefix(link, tunnelSetupLinkPrefix) {
		t.Fatalf("link %q missing the %q prefix", link, tunnelSetupLinkPrefix)
	}
	got, err := decodeTunnelSetupLink(link)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.Name != want.Name || got.Token != want.Token || got.ServerPort != want.ServerPort ||
		got.Role != want.Role || got.Direction != want.Direction || got.Transport != want.Transport ||
		got.ForwardedPorts != want.ForwardedPorts || got.Requester != want.Requester {
		t.Fatalf("round trip mismatch:\n got %+v\nwant %+v", got, want)
	}
	// A link pasted with surrounding whitespace (the common case) decodes.
	if _, err := decodeTunnelSetupLink("  " + link + "\n"); err != nil {
		t.Fatalf("decode with whitespace: %v", err)
	}
}

func TestDecodeTunnelSetupLinkRejects(t *testing.T) {
	cases := map[string]func(p *tunnelSetupPayload){
		"wrong version":     func(p *tunnelSetupPayload) { p.V = 2 },
		"short token":       func(p *tunnelSetupPayload) { p.Token = "xyz" },
		"zero port":         func(p *tunnelSetupPayload) { p.ServerPort = 0 },
		"port out of range": func(p *tunnelSetupPayload) { p.ServerPort = 70000 },
		"bad role":          func(p *tunnelSetupPayload) { p.Role = "both" },
		"bad direction":     func(p *tunnelSetupPayload) { p.Direction = "sideways" },
		"malformed ports":   func(p *tunnelSetupPayload) { p.ForwardedPorts = "not json" },
		"blank name":        func(p *tunnelSetupPayload) { p.Name = " " },
	}
	for name, mutate := range cases {
		p := validSetupPayload()
		mutate(p)
		link, err := encodeTunnelSetupLink(p)
		if err != nil {
			t.Fatalf("%s: encode: %v", name, err)
		}
		if _, err := decodeTunnelSetupLink(link); err == nil {
			t.Errorf("%s: decode accepted an invalid link", name)
		}
	}
	if _, err := decodeTunnelSetupLink("definitely not a setup link"); err == nil {
		t.Error("garbage string decoded without error")
	}
}

// Export renders a stored row faithfully: the other panel must be able to
// rebuild this exact half from the string alone.
func TestExportTunnelSetupLink(t *testing.T) {
	newTunnelTestDB(t)
	row := &model.TunnelPair{
		Name:           "Coming",
		Direction:      model.TunnelDirectionReverse,
		Role:           model.TunnelRoleClient,
		Transport:      "bh-tcp",
		Tuning:         "turbo",
		ServerAddr:     model.TunnelAddr{Host: "peer.example.com", Port: 65050},
		ForwardedPorts: `[{"local":8444,"backend":"","udp":false}]`,
		Token:          strings.Repeat("0123456789abcdef", 4),
		Enable:         true,
	}
	if err := database.GetDB().Create(row).Error; err != nil {
		t.Fatalf("seed row: %v", err)
	}
	link, err := (&TunnelService{}).ExportTunnelSetupLink(row.Id)
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	p, err := decodeTunnelSetupLink(link)
	if err != nil {
		t.Fatalf("decode exported link: %v", err)
	}
	if p.Name != row.Name || p.ServerHost != "peer.example.com" || p.ServerPort != 65050 ||
		p.Token != row.Token || p.Transport != "bh-tcp" || !strings.Contains(p.ForwardedPorts, "8444") {
		t.Fatalf("exported payload mismatch: %+v (row %+v)", p, row)
	}
}

// Import builds the mirror half through the approval path: opposite wire
// role, same token/ports/transport, born approved — and the fields the
// request row cannot carry (remark, TLS fingerprint, PROXY v2) converge
// onto the created half. Re-importing converges instead of duplicating.
func TestImportTunnelSetupLinkBuildsMirrorHalf(t *testing.T) {
	newTunnelTestDB(t)
	p := validSetupPayload() // source half is the SERVER role
	p.Remark = "from link"
	p.TLSFingerprint = "fp.example"
	p.ProxyV2 = true
	link, err := encodeTunnelSetupLink(p)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	svc := &TunnelService{}
	row, err := svc.ImportTunnelSetupLink(link)
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if row.Role != model.TunnelRoleClient {
		t.Fatalf("mirror role = %s, want client (opposite of the link's server)", row.Role)
	}
	if row.Name != p.Name || row.Token != p.Token || !strings.Contains(row.ForwardedPorts, "8443") {
		t.Fatalf("mirror spec mismatch: %+v", row)
	}
	if row.PeerRequestState != TunnelReqApproved {
		t.Fatalf("mirror peer state = %q, want born-approved %q", row.PeerRequestState, TunnelReqApproved)
	}
	if row.Remark != "from link" || row.TLSFingerprint != "fp.example" || !row.ProxyProtoV2 {
		t.Fatalf("link-only fields did not converge: remark=%q fingerprint=%q proxyV2=%v",
			row.Remark, row.TLSFingerprint, row.ProxyProtoV2)
	}

	again, err := svc.ImportTunnelSetupLink(link)
	if err != nil {
		t.Fatalf("re-import: %v", err)
	}
	if again.Id != row.Id {
		t.Fatalf("re-import created a second half (ids %d vs %d), want convergence", row.Id, again.Id)
	}
}
