package main

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"syscall"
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
	verify := []string{"verify", "--manifest", filepath.Join(dir, "release-manifest.json"), "--signature", sigPath}
	var verified bytes.Buffer
	if err := runWithOutput(verify, &verified); err != nil {
		t.Fatal(err)
	}
	parsed, err := githubrelease.ParseOfficial(manifest, sig)
	if err != nil {
		t.Fatal(err)
	}
	if want := string(manifest) + "\n"; verified.String() != want {
		t.Fatalf("verify output differs from canonical signed manifest:\ngot  %q\nwant %q (%+v)", verified.String(), want, parsed)
	}
	if err := os.WriteFile(sigPath, []byte(strings.Repeat("0", 128)), 0600); err != nil {
		t.Fatal(err)
	}
	if err := run(verify); err == nil {
		t.Fatal("verified tampered signature")
	}
	if err := os.WriteFile(sigPath, sig, 0600); err != nil {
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

func TestReadBoundedRejectsSpecialFiles(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readBounded(fifo, 10); err == nil {
		t.Fatal("read proof from FIFO")
	}
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, []byte("123456"), 0644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(file, link); err != nil {
		t.Fatal(err)
	}
	if _, err := readBounded(link, 10); err == nil {
		t.Fatal("read proof through symlink")
	}
	if _, err := readBounded(file, 5); err == nil {
		t.Fatal("accepted oversized proof")
	}
}
