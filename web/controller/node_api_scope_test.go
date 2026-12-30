package controller

import (
	"net/http"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/web/service"
)

// The node-token scope gate is method-aware where one path serves both
// verbs: GET /panel/node/clients lists accounts (read), POST on the same
// path PROVISIONS one (write). Classifying by path alone put provisioning
// in the read set, so a read-only scoped token could mint clients — the
// escalation the scope split exists to prevent.
func TestRouteScopeForPathIsMethodAware(t *testing.T) {
	cases := []struct {
		method, path string
		want         int64
	}{
		{http.MethodGet, "/panel/node/clients", service.RouteScopeRead},
		{http.MethodPost, "/panel/node/clients", service.RouteScopeWrite},
		{http.MethodGet, "/panel/node/inbounds", service.RouteScopeRead},
		{http.MethodPost, "/panel/node/inbounds", service.RouteScopeWrite},
		{http.MethodGet, "/panel/node/traffic", service.RouteScopeRead},
		{http.MethodPost, "/panel/node/heartbeat", service.RouteScopeTelemetry},
		{http.MethodPost, "/panel/node/some/future/route", service.RouteScopeWrite},
	}
	for _, tc := range cases {
		if got := routeScopeForPath(tc.method, tc.path); got != tc.want {
			t.Errorf("routeScopeForPath(%s, %s) = %d, want %d", tc.method, tc.path, got, tc.want)
		}
	}
}
