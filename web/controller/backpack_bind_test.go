package controller

import (
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

// The browser posts url-encoded (axios-init.js), with the Zefira field
// shape: iran/kharej addresses, tunnel port, forwarded ports as
// "iran:kharej" text. The bind must land all of it in the row.
func TestBackpackBindAcceptsBrowserFormPost(t *testing.T) {
	gin.SetMode(gin.TestMode)
	form := url.Values{}
	form.Set("name", "My Tunnel")
	form.Set("transport", "kcp")
	form.Set("iranIp", "5.6.7.8")
	form.Set("kharejIp", "1.2.3.4")
	form.Set("tunnelPort", "443")
	form.Set("forwardedPorts", "443:8000, 80:8080")
	form.Set("udpForward", "true")
	form.Set("preset", "throughput")
	form.Set("trafficLimitGb", "100")
	form.Set("restartHours", "24")
	form.Set("backupHosts", "9.9.9.9")

	req := httptest.NewRequest("POST", "/panel/api/tunnels/add", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = req

	row, err := bpBind(c)
	if err != nil {
		t.Fatalf("bind: %v", err)
	}
	if row.Name != "My Tunnel" || row.Transport != "kcp" || row.IranIp != "5.6.7.8" ||
		row.KharejIp != "1.2.3.4" || row.TunnelPort != 443 ||
		row.ForwardedPorts != "443:8000, 80:8080" || !row.UdpForward ||
		row.Preset != "throughput" || row.TrafficLimitGb != 100 ||
		row.RestartHours != 24 || row.BackupHosts != "9.9.9.9" {
		t.Fatalf("row = %+v, want the full Zefira field set", row)
	}
}

// Zefira's own snake_case names bind too, so a caller speaking that
// panel's API shape lands in the same row.
func TestBackpackBindAcceptsZefiraSnakeCase(t *testing.T) {
	gin.SetMode(gin.TestMode)
	form := url.Values{}
	form.Set("name", "t1")
	form.Set("iran_ip", "5.6.7.8")
	form.Set("kharej_ip", "1.2.3.4")
	form.Set("tunnel_port", "8443")
	form.Set("forwarded_ports", "443:8000")
	form.Set("udp_forward", "true")
	form.Set("traffic_limit_gb", "50")
	form.Set("restart_hours", "12")
	form.Set("backup_hosts", "9.9.9.9")

	req := httptest.NewRequest("POST", "/panel/api/tunnels/add", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = req

	row, err := bpBind(c)
	if err != nil {
		t.Fatalf("bind: %v", err)
	}
	if row.IranIp != "5.6.7.8" || row.KharejIp != "1.2.3.4" || row.TunnelPort != 8443 ||
		row.ForwardedPorts != "443:8000" || !row.UdpForward ||
		row.TrafficLimitGb != 50 || row.RestartHours != 12 || row.BackupHosts != "9.9.9.9" {
		t.Fatalf("row = %+v, want the snake_case fields bound", row)
	}
}
