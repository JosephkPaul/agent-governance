package secrets

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadCreatesKeyOnceAndReusesIt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys", "master.key")
	first, created, err := Load("", path)
	if err != nil || !created {
		t.Fatalf("first load: created=%v err=%v", created, err)
	}
	second, created, err := Load("", path)
	if err != nil || created {
		t.Fatalf("second load: created=%v err=%v", created, err)
	}
	if !second.CheckSecret("s3cret", first.HashSecret("s3cret")) {
		t.Fatal("the reloaded key must verify hashes made before")
	}
	if !first.TokenKey().Equal(second.TokenKey()) || first.TokenKey().Equal(first.AuditKey()) {
		t.Fatal("signing keys must be stable and must differ per purpose")
	}
}

func TestLoadRejectsBadKeys(t *testing.T) {
	for _, bad := range []string{"not base64!", "c2hvcnQ="} {
		if _, _, err := Load(bad, ""); err == nil {
			t.Errorf("Load(%q) must fail", bad)
		}
	}
}

func TestEncryptBindsLabel(t *testing.T) {
	k, err := New(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	sealed := k.Encrypt("backend:a", "token")
	if strings.Contains(sealed, "token") || sealed == k.Encrypt("backend:a", "token") {
		t.Fatal("ciphertext must hide the value and use a fresh nonce")
	}
	if got, err := k.Decrypt("backend:a", sealed); err != nil || got != "token" {
		t.Fatalf("got %q, %v", got, err)
	}
	if _, err := k.Decrypt("backend:b", sealed); err == nil {
		t.Fatal("a sealed value must not open under another label")
	}
}
