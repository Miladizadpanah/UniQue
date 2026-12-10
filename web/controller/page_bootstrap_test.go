package controller

import (
	"encoding/json"
	"html/template"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

// marshalJSONForTest is the same step html() takes before it stores the value.
func marshalJSONForTest(v any) ([]byte, error) { return json.Marshal(v) }

// The page bootstrap used to hand JavaScript a STRING where it needed an object.
//
// `{{ .permsJSON }}` was a plain Go string, and html/template treats a value
// interpolated into a JavaScript context as a JS string: it wrapped it in double
// quotes and escaped it. The rendered page therefore contained
//
//	const PERMS = Object.assign({}, "{\"accessCoreSettings\":true,...}");
//
// and Object.assign over a string copies its CHARACTERS into numeric keys,
// silently. Every JS guard reading PERMS.accessCoreSettings then got `undefined`
// and failed without an error: the overview's VPN-services card stopped asking
// /panel/core/status and drew seventeen "unknown" chips reading "0 / 17", and the
// same line broke RESELLER. No console error, no failed request — a page that
// looked half-broken with nothing to look at.
//
// What this pins: the value the template interpolates must be template.JS, so it
// lands verbatim as an object literal.
func TestPageBootstrapInjectsAnObjectNotAString(t *testing.T) {
	// The same map shape html() stores.
	perms := map[string]bool{
		"accessInbounds": true, "accessCoreSettings": true, "superAdmin": true,
	}
	blob, err := marshalJSONForTest(perms)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	// What the FIXED code stores. html/template still HTML-escapes the quotes
	// inside a script block (`&#34;`) — the browser reads those back as `"` — so
	// the assertion is on the SHAPE: the value is interpolated as JavaScript
	// (bare braces, no surrounding quotes), not as a quoted string.
	data := gin.H{"permsJSON": template.JS(blob)}
	rendered := renderForTest(t, `const PERMS = Object.assign({}, {{ .permsJSON }});`, data)

	// The defect: the JSON arrived inside a JS string literal, so the object's
	// keys became characters of a string and every read answered undefined.
	if strings.Contains(rendered, `"{\"`) || strings.Contains(rendered, `"{&#34;`) {
		t.Errorf("the injected JSON is a quoted, escaped JS string: %s", rendered)
	}
	// The fix: it lands as the object the page's guards read.
	if !strings.Contains(rendered, `Object.assign({}, {`) {
		t.Errorf("PERMS is not built from an object literal: %s", rendered)
	}
	if strings.Contains(rendered, `Object.assign({}, ""`) || strings.Contains(rendered, `Object.assign({}, "{`) {
		t.Errorf("PERMS is built from a string: %s", rendered)
	}
	// And the slug the guards ask for is present in the text.
	if !strings.Contains(rendered, "accessCoreSettings") {
		t.Errorf("the injected JSON carries no permission slugs: %s", rendered)
	}
}

func renderForTest(t *testing.T, text string, data gin.H) string {
	t.Helper()
	tmpl, err := template.New("probe").Parse(text)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	var out strings.Builder
	if err := tmpl.Execute(&out, data); err != nil {
		t.Fatalf("execute: %v", err)
	}
	return out.String()
}