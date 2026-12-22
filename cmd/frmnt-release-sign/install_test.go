package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"frmnt/internal/githubrelease"
)

func TestInstallerAuthenticatesBeforeExtraction(t *testing.T) {
	if runtime.GOOS != "darwin" || runtime.GOARCH != "arm64" {
		t.Skip("installer targets Apple Silicon macOS")
	}
	root := t.TempDir()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	script, err := os.ReadFile("../../install.sh")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(script), githubrelease.OfficialPublicKeyHex) != 1 {
		t.Fatal("installer key differs from embedded trust anchor")
	}
	// Test a private copy with a fixture key. The production signer and key
	// remain entirely outside this test.
	installer := filepath.Join(root, "install.sh")
	fixture := strings.Replace(string(script), githubrelease.OfficialPublicKeyHex, hex.EncodeToString(public), 1)
	if err := os.WriteFile(installer, []byte(fixture), 0700); err != nil {
		t.Fatal(err)
	}
	const asset = "frmnt_0.2.2_darwin_arm64.tar.gz"
	archive := []byte("signed fixture bytes")
	digest := sha256.Sum256(archive)
	manifest, err := json.Marshal(githubrelease.OfficialManifest{Schema: 1, Repo: githubrelease.SelfRepository, RepositoryID: 1503625443, ReleaseID: 1, AssetID: 2, Tag: "v0.2.2", Sequence: 3, Platform: "darwin/arm64", MinimumOS: "14.0", Asset: asset, Size: int64(len(archive)), SHA256: hex.EncodeToString(digest[:]), LauncherProtocol: 1, StateSchemaMin: 1, StateSchemaMax: 1})
	if err != nil {
		t.Fatal(err)
	}
	validSignature := []byte(hex.EncodeToString(ed25519.Sign(private, manifest)) + "\n")
	write := func(name string, data []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(asset, archive)
	write("release-manifest.json", manifest)
	write("release-manifest.sig", validSignature)
	t.Setenv("FRMNT_VERSION", "v0.2.2")
	t.Setenv("FRMNT_CONFIG", "")
	verify := func(wantSuccess bool) {
		t.Helper()
		out, err := exec.Command("/bin/sh", installer, "--verify-only", root).CombinedOutput()
		if (err == nil) != wantSuccess {
			t.Fatalf("verification success=%t, want %t: %s %v", err == nil, wantSuccess, out, err)
		}
	}
	verify(true)
	write(asset, []byte("modified fixture bytes"))
	verify(false)
	write(asset, archive)
	t.Setenv("FRMNT_VERSION", "v0.2.1")
	verify(false)
	t.Setenv("FRMNT_VERSION", "v0.2.2")
	write("release-manifest.sig", []byte(strings.Repeat("0", 128)+"\n"))
	verify(false)

	// Simulate a release-asset compromise with a matching checksum but no
	// signing key. An invocation of tar would mean untrusted extraction.
	bin := filepath.Join(root, "bin")
	if err := os.Mkdir(bin, 0700); err != nil {
		t.Fatal(err)
	}
	curl := `#!/bin/sh
while [ "$#" -gt 0 ]; do
  case "$1" in
    -o) shift; dest=$1 ;;
    https://*) src=${1##*/} ;;
  esac
  shift
done
/bin/cp "$FRMNT_TEST_BUNDLE/$src" "$dest"
`
	if err := os.WriteFile(filepath.Join(bin, "curl"), []byte(curl), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "tar"), []byte("#!/bin/sh\nprintf extracted > \"$FRMNT_TEST_MARKER\"\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FRMNT_TEST_BUNDLE", root)
	marker := filepath.Join(root, "extraction")
	t.Setenv("FRMNT_TEST_MARKER", marker)
	if out, err := exec.Command("/bin/sh", installer).CombinedOutput(); err == nil || !strings.Contains(string(out), "signature verification failed") {
		t.Fatalf("expected signature rejection, got %s %v", out, err)
	}
	if _, err := os.Lstat(marker); !os.IsNotExist(err) {
		t.Fatalf("archive extraction occurred before authentication: %v", err)
	}
}
