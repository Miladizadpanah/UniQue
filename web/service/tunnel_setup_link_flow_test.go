package service

import (
	"encoding/json"
	"net"
	"strconv"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
)

// freePortForFlow asks the kernel for a free port; the wizard's forwarded
// ports are bound at save time, so a fixed port would be flaky on CI.
func freePortForFlow(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	return p
}

// TestBackpackSetupLinkPairing is the whole of the requested flow in one
// test: build THIS half → one backpack:// link → review on the other panel
// → Create This Tunnel → the mirror half with the same token, carrier,
// preset and ports, opposite wire role, no approval request filed.
func TestBackpackSetupLinkPairing(t *testing.T) {
	newTunnelTestDB(t)
	port := freePortForFlow(t)
	forward := freePortForFlow(t)
	maps, err := json.Marshal([]model.TunnelPortMap{{Local: forward, Backend: "127.0.0.1:9"}})
	if err != nil {
		t.Fatal(err)
	}
	tok := strings.Repeat("0123456789abcdef", 4)
	row := &model.TunnelPair{
		Name:           "Iran side",
		Direction:      model.TunnelDirectionReverse,
		Role:           model.TunnelRoleServer,
		Transport:      model.TunnelTransportTCPMux,
		Tuning:         "aggressive",
		ServerAddr:     model.TunnelAddr{Host: "127.0.0.1", Port: port},
		ForwardedPorts: string(maps),
		Token:          tok,
		Enable:         true,
	}
	if err := database.GetDB().Create(row).Error; err != nil {
		t.Fatal(err)
	}
	svc := &TunnelService{}
	info, err := svc.ExportTunnelSetupLinkInfo(row.Id, "pro.example.com:2056")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(info.Link, "backpack://2.") {
		t.Fatalf("link = %q, want a BackPack format-2 link", info.Link[:20])
	}
	if info.Side != "kharej" || info.Host != "pro.example.com" || info.Port != port {
		t.Fatalf("done-pane info mismatch: %+v", info)
	}
	if info.Install != uniqueInstallLine || info.Apply == "" {
		t.Fatalf("the wizard's install/apply lines are missing: %+v", info)
	}
	// The other panel has its OWN tunnel table: a setup link is a
	// point-to-point pairing between two panels, never a loopback to the
	// same row. Empty this panel's half so the import is exactly the
	// "other, still empty, panel" state (one DB handle keeps the test
	// process's global store consistent with the other service tests).
	if err := database.GetDB().Delete(&model.TunnelPair{}, row.Id).Error; err != nil {
		t.Fatal(err)
	}

	l, err := decodeBackpackSetupLink(info.Link)
	if err != nil {
		t.Fatal(err)
	}
	if l.From != "iran" || l.Tr != "tcpmux" || l.Preset != "aggressive" ||
		l.Tok != tok || l.Port != strconv.Itoa(port) ||
		!strings.Contains(l.Ports, strconv.Itoa(forward)) {
		t.Fatalf("link did not carry the paired spec: %+v", l)
	}

	preview, err := svc.SetupLinkPreview(info.Link)
	if err != nil {
		t.Fatal(err)
	}
	if preview.Side != "kharej" || preview.AlreadyHere || preview.TokenHint == "" || preview.TokenHint == tok {
		t.Fatalf("review pane is wrong or leaks the token: %+v", preview)
	}

	mirror, err := svc.ImportTunnelSetupLink(info.Link)
	if err != nil {
		t.Fatal(err)
	}
	if mirror.Role != model.TunnelRoleClient || mirror.Direction != model.TunnelDirectionDirect {
		t.Fatalf("mirror half is not the dialing kharej: %+v", mirror)
	}
	if mirror.Token != tok || mirror.Transport != model.TunnelTransportTCPMux ||
		mirror.Tuning != "aggressive" || mirror.ServerAddr.Host != "pro.example.com" ||
		mirror.ServerAddr.Port != port || !strings.Contains(mirror.ForwardedPorts, strconv.Itoa(forward)) {
		t.Fatalf("mirror spec differs from the link: %+v", mirror)
	}
	var requests int64
	_ = database.GetDB().Model(&model.TunnelRequest{}).Count(&requests).Error
	if requests != 0 {
		t.Fatalf("import filed %d approval requests; BackPack has no inbox", requests)
	}
	// Re-pasting the same link converges instead of creating a second half.
	again, err := svc.ImportTunnelSetupLink(info.Link)
	if err != nil {
		t.Fatal(err)
	}
	if again.Id != mirror.Id {
		t.Fatalf("re-paste created a second half (%d vs %d)", again.Id, mirror.Id)
	}
	after, err := svc.SetupLinkPreview(info.Link)
	if err != nil || !after.AlreadyHere {
		t.Fatalf("review did not recognise the existing half: %+v, %v", after, err)
	}
}
