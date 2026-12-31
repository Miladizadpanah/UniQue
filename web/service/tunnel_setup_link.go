package service

// Setup links, exactly the shape BackPack mints and reads.
//
// BackPack's wizard ends with one line, "backpack://…". The operator pastes it
// on the other server, reviews what it carries and confirms; the second half
// is built from that one string, so no setting is typed twice and none can be
// typed differently. UniQue's Tunnels page now does the same thing, with the
// SAME wire format:
//
//   - format 1: "backpack://1." + base64url(gzip(short-key JSON));
//   - format 2: "backpack://2." + base64url(positional fields + crc32 tail).
//
// Both decode to the same settings. Format 2 is what a current BackPack build
// writes; format 1 is what older ones wrote. We write format 2 (and accept
// both), so a link made here can be pasted into BackPack's "Setup Link" form
// and a link made there can be pasted into this panel's Import Setup Link.
//
// The link carries the shared token: it IS the credential. It is compressed
// and encoded, not encrypted, and the UI says so next to the copy button.
//
// UniQue's earlier "unique://tunnel/" links (plain base64 JSON) are still read,
// so upgrading one panel while the other still holds an old link never breaks
// a pairing. They are no longer produced.

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"io"
	"math/big"
	"net"
	"strconv"
	"strings"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/util/common"
)

const (
	backpackLinkScheme  = "backpack://"
	backpackLinkVersion = "2"
	backpackLinkV1      = "1"
	// tokenCharset is BackPack's token alphabet (internal/manage/token.go).
	// Format 2 packs a token made of these characters as a base-62 number.
	tokenCharset = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	// A link is a few hundred bytes; never let a pasted string make the
	// decompressor or a varint reader allocate without a bound.
	backpackLinkMaxRaw = 64 << 10
)

// shareFieldIDs and shareWords are BackPack's numbered link fields and word
// table (internal/manage/sharelinkv2.go). Numbers are never reused or
// reordered: a link carries them.
var shareFieldIDs = []string{
	"k", "f", "n", "t", "tr", "e", "sni", "p", "h", "pr", "po", "u", "m", "mt",
	"li", "pi", "fd", "fp", "pa", "gk", "lm", "am", "sp", "su", "sd", "ss", "sl",
	"si", "sa", "mv", "hs", "rh", "rm", "ft", "fw", "ed",
	"hi", "hu", "hp", "hid", "hn", "hpa", "hh", "hk", "hsid", "hca",
	"pn", "pm", "pu", "ps", "pw", "pb",
	"eg", "pv",
	"uo",
	"en", "spl", "ssn",
	"cv",
	"spd", "stn",
	"fa",
	"awgp", "krp",
	"mq", "mqn",
	"ka",
}

var shareWords = []string{
	"reverse", "direct", "iran", "kharej",
	"tcp", "tcpmux", "stealth", "pck", "ws", "wss", "wsmux", "wssmux", "kcp", "quic", "udp",
	"xdi", "sni", "spoof", "gre", "balance", "turbo", "aggressive", "throughput",
	"ip6gre",
	"stealth+", "shadow", "scrap",
}

// shareFieldKind is the value shape of each numbered field, from BackPack's
// ShareLink struct. Unknown-but-known-shaped fields are consumed and ignored,
// which is what lets a link from a newer BackPack build still be read here.
const (
	kindString = 's'
	kindInt    = 'i'
	kindUint32 = 'u'
	kindBool   = 'b'
	kindPtr    = 'p'
	kindList   = 'l'
)

var shareFieldKinds = []byte{
	kindString, kindString, kindString, kindString, kindString, kindString, kindString, // 0-6
	kindString, kindString, kindString, kindString, kindBool, kindInt, kindInt, // 7-13
	kindString, kindString, kindInt, kindInt, kindInt, kindUint32, kindInt, kindPtr, // 14-21
	kindString, kindString, kindString, kindString, kindBool, kindBool, kindBool, kindInt, kindList, // 22-30
	kindInt, kindInt, kindList, kindInt, kindString, // 31-35
	kindString, kindString, kindString, kindString, kindString, kindString, kindString, kindString, kindString, kindString, // 36-45
	kindInt, kindString, kindInt, kindInt, kindInt, kindString, // 46-51
	kindString, kindBool, // 52-53
	kindBool,  // 54 uo
	kindString, kindBool, kindString, // 55-57
	kindString, // 58 cv
	kindString, kindInt, // 59-60
	kindBool,   // 61 fa
	kindString, kindString, // 62-63
	kindString, kindString, // 64-65
	kindString, // 66 ka
}

// How a string value is written in format 2 (same codes as upstream).
const (
	strRaw    = 0
	strWord   = 1
	strIPv4   = 2
	strNumber = 3
	strBase62 = 4
)

// backpackSetupLink is the paired half of a tunnel's settings: everything
// the two ends must agree on, and nothing local to one of them. Field names
// are short because they travel; they are BackPack's own JSON names.
type backpackSetupLink struct {
	V        int    `json:"v"`
	Kind     string `json:"k"`           // "reverse" (UniQue's tunnel pairs)
	From     string `json:"f"`           // "iran" (server role) or "kharej" (client role)
	Name     string `json:"n,omitempty"` // a suggestion, not a requirement
	Tok      string `json:"t"`           // the shared 64-character secret
	Tr       string `json:"tr"`          // transport
	Port     string `json:"p"`           // tunnel port
	Host     string `json:"h,omitempty"` // address of the side that made the link
	Preset   string `json:"pr,omitempty"`
	Ports    string `json:"po,omitempty"` // forwarded ports, BackPack text syntax
	AcceptUDP bool  `json:"u,omitempty"`
	UDPOnly  bool   `json:"uo,omitempty"`
}

// SetupLinkPreview is what the other panel shows before the operator
// confirms: the link's settings in plain words, with the token hidden.
type SetupLinkPreview struct {
	Name       string `json:"name"`
	Side       string `json:"side"`       // "iran" or "kharej" — the half THIS panel would build
	Transport  string `json:"transport"`
	Host       string `json:"host"`
	Port       int    `json:"port"`
	Ports      string `json:"ports"`
	Preset     string `json:"preset"`
	UDP        bool   `json:"udp"`
	TokenHint  string `json:"tokenHint"`
	Apply      string `json:"apply"`
	AlreadyHere bool  `json:"alreadyHere"`
}

// findBackpackLink pulls the link out of whatever was pasted — a chat message
// around it, quotes, a line break a messenger put in the middle of it.
// No decoding happens here (the decoder calls this): the link ends at the
// first character that cannot belong to one.
func findBackpackLink(text string) string {
	text = strings.TrimSpace(text)
	i := strings.Index(text, backpackLinkScheme)
	if i < 0 {
		return text
	}
	candidate := ""
	for _, piece := range strings.Fields(text[i:]) {
		clean := ""
		for _, r := range piece {
			if r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' || r == '-' || r == '.' || r == '=' || r == ':' || r == '/' {
				clean += string(r)
			} else {
				break
			}
		}
		clean = strings.TrimRight(clean, ".")
		if clean == "" {
			break
		}
		candidate += clean
		// BackPack's own "find the link" rule: keep joining pieces only
		// while the link does not decode yet, so the word after a whole
		// link is never taken for the rest of it.
		if _, err := decodeBackpackLinkBody(candidate); err == nil {
			return candidate
		}
		// A piece that had junk after the link ends the link right there.
		if len(clean) != len(piece) {
			break
		}
	}
	if candidate == "" {
		return text[i:]
	}
	return candidate
}

// encodeBackpackSetupLink writes format 2, the shape a current BackPack build
// writes. The crc32 tail is what makes a truncated paste fail loudly.
func encodeBackpackSetupLink(l *backpackSetupLink) (string, error) {
	l.V = 1
	values := map[string]string{
		"k": l.Kind, "f": l.From, "n": l.Name, "t": l.Tok, "tr": l.Tr,
		"p": l.Port, "h": l.Host, "pr": l.Preset, "po": l.Ports,
	}
	var b []byte
	for id, tag := range shareFieldIDs {
		s, ok := values[tag]
		if !ok || s == "" {
			continue
		}
		b = append(b, byte(id))
		b = appendShareString(b, s)
	}
	if l.AcceptUDP {
		b = append(b, byte(indexOfField("u")))
	}
	if l.UDPOnly {
		b = append(b, byte(indexOfField("uo")))
	}
	sum := crc32.ChecksumIEEE(b)
	b = append(b, byte(sum>>16), byte(sum>>8), byte(sum))
	return backpackLinkScheme + backpackLinkVersion + "." + base64.RawURLEncoding.EncodeToString(b), nil
}

func indexOfField(tag string) int {
	for i, t := range shareFieldIDs {
		if t == tag {
			return i
		}
	}
	return -1
}

// appendShareString / readShareString are BackPack's format-2 string codec,
// including the word table, IPv4 packing, decimal varints and base-62 token
// packing. Keeping the same codec is what makes the links interchangeable.
func appendShareString(b []byte, s string) []byte {
	for i, w := range shareWords {
		if s == w {
			return append(b, strWord, byte(i))
		}
	}
	if ip := net.ParseIP(s).To4(); ip != nil && ip.String() == s {
		return append(append(b, strIPv4), ip...)
	}
	if n, err := strconv.ParseUint(s, 10, 32); err == nil && strconv.FormatUint(n, 10) == s {
		return binary.AppendUvarint(append(b, strNumber), n)
	}
	if packed, ok := packBase62(s); ok && len(packed)+2 < len(s)+1 {
		return append(append(b, strBase62, byte(len(s))), packed...)
	}
	b = binary.AppendUvarint(append(b, strRaw), uint64(len(s)))
	return append(b, s...)
}

func readShareString(b []byte) (string, []byte, error) {
	damaged := common.NewError("the setup link is damaged — copy it again, all of it")
	if len(b) < 1 {
		return "", nil, damaged
	}
	mode, b := b[0], b[1:]
	switch mode {
	case strWord:
		if len(b) < 1 || int(b[0]) >= len(shareWords) {
			return "", nil, common.NewError("this setup link was made by a newer version — update the panel")
		}
		return shareWords[b[0]], b[1:], nil
	case strIPv4:
		if len(b) < 4 {
			return "", nil, damaged
		}
		return net.IP(b[:4]).String(), b[4:], nil
	case strNumber:
		n, k := binary.Uvarint(b)
		if k <= 0 {
			return "", nil, damaged
		}
		return strconv.FormatUint(n, 10), b[k:], nil
	case strBase62:
		if len(b) < 1 {
			return "", nil, damaged
		}
		length := int(b[0])
		width := base62Width(length)
		if len(b) < 1+width {
			return "", nil, damaged
		}
		s, ok := unpackBase62(b[1:1+width], length)
		if !ok {
			return "", nil, damaged
		}
		return s, b[1+width:], nil
	case strRaw:
		n, k := binary.Uvarint(b)
		if k <= 0 || uint64(len(b)-k) < n || n > backpackLinkMaxRaw {
			return "", nil, damaged
		}
		return string(b[k : k+int(n)]), b[k+int(n):], nil
	}
	return "", nil, damaged
}

func packBase62(s string) ([]byte, bool) {
	if len(s) == 0 || len(s) > 255 {
		return nil, false
	}
	n := new(big.Int)
	base := big.NewInt(int64(len(tokenCharset)))
	for i := 0; i < len(s); i++ {
		d := strings.IndexByte(tokenCharset, s[i])
		if d < 0 {
			return nil, false
		}
		n.Mul(n, base).Add(n, big.NewInt(int64(d)))
	}
	return n.FillBytes(make([]byte, base62Width(len(s)))), true
}

func unpackBase62(b []byte, length int) (string, bool) {
	n := new(big.Int).SetBytes(b)
	base := big.NewInt(int64(len(tokenCharset)))
	out := make([]byte, length)
	mod := new(big.Int)
	for i := length - 1; i >= 0; i-- {
		n.DivMod(n, base, mod)
		out[i] = tokenCharset[mod.Int64()]
	}
	if n.Sign() != 0 {
		return "", false
	}
	return string(out), true
}

func base62Width(length int) int {
	if length <= 0 {
		return 0
	}
	max := new(big.Int).Exp(big.NewInt(int64(len(tokenCharset))), big.NewInt(int64(length)), nil)
	return len(max.Sub(max, big.NewInt(1)).Bytes())
}

// decodeBackpackSetupLink reads a v1 or v2 BackPack link out of whatever
// was pasted.
func decodeBackpackSetupLink(link string) (*backpackSetupLink, error) {
	return decodeBackpackLinkBody(findBackpackLink(link))
}

// decodeBackpackLinkBody decodes one already-isolated link. It does NOT call
// findBackpackLink, so the incremental join above can use it as its "does
// this decode yet?" test without recursing.
func decodeBackpackLinkBody(s string) (*backpackSetupLink, error) {
	if !strings.HasPrefix(s, backpackLinkScheme) {
		return nil, common.NewError("that does not look like a BackPack setup link — it should begin with backpack://")
	}
	body := strings.TrimPrefix(s, backpackLinkScheme)
	ver, payload, ok := strings.Cut(body, ".")
	if !ok {
		return nil, common.NewError("the setup link is incomplete — copy the whole of it, including the end")
	}
	switch ver {
	case backpackLinkVersion:
		return decodeBackpackV2(payload)
	case backpackLinkV1:
		return decodeBackpackV1(payload)
	default:
		return nil, fmt.Errorf("this setup link is version %s and this panel understands 1 and 2 — update the older of the two servers", ver)
	}
}

func decodeBackpackV1(payload string) (*backpackSetupLink, error) {
	gz, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return nil, common.NewError("the setup link is damaged — copy it again, all of it")
	}
	zr, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		return nil, common.NewError("the setup link is damaged — copy it again, all of it")
	}
	defer zr.Close()
	raw, err := io.ReadAll(io.LimitReader(zr, backpackLinkMaxRaw+1))
	if err != nil || len(raw) > backpackLinkMaxRaw {
		return nil, common.NewError("the setup link is incomplete — copy the whole of it, including the end")
	}
	var out backpackSetupLink
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, common.NewError("the setup link is damaged — copy it again, all of it")
	}
	if err := checkBackpackLink(&out); err != nil {
		return nil, err
	}
	return &out, nil
}

func decodeBackpackV2(payload string) (*backpackSetupLink, error) {
	b, err := base64.RawURLEncoding.DecodeString(payload)
	damaged := common.NewError("the setup link is incomplete or damaged — copy the whole of it again")
	if err != nil || len(b) < 4 || len(b) > backpackLinkMaxRaw {
		return nil, damaged
	}
	body, check := b[:len(b)-3], b[len(b)-3:]
	if sum := crc32.ChecksumIEEE(body); check[0] != byte(sum>>16) || check[1] != byte(sum>>8) || check[2] != byte(sum) {
		return nil, damaged
	}
	b = body
	out := &backpackSetupLink{V: 1}
	nameSet := false
	for len(b) > 0 {
		id := int(b[0])
		b = b[1:]
		if id >= len(shareFieldIDs) || id >= len(shareFieldKinds) {
			return nil, common.NewError("this setup link was made by a newer version — update the panel")
		}
		tag := shareFieldIDs[id]
		kind := shareFieldKinds[id]
		var val string
		switch kind {
		case kindString:
			var s string
			if s, b, err = readShareString(b); err != nil {
				return nil, err
			}
			val = s
			setBackpackField(out, tag, val)
			if tag == "n" {
				nameSet = true
			}
		case kindInt, kindUint32:
			// BackPack writes an Int as AppendVarint and a Uint32 (the GRE
			// key) as AppendUvarint. They are NOT the same on the wire for
			// values with the high bit set, so consume by the field's kind.
			k := 0
			if kind == kindUint32 {
				var n uint64
				n, k = binary.Uvarint(b)
				if k <= 0 || n > 1<<32-1 {
					return nil, damaged
				}
			} else {
				_, k = binary.Varint(b)
			}
			if k <= 0 {
				return nil, damaged
			}
			b = b[k:]
		case kindBool, kindPtr:
			if kind == kindPtr {
				if len(b) < 1 {
					return nil, damaged
				}
				b = b[1:]
			}
			switch tag {
			case "u":
				out.AcceptUDP = true
			case "uo":
				out.UDPOnly = true
			}
		case kindList:
			n, k := binary.Uvarint(b)
			if k <= 0 || n > 64 {
				return nil, damaged
			}
			b = b[k:]
			for i := uint64(0); i < n; i++ {
				if _, b, err = readShareString(b); err != nil {
					return nil, err
				}
			}
		default:
			return nil, damaged
		}
	}
	if !nameSet {
		out.Name = defaultBackpackName(out)
	}
	if err := checkBackpackLink(out); err != nil {
		return nil, err
	}
	return out, nil
}

func setBackpackField(l *backpackSetupLink, tag, val string) {
	switch tag {
	case "k":
		l.Kind = val
	case "f":
		l.From = val
	case "n":
		l.Name = val
	case "t":
		l.Tok = val
	case "tr":
		l.Tr = val
	case "p":
		l.Port = val
	case "h":
		l.Host = val
	case "pr":
		l.Preset = val
	case "po":
		l.Ports = val
	}
}

func defaultBackpackName(l *backpackSetupLink) string {
	if l.Port == "" {
		return ""
	}
	if strings.EqualFold(l.From, "iran") {
		return "server-" + l.Port
	}
	return "client-" + l.Port
}

func checkBackpackLink(l *backpackSetupLink) error {
	if l.Kind != "reverse" {
		return fmt.Errorf("this setup link describes a %q tunnel; UniQue's tunnel pairs build reverse links", l.Kind)
	}
	if !strings.EqualFold(l.From, "iran") && !strings.EqualFold(l.From, "kharej") {
		return common.NewError("the setup link does not say which server made it")
	}
	// A stock BackPack link carries a 64-character alphanumeric token, not
	// UniQue's 64-hex one. Fold it into the same 64-hex shape deterministically,
	// so BOTH UniQue halves built from that link hold the same secret without
	// the operator ever seeing or retyping it.
	l.Tok = normalizeSetupLinkToken(l.Tok)
	if !isValidTunnelToken(l.Tok) {
		return common.NewError("the setup link has no valid 64-character tunnel token")
	}
	port, err := strconv.Atoi(l.Port)
	if err != nil || port <= 0 || port > 65535 {
		return common.NewError("the setup link's tunnel port is missing or out of range")
	}
	if l.Tr == "" {
		l.Tr = string(model.TunnelTransportTCP)
	}
	if l.Name == "" {
		l.Name = defaultBackpackName(l)
	}
	return nil
}

// normalizeSetupLinkToken folds a BackPack alphanumeric token into UniQue's
// 64-hex token shape. UniQue-made links already carry hex and pass through
// untouched; the fold is one-way and deterministic on both panels.
func normalizeSetupLinkToken(tok string) string {
	tok = strings.TrimSpace(tok)
	if isValidTunnelToken(tok) {
		return tok
	}
	if len(tok) < 16 || len(tok) > 128 {
		return ""
	}
	for i := 0; i < len(tok); i++ {
		if strings.IndexByte(tokenCharset, tok[i]) < 0 {
			return ""
		}
	}
	sum := sha256.Sum256([]byte("unique-tunnel-token:" + tok))
	return fmt.Sprintf("%x", sum)
}

// setupLinkPortText renders UniQue's forwarded-port JSON in BackPack's port
// syntax ("443, 53/udp, 443=127.0.0.1:2096"), so a stock BackPack reader sees
// exactly the ports the UniQue mirror half will build.
func setupLinkPortText(forwardedPorts string) string {
	maps, err := (&model.TunnelPair{ForwardedPorts: forwardedPorts}).ForwardedPortsJSON()
	if err != nil {
		return ""
	}
	parts := make([]string, 0, len(maps))
	for _, m := range maps {
		parts = append(parts, m.String())
	}
	return strings.Join(parts, ", ")
}

// parseSetupLinkPorts reads BackPack's forwarded-port text into UniQue's
// TunnelPortMap rows. It accepts the same syntax as the wizard's port field
// ("443", "53/udp", "443=5201", "443-450", "443-450=5201"), capped so a
// hostile link cannot expand into a million listeners.
func parseSetupLinkPorts(text string) (string, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return "[]", nil
	}
	maps := make([]model.TunnelPortMap, 0, 16)
	for _, spec := range strings.Split(text, ",") {
		spec = strings.TrimSpace(spec)
		if spec == "" {
			continue
		}
		udp := false
		if strings.HasSuffix(strings.ToLower(spec), "/udp") {
			udp = true
			spec = spec[:len(spec)-4]
		}
		backend := ""
		localPart := spec
		if eq := strings.IndexByte(spec, '='); eq >= 0 {
			localPart = strings.TrimSpace(spec[:eq])
			backend = strings.TrimSpace(spec[eq+1:])
			if n, err := strconv.Atoi(backend); err == nil && n > 0 {
				backend = "127.0.0.1:" + strconv.Itoa(n)
			}
		}
		lo, hi := 0, 0
		start, end, hasRange := strings.Cut(strings.TrimSpace(localPart), "-")
		lo, err := strconv.Atoi(strings.TrimSpace(start))
		if err != nil {
			continue
		}
		hi = lo
		if hasRange {
			hi, err = strconv.Atoi(strings.TrimSpace(end))
			if err != nil {
				continue
			}
		}
		if lo < 1 || lo > 65535 || hi < lo || hi > 65535 || hi-lo+1 > 1024 || len(maps)+hi-lo+1 > 1024 {
			return "", common.NewError("the setup link carries too many or invalid forwarded ports")
		}
		for p := lo; p <= hi; p++ {
			maps = append(maps, model.TunnelPortMap{Local: p, Backend: backend, UDP: udp})
		}
	}
	out, err := json.Marshal(maps)
	if err != nil {
		return "", err
	}
	return string(out), nil
}
