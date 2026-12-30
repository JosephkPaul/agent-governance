// Package secrets derives every key the platform needs from one master key and
// encrypts upstream credentials at rest.
package secrets

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ed25519"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

const keySize = 32

// Keyring holds the purpose-bound keys derived from the master key. The master
// key itself is never stored in the database, so a copy of the database alone
// can neither decrypt credentials nor forge tokens or audit checkpoints.
type Keyring struct {
	pepper []byte
	digest []byte
	aead   cipher.AEAD
	token  ed25519.PrivateKey
	audit  ed25519.PrivateKey
}

// Load reads the master key from encoded (an environment value) or from path.
// When both are empty or missing it creates a new key file with owner-only
// permissions. The second result reports whether a new key was created.
func Load(encoded, path string) (*Keyring, bool, error) {
	if encoded != "" {
		k, err := parse(encoded)
		return k, false, err
	}
	raw, err := os.ReadFile(path)
	if err == nil {
		k, err := parse(string(raw))
		return k, false, err
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return nil, false, fmt.Errorf("read master key: %w", err)
	}
	master := make([]byte, keySize)
	if _, err := rand.Read(master); err != nil {
		return nil, false, fmt.Errorf("generate master key: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, false, fmt.Errorf("create key directory: %w", err)
	}
	// O_EXCL: two processes starting together must not each write a key.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, false, fmt.Errorf("create master key: %w", err)
	}
	_, werr := f.WriteString(base64.StdEncoding.EncodeToString(master) + "\n")
	if err := errors.Join(werr, f.Close()); err != nil {
		return nil, false, fmt.Errorf("write master key: %w", err)
	}
	k, err := New(master)
	return k, true, err
}

func parse(encoded string) (*Keyring, error) {
	master, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil {
		return nil, fmt.Errorf("master key is not valid base64: %w", err)
	}
	return New(master)
}

// New derives a keyring from a 32-byte master key.
func New(master []byte) (*Keyring, error) {
	if len(master) != keySize {
		return nil, fmt.Errorf("master key must be %d bytes, got %d", keySize, len(master))
	}
	derive := func(purpose string) ([]byte, error) {
		return hkdf.Key(sha256.New, master, nil, "agentgov/"+purpose+"/v1", keySize)
	}
	keys := make(map[string][]byte)
	for _, p := range []string{"api-key-pepper", "argument-digest", "credential-encryption", "token-signing", "audit-signing"} {
		k, err := derive(p)
		if err != nil {
			return nil, fmt.Errorf("derive %s key: %w", p, err)
		}
		keys[p] = k
	}
	block, err := aes.NewCipher(keys["credential-encryption"])
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, err
	}
	return &Keyring{
		pepper: keys["api-key-pepper"],
		digest: keys["argument-digest"],
		aead:   aead,
		token:  ed25519.NewKeyFromSeed(keys["token-signing"]),
		audit:  ed25519.NewKeyFromSeed(keys["audit-signing"]),
	}, nil
}

// HashSecret returns the keyed hash stored in place of an API key or session
// secret. Those secrets carry 256 random bits, so a slow password hash would
// add latency on every request without adding protection.
func (k *Keyring) HashSecret(secret string) string { return mac(k.pepper, secret) }

// CheckSecret reports in constant time whether secret matches hash.
func (k *Keyring) CheckSecret(secret, hash string) bool {
	return hmac.Equal([]byte(k.HashSecret(secret)), []byte(hash))
}

// Digest returns a keyed digest of content for the audit log. A plain hash of a
// short argument (an amount, a phone number) could be reversed by guessing.
func (k *Keyring) Digest(content []byte) string { return mac(k.digest, string(content)) }

func mac(key []byte, msg string) string {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(msg))
	return hex.EncodeToString(h.Sum(nil))
}

// Encrypt seals a credential. The label (for example "backend:ollama") is
// authenticated, so a sealed value cannot be moved to another record.
func (k *Keyring) Encrypt(label, plaintext string) string {
	if plaintext == "" {
		return ""
	}
	sealed := k.aead.Seal(nil, nil, []byte(plaintext), []byte(label)) //nolint:gosec // this cipher makes its own random nonce
	return base64.StdEncoding.EncodeToString(sealed)
}

// Decrypt opens a value sealed by Encrypt with the same label.
func (k *Keyring) Decrypt(label, sealed string) (string, error) {
	if sealed == "" {
		return "", nil
	}
	raw, err := base64.StdEncoding.DecodeString(sealed)
	if err != nil {
		return "", fmt.Errorf("sealed credential is not valid base64: %w", err)
	}
	plain, err := k.aead.Open(nil, nil, raw, []byte(label))
	if err != nil {
		return "", errors.New("credential cannot be decrypted with this master key")
	}
	return string(plain), nil
}

// TokenKey signs the short-lived access tokens issued to agents.
func (k *Keyring) TokenKey() ed25519.PrivateKey { return k.token }

// AuditKey signs audit log checkpoints.
func (k *Keyring) AuditKey() ed25519.PrivateKey { return k.audit }
