package service

import (
	"fmt"
	"strings"

	"github.com/mhsanaei/3x-ui/v2/database/model"
)

// BackPack pin, copied from Zefira: a pinned, hash-verified installer.
// Piping a floating branch to bash turns an upstream compromise into
// RCE-as-root on both tunnel servers, so the guide is fail-closed.
const (
	BackpackVersion    = "v2.0.0"
	BackpackPinCommit  = "2d254553cda2c52ac2b1add6ee82d0e49d6ceb3c"
	BackpackPinSHA256  = "8fa8f07ecc14d1124cc473ef643bf3c7058a7def65d81954e2c80fe15e7417a9"
)

var bpTransportLabels = map[string]string{
	"tcp": "TCP", "tcp-mux": "TCP Mux", "tcp-stealth": "TCP + Stealth",
	"tcp-pck": "TCP + PCK", "udp": "UDP", "kcp": "UDP + KCP + FEC",
	"quic": "UDP + QUIC", "ws": "WS", "ws-mux": "WS Mux",
	"wss": "WSS", "wss-mux": "WSS Mux", "icmp": "xDi (ICMP)",
	"ip-spoof": "IP Spoofing", "sni": "SNI Spoofing", "gre": "GRE (kernel)",
}

// bpOptional renders the optional sections, each only when the node sets it.
func bpOptional(t *model.BackpackTunnel) string {
	var out strings.Builder
	if t.TrafficLimitGb > 0 {
		fmt.Fprintf(&out, "  Traffic limit : %d GB  (no limit is written when this is 0)\n"+
			"      the engine enforces it: the tunnel goes offline the moment the\n"+
			"      total is reached, and comes back within two seconds of the cap\n"+
			"      being raised. Stored as <name>.quota.json beside the config.\n", t.TrafficLimitGb)
	}
	if t.RestartHours > 0 {
		fmt.Fprintf(&out, "  Restart both  : every %d h, as a systemd timer in UTC\n"+
			"      both ends restart together on the same timer, so an Iran box on\n"+
			"      +03:30 and a kharej on UTC still line up. 0 is off, which is\n"+
			"      upstream's default. (Auto Refresh is different: it runs from cron\n"+
			"      in each machine's own timezone, so the two ends drift apart.)\n", t.RestartHours)
	}
	if strings.TrimSpace(t.BackupHosts) != "" {
		fmt.Fprintf(&out, "  Backup hosts  : %s\n"+
			"      these ride in the setup link. A kharej built from that link\n"+
			"      fails over to them on its own if the Iran address stops\n"+
			"      answering - another IP, a domain, a CDN edge, separated by\n"+
			"      commas.\n", t.BackupHosts)
	}
	return out.String()
}

// BackpackGuide is Zefira's backpack_guide, verbatim apart from the panel
// name: the same wizard answers, the same pinned installer, the same notes.
func BackpackGuide(t *model.BackpackTunnel, token string) string {
	tlabel := bpTransportLabels[t.Transport]
	if tlabel == "" {
		tlabel = t.Transport
	}
	ports := strings.TrimSpace(t.ForwardedPorts)
	if ports == "" {
		ports = "(none - tunnel port only)"
	}
	udp := "no"
	udpProto := "tcp"
	if t.UdpForward {
		udp = "yes"
		udpProto = "udp+tcp"
	}
	preset := strings.TrimSpace(t.Preset)
	if preset == "" {
		preset = "turbo"
	}
	isDirect := model.BackpackDirectCarriers[t.Transport]
	wizardIran := fmt.Sprintf("    Kharej address : %s\n", t.KharejIp)
	if isDirect {
		wizardIran = "    (Direct carrier: Iran dials OUT, so no Iran inbound port is needed.)\n"
	}

	return fmt.Sprintf(`================================================================
 UNIQUE x BACKPACK - Tunnel Setup Guide (for BackPack %s+)
 Tunnel name : %s
 Transport   : %s
 Preset      : %s
================================================================

STEP 0 - Install BackPack %s on the IRAN server.
NEVER pipe an unpinned URL to bash (upstream compromise = RCE as root).
The block below is FAIL-CLOSED on purpose: if the download or the hash check
fails, it stops instead of continuing to `+"`sudo bash`"+`. Copy it as ONE block
into an interactive shell (not with `+"`sh -c`"+` on a single line, where a failure
in the middle can be ignored), and run it exactly like this:

    set -e
    d="$(mktemp -d)"
    curl -fsSL -o "$d/bp-install.sh" \
      https://raw.githubusercontent.com/AminMGMT/BackPack/%s/install.sh
    echo "%s  $d/bp-install.sh" | sha256sum -c -
    sudo bash "$d/bp-install.sh"
    rm -rf "$d"

If sha256sum reports FAILED, stop: that file is not the one this panel was
tested against. The kharej needs BackPack too - STEP 2 does that for you.

----------------------------------------------------------------
STEP 1 - IRAN SERVER (entry point):  %s
----------------------------------------------------------------
Run:  sudo backpack   ->   1. Setup Iran
Answer the wizard like this:
    Transport      : %s
    Tunnel port    : %d
    Tunnel name    : %s
    TOKEN          : %s
%s    Exposed ports  : %s
    Forward UDP    : %s
    Preset         : %s
%s=> COPY THE TOKEN shown by the wizard (it must match the one above).
=> COPY THE SETUP LINK it ends with. It starts with backpack:// and carries
   everything the two ends must agree on, including the token - the kharej
   must NOT be given a token of its own, upstream refuses a link that pairs
   two different ones.

----------------------------------------------------------------
STEP 2 - KHAREJ SERVER (exit / origin):  %s
----------------------------------------------------------------
Pick ONE:

  (a) The kharej already runs BackPack:
        sudo backpack link apply '<paste the setup link from STEP 1>'

  (b) The kharej has no BackPack at all - this installs it, builds the
      tunnel, starts it and waits to say whether it connected:

        BP="https://raw.githubusercontent.com/AminMGMT/BackPack/%s/install.sh"
        bash <(curl -fsSL "$BP") link apply '<paste the setup link from STEP 1>'

  Only a name is asked. Applying the SAME link again UPDATES that tunnel in
  place - new transport, new port, same name - so this is also how you change
  an existing tunnel after editing it here (true since v1.8.5; older builds
  refused a link they had already applied, and v2.0.0 keeps it, rolling the
  kharej back to what it was if the new settings will not start).

----------------------------------------------------------------
STEP 3 - Verify
----------------------------------------------------------------
On both servers:  sudo backpack  ->  Manage  ->  Status
If something looks wrong: Manage -> Health Check (it prints the fix).
From the panel press "Check now" to probe %s:%d.

NOTES
-----
* Keep the token and the setup link secret - anyone holding the token can join
  your tunnel.
* Not sure which transport fits? Run Connection Test:  sudo backpack  ->  option 0.
  It tries every transport between the two servers for real, groups the result
  as OK / UNSTABLE / DOWN, and ends with a suggested preset, the path MTU and
  the TCP MSS clamp it implies. Nothing is installed and nothing is left behind.
* Only WSS proves the far end by TLS: the server answers the upgrade with
  X-Backpack-Proof, a MAC of the TLS session under the tunnel token. Since
  v2.0.0 the PLAIN transports prove both ends too: tcp, tcpmux, ws, wsmux and
  udp run a challenge/response on the token instead of sending it, and every
  address the server sends is sealed with the session's key. Peer authentication
  is still not encryption: on an untrusted path prefer WSS, or Stealth / PCK /
  KCP / QUIC, whose traffic is encrypted or custom-built.
* WSS needs a certificate configured, and answers probes with a decoy site.
* PCK carries FORWARDED PORTS and nothing routed: since v2.0.0 it is the
  paqet engine - port forwarding over KCP with libpcap-built frames - with
  no interface, no tunnel address and no MTU. For routed traffic use a direct
  carrier instead (xDi, SNI Spoofing, IP Spoofing or GRE).
* If Iran cannot accept inbound, use Direct mode instead (wizard -> Direct ->
  carrier: xDi, PCK, GRE, IP Spoofing, SNI Spoofing). Iran dials out, so
  no inbound port is needed at all. GRE is plain kernel GRE (IP protocol 47)
  and is NOT encrypted; the wizard, the panel and the health screen all say so.
* The wizard tunes the tunnel with one of four presets: Balance (light on CPU
  and RAM - small or shared VPS), Turbo (the recommended default), Aggressive
  (maximum gaming headroom, more CPU) and - on the udp+kcp+fec transport
  only - Throughput (maximum bandwidth, trades steady ping for speed).
* A tunnel can be capped: the panel writes <name>.quota.json beside the config
  and the engine enforces it, taking the tunnel offline when the total is
  reached and bringing it back within two seconds of the cap being raised. No
  limit means infinity.
* The built-in proxy (Manage -> Built-in Proxy) is refused for loopback,
  link-local, unspecified and multicast destinations, so a forwarded port can
  no longer be used to reach the server's own services or cloud metadata.
* Open/forward the tunnel port (%d/%s) on the Iran firewall.
* Tunnel port can be pinned to one address (IP:port) in the wizard.
================================================================
`, BackpackVersion, t.Name, tlabel, preset,
		BackpackVersion, BackpackPinCommit, BackpackPinSHA256,
		t.IranIp, tlabel, t.TunnelPort, t.Name, token, wizardIran, ports, udp, preset, bpOptional(t),
		t.KharejIp, BackpackPinCommit,
		t.IranIp, t.TunnelPort,
		t.TunnelPort, udpProto)
}
