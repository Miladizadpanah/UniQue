package service

import "strings"

// ---------------------------------------------------------------------------
// Site blocker (3.4.0, Zefira blocker parity): one toggle blocks the
// major adult sites for every user, plus an operator's own domain list.
// The block lands in generated Clash configs as DOMAIN-SUFFIX REJECT
// rules (the same delivery Zefira uses); Xray-side blocking stays
// available through routing rules for operators who want it enforced
// server-side instead.
// ---------------------------------------------------------------------------

// PornBlockPreset is the built-in domain list (suffix-matched).
var PornBlockPreset = []string{
	"pornhub.com", "xvideos.com", "xnxx.com", "xhamster.com", "redtube.com",
	"youporn.com", "brazzers.com", "onlyfans.com", "chaturbate.com",
	"livejasmin.com", "stripchat.com", "bongacams.com", "myfreecams.com",
	"porn.com", "sex.com", "adultfriendfinder.com", "liveleak.com",
	"rule34.xxx", "e-hentai.org", "nhentai.net", "hentai.net",
	"spankbang.com", "eporner.com", "tube8.com", "drtuber.com",
	"pornhd.com", "hclips.com", "vporn.com", "4tube.com", "pornerbros.com",
}

// BlockedDomains returns the active block list: the preset when the
// porn blocker is on, plus the operator's custom domains (one per line
// or comma-separated), de-duplicated and tidied.
func BlockedDomains() []string {
	s := &SettingService{}
	seen := map[string]bool{}
	var out []string
	add := func(d string) {
		d = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(d), "*.")))
		if d == "" || seen[d] || !strings.Contains(d, ".") {
			return
		}
		seen[d] = true
		out = append(out, d)
	}
	if on, _ := s.getBool("pornBlockEnable"); on {
		for _, d := range PornBlockPreset {
			add(d)
		}
	}
	if custom, _ := s.getString("blockedSites"); custom != "" {
		for _, d := range strings.FieldsFunc(custom, func(r rune) bool {
			return r == '\n' || r == '\r' || r == ',' || r == ' '
		}) {
			add(d)
		}
	}
	return out
}

// ClashBlockRules renders the block list as Clash REJECT rules.
func ClashBlockRules() []string {
	domains := BlockedDomains()
	rules := make([]string, 0, len(domains))
	for _, d := range domains {
		rules = append(rules, "DOMAIN-SUFFIX,"+d+",REJECT")
	}
	return rules
}
