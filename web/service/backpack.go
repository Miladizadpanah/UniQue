package service

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/util/secure"
)

// ---------------------------------------------------------------------------
// BackpackService: the Zefira BackPack tunnel model, ported field-for-field
// (3.3.6). The panel keeps the record, mints the token, renders the setup
// guide, and probes the Iran side on demand. The tunnel itself is run by
// the external BackPack binary on the two servers — there is deliberately
// NO native engine behind this service any more.
// ---------------------------------------------------------------------------

type BackpackService struct{}

// ErrBackpackExists is the duplicate-name answer (Zefira: HTTP 409).
var ErrBackpackExists = errors.New("a tunnel with this name already exists")

// ErrBackpackNotFound is the missing-row answer (Zefira: HTTP 404).
var ErrBackpackNotFound = errors.New("tunnel not found")

var (
	bpNameRe = regexp.MustCompile(`^[a-zA-Z0-9 _-]+$`)
	bpHostRe = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9-]*[a-zA-Z0-9])?(\.[a-zA-Z0-9]([a-zA-Z0-9-]*[a-zA-Z0-9])?)*$`)
)

// bpMetadataHosts are never dialed or carried into a tunnel (SSRF guard,
// same set Zefira blocks).
var bpMetadataHosts = map[string]bool{
	"metadata.google.internal": true, "metadata.google": true,
	"instance-data": true, "instance-data-compute": true,
	"169.254.169.254": true,
}

// bpIPBlocked reports whether a literal/resolved IP is a metadata,
// link-local, multicast or unspecified target.
func bpIPBlocked(ip net.IP) bool {
	if ip == nil {
		return true
	}
	return ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() || ip.IsUnspecified()
}

// bpHostBlocked is Zefira's _hostname_is_ssrf_blocked: metadata hostnames
// and blocked literal IPs are refused; loopback/private stay allowed.
func bpHostBlocked(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if h == "" || bpMetadataHosts[h] || strings.Contains(h, "@") {
		return true
	}
	if ip := net.ParseIP(h); ip != nil {
		return bpIPBlocked(ip)
	}
	return false
}

func bpValidHost(host string) bool {
	return len(host) >= 3 && len(host) <= 253 && bpHostRe.MatchString(host)
}

// bpValidatePorts is Zefira's forwarded_ports validator: "443:8000, 80:8080"
// iran:kharej pairs, each 1..65535, no duplicate Iran port. It returns the
// tidied ", "-joined form Zefira stores.
func bpValidatePorts(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	if len(raw) > 200 {
		return "", errors.New("forwarded_ports is too long")
	}
	seen := map[int]bool{}
	var pairs []string
	for _, pair := range strings.Split(raw, ",") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		a, b, ok := strings.Cut(pair, ":")
		if !ok {
			return "", errors.New("forwarded_ports must be like 443:8000")
		}
		pa, ea := strconv.Atoi(strings.TrimSpace(a))
		pb, eb := strconv.Atoi(strings.TrimSpace(b))
		if ea != nil || eb != nil || pa < 1 || pa > 65535 || pb < 1 || pb > 65535 {
			return "", fmt.Errorf("port out of range in %q", pair)
		}
		if seen[pa] {
			return "", fmt.Errorf("duplicate Iran port in %q", pair)
		}
		seen[pa] = true
		pairs = append(pairs, strconv.Itoa(pa)+":"+strconv.Itoa(pb))
	}
	return strings.Join(pairs, ", "), nil
}

// bpJoinHosts tidies a comma-separated host list the way Zefira does.
func bpJoinHosts(raw string) string {
	var out []string
	for _, h := range strings.Split(raw, ",") {
		if h = strings.TrimSpace(h); h != "" {
			out = append(out, h)
		}
	}
	return strings.Join(out, ", ")
}

// bpNewToken mints a token the Zefira way: secrets.token_urlsafe(24).
func bpNewToken() (string, error) {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// Validate checks one record against the Zefira TunnelNodeIn schema.
func (s *BackpackService) Validate(t *model.BackpackTunnel) error {
	t.Name = strings.TrimSpace(t.Name)
	if len(t.Name) < 1 || len(t.Name) > 40 || !bpNameRe.MatchString(t.Name) {
		return errors.New("name must be 1-40 chars: letters, digits, space, _ or -")
	}
	ok := false
	for _, tr := range model.BackpackTransports {
		if t.Transport == tr {
			ok = true
			break
		}
	}
	if t.Transport == "" {
		t.Transport = "tcp"
		ok = true
	}
	if !ok {
		return fmt.Errorf("unknown transport %q", t.Transport)
	}
	t.IranIp = strings.TrimSpace(t.IranIp)
	t.KharejIp = strings.TrimSpace(t.KharejIp)
	if !bpValidHost(t.IranIp) {
		return errors.New("iranIp must be an IP or domain")
	}
	if !bpValidHost(t.KharejIp) {
		return errors.New("kharejIp must be an IP or domain")
	}
	// SSRF guard: tunnel IPs become probe targets (Check dials iran_ip).
	if bpHostBlocked(t.IranIp) {
		return errors.New("iranIp: metadata/link-local targets blocked")
	}
	if bpHostBlocked(t.KharejIp) {
		return errors.New("kharejIp: metadata/link-local targets blocked")
	}
	if t.TunnelPort < 1 || t.TunnelPort > 65535 {
		return errors.New("tunnelPort must be 1-65535")
	}
	ports, err := bpValidatePorts(t.ForwardedPorts)
	if err != nil {
		return err
	}
	t.ForwardedPorts = ports
	if t.Preset == "" {
		t.Preset = "turbo"
	}
	presetOK := false
	for _, p := range append(append([]string{}, model.BackpackPresets...), "conservative", "custom") {
		if t.Preset == p {
			presetOK = true
			break
		}
	}
	if !presetOK {
		return fmt.Errorf("unknown preset %q", t.Preset)
	}
	// Upstream PresetSuitsTransport: Throughput only suits udp+kcp+fec.
	if t.Preset == "throughput" && t.Transport != "kcp" {
		return errors.New("the throughput preset only applies to the udp + kcp + fec transport")
	}
	if t.TrafficLimitGb < 0 || t.TrafficLimitGb > 1024000 {
		return errors.New("trafficLimitGb must be 0-1024000")
	}
	if t.RestartHours < 0 || t.RestartHours > 8760 {
		return errors.New("restartHours must be 0-8760")
	}
	t.BackupHosts = bpJoinHosts(t.BackupHosts)
	if len(t.BackupHosts) > 253 {
		return errors.New("backupHosts is too long")
	}
	for i, h := range strings.Split(t.BackupHosts, ",") {
		h = strings.TrimSpace(h)
		if h == "" {
			continue
		}
		if !bpValidHost(h) {
			return fmt.Errorf("backupHosts[%d] must be an IP or domain", i)
		}
		if bpHostBlocked(h) {
			return fmt.Errorf("backupHosts[%d]: metadata/link-local targets blocked", i)
		}
	}
	return nil
}

// List returns every BackPack tunnel, newest first (Zefira's order). The
// token is scrubbed from every row.
func (s *BackpackService) List() ([]model.BackpackTunnel, error) {
	var rows []model.BackpackTunnel
	err := database.GetDB().Order("id desc").Find(&rows).Error
	for i := range rows {
		rows[i].Token = ""
	}
	return rows, err
}

func (s *BackpackService) get(id int) (*model.BackpackTunnel, error) {
	var t model.BackpackTunnel
	if err := database.GetDB().First(&t, id).Error; err != nil {
		return nil, ErrBackpackNotFound
	}
	// Encryption at rest (3.4.0): the stored form is sealed; callers
	// always see the plaintext. Legacy plaintext rows read as-is.
	t.Token = secure.Decrypt(t.Token)
	return &t, nil
}

// Create validates, mints the token and stores one tunnel. The returned
// row carries the token ONCE (Zefira's token_once) — it is also stored, so
// reveal/regen/guide keep working.
func (s *BackpackService) Create(t *model.BackpackTunnel) (*model.BackpackTunnel, string, error) {
	if err := s.Validate(t); err != nil {
		return nil, "", err
	}
	var count int64
	database.GetDB().Model(&model.BackpackTunnel{}).Where("name = ?", t.Name).Count(&count)
	if count > 0 {
		return nil, "", ErrBackpackExists
	}
	token, err := bpNewToken()
	if err != nil {
		return nil, "", err
	}
	sealed, serr := secure.Encrypt(token)
	if serr != nil {
		return nil, "", serr
	}
	t.Id = 0
	t.Token = sealed
	t.Status = "unknown"
	t.LastCheck = 0
	t.CreatedAt = time.Now().UnixMilli()
	if err := database.GetDB().Create(t).Error; err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return nil, "", ErrBackpackExists
		}
		return nil, "", err
	}
	return t, token, nil
}

// Update edits one tunnel in place (same validation; the token and the
// last probe survive an edit, as in Zefira's round-trip).
func (s *BackpackService) Update(t *model.BackpackTunnel) (*model.BackpackTunnel, error) {
	old, err := s.get(t.Id)
	if err != nil {
		return nil, err
	}
	if err := s.Validate(t); err != nil {
		return nil, err
	}
	var count int64
	database.GetDB().Model(&model.BackpackTunnel{}).
		Where("name = ? AND id <> ?", t.Name, t.Id).Count(&count)
	if count > 0 {
		return nil, ErrBackpackExists
	}
	sealed, serr := secure.Encrypt(old.Token)
	if serr != nil {
		return nil, serr
	}
	t.Token = sealed
	t.Status = old.Status
	t.LastCheck = old.LastCheck
	t.CreatedAt = old.CreatedAt
	if err := database.GetDB().Save(t).Error; err != nil {
		return nil, err
	}
	t.Token = ""
	return t, nil
}

// Delete removes one tunnel.
func (s *BackpackService) Delete(id int) error {
	if _, err := s.get(id); err != nil {
		return err
	}
	return database.GetDB().Delete(&model.BackpackTunnel{}, id).Error
}

// RevealToken returns the stored token (Zefira: POST reveal-token).
func (s *BackpackService) RevealToken(id int) (string, error) {
	t, err := s.get(id)
	if err != nil {
		return "", err
	}
	if t.Token == "" {
		return "", errors.New("stored tunnel token is empty — regenerate it")
	}
	return t.Token, nil
}

// RegenToken mints a fresh token and resets the probe state: the far end
// is being reconfigured, so the old result describes nothing.
func (s *BackpackService) RegenToken(id int) (string, error) {
	_, err := s.get(id)
	if err != nil {
		return "", err
	}
	token, err := bpNewToken()
	if err != nil {
		return "", err
	}
	sealed, serr := secure.Encrypt(token)
	if serr != nil {
		return "", serr
	}
	err = database.GetDB().Model(&model.BackpackTunnel{}).Where("id = ?", id).
		Updates(map[string]any{"token": sealed, "status": "unknown", "last_check": 0}).Error
	return token, err
}

// Guide renders the BackPack setup guide for one tunnel (token included).
func (s *BackpackService) Guide(id int) (string, string, error) {
	t, err := s.get(id)
	if err != nil {
		return "", "", err
	}
	if t.Token == "" {
		return "", "", errors.New("stored tunnel token is empty — regenerate it")
	}
	return BackpackGuide(t, t.Token), t.Name, nil
}

// CheckResult is one probe's answer, Zefira's inline latency/reason shape.
type CheckResult struct {
	*model.BackpackTunnel
	LatencyMs *int   `json:"latencyMs"`
	Reason    string `json:"reason,omitempty"`
}

// Check probes iran_ip:tunnel_port with a 3s TCP dial and stamps the row
// (Zefira: POST /api/nodes/{id}/check). Reasons: "blocked" (SSRF-filtered),
// "dns" (unresolvable), "unreachable" (refused/timeout).
func (s *BackpackService) Check(id int) (*CheckResult, error) {
	t, err := s.get(id)
	if err != nil {
		return nil, err
	}
	host, port := t.IranIp, t.TunnelPort
	online, latency, reason := bpProbe(host, port, 3*time.Second)

	// The row may have been edited (or deleted and re-created) during the
	// probe: writing this answer would stamp the new config with the old
	// one's status. Zefira answers 409; mirror that.
	cur, err := s.get(id)
	if err != nil {
		return nil, err
	}
	if cur.IranIp != host || cur.TunnelPort != port {
		return nil, errors.New("tunnel changed while checking - run the check again")
	}
	status := "offline"
	if online {
		status = "online"
	}
	now := time.Now().UnixMilli()
	if err := database.GetDB().Model(&model.BackpackTunnel{}).Where("id = ?", id).
		Updates(map[string]any{"status": status, "last_check": now}).Error; err != nil {
		return nil, err
	}
	cur.Status = status
	cur.LastCheck = now
	cur.Token = ""
	return &CheckResult{BackpackTunnel: cur, LatencyMs: latency, Reason: reason}, nil
}

// bpProbe is Zefira's probe_host: resolve, drop blocked addresses
// (DNS-rebinding guard), dial with a timeout, report the reason class.
func bpProbe(host string, port int, timeout time.Duration) (bool, *int, string) {
	if bpHostBlocked(host) {
		return false, nil, "blocked"
	}
	ips, err := net.DefaultResolver.LookupIPAddr(context.Background(), host)
	if err != nil {
		return false, nil, "dns"
	}
	var targets []net.IP
	for _, a := range ips {
		if bpIPBlocked(a.IP) {
			continue
		}
		targets = append(targets, a.IP)
		if len(targets) >= 3 {
			break
		}
	}
	if len(targets) == 0 {
		return false, nil, "blocked"
	}
	d := net.Dialer{Timeout: timeout}
	for _, ip := range targets {
		start := time.Now()
		conn, err := d.Dial("tcp", net.JoinHostPort(ip.String(), strconv.Itoa(port)))
		if err != nil {
			continue
		}
		_ = conn.Close()
		ms := int(time.Since(start).Milliseconds())
		return true, &ms, ""
	}
	return false, nil, "unreachable"
}
