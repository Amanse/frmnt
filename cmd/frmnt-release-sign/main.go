// frmnt-release-sign creates the canonical proof for a staged official release.
// It never contacts GitHub or logs the private key.
package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"frmnt/internal/githubrelease"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
func writeExclusive(path string, data []byte, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}
func run(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: frmnt-release-sign keygen|sign [options]")
	}
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	keyPath := flags.String("key", "", "private key file (outside repository)")
	if args[0] == "keygen" {
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		if *keyPath == "" || flags.NArg() != 0 {
			return errors.New("keygen requires --key PATH")
		}
		public, private, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return err
		}
		if err = writeExclusive(*keyPath, []byte(hex.EncodeToString(private.Seed())+"\n"), 0600); err != nil {
			return err
		}
		fmt.Println(hex.EncodeToString(public))
		return nil
	}
	if args[0] != "sign" {
		return errors.New("unknown signing action")
	}
	archive := flags.String("archive", "", "official release archive")
	repoID := flags.Int64("repo-id", 0, "GitHub repository ID")
	releaseID := flags.Int64("release-id", 0, "draft release ID")
	assetID := flags.Int64("asset-id", 0, "uploaded archive asset ID")
	tag := flags.String("tag", "", "exact release tag")
	sequence := flags.Uint64("sequence", 0, "monotonically increasing release sequence")
	minOS := flags.String("min-os", "14.0", "minimum macOS deployment target")
	output := flags.String("output", ".", "directory for release manifest and signature")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if *archive == "" || *keyPath == "" || flags.NArg() != 0 {
		return errors.New("sign requires --archive and --key")
	}
	keyInfo, err := os.Lstat(*keyPath)
	if err != nil {
		return err
	}
	if !keyInfo.Mode().IsRegular() || keyInfo.Mode().Perm()&0077 != 0 || keyInfo.Size() > 1024 {
		return errors.New("private key must be a small regular file with mode 0600 or stricter")
	}
	raw, err := os.ReadFile(*keyPath)
	if err != nil {
		return err
	}
	seed, err := hex.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil || len(seed) != ed25519.SeedSize {
		return errors.New("invalid private key encoding")
	}
	private := ed25519.NewKeyFromSeed(seed)
	f, err := os.Open(*archive)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > githubrelease.MaxAssetBytes {
		return errors.New("archive must be a bounded regular file")
	}
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, info.Size()+1))
	if err != nil || n != info.Size() {
		return errors.New("archive changed while reading")
	}
	m := githubrelease.OfficialManifest{Schema: 1, Repo: githubrelease.SelfRepository, RepositoryID: *repoID, ReleaseID: *releaseID, AssetID: *assetID, Tag: *tag, Sequence: *sequence, Platform: "darwin/arm64", MinimumOS: *minOS, Asset: filepath.Base(*archive), Size: n, SHA256: hex.EncodeToString(h.Sum(nil)), LauncherProtocol: 1, StateSchemaMin: 1, StateSchemaMax: 1}
	payload, err := json.Marshal(m)
	if err != nil {
		return err
	}
	signature := ed25519.Sign(private, payload)
	githubrelease.OfficialPublicKeyHex = hex.EncodeToString(private.Public().(ed25519.PublicKey))
	if _, err = githubrelease.ParseOfficial(payload, signature); err != nil {
		return err
	}
	first := filepath.Join(*output, "release-manifest.json")
	second := filepath.Join(*output, "release-manifest.sig")
	for _, path := range []string{first, second} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			return fmt.Errorf("proof output already exists or is inaccessible: %s", path)
		}
	}
	if err = writeExclusive(first, payload, 0644); err != nil {
		return err
	}
	if err = writeExclusive(second, []byte(hex.EncodeToString(signature)+"\n"), 0644); err != nil {
		return err
	}
	fmt.Println("Signed", m.Tag, "SHA-256", m.SHA256)
	return nil
}
