// frmnt-release-sign creates the canonical proof for a staged official release.
// It never contacts GitHub or logs the private key.
package main

import (
	"bytes"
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
	"syscall"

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

func readPrivateKey(path string) (ed25519.PrivateKey, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	owner, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(owner.Uid) != os.Geteuid() || owner.Nlink != 1 || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 1024 {
		return nil, errors.New("private key must be a privately owned, single-link regular file with mode 0600 or stricter")
	}
	raw, err := io.ReadAll(io.LimitReader(f, 1025))
	if err != nil {
		return nil, err
	}
	if len(raw) > 1024 {
		return nil, errors.New("private key exceeds size limit")
	}
	seed, err := hex.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil || len(seed) != ed25519.SeedSize {
		return nil, errors.New("invalid private key encoding")
	}
	return ed25519.NewKeyFromSeed(seed), nil
}

func run(args []string) error {
	return runWithOutput(args, os.Stdout)
}

func runWithOutput(args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: frmnt-release-sign keygen|public-key|verify|sign [options]")
	}
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	keyPath := flags.String("key", "", "private key file (outside repository)")
	if args[0] == "verify" {
		manifestPath := flags.String("manifest", "", "signed release manifest")
		signaturePath := flags.String("signature", "", "release signature")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		if *manifestPath == "" || *signaturePath == "" || *keyPath != "" || flags.NArg() != 0 {
			return errors.New("verify requires --manifest and --signature")
		}
		manifest, err := readBounded(*manifestPath, 64<<10)
		if err != nil {
			return err
		}
		signature, err := readBounded(*signaturePath, 1024)
		if err != nil {
			return err
		}
		proof, err := githubrelease.ParseOfficial(manifest, signature)
		if err != nil {
			return err
		}
		return json.NewEncoder(stdout).Encode(proof)
	}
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
		fmt.Fprintln(stdout, hex.EncodeToString(public))
		return nil
	}
	if args[0] == "public-key" {
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		if *keyPath == "" || flags.NArg() != 0 {
			return errors.New("public-key requires --key PATH")
		}
		private, err := readPrivateKey(*keyPath)
		if err != nil {
			return err
		}
		fmt.Fprintln(stdout, hex.EncodeToString(private.Public().(ed25519.PublicKey)))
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
	private, err := readPrivateKey(*keyPath)
	if err != nil {
		return err
	}
	public := hex.EncodeToString(private.Public().(ed25519.PublicKey))
	if githubrelease.OfficialPublicKeyHex != "" && githubrelease.OfficialPublicKeyHex != public {
		return errors.New("private key does not match the official public trust anchor")
	}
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
	after, err := f.Stat()
	if err != nil || after.Size() != info.Size() || !after.ModTime().Equal(info.ModTime()) {
		return errors.New("archive changed while reading")
	}
	m := githubrelease.OfficialManifest{Schema: 1, Repo: githubrelease.SelfRepository, RepositoryID: *repoID, ReleaseID: *releaseID, AssetID: *assetID, Tag: *tag, Sequence: *sequence, Platform: "darwin/arm64", MinimumOS: *minOS, Asset: filepath.Base(*archive), Size: n, SHA256: hex.EncodeToString(h.Sum(nil)), LauncherProtocol: 1, StateSchemaMin: 1, StateSchemaMax: 1}
	payload, err := json.Marshal(m)
	if err != nil {
		return err
	}
	signature := ed25519.Sign(private, payload)
	githubrelease.OfficialPublicKeyHex = public
	if _, err = githubrelease.ParseOfficial(payload, signature); err != nil {
		return err
	}
	first := filepath.Join(*output, "release-manifest.json")
	second := filepath.Join(*output, "release-manifest.sig")
	proofs := []struct {
		path string
		data []byte
	}{
		{first, payload},
		{second, []byte(hex.EncodeToString(signature) + "\n")},
	}
	missing := make([]bool, len(proofs))
	for i, proof := range proofs {
		info, err := os.Lstat(proof.path)
		if os.IsNotExist(err) {
			missing[i] = true
			continue
		}
		if err != nil || !info.Mode().IsRegular() || info.Size() != int64(len(proof.data)) {
			return fmt.Errorf("proof output already exists or is inaccessible: %s", proof.path)
		}
		data, err := os.ReadFile(proof.path)
		if err != nil || !bytes.Equal(data, proof.data) {
			return fmt.Errorf("proof output differs from expected bytes: %s", proof.path)
		}
	}
	for i, proof := range proofs {
		if missing[i] {
			if err = writeExclusive(proof.path, proof.data, 0644); err != nil {
				return err
			}
		}
	}
	fmt.Fprintln(stdout, "Signed", m.Tag, "SHA-256", m.SHA256)
	return nil
}

func readBounded(path string, limit int64) ([]byte, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > limit {
		return nil, errors.New("proof must be a bounded regular file")
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errors.New("proof exceeds size limit")
	}
	return data, nil
}
