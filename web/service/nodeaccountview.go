package service

import (
	"encoding/json"
	"net/url"
	"strings"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
)

// NodeAccountConnection is the connection detail a customer needs for one
// hub-owned account hosted on a remote node's inbound.
//
// The read models used to hand the browser only a precomputed Link. That is the
// right shape for an importable config, but the username/password VPNs
// (l2tp/pptp/openvpn/openconnect/sstp/ikev2) have no importable URI: the
// subscription builder emits a `trojan://` CARD for them so their quota reaches a
// client, and showing that card as the customer's "config" was misleading — it
// names a protocol the account does not speak and hides the very fields the
// customer types into their VPN client. The fields below are those fields, read
// from the inbound snapshot the hub captured when it provisioned the account.
//
// Linkable says whether Link is a real, dialable config. When it is false the UI
// renders Server/Port/Username/Password/PSK instead of a URI.
type NodeAccountConnection struct {
	Protocol string `json:"protocol"`
	Remark   string `json:"remark"`
	Server   string `json:"server,omitempty"`
	Port     int    `json:"port"`
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
	PSK      string `json:"psk,omitempty"`
	// HideUserPass is ikev2 on psk or eap-tls, where the per-account id/password
	// authenticates nothing next to the key or the client certificate. Same rule
	// as AccountExport._hideUserPass.
	HideUserPass bool `json:"hideUserPass,omitempty"`
	// Linkable is false exactly for the username/password VPNs.
	Linkable bool `json:"linkable"`
}

// isCredentialVPNProtocol reports whether a protocol authenticates with a
// username and password typed into a VPN client, as opposed to an importable
// proxy URI or a key/config file.
func isCredentialVPNProtocol(p model.Protocol) bool {
	switch p {
	case model.L2TP, model.PPTP, model.OPENVPN, model.OPENCONNECT, model.SSTP, model.IKEV2:
		return true
	}
	return false
}

// nodeAccountHost answers the address a customer dials for a node's inbounds:
// the host of the node's panel base url (a domain like pro.uniqueme.ir or a bare
// IP like 141.0.11.200), with no scheme or port — the port is the inbound's own.
//
// The stored value is documented as a scheme-ful base, but an operator (or an
// auto-discovery that stored a bare IP) can hand us "1.2.3.4" or "1.2.3.4:2053".
// url.Parse reads the first form as a path and the second as scheme "1.2.3.4",
// both with an empty Hostname, so the "//" prefix makes both parse as an
// authority, which is what they are. Mirrors nodeHostFromBaseUrl in the sub
// package, which cannot be imported here without a cycle.
func nodeAccountHost(baseUrl string) string {
	baseUrl = strings.TrimSpace(baseUrl)
	if baseUrl == "" {
		return ""
	}
	if !strings.Contains(baseUrl, "://") {
		baseUrl = "//" + baseUrl
	}
	u, err := url.Parse(baseUrl)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// DescribeNodeAccount reads the connection fields for one node-hosted account
// from its snapshot. It never touches the database: every caller already holds
// the row (with its Node preloaded), and the point of the snapshot is that the
// node's live list is not needed to describe an account that already exists.
func DescribeNodeAccount(na *model.NodeAccount) NodeAccountConnection {
	var inb model.Inbound
	if na == nil || json.Unmarshal([]byte(na.InboundSnapshot), &inb) != nil {
		return NodeAccountConnection{}
	}
	out := NodeAccountConnection{
		Protocol: string(inb.Protocol),
		Remark:   inb.Remark,
		Port:     inb.Port,
		Server:   nodeAccountHost(na.Node.BaseUrl),
		Linkable: !isCredentialVPNProtocol(inb.Protocol),
	}
	if out.Server == "" {
		// Same fallback as the subscription link: the snapshot's listen is the
		// node's bind address, useful only while BaseUrl is still undiscovered and
		// only when it names a real interface.
		if l := strings.TrimSpace(inb.Listen); l != "" && l != "0.0.0.0" && l != "::" && l != "::0" {
			out.Server = l
		}
	}
	if out.Linkable {
		return out
	}

	clients, err := (&InboundService{}).GetClients(&inb)
	if err == nil {
		var match *model.Client
		for i := range clients {
			if sameEmail(clients[i].Email, na.Email) {
				match = &clients[i]
				break
			}
		}
		// The email can be missing from an old snapshot while ClientId still names
		// the entry the hub owns. Fall back to it rather than showing blank fields.
		if match == nil && na.ClientId != "" {
			for i := range clients {
				if clients[i].ID == na.ClientId {
					match = &clients[i]
					break
				}
			}
		}
		if match != nil {
			// The login name lives in id on every credential VPN; the email is only
			// a tracking label (the SSH gateway matches the id alone).
			out.Username = match.ID
			if out.Username == "" {
				out.Username = na.Email
			}
			out.Password = match.Password
		}
	}

	// The snapshot is captured when the account is provisioned, and it is not
	// always complete: an account adopted onto an inbound that already carried
	// it, or one whose snapshot was written by an older build, can arrive with
	// an empty clients list. That is exactly the "SSTP/L2TP shows no username or
	// password on the source panel while the destination shows them" report —
	// the destination knows, because it holds the live inbound.
	//
	// So when the snapshot yields nothing, fall back to what the hub itself
	// stored: ClientId is the credential the protocol keys on (the login name of
	// every username/password VPN), and the account row carries the password.
	if out.Username == "" {
		out.Username = strings.TrimSpace(na.ClientId)
	}
	if out.Username == "" {
		out.Username = na.Email
	}
	if out.Password == "" {
		// The hub's own account row is the last resort: Account carries the
		// credential VPN's login name and password directly (VpnUsername /
		// Password), so a snapshot that lost its clients list still yields the
		// fields the customer types into their VPN client.
		var acct model.Account
		if err := database.GetDB().Where("LOWER(TRIM(email)) = ?", accountKey(na.Email)).
			First(&acct).Error; err == nil {
			if out.Username == "" {
				out.Username = strings.TrimSpace(acct.VpnUsername)
			}
			out.Password = acct.Password
		}
	}

	var settings map[string]any
	_ = json.Unmarshal([]byte(inb.Settings), &settings)
	switch inb.Protocol {
	case model.L2TP:
		// ipsecEnable defaults ON in the panel's model and in the driver, so an
		// absent key is not "off".
		on := true
		if v, ok := settings["ipsecEnable"].(bool); ok {
			on = v
		} else if v, ok := settings["ipsec"].(bool); ok {
			on = v
		}
		if on {
			if psk, _ := settings["ipsecPsk"].(string); strings.TrimSpace(psk) != "" {
				out.PSK = strings.TrimSpace(psk)
			} else if psk, _ := settings["psk"].(string); strings.TrimSpace(psk) != "" {
				out.PSK = strings.TrimSpace(psk)
			}
		}
	case model.IKEV2:
		mode, _ := settings["authMode"].(string)
		if mode == "psk" {
			if psk, _ := settings["psk"].(string); strings.TrimSpace(psk) != "" {
				out.PSK = strings.TrimSpace(psk)
			}
		}
		out.HideUserPass = mode == "psk" || mode == "eap-tls"
	}
	return out
}
