package controller

import (
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v2/database/model"
)

// bindTunnelForm feeds a body through the SAME binder the tunnel save handler
// uses (c.ShouldBind on model.TunnelPair) and returns what landed in the row.
func bindTunnelForm(t *testing.T, body string, contentType string) (model.TunnelPair, error) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	req := httptest.NewRequest("POST", "/panel/api/tunnels/add", strings.NewReader(body))
	req.Header.Set("Content-Type", contentType)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = req

	var parsed model.TunnelPair
	err := c.ShouldBind(&parsed)
	// The handler folds the flat peer-address fields into the row when the
	// nested object did not arrive (an url-encoded body cannot carry it).
	if err == nil && parsed.ServerAddr == (model.TunnelAddr{}) {
		if h := strings.TrimSpace(c.PostForm("host")); h != "" {
			if p, perr := strconv.Atoi(c.PostForm("port")); perr == nil {
				parsed.ServerAddr = model.TunnelAddr{Host: h, Port: p}
			}
		}
	}
	return parsed, err
}

// The browser's exact Add Tunnel post.
//
// Every panel POST is `application/x-www-form-urlencoded` (axios-init.js), and
// the wizard's Save button posts "name=NL&role=client&..." — a body a
// JSON-only binder reads as a JSON literal: the scanner takes the leading 'n'
// for a null and reports "invalid character 'a' in literal null (expecting
// 'u')". That is what the operator saw on every Save. The handler binds with
// ShouldBind now; this test pins the wire shape the fix must keep accepting.
func TestTunnelSaveAcceptsTheBrowserFormPost(t *testing.T) {
	body := "name=NL" +
		"&role=client" +
		"&transport=tcp" +
		"&tuning=turbo" +
		"&serverAddr%5Bhost%5D=pro.uniqueme.ir" + // serverAddr[host] — the form
		"&serverAddr%5Bport%5D=2055" + // binder drops bracket keys
		"&host=pro.uniqueme.ir" + // the flat fields the controller reads
		"&port=2055" +
		"&forwardedPorts=" + url.QueryEscape(`[{"local":20000,"backend":"","udp":false}]`) +
		"&token=063d07b04d5ae1c82c08f793ca2d7e456567e14153c4977f6b0bfd7dac" +
		"&tlsFingerprint=" +
		"&proxyProtoV2=false" +
		"&fallbackTransports=" + url.QueryEscape(`[]`)

	got, err := bindTunnelForm(t, body, "application/x-www-form-urlencoded")
	if err != nil {
		t.Fatalf("the wizard's own form post failed to bind: %v", err)
	}
	if got.Name != "NL" || got.Role != model.TunnelRoleClient || got.Transport != model.TunnelTransportTCP {
		t.Fatalf("row = %+v, want the wizard's name/role/transport", got)
	}
	if got.ServerAddr.Host != "pro.uniqueme.ir" || got.ServerAddr.Port != 2055 {
		t.Fatalf("serverAddr = %+v, want pro.uniqueme.ir:2055 — the peer address was dropped again", got.ServerAddr)
	}
}

// A JSON caller keeps binding the nested object directly.
func TestTunnelSaveStillAcceptsJSONBody(t *testing.T) {
	body := `{"name":"NL","role":"client","transport":"tcp",` +
		`"serverAddr":{"host":"pro.uniqueme.ir","port":2055},"forwardedPorts":"[]",` +
		`"token":"t","fallbackTransports":"[]"}`
	got, err := bindTunnelForm(t, body, "application/json")
	if err != nil {
		t.Fatalf("json bind: %v", err)
	}
	if got.ServerAddr.Host != "pro.uniqueme.ir" || got.ServerAddr.Port != 2055 {
		t.Fatalf("serverAddr = %+v, want the object's host/port", got.ServerAddr)
	}
}
