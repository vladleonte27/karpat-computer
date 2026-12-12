package vault

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestVaultEncryptionRedactionAndResolve(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vault.enc")
	s, err := NewStore(path, "master-token-super-strong-256bit")
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	red, err := s.Upsert(Item{
		Kind:     KindLogin,
		Domain:   "https://dash.cloudflare.com",
		Label:    "Cloudflare",
		Username: "vlad@vlmedia.online",
		Password: "UltraSecretPassword!99",
	})
	if err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	if !red.HasPassword || red.Username != "vlad@vlmedia.online" {
		t.Fatalf("unexpected redacted item: %+v", red)
	}

	// Ensure disk file is encrypted and contains zero plaintext password
	rawDisk, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if strings.Contains(string(rawDisk), "UltraSecretPassword!99") || strings.Contains(string(rawDisk), "vlad@vlmedia.online") {
		t.Fatalf("vault file on disk is NOT encrypted!")
	}

	// Reload from disk and verify decryption
	s2, err := NewStore(path, "master-token-super-strong-256bit")
	if err != nil {
		t.Fatalf("reload NewStore: %v", err)
	}
	val, lbl, err := s2.ResolveField(red.ID, "password")
	if err != nil || val != "UltraSecretPassword!99" || !strings.Contains(lbl, "Cloudflare") {
		t.Fatalf("ResolveField failed: val=%q lbl=%q err=%v", val, lbl, err)
	}

	// Wrong key must fail decryption
	if _, err := NewStore(path, "wrong-key"); err == nil {
		t.Fatalf("expected decryption error with wrong master key")
	}
}
