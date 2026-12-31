package service

import (
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database/model"
)

// The Zefira tunnel schema, ported: the cases Zefira's own validators
// reject must be rejected here too, byte for byte in spirit.

func bpValid() *model.BackpackTunnel {
	return &model.BackpackTunnel{
		Name: "My Tunnel", Transport: "tcp", IranIp: "5.6.7.8",
		KharejIp: "1.2.3.4", TunnelPort: 443,
		ForwardedPorts: "443:8000, 80:8080", Preset: "turbo",
	}
}

func TestBackpackValidateAcceptsZefiraShape(t *testing.T) {
	s := &BackpackService{}
	row := bpValid()
	if err := s.Validate(row); err != nil {
		t.Fatalf("validate: %v", err)
	}
	if row.ForwardedPorts != "443:8000, 80:8080" {
		t.Fatalf("forwardedPorts = %q, want the tidied Zefira form", row.ForwardedPorts)
	}
	// Every transport Zefira offers must validate.
	for _, tr := range model.BackpackTransports {
		row = bpValid()
		row.Transport = tr
		if err := s.Validate(row); err != nil {
			t.Fatalf("transport %s: %v", tr, err)
		}
	}
}

func TestBackpackValidateRejectsBadPorts(t *testing.T) {
	s := &BackpackService{}
	for _, ports := range []string{"99999:1", "443:0", "443", "443:8000, 443:9000", "abc:8000"} {
		row := bpValid()
		row.ForwardedPorts = ports
		if err := s.Validate(row); err == nil {
			t.Fatalf("ports %q accepted, want rejection", ports)
		}
	}
}

func TestBackpackThroughputIsKcpOnly(t *testing.T) {
	s := &BackpackService{}
	row := bpValid()
	row.Preset = "throughput"
	if err := s.Validate(row); err == nil {
		t.Fatal("throughput on tcp accepted; upstream only suits it to kcp")
	}
	row.Transport = "kcp"
	if err := s.Validate(row); err != nil {
		t.Fatalf("throughput on kcp: %v", err)
	}
}

func TestBackpackValidateBlocksMetadataTargets(t *testing.T) {
	s := &BackpackService{}
	row := bpValid()
	row.IranIp = "169.254.169.254"
	if err := s.Validate(row); err == nil {
		t.Fatal("metadata iran_ip accepted")
	}
	row = bpValid()
	row.BackupHosts = "169.254.169.254"
	if err := s.Validate(row); err == nil {
		t.Fatal("metadata backup host accepted")
	}
}

func TestBackpackGuideCarriesZefiraWizard(t *testing.T) {
	row := bpValid()
	row.TrafficLimitGb = 100
	row.RestartHours = 24
	row.BackupHosts = "9.9.9.9"
	guide := BackpackGuide(row, "tok123")
	for _, want := range []string{
		"UNIQUE x BACKPACK", "BackPack v2.0.0",
		BackpackPinCommit, BackpackPinSHA256,
		"TOKEN          : tok123",
		"Exposed ports  : 443:8000, 80:8080",
		"Traffic limit : 100 GB", "Restart both  : every 24 h",
		"Backup hosts  : 9.9.9.9",
		"sudo backpack link apply",
		"Check now\" to probe 5.6.7.8:443",
	} {
		if !strings.Contains(guide, want) {
			t.Fatalf("guide missing %q", want)
		}
	}
	// A tunnel with none of the optional settings shows none of them.
	plain := BackpackGuide(bpValid(), "tok123")
	if strings.Contains(plain, "Traffic limit :") || strings.Contains(plain, "Backup hosts  :") {
		t.Fatal("plain guide grew optional sections it does not set")
	}
}

func TestBackpackProbeBlocksMetadataWithoutDialing(t *testing.T) {
	online, lat, reason := bpProbe("169.254.169.254", 443, 50_000_000)
	if online || lat != nil || reason != "blocked" {
		t.Fatalf("probe = (%v, %v, %q), want blocked", online, lat, reason)
	}
}
