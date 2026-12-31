// Package secure is the panel's encryption-at-rest for sensitive values
// (Zefira's secret-at-rest, ported in 3.4.0): values are stored as
// "enc:v1:<base64>" AES-256-GCM blobs under a master key kept in a
// 0600 file beside the database. A value without the prefix is legacy
// plaintext and reads back as-is, so existing rows keep working and are
// upgraded the next time they are written.
package secure

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

const prefix = "enc:v1:"

var (
	mu  sync.Mutex
	key []byte
)

// Init loads (or creates) the master key at <dbDir>/secret.key.
func Init(dbDir string) error {
	mu.Lock()
	defer mu.Unlock()
	if key != nil {
		return nil
	}
	path := filepath.Join(dbDir, "secret.key")
	raw, err := os.ReadFile(path)
	if err == nil && len(raw) >= 32 {
		key = raw[:32]
		return nil
	}
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		return err
	}
	if err := os.MkdirAll(dbDir, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(path, k, 0o600); err != nil {
		return err
	}
	key = k
	return nil
}

// SetKey installs a key directly (tests).
func SetKey(k []byte) {
	mu.Lock()
	defer mu.Unlock()
	if len(k) >= 32 {
		key = append([]byte(nil), k[:32]...)
	}
}

func gcm() (cipher.AEAD, error) {
	mu.Lock()
	k := key
	mu.Unlock()
	if k == nil {
		return nil, errors.New("secure: master key not initialised")
	}
	block, err := aes.NewCipher(k)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// Encrypt seals a plaintext for storage. Empty stays empty, and a value
// that is already sealed is returned unchanged.
func Encrypt(plain string) (string, error) {
	if plain == "" || strings.HasPrefix(plain, prefix) {
		return plain, nil
	}
	g, err := gcm()
	if err != nil {
		return "", err
	}
	nonce := make([]byte, g.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	sealed := g.Seal(nonce, nonce, []byte(plain), nil)
	return prefix + base64.StdEncoding.EncodeToString(sealed), nil
}

// Decrypt opens a sealed value. Legacy plaintext (no prefix) is returned
// as-is; a sealed value that no longer opens degrades to "" rather than
// handing the caller the ciphertext as if it were the secret.
func Decrypt(stored string) string {
	if stored == "" || !strings.HasPrefix(stored, prefix) {
		return stored
	}
	g, err := gcm()
	if err != nil {
		return ""
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(stored, prefix))
	if err != nil || len(raw) < g.NonceSize() {
		return ""
	}
	plain, err := g.Open(nil, raw[:g.NonceSize()], raw[g.NonceSize():], nil)
	if err != nil {
		return ""
	}
	return string(plain)
}

// IsSealed reports whether a stored value is in the sealed form.
func IsSealed(stored string) bool { return strings.HasPrefix(stored, prefix) }
