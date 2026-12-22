package githubrelease

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

const SelfRepository = "amanse/frmnt"
const selfAssetTemplate = "frmnt_{version}_darwin_arm64.tar.gz"
const selfEvidence = "frmnt-signature"

// OfficialPublicKeyHex is the public Ed25519 trust anchor for official frmnt
// releases. The corresponding private seed is kept outside this repository.
// Fixture builds may override it through the Go linker.
var OfficialPublicKeyHex = "31ce7dab0080cba9dc8d26ffc98ea8f5db506936a9e12fcecc3ec585709142f0"

// OfficialManifest binds a signed release to its publisher, exact archive,
// compatibility range, and monotonic update sequence.
type OfficialManifest struct {
	Schema           int    `json:"schema"`
	Repo             string `json:"repo"`
	RepositoryID     int64  `json:"repository_id"`
	ReleaseID        int64  `json:"release_id"`
	AssetID          int64  `json:"asset_id"`
	Tag              string `json:"tag"`
	Sequence         uint64 `json:"sequence"`
	Platform         string `json:"platform"`
	MinimumOS        string `json:"minimum_os"`
	Asset            string `json:"asset"`
	Size             int64  `json:"size"`
	SHA256           string `json:"sha256"`
	LauncherProtocol int    `json:"launcher_protocol"`
	StateSchemaMin   int    `json:"state_schema_min"`
	StateSchemaMax   int    `json:"state_schema_max"`
}

func SelfRecipe(version string) Recipe {
	return Recipe{Repo: SelfRepository, Version: version, Asset: selfAssetTemplate, Bins: map[string]string{"frmnt": "frmnt"}}
}

func (r Recipe) IsSelf() bool   { return strings.EqualFold(r.Repo, SelfRepository) }
func (r Resolved) IsSelf() bool { return r.Repo == SelfRepository }

func isOfficialRecipe(r Recipe) bool {
	return r.Repo == SelfRepository && r.Asset == selfAssetTemplate && len(r.Bins) == 1 && r.Bins["frmnt"] == "frmnt" && r.SHA256 == "" && r.Checksums == ""
}

// ParseOfficial verifies the exact signed manifest bytes against the key
// embedded in this build. It never trusts a key supplied by a remote release.
func ParseOfficial(raw, signature []byte) (OfficialManifest, error) {
	var m OfficialManifest
	key, err := hex.DecodeString(OfficialPublicKeyHex)
	if err != nil || len(key) != ed25519.PublicKeySize {
		return m, errors.New("official frmnt signing key is not embedded in this build")
	}
	if len(raw) == 0 || len(raw) > 64<<10 {
		return m, errors.New("invalid official release manifest size")
	}
	sig := signature
	if len(sig) != ed25519.SignatureSize {
		sig, err = hex.DecodeString(strings.TrimSpace(string(signature)))
		if err != nil {
			return m, errors.New("invalid official release signature encoding")
		}
	}
	if len(sig) != ed25519.SignatureSize || !ed25519.Verify(ed25519.PublicKey(key), raw, sig) {
		return m, errors.New("official frmnt release signature verification failed")
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err = d.Decode(&m); err != nil {
		return m, fmt.Errorf("invalid official release manifest: %w", err)
	}
	var extra any
	if err = d.Decode(&extra); !errors.Is(err, io.EOF) {
		return m, errors.New("official manifest must be a single JSON object")
	}
	// The signing tool emits canonical JSON followed by one optional newline.
	// Exact canonical field encoding also excludes duplicate-key ambiguity.
	canonical, err := json.Marshal(m)
	if err != nil {
		return m, err
	}
	if !bytes.Equal(bytes.TrimSpace(raw), canonical) {
		return m, errors.New("official release manifest must use canonical JSON")
	}
	if m.Schema != 1 || m.Repo != SelfRepository || m.RepositoryID <= 0 || m.ReleaseID <= 0 || m.AssetID <= 0 || m.Sequence == 0 || m.Platform != "darwin/arm64" || m.LauncherProtocol != 1 || m.StateSchemaMin > 1 || m.StateSchemaMax < 1 || m.StateSchemaMin <= 0 || m.Size <= 0 || m.Size > MaxAssetBytes || !digestPattern.MatchString(m.SHA256) || m.MinimumOS == "" {
		return m, errors.New("incompatible or invalid official release manifest")
	}
	expected, err := SelfRecipe(m.Tag).AssetName(m.Tag)
	if err != nil || expected != m.Asset {
		return m, errors.New("official asset name does not match signed tag")
	}
	return m, nil
}

func (r Resolved) verifyOfficial() error {
	if !r.IsSelf() || len(r.Bins) != 1 || r.Bins["frmnt"] != "frmnt" || !containsEvidence(strings.Split(r.Verification, "+"), selfEvidence) {
		return errors.New("invalid official frmnt release identity")
	}
	manifest, err := ParseOfficial(r.OfficialManifest, r.OfficialSignature)
	if err != nil {
		return err
	}
	if manifest.RepositoryID != r.RepositoryID || manifest.ReleaseID != r.ReleaseID || manifest.AssetID != r.AssetID || manifest.Tag != r.Tag || manifest.Asset != r.Asset || manifest.Size != r.Size || manifest.SHA256 != r.SHA256 {
		return errors.New("official release differs from signed manifest")
	}
	return nil
}

// ResolveOfficialLocal binds an independently downloaded release bundle to the
// same identity as the published release without contacting GitHub.
func ResolveOfficialLocal(recipe Recipe, raw, signature []byte) (Resolved, error) {
	m, err := ParseOfficial(raw, signature)
	if err != nil {
		return Resolved{}, err
	}
	fingerprint, err := recipe.Fingerprint()
	if err != nil {
		return Resolved{}, err
	}
	r := Resolved{Repo: m.Repo, RepositoryID: m.RepositoryID, ReleaseID: m.ReleaseID, AssetID: m.AssetID, Tag: m.Tag, Asset: m.Asset, Size: m.Size, SHA256: m.SHA256, RecipeFingerprint: fingerprint, Verification: selfEvidence, Bins: recipe.Bins, OfficialManifest: raw, OfficialSignature: signature}
	if err = r.Matches(recipe); err != nil {
		return Resolved{}, err
	}
	return r, nil
}

func (r Resolved) SelfSequence() uint64 {
	if !r.IsSelf() {
		return 0
	}
	manifest, err := ParseOfficial(r.OfficialManifest, r.OfficialSignature)
	if err != nil {
		return 0
	}
	return manifest.Sequence
}
