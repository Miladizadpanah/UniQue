package sub

import (
	"bytes"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v2/config"
	webpkg "github.com/mhsanaei/3x-ui/v2/web"
	"github.com/mhsanaei/3x-ui/v2/web/locale"
)

// The subscriber page is the ONE screen the customer reads, and it is a Go
// template with script tags whose ORDER decides whether the Shamsi calendar is
// even available to it: the theme-switch component includes its own copy of
// moment.min.js, which replaces the global moment and drops the Jalali
// extension the page's dates are composed from. That is how "1405/09/19" used to
// render as "j2026/j12/10".
//
// This parses and renders the page the same way SUBController does, so a
// template typo fails here rather than on a customer's phone, and pins the two
// things the page must keep: moment-jalali loading AFTER the last moment.min.js,
// and no "j"-prefixed format token reaching plain moment.
func TestSubPageTemplateParsesAndLoadsJalaliLast(t *testing.T) {
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	// The same i18n function the subscription server registers before it parses
	// its templates (sub.initRouter), so the render is the real one rather than a
	// missing-func failure.
	engine.SetFuncMap(map[string]any{
		"i18n": func(key string, params ...string) string {
			return locale.I18n(locale.Web, key, params...)
		},
	})
	if err := setEmbeddedTemplates(engine); err != nil {
		t.Fatalf("setEmbeddedTemplates: %v", err)
	}

	rec := httptest.NewRecorder()
	fields := gin.H{
		"title":           "subscription.title",
		"cur_ver":         config.GetVersion(),
		"asset_ver":       config.GetAssetVersion(),
		"base_path":       "/9aqigxifvucimnop/",
		"sId":             "9aqigxifvucimnop",
		"download":        "1 GB",
		"upload":          "1 GB",
		"used":            "1 GB",
		"total":           "10 GB",
		"remained":        "9 GB",
		"expire":          "1800000000",
		"expireDelayDays": 30,
		"lastOnline":      "1700000000000",
		"datepicker":      "jalali",
		"downloadByte":    1073741824,
		"uploadByte":      1073741824,
		"totalByte":       10737418240,
		"subUrl":          "https://example.com/sub/9aqigxifvucimnop",
		"subJsonUrl":      "",
		"subClashUrl":     "",
		"result":          []string{"vless://example"},
		"configs":         nil,
		"host":            "example.com",
		// The panel shell's own fields. The sub server does not set them; the
		// render includes page.html's shared head/body, which reads them.
		"permsJSON":    "{}",
		"resellerJSON": "[]",
	}
	if err := engine.HTMLRender.Instance("subpage.html", fields).Render(rec); err != nil {
		t.Fatalf("render subpage: %v", err)
	}
	out := rec.Body.String()

	// The i18n keys the page asks for must resolve, or the customer reads the key
	// itself. The localizer is a package global initialised by the panel at boot
	// (locale.InitLocalizer), so the check is skipped when a test binary has not
	// booted the panel — rather than failing on an unrelated global.
	if locale.LocalizerWeb != nil && strings.Contains(out, "pages.clients.daysAfterFirstUse") {
		t.Error("an i18n key is being served literally")
	}

	lastScript := func(name string) int { return strings.LastIndex(out, "assets/"+name) }
	momentAt := strings.Index(out, "assets/moment/moment.min.js")
	jalaliAt := lastScript("moment/moment-jalali.min.js")
	if momentAt < 0 || jalaliAt < 0 {
		t.Fatalf("the page does not load moment and moment-jalali: moment=%d jalali=%d", momentAt, jalaliAt)
	}
	// The LAST moment on the page must be followed by moment-jalali, otherwise the
	// calendar extension is dropped.
	lastMoment := strings.LastIndex(out, "assets/moment/moment.min.js")
	if jalaliAt < lastMoment {
		t.Errorf("moment-jalali (%d) loads before the last moment.min.js (%d); the Jalali calendar will not be applied",
			jalaliAt, lastMoment)
	}

	// The page's own date formatter must not hand a "j"-prefixed format token to
	// plain moment, which prints it literally — that is exactly the "j2026/j12/10"
	// the customer reported.
	asset, err := webpkg.EmbeddedAssets().Open("assets/js/subscription.js")
	if err != nil {
		t.Fatalf("open embedded subscription.js: %v", err)
	}
	defer asset.Close()
	js, err := io.ReadAll(asset)
	if err != nil {
		t.Fatalf("read embedded subscription.js: %v", err)
	}
	// The page's own date formatter must not hand a "j"-prefixed format token to
	// plain moment, which prints it literally — that is exactly the
	// "j2026/j12/10" the customer reported. The assertion is on the CALL, not on
	// the letter: the comment that explains the bug names the tokens on purpose,
	// and a bare string search would flag the explanation instead of the defect.
	if bytes.Contains(js, []byte("format('j")) || bytes.Contains(js, []byte(`format("j`)) {
		t.Error("subscription.js still passes a j-prefixed format token to moment")
	}
	if !bytes.Contains(js, []byte("jYear")) {
		t.Error("subscription.js no longer composes the Shamsi date from the calendar's own accessors")
	}
	// And the subscription app must be the last thing on the page, after the
	// calendar is in place.
	appAt := lastScript("js/subscription.js")
	if appAt < jalaliAt {
		t.Errorf("subscription.js (%d) loads before moment-jalali (%d)", appAt, jalaliAt)
	}
}
