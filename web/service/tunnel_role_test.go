package service

import (
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database/model"
)

// TestOppositeTunnelRole pins the bug this service fixed: the destination
// half used to inherit the requester's role from the Iran-relative Direction
// and end up the same side of the link (two listeners on a reverse pair,
// two dialers on a direct one). A pair must be one listener and one dialer.
func TestOppositeTunnelRole(t *testing.T) {
	tests := []struct {
		in   model.TunnelRole
		want model.TunnelRole
	}{
		{model.TunnelRoleClient, model.TunnelRoleServer},
		{model.TunnelRoleServer, model.TunnelRoleClient},
		{"", ""},
	}
	for _, tt := range tests {
		if got := oppositeTunnelRole(tt.in); got != tt.want {
			t.Errorf("oppositeTunnelRole(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

// TestDirectionForRole keeps the stored label consistent with the explicit
// wire role: a client row is Direct, a server row Reverse, so the UI and the
// audit do not describe the half opposite to what the engine does with it.
func TestDirectionForRole(t *testing.T) {
	if got := directionForRole(model.TunnelRoleClient); got != model.TunnelDirectionDirect {
		t.Errorf("directionForRole(client) = %q, want direct", got)
	}
	if got := directionForRole(model.TunnelRoleServer); got != model.TunnelDirectionReverse {
		t.Errorf("directionForRole(server) = %q, want reverse", got)
	}
}