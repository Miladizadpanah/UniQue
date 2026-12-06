package web

import (
	"io/fs"
	"regexp"
	"strings"
	"testing"
)

// TestPresetMenuPassesKey guards the "click a preset and nothing happens" bug.
//
// ant-design-vue's a-menu emits its click listener argument as
// { item, key, keyPath, domEvent }. The preset handler compares a string name
// against the preset list, so the template has to pass the event's key:
//
//	@click="a => openPresetModal(a.key)"
//
// Passing the whole event object left name as an object, find() never matched,
// and the handler returned silently -- no modal, no request, no error.
func TestPresetMenuPassesKey(t *testing.T) {
	b, err := fs.ReadFile(htmlFS, "html/inbounds.html")
	if err != nil {
		t.Fatalf("read html/inbounds.html: %v", err)
	}
	src := string(b)

	if !strings.Contains(src, "openPresetModal(a.key)") {
		t.Error("the preset menu must pass the menu event's key: @click=\"a => openPresetModal(a.key)\"")
	}

	// Catch a reintroduction of the dead handler: the whole event object (or a
	// bare, non-key argument) handed to a function that expects a preset name.
	if regexp.MustCompile(`openPresetModal\(\s*a\s*\)`).MatchString(src) {
		t.Error("openPresetModal must not be called with the raw menu event: its name lookup compares strings")
	}
}
