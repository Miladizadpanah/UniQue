package model

import "testing"

// TestPairHalvesKeepTheirOwnRole is the regression for the reverse tunnel that
// sat at "up" with zero bytes.
//
// A tunnel is TWO rows: one listens (server), one dials (client). Direction
// describes the pair as a whole — reverse means the Iran side listens — and it
// is IDENTICAL on both rows. Deriving role from direction therefore stamped
// "server" on both ends, neither dialed, and the forwarded port never came up
// while both panels happily reported the tunnel as up.
func TestPairHalvesKeepTheirOwnRole(t *testing.T) {
	server := TunnelPair{Direction: TunnelDirectionReverse, Role: TunnelRoleServer}
	client := TunnelPair{Direction: TunnelDirectionReverse, Role: TunnelRoleClient}

	server.Normalize()
	client.Normalize()

	if server.Role != TunnelRoleServer {
		t.Errorf("listening half lost its role: got %q, want %q", server.Role, TunnelRoleServer)
	}
	if client.Role != TunnelRoleClient {
		t.Errorf("dialing half was rewritten to %q — nothing will ever dial", client.Role)
	}
	if server.Direction != TunnelDirectionReverse || client.Direction != TunnelDirectionReverse {
		t.Errorf("direction must survive Normalize: got %q / %q",
			server.Direction, client.Direction)
	}
}

// TestUnsetRoleFollowsDirection keeps rows written by older binaries working:
// with no role recorded, the direction's default half is assumed.
func TestUnsetRoleFollowsDirection(t *testing.T) {
	rev := TunnelPair{Direction: TunnelDirectionReverse}
	rev.Normalize()
	if rev.Role != TunnelRoleServer {
		t.Errorf("reverse with no role: got %q, want %q", rev.Role, TunnelRoleServer)
	}

	dir := TunnelPair{Direction: TunnelDirectionDirect}
	dir.Normalize()
	if dir.Role != TunnelRoleClient {
		t.Errorf("direct with no role: got %q, want %q", dir.Role, TunnelRoleClient)
	}
}

// TestDirectionRecoveredFromLegacyRole covers rows from before Direction
// existed: the stored role is the only fact, and it implies the direction.
func TestDirectionRecoveredFromLegacyRole(t *testing.T) {
	legacyClient := TunnelPair{Role: TunnelRoleClient}
	legacyClient.Normalize()
	if legacyClient.Direction != TunnelDirectionDirect {
		t.Errorf("legacy client should mean direct: got %q", legacyClient.Direction)
	}

	legacyServer := TunnelPair{Role: TunnelRoleServer}
	legacyServer.Normalize()
	if legacyServer.Direction != TunnelDirectionReverse {
		t.Errorf("legacy server should mean reverse: got %q", legacyServer.Direction)
	}
}
