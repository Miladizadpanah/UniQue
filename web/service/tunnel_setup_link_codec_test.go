package service

// The setup-link codec is the pairing contract: a link minted here must be
// readable by a BackPack build, and a link minted there must build the mirror
// half here. These tests hold the wire shape still.

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
)

func TestBackpackLinkRoundTripV2(t *testing.T) {
	want := &backpackSetupLink{
		V: 1, Kind: "reverse", From: "iran", Name: " Tehran tunnel ", Tok: strings.Repeat("ab", 32),
		Tr: "tcpmux", Port: "8443", Host: "pro.uniqueme.ir", Preset: "aggressive",
		Ports: "443, 53/udp, 8443=127.0.0.1:2096", AcceptUDP: true,
	}
	link, err := encodeBackpackSetupLink(want)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if !strings.HasPrefix(link, "backpack://2.") {
		t.Fatalf("link is not BackPack format 2: %q", link[:20])
	}
	got, err := decodeBackpackSetupLink(link)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.Kind != want.Kind || got.From != want.From || got.Name != want.Name ||
		got.Tok != want.Tok || got.Tr != want.Tr || got.Port != want.Port ||
		got.Host != want.Host || got.Preset != want.Preset || got.Ports != want.Ports ||
		got.AcceptUDP != want.AcceptUDP {
		t.Fatalf("round trip lost settings:\n got %+v\nwant %+v", got, want)
	}
	// A truncated paste must fail loudly, not build half a tunnel.
	if _, err := decodeBackpackSetupLink(link[:len(link)-8]); err == nil {
		t.Fatal("a truncated link decoded without an error")
	}
	// Pasted inside a chat message, with a line break in the middle.
	wrapped := "here you go\n" + link[:len(link)/2] + "\n" + link[len(link)/2:] + "\nthanks!"
	if got2, err := decodeBackpackSetupLink(wrapped); err != nil || got2.Tok != want.Tok {
		t.Fatalf("wrapped link: %v (%+v)", err, got2)
	}
}

func TestBackpackLinkV1FromStockBackpack(t *testing.T) {
	// A v1 link is gzipped short-key JSON, the format older BackPack builds
	// wrote. Its token is alphanumeric, not UniQue's hex shape.
	raw := map[string]any{
		"v": 1, "k": "reverse", "f": "iran", "n": "server-8443",
		"t": strings.Repeat("aB3", 21) + "x", "tr": "ws",
		"p": "8443", "h": "5.6.7.8", "pr": "turbo", "po": "443, 2053",
	}
	body, err := json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	if _, err := zw.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	link := "backpack://1." + base64.RawURLEncoding.EncodeToString(gz.Bytes())
	got, err := decodeBackpackSetupLink(link)
	if err != nil {
		t.Fatalf("decode v1: %v", err)
	}
	if got.Tr != "ws" || got.Port != "8443" || got.Host != "5.6.7.8" || got.Preset != "turbo" {
		t.Fatalf("v1 settings lost: %+v", got)
	}
	if !isValidTunnelToken(got.Tok) {
		t.Fatalf("the BackPack token was not folded into a 64-hex token: %q", got.Tok)
	}
	// The fold is deterministic: the same link always builds both halves
	// with the same secret.
	again, _ := decodeBackpackSetupLink(link)
	if again.Tok != got.Tok {
		t.Fatal("token fold is not deterministic")
	}
}

func TestBackpackLinkFieldTableComplete(t *testing.T) {
	if len(shareFieldIDs) != len(shareFieldKinds) {
		t.Fatalf("%d field ids but %d field kinds", len(shareFieldIDs), len(shareFieldKinds))
	}
}

func TestParseSetupLinkPorts(t *testing.T) {
	for _, spec := range []string{
		"443", "53/udp", "443=5201", "443-445", "443-445=127.0.0.1:2096",
	} {
		out, err := parseSetupLinkPorts(spec)
		if err != nil {
			t.Fatalf("%q: %v", spec, err)
		}
		var maps []struct {
			Local   int    `json:"local"`
			Backend string `json:"backend"`
			UDP     bool   `json:"udp"`
		}
		if err := json.Unmarshal([]byte(out), &maps); err != nil {
			t.Fatalf("%q produced invalid JSON: %v", spec, err)
		}
		if len(maps) == 0 {
			t.Fatalf("%q produced no port maps", spec)
		}
	}
	if out, err := parseSetupLinkPorts(""); err != nil || out != "[]" {
		t.Fatalf("empty ports: %q %v", out, err)
	}
	if _, err := parseSetupLinkPorts("1-70000"); err == nil {
		t.Fatal("an out-of-range range was accepted")
	}
}
