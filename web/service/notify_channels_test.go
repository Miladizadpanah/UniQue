package service

import "testing"

func TestEventAllowed(t *testing.T) {
	if !eventAllowed("", "node.offline") {
		t.Fatal("empty allowlist must allow everything")
	}
	if !eventAllowed("node,client", "node.offline") {
		t.Fatal("prefix match must allow node.offline")
	}
	if !eventAllowed("node.offline", "node.offline") {
		t.Fatal("exact match must allow")
	}
	if eventAllowed("client", "node.offline") {
		t.Fatal("unrelated prefix must refuse")
	}
}

func TestPornBlockPresetIsWellFormed(t *testing.T) {
	if len(PornBlockPreset) < 20 {
		t.Fatalf("preset has %d domains, want a real list", len(PornBlockPreset))
	}
	for _, d := range PornBlockPreset {
		if d == "" || d[0] == '.' || d[len(d)-1] == '.' {
			t.Fatalf("malformed preset domain %q", d)
		}
	}
}
