package githubrelease

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

const MaxAssetBytes int64 = 512 << 20

// Recipe describes a literal GitHub release declaration. It contains no credentials.
type Recipe struct {
	Repo      string            `json:"repo"`
	Version   string            `json:"version"`
	Asset     string            `json:"asset"`
	Bins      map[string]string `json:"bins"`
	SHA256    string            `json:"sha256,omitempty"`
	Checksums string            `json:"checksums,omitempty"`
}

// Resolved records an approved immutable release asset identity and its exports.
type Resolved struct {
	Repo              string            `json:"repo"`
	RepositoryID      int64             `json:"repository_id"`
	Tag               string            `json:"tag"`
	ReleaseID         int64             `json:"release_id"`
	AssetID           int64             `json:"asset_id"`
	Asset             string            `json:"asset"`
	Size              int64             `json:"size"`
	SHA256            string            `json:"sha256"`
	RecipeFingerprint string            `json:"recipe_fingerprint"`
	Verification      string            `json:"verification"`
	Bins              map[string]string `json:"bins"`
	OfficialManifest  []byte            `json:"official_manifest,omitempty"`
	OfficialSignature []byte            `json:"official_signature,omitempty"`
}

var (
	repoOwner     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}$`)
	repoName      = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,100}$`)
	tagName       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.+-]{0,127}$`)
	filename      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.+-]{0,239}$`)
	commandName   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.+-]{0,127}$`)
	digestPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)
)

func CanonicalRepo(repo string) (string, error) {
	parts := strings.Split(repo, "/")
	if len(parts) != 2 || !repoOwner.MatchString(parts[0]) || strings.HasSuffix(parts[0], "-") || !repoName.MatchString(parts[1]) || parts[1] == "." || parts[1] == ".." {
		return "", fmt.Errorf("invalid GitHub repository %q; use owner/repo", repo)
	}
	return strings.ToLower(repo), nil
}

func validateBins(bins map[string]string) error {
	if len(bins) == 0 || len(bins) > 32 {
		return errors.New("one to 32 binary exports required")
	}
	seen := make(map[string]bool, len(bins))
	for name, member := range bins {
		folded := strings.ToLower(name)
		if !commandName.MatchString(name) || folded == "brew" || folded == "malt" || folded == "frmnt-launcher" || seen[folded] {
			return fmt.Errorf("invalid, reserved or duplicate export %q", name)
		}
		seen[folded] = true
		if member == "" || len(member) > 1024 || !utf8.ValidString(member) || strings.ContainsFunc(member, unicode.IsControl) || path.IsAbs(member) || path.Clean(member) != member || strings.ContainsAny(member, "\\:") {
			return fmt.Errorf("invalid archive member %q", member)
		}
		for _, part := range strings.Split(member, "/") {
			if part == "." || part == ".." || part == "" {
				return fmt.Errorf("invalid archive member %q", member)
			}
		}
	}
	return nil
}

func (r Recipe) Normalized() (Recipe, error) {
	repo, err := CanonicalRepo(r.Repo)
	if err != nil {
		return Recipe{}, err
	}
	r.Repo = repo
	if r.Version == "" {
		r.Version = "latest"
	}
	if r.Version != "latest" && !tagName.MatchString(r.Version) {
		return Recipe{}, fmt.Errorf("invalid release tag %q", r.Version)
	}
	if r.SHA256 != "" && (!digestPattern.MatchString(r.SHA256) || r.Version == "latest") {
		return Recipe{}, errors.New("sha256 requires a lowercase hexadecimal digest and an exact version")
	}
	if r.Checksums != "" && !filename.MatchString(r.Checksums) {
		return Recipe{}, errors.New("invalid checksums asset name")
	}
	if err = validateBins(r.Bins); err != nil {
		return Recipe{}, err
	}
	if (r.IsSelf() || hasSelfExport(r.Bins)) && !isOfficialRecipe(r) {
		return Recipe{}, errors.New("frmnt is reserved for its official signed self-management recipe")
	}
	tag := r.Version
	if tag == "latest" {
		tag = "v0.0.0"
	}
	if _, err = r.AssetName(tag); err != nil {
		return Recipe{}, err
	}
	if _, err = r.ResolvedBins(tag); err != nil {
		return Recipe{}, err
	}
	return r, nil
}

func hasSelfExport(bins map[string]string) bool {
	for name := range bins {
		if strings.EqualFold(name, "frmnt") {
			return true
		}
	}
	return false
}

func (r Recipe) Validate() error { _, err := r.Normalized(); return err }

func (r Recipe) AssetName(tag string) (string, error) {
	if !tagName.MatchString(tag) {
		return "", fmt.Errorf("unsupported release tag %q", tag)
	}
	name := strings.NewReplacer("{tag}", tag, "{version}", strings.TrimPrefix(tag, "v"), "{os}", "darwin", "{arch}", "arm64").Replace(r.Asset)
	if !filename.MatchString(name) {
		return "", fmt.Errorf("invalid or unsupported asset template %q", r.Asset)
	}
	return name, nil
}

// ResolvedBins expands only the supported literal platform/version tokens.
// This is useful for raw assets or archives whose top-level directory tracks
// the release version. Actual resolved paths are validated again.
func (r Recipe) ResolvedBins(tag string) (map[string]string, error) {
	asset, err := r.AssetName(tag)
	if err != nil {
		return nil, err
	}
	replacer := strings.NewReplacer("{tag}", tag, "{version}", strings.TrimPrefix(tag, "v"), "{os}", "darwin", "{arch}", "arm64", "{asset}", asset)
	bins := make(map[string]string, len(r.Bins))
	for name, member := range r.Bins {
		member = replacer.Replace(member)
		if strings.ContainsAny(member, "{}") {
			return nil, fmt.Errorf("unsupported export path template %q", member)
		}
		bins[name] = member
	}
	if err = validateBins(bins); err != nil {
		return nil, err
	}
	return bins, nil
}

func (r Recipe) Fingerprint() (string, error) {
	r, err := r.Normalized()
	if err != nil {
		return "", err
	}
	b, err := json.Marshal(r)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

func (r Resolved) Validate() error {
	repo, err := CanonicalRepo(r.Repo)
	if err != nil || repo != r.Repo {
		return errors.New("invalid canonical release repository")
	}
	if r.RepositoryID <= 0 || r.ReleaseID <= 0 || r.AssetID <= 0 || r.Size <= 0 || r.Size > MaxAssetBytes || !tagName.MatchString(r.Tag) || !filename.MatchString(r.Asset) || !digestPattern.MatchString(r.SHA256) || !strings.HasPrefix(r.RecipeFingerprint, "sha256:") || !digestPattern.MatchString(strings.TrimPrefix(r.RecipeFingerprint, "sha256:")) || r.Verification == "" {
		return errors.New("invalid resolved release asset identity")
	}
	seen := map[string]bool{}
	for _, evidence := range strings.Split(r.Verification, "+") {
		if seen[evidence] || (evidence != "github-digest" && evidence != "manifest-sha256" && evidence != "publisher-checksums" && evidence != selfEvidence) {
			return errors.New("unsupported or duplicate verification evidence")
		}
		seen[evidence] = true
	}
	if r.IsSelf() {
		if err := r.verifyOfficial(); err != nil {
			return err
		}
	} else if hasSelfExport(r.Bins) || len(r.OfficialManifest) != 0 || len(r.OfficialSignature) != 0 || seen[selfEvidence] {
		return errors.New("frmnt is reserved for the signed self-management workflow")
	}
	return validateBins(r.Bins)
}

// Matches checks the semantic lock binding as well as its fingerprint. A
// matching fingerprint alone does not establish that the lock contents agree.
func (r Resolved) Matches(recipe Recipe) error {
	if err := r.Validate(); err != nil {
		return err
	}
	q, err := recipe.Normalized()
	if err != nil {
		return err
	}
	fingerprint, err := q.Fingerprint()
	if err != nil {
		return err
	}
	asset, err := q.AssetName(r.Tag)
	if err != nil {
		return err
	}
	bins, err := q.ResolvedBins(r.Tag)
	if err != nil {
		return err
	}
	if q.Repo != r.Repo || (q.Version != "latest" && q.Version != r.Tag) || asset != r.Asset || fingerprint != r.RecipeFingerprint || !maps.Equal(bins, r.Bins) || (q.SHA256 != "" && q.SHA256 != r.SHA256) {
		return errors.New("locked release does not match its recipe")
	}
	evidence := strings.Split(r.Verification, "+")
	if (q.SHA256 != "") != containsEvidence(evidence, "manifest-sha256") || (q.Checksums != "") != containsEvidence(evidence, "publisher-checksums") {
		return errors.New("locked release lacks the recipe's required verification evidence")
	}
	return nil
}

func containsEvidence(evidence []string, required string) bool {
	for _, value := range evidence {
		if value == required {
			return true
		}
	}
	return false
}
