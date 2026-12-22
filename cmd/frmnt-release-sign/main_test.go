package main

import (
	"crypto/ed25519"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"frmnt/internal/githubrelease"
)

func TestSignAndRetry(t *testing.T) {
	dir := t.TempDir()
	key := filepath.Join(dir, "seed")
	if err := run([]string{"keygen", "--key", key}); err != nil {
		t.Fatal(err)
	}
	private, err := readPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	old := githubrelease.OfficialPublicKeyHex
	t.Cleanup(func() { githubrelease.OfficialPublicKeyHex = old })
	githubrelease.OfficialPublicKeyHex = hex.EncodeToString(private.Public().(ed25519.PublicKey))
	archive := filepath.Join(dir, "frmnt_0.2.0_darwin_arm64.tar.gz")
	if err := os.WriteFile(archive, []byte("test fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{"sign", "--key", key, "--archive", archive, "--repo-id", "1", "--release-id", "2", "--asset-id", "3", "--tag", "v0.2.0", "--sequence", "1", "--output", dir}
	if err := run(args); err != nil {
		t.Fatal(err)
	}
	sigPath := filepath.Join(dir, "release-manifest.sig")
	if err := os.Remove(sigPath); err != nil {
		t.Fatal(err)
	}
	if err := run(args); err != nil {
		t.Fatal("interrupted signing", err)
	}
	manifest, err := os.ReadFile(filepath.Join(dir, "release-manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	sig, err := os.ReadFile(sigPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := githubrelease.ParseOfficial(manifest, sig); err != nil {
		t.Fatal(err)
	}
	githubrelease.OfficialPublicKeyHex = old
	if err := run(args); err == nil {
		t.Fatal("accepted unrelated trust anchor")
	}
	if err := os.Chmod(key, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := readPrivateKey(key); err == nil {
		t.Fatal("accepted publicly readable private key")
	}
}
