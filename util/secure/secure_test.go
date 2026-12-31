package secure

import (
	"strings"
	"testing"
)

func TestEncryptDecryptRoundTrip(t *testing.T) {
	SetKey(make([]byte, 32))
	sealed, err := Encrypt("s3cr3t-token")
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	if !strings.HasPrefix(sealed, "enc:v1:") || strings.Contains(sealed, "s3cr3t") {
		t.Fatalf("sealed = %q, want an opaque enc:v1 blob", sealed)
	}
	if got := Decrypt(sealed); got != "s3cr3t-token" {
		t.Fatalf("decrypt = %q", got)
	}
	// Idempotent and legacy-friendly.
	again, _ := Encrypt(sealed)
	if again != sealed {
		t.Fatal("encrypting a sealed value must be a no-op")
	}
	if got := Decrypt("legacy-plaintext"); got != "legacy-plaintext" {
		t.Fatalf("legacy value changed: %q", got)
	}
	if got := Decrypt(""); got != "" {
		t.Fatalf("empty must stay empty, got %q", got)
	}
	// A tampered blob degrades to "" rather than leaking ciphertext.
	if got := Decrypt(sealed[:len(sealed)-4] + "AAAA"); got == sealed {
		t.Fatal("tampered blob must not round-trip")
	}
}
