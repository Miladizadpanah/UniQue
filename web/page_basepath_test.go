package web

import (
	"io/fs"
	"regexp"
	"strings"
	"testing"
)

// TestPageTemplateDoesNotDoublePrefixBasePath guards the fix for the
// "/subs/subs/panel/api/..." 404 storm.
//
// axios joins defaults.baseURL ("/subs/") with a root-absolute request URL
// ("/panel/api/x") itself, producing "/subs/panel/api/x". A request interceptor
// that prepends basePath as well produces "/subs/subs/panel/api/x", which no
// route matches. The shared page template must keep the single baseURL wiring
// and must not carry a URL-prefixing request interceptor.
//
// The check is on the template text, not a rendered page, because every panel
// page includes this one block and a re-render would only repeat the same
// string.
func TestPageTemplateDoesNotDoublePrefixBasePath(t *testing.T) {
	b, err := fs.ReadFile(htmlFS, "html/common/page.html")
	if err != nil {
		t.Fatalf("read html/common/page.html: %v", err)
	}
	src := string(b)

	if !strings.Contains(src, "axios.defaults.baseURL = basePath;") {
		t.Error("page.html must set axios.defaults.baseURL = basePath; that is what prefixes root-absolute API calls")
	}

	if strings.Contains(src, "axios.interceptors.request.use") {
		t.Error("page.html must not install a request interceptor: axios already applies baseURL, and prepending basePath again yields /<base>/<base>/panel/... (404)")
	}

	// Catch a rewrite that keeps the interceptor name out but still rewrites
	// config.url by hand, e.g. `config.url = basePath + config.url`.
	if regexp.MustCompile(`config\.url\s*=\s*basePath`).MatchString(src) {
		t.Error("page.html must not prepend basePath to config.url: axios applies baseURL itself, so this doubles the prefix")
	}
}
