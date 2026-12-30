package service

import (
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database/model"
)

// The upstream share-address strategy (#5162) lands verbatim in every
// generated link's authority, so the save-time gate is the only thing
// standing between a typo and a panel-wide set of broken links.
func TestNormalizeInboundShareHost(t *testing.T) {
	valid := map[string]string{
		"ans.uniqueme.ir":  "ans.uniqueme.ir",
		"  node-1.example.com ": "node-1.example.com",
		"203.0.113.7":       "203.0.113.7",
		"[2001:db8::1]":     "[2001:db8::1]",
		"2001:db8::2":       "[2001:db8::2]",
		"":                  "",
	}
	for raw, want := range valid {
		got, err := normalizeInboundShareHost(raw)
		if err != nil {
			t.Errorf("normalizeInboundShareHost(%q) error = %v, want %q", raw, err, want)
			continue
		}
		if got != want {
			t.Errorf("normalizeInboundShareHost(%q) = %q, want %q", raw, got, want)
		}
	}

	invalid := []string{
		"https://ans.uniqueme.ir",      // scheme
		"//ans.uniqueme.ir",            // scheme-relative
		"ans.uniqueme.ir:2089",         // port — comes from the inbound/tunnel route
		"ans.uniqueme.ir/panel",        // path
		"ans.uniqueme.ir?x=1",          // query
		"user@ans.uniqueme.ir",         // userinfo
		"ans .uniqueme.ir",             // whitespace
		"-bad.example.com",             // label-leading hyphen
		"bad-.example.com",             // label-trailing hyphen
		"a..example.com",               // empty label
		"[2001:db8::1",                 // unterminated bracket
		"[not-an-ip]",                  // bracketed non-IP
	}
	for _, raw := range invalid {
		if got, err := normalizeInboundShareHost(raw); err == nil {
			t.Errorf("normalizeInboundShareHost(%q) = %q, want an error", raw, got)
		}
	}
}

func TestNormalizeInboundShareAddressStrict(t *testing.T) {
	// A bad CUSTOM address refuses the save: the operator typed it just now.
	ib := &model.Inbound{ShareAddrStrategy: "custom", ShareAddr: "ans.uniqueme.ir:2089"}
	if err := normalizeInboundShareAddressStrict(ib); err == nil {
		t.Fatal("custom strategy with a port in the address: want a refusal")
	}

	// The same junk under a non-custom strategy is cleared, not fatal: an
	// unrelated edit must not be held hostage by an unused field.
	ib = &model.Inbound{ShareAddrStrategy: "node", ShareAddr: "https://junk.example.com"}
	if err := normalizeInboundShareAddressStrict(ib); err != nil {
		t.Fatalf("node strategy with junk in the unused field: %v, want nil (cleared)", err)
	}
	if ib.ShareAddr != "" {
		t.Fatalf("unused junk share addr = %q, want cleared", ib.ShareAddr)
	}

	// Strategy vocabulary settles to the legacy default on unknown input.
	ib = &model.Inbound{ShareAddrStrategy: " CUSTOM ", ShareAddr: " ans.uniqueme.ir "}
	if err := normalizeInboundShareAddressStrict(ib); err != nil {
		t.Fatalf("padded custom: %v", err)
	}
	if ib.ShareAddrStrategy != "custom" || ib.ShareAddr != "ans.uniqueme.ir" {
		t.Fatalf("normalized = (%q, %q), want (custom, ans.uniqueme.ir)", ib.ShareAddrStrategy, ib.ShareAddr)
	}

	ib = &model.Inbound{ShareAddrStrategy: "banana"}
	if err := normalizeInboundShareAddressStrict(ib); err != nil {
		t.Fatalf("unknown strategy: %v", err)
	}
	if ib.ShareAddrStrategy != "node" {
		t.Fatalf("unknown strategy normalized to %q, want node", ib.ShareAddrStrategy)
	}
}
