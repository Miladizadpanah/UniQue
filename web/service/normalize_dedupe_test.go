package service

import (
	"encoding/json"
	"strings"
	"testing"
)

// A STORED settings blob carrying the same email twice must not poison every
// later additive write: the heal runs on the stored side only (the merge base
// and the blob NodeAddClient appends to), while a duplicate the operator posts
// right now is still refused (TestDuplicateEmailRejectedWithinOneInbound pins
// that). Found live: the foreign node's vmess inbound stored "starter" twice,
// after which every node provision failed with "Duplicate email: starter is
// already used by another client" even though the account being added was a
// different one.
func TestDedupeStoredClientEntriesHealsRepeatedEntries(t *testing.T) {
	poisoned := `{
  "clients": [
    {"email": "starter", "id": "old-uuid", "created_at": 1000},
    {"email": " Sana ", "id": "sana-uuid"},
    {"email": "starter", "id": "new-uuid", "created_at": 2000}
  ]
}`
	clean := dedupeStoredClientEntries(poisoned)
	var settings struct {
		Clients []map[string]any `json:"clients"`
	}
	if err := json.Unmarshal([]byte(clean), &settings); err != nil {
		t.Fatalf("normalized blob does not parse: %v\n%s", err, clean)
	}
	emails := make([]string, 0, len(settings.Clients))
	for _, c := range settings.Clients {
		emails = append(emails, c["email"].(string))
	}
	// starter once (the newest copy), Sana once, trimmed.
	var starterCopies int
	for _, e := range emails {
		if strings.EqualFold(e, "starter") {
			starterCopies++
		}
	}
	if starterCopies != 1 {
		t.Fatalf("expected exactly one starter entry, got %d (%v)", starterCopies, emails)
	}
	hasSana := false
	for _, e := range emails {
		if e == "Sana" {
			hasSana = true
		}
	}
	if !hasSana {
		t.Fatalf("unrelated client dropped: %v", emails)
	}
	for _, c := range settings.Clients {
		if c["email"] == "starter" {
			if c["id"] != "new-uuid" {
				t.Fatalf("the survivor must be the LAST entry (newest edit), got id %v", c["id"])
			}
		}
		if c["email"] == "Sana" {
			if c["email"] != "Sana" || c["email"] == " Sana " {
				t.Fatalf("email not trimmed: %q", c["email"])
			}
		}
	}
}

// A blob that is already clean must come back byte-identical: the dedupe is a
// heal, not an excuse to rewrite every stored inbound on the next save.
func TestDedupeStoredClientEntriesLeavesCleanBlobsAlone(t *testing.T) {
	clean := "{\n  \"clients\": [\n    {\"email\": \"starter\", \"id\": \"u1\"},\n    {\"email\": \"Sana\", \"id\": \"u2\"}\n  ]\n}"
	if got := dedupeStoredClientEntries(clean); got != clean {
		t.Fatalf("clean blob churned:\nwant %q\ngot  %q", clean, got)
	}
}

// Entries without an email are protocol placeholders, not accounts: they must
// never be collapsed into each other.
func TestDedupeStoredClientEntriesKeepsEmptyEntries(t *testing.T) {
	blob := `{"clients": [{"id": "a"}, {"id": "b"}]}`
	if got := dedupeStoredClientEntries(blob); got != blob {
		t.Fatalf("email-less entries were touched: %s", got)
	}
}
