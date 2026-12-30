package service

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The peer panel API URL is auto-detected from the tunnel's peer HOST: the
// candidates are the standard panel ports over https then http, each with
// and without the "/subs" base path, best guess first. No operator ever
// types a peer panel URL, a source address or a legacy node token again.
func TestTunnelPeerCandidatesFromHost(t *testing.T) {
	got := tunnelPeerCandidates("ans.uniqueme.ir")
	if len(got) == 0 {
		t.Fatal("no candidates for a plain host")
	}
	if got[0] != "https://ans.uniqueme.ir:2053" {
		t.Fatalf("first candidate = %q, want the default panel https://ans.uniqueme.ir:2053", got[0])
	}
	for _, want := range []string{
		"https://ans.uniqueme.ir:2053/subs",
		"https://ans.uniqueme.ir:443",
		"https://ans.uniqueme.ir:2056",
		"http://ans.uniqueme.ir:2053",
		"http://ans.uniqueme.ir:2056",
		"http://ans.uniqueme.ir:80",
	} {
		found := false
		for _, c := range got {
			if c == want {
				found = true
			}
		}
		if !found {
			t.Errorf("candidates missing %q (got %v)", want, got)
		}
	}
}

func TestTunnelPeerCandidatesHonoursWrittenSchemeAndPort(t *testing.T) {
	got := tunnelPeerCandidates("https://node.example.com:2053/subs/")
	if len(got) != 1 || got[0] != "https://node.example.com:2053/subs" {
		t.Fatalf("schemeful host = %v, want the single written base", got)
	}

	got = tunnelPeerCandidates("node.example.com:8443")
	if len(got) == 0 || got[0] != "https://node.example.com:8443" {
		t.Fatalf("host:port = %v, want the written port probed first", got)
	}

	if got := tunnelPeerCandidates(""); got != nil {
		t.Fatalf("empty host = %v, want nil", got)
	}

	got = tunnelPeerCandidates("::1")
	found := false
	for _, c := range got {
		if c == "https://[::1]:2053" {
			found = true
		}
	}
	if !found {
		t.Fatalf("IPv6 candidates = %v, want a bracketed https://[::1]:2053", got)
	}
}

// The probe's ranking is the detection policy: the tunnel-peer gate's own
// 401 (no credential presented) proves a UniQue panel; any other HTTP answer
// only proves something-somewhere; silence proves nothing.
func TestProbeTunnelPeerBaseRanking(t *testing.T) {
	gate := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/panel/tunnelpeer/") {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprintln(w, "not here")
			return
		}
		w.WriteHeader(http.StatusUnauthorized) // the gate, with no token sent
	}))
	defer gate.Close()

	if rank := probeTunnelPeerBase(gate.URL); rank != 2 {
		t.Fatalf("probe of a panel base = rank %d, want 2 (the gate answered)", rank)
	}
	// Wrong base path on the same server: the panel route does not answer
	// there (404 in this stub), so the candidate ranks 1 — something is
	// listening, but the gate did not prove a panel. It must never outrank
	// the rank-2 base above, which is what discoverTunnelPeer's pick does.
	if rank := probeTunnelPeerBase(gate.URL + "/subs"); rank != 1 {
		t.Fatalf("probe of the wrong base path = rank %d, want 1", rank)
	}

	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := dead.URL
	dead.Close()
	if rank := probeTunnelPeerBase(deadURL); rank != 0 {
		t.Fatalf("probe of a dead base = rank %d, want 0", rank)
	}
}

// A real panel serves HTTPS with a self-signed certificate. Default TLS
// verification rejected every such peer (rank 0, "silent"), discovery fell
// back to a guessed base, and the approval request died in TLS before it
// was ever sent — the "request not sent to the destination" failure. The
// probe must accept the panel's cert: the tunnel token, not TLS, is the
// credential on this channel (the same trust model as the wire handshake).
func TestProbeTunnelPeerBaseAcceptsSelfSignedPanel(t *testing.T) {
	panel := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized) // the gate, with no token sent
	}))
	defer panel.Close()

	if rank := probeTunnelPeerBase(panel.URL); rank != 2 {
		t.Fatalf("probe of a self-signed panel base = rank %d, want 2 (the gate answered)", rank)
	}
}
