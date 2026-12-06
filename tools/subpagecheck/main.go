package main

// Standalone template verifier: parses web/html/common/page.html,
// web/html/component/aThemeSwitch.html and
// web/html/settings/panel/subscription/subpage.html exactly the way the sub
// server does, then executes subpage.html with the same data map the
// controller passes. It reports the rendered structural markers so a broken
// {{ if }}/{{ range }}/{{ end }} nesting is caught before a release.
//
// Run from the repo root: go run ./tools/subpagecheck

import (
	"fmt"
	"html/template"
	"os"
	"strings"
)

func main() {
	funcs := template.FuncMap{"i18n": func(key string, params ...string) string { return key }}

	tpl, err := template.New("").Funcs(funcs).ParseFiles(
		"web/html/common/page.html",
		"web/html/component/aThemeSwitch.html",
		"web/html/settings/panel/subscription/subpage.html",
	)
	if err != nil {
		fmt.Println("PARSE ERROR:", err)
		os.Exit(1)
	}

	page := tpl.Lookup("subpage.html")
	if page == nil {
		fmt.Println("subpage.html not registered")
		os.Exit(1)
	}

	data := map[string]any{
		"title": "subscription.title", "cur_ver": "v2.8.0", "asset_ver": "1",
		"host": "sub.example.com", "base_path": "/subs/", "sId": "42",
		"download": "1.2 GiB", "upload": "340 MiB", "total": "10 GiB",
		"used": "1.5 GiB", "remained": "8.5 GiB", "expire": 1767744000,
		"expireDelayDays": 0, "lastOnline": 1767744000, "datepicker": "gregorian",
		"downloadByte": 1288490188, "uploadByte": 356515916, "totalByte": 10737418240,
		"subUrl": "https://sub.example.com/subs/42", "subJsonUrl": "https://sub.example.com/subs/42/sub/json",
		"subClashUrl": "https://sub.example.com/subs/42/clash",
		"result": []string{
			"vless://uuid@a.example.com:443#node-1",
			"trojan://uuid@b.example.com:443#node-2",
		},
		"configs": []map[string]string{
			{"Label": "OpenVPN", "Filename": "client.ovpn", "Url": "https://sub.example.com/subs/42/configs/openvpn"},
			{"Label": "WireGuard", "Filename": "wg.conf", "Url": "https://sub.example.com/subs/42/configs/wg"},
		},
	}

	var out strings.Builder
	if err := page.Execute(&out, data); err != nil {
		fmt.Println("EXECUTE ERROR:", err)
		os.Exit(1)
	}
	body := out.String()

	checks := []string{
		`id="subscription-data"`, `data-sid="42"`, `data-host="sub.example.com"`,
		`id="subscription-links"`, `id="qrcode"`, `id="qrcode-subjson"`, `id="qrcode-subclash"`,
		`class="sub-brand"`, `class="sub-hero"`, `class="sub-ring"`,
		`class="sub-quota"`, `class="sub-stats"`, `class="sub-actions"`,
		`class="sub-link-list"`, `class="sub-link-row"`,
		`class="sub-configs"`, `class="sub-config-btn"`, `download="client.ovpn"`,
		`class="sub-app-grid"`, `class="sub-app-card"`,
		`class="sub-qr-canvas-wrap"`, `class="sub-footer"`,
		`vless://uuid@a.example.com:443#node-1`,
		`subscription.js`,
	}
	fail := false
	for _, want := range checks {
		if !strings.Contains(body, want) {
			fmt.Printf("MISSING: %q\n", want)
			fail = true
		}
	}

	appCards := strings.Count(body, `class="sub-app-card"`)
	cfgBtns := strings.Count(body, `class="sub-config-btn"`)
	linkRows := strings.Count(body, `class="sub-link-row"`)
	fmt.Printf("rendered: app-cards=%d config-btns=%d link-rows=%d bytes=%d\n",
		appCards, cfgBtns, linkRows, len(body))
	if cfgBtns != 2 {
		fmt.Printf("EXPECTED 2 config buttons, got %d\n", cfgBtns)
		fail = true
	}
	if linkRows != 2 {
		fmt.Printf("EXPECTED 2 link rows, got %d\n", linkRows)
		fail = true
	}
	if fail {
		os.Exit(1)
	}
	fmt.Println("OK: subpage.html renders complete and balanced")
}
