package githubrelease

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	apiOrigin       = "https://api.github.com"
	metadataLimit   = 8 << 20
	checksumLimit   = 2 << 20
	assetLimit      = MaxAssetBytes
	assetsPerPage   = 100
	maxAssetPages   = 20
	metadataTimeout = 30 * time.Second
	assetTimeout    = 15 * time.Minute
)

// Client resolves GitHub release metadata and streams verified assets. An
// optional Token provider is called for the normalized repository slug; the
// caller is responsible for selecting credentials appropriate to that source.
// Credentials are attached only to requests to api.github.com.
type Client struct {
	HTTP  *http.Client
	Token func(context.Context, string) (string, error)
}

type githubRepository struct {
	ID       int64  `json:"id"`
	FullName string `json:"full_name"`
}

type githubRelease struct {
	ID         int64  `json:"id"`
	Tag        string `json:"tag_name"`
	Draft      bool   `json:"draft"`
	Prerelease bool   `json:"prerelease"`
}

type githubAsset struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	State  string `json:"state"`
	Digest string `json:"digest"`
}

func repoEndpoint(repo string) (string, error) {
	canonical, err := CanonicalRepo(repo)
	if err != nil {
		return "", err
	}
	return "/repos/" + canonical, nil
}

func parseSHA256(value string) (string, error) {
	if len(value) != sha256.Size*2 {
		return "", errors.New("invalid SHA-256 length")
	}
	if _, err := hex.DecodeString(value); err != nil {
		return "", errors.New("invalid SHA-256 encoding")
	}
	return strings.ToLower(value), nil
}

func githubDigest(value string) (string, error) {
	if value == "" {
		return "", nil
	}
	const prefix = "sha256:"
	if !strings.HasPrefix(value, prefix) {
		return "", errors.New("unsupported GitHub asset digest")
	}
	return parseSHA256(strings.TrimPrefix(value, prefix))
}

// Request destinations are fixed API endpoints or HTTPS GitHub asset delivery
// hosts. Do not follow metadata redirects, which may conceal repo transfers.
func validDeliveryURL(u *url.URL) bool {
	if u.Scheme != "https" || u.User != nil || u.Port() != "" || u.Opaque != "" {
		return false
	}
	switch strings.ToLower(u.Hostname()) {
	case "release-assets.githubusercontent.com", "objects.githubusercontent.com", "github-releases.githubusercontent.com":
		return true
	default:
		return false
	}
}

func (c Client) open(ctx context.Context, repo, endpoint string, binary bool) (*http.Response, error) {
	accept := "application/vnd.github+json"
	timeout := metadataTimeout
	if binary {
		accept = "application/octet-stream"
		timeout = assetTimeout
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiOrigin+endpoint, nil)
	if err != nil || req.URL.Scheme != "https" || req.URL.Host != "api.github.com" || req.URL.User != nil {
		return nil, errors.New("invalid GitHub API request")
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("User-Agent", "frmnt")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if c.Token != nil {
		token, err := c.Token(ctx, strings.ToLower(repo))
		if err != nil {
			return nil, errors.New("GitHub credential provider failed")
		}
		if token != "" {
			if strings.ContainsAny(token, "\r\n\t ") {
				return nil, errors.New("invalid GitHub credential")
			}
			req.Header.Set("Authorization", "Bearer "+token)
		}
	}
	client := http.Client{}
	if c.HTTP != nil {
		client = *c.HTTP
	}
	if client.Timeout <= 0 || client.Timeout > timeout {
		client.Timeout = timeout
	}
	client.Jar = nil
	client.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		if !binary || len(via) >= 5 || !validDeliveryURL(next.URL) {
			return errors.New("GitHub redirect refused")
		}
		// The signed redirect URL already conveys authorization for this
		// asset. Never forward API credentials, cookies, or referers to it.
		next.Header.Del("Authorization")
		next.Header.Del("Proxy-Authorization")
		next.Header.Del("Cookie")
		next.Header.Del("Referer")
		return nil
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// Transport errors may include a signed CDN URL or other credentials.
		return nil, errors.New("GitHub request failed or redirect was refused")
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		switch resp.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
			return nil, fmt.Errorf("GitHub source unavailable or not authorized (HTTP %d)", resp.StatusCode)
		case http.StatusTooManyRequests:
			return nil, errors.New("GitHub API rate limit reached (HTTP 429)")
		default:
			return nil, fmt.Errorf("GitHub request failed (HTTP %d)", resp.StatusCode)
		}
	}
	if encoding := resp.Header.Get("Content-Encoding"); encoding != "" && !strings.EqualFold(encoding, "identity") {
		resp.Body.Close()
		return nil, errors.New("unexpected GitHub response content encoding")
	}
	return resp, nil
}

func (c Client) metadata(ctx context.Context, repo, endpoint string, result any) error {
	resp, err := c.open(ctx, repo, endpoint, false)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.ContentLength > metadataLimit {
		return errors.New("GitHub metadata exceeds size limit")
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, metadataLimit+1))
	if err != nil {
		return errors.New("cannot read GitHub metadata")
	}
	if len(data) > metadataLimit {
		return errors.New("GitHub metadata exceeds size limit")
	}
	if err := json.Unmarshal(data, result); err != nil {
		return errors.New("invalid GitHub metadata response")
	}
	return nil
}

func (c Client) releaseAssets(ctx context.Context, repo, endpoint string, releaseID int64) ([]githubAsset, error) {
	var assets []githubAsset
	seen := make(map[int64]bool)
	for page := 1; page <= maxAssetPages; page++ {
		var batch []githubAsset
		path := fmt.Sprintf("%s/releases/%d/assets?per_page=%d&page=%d", endpoint, releaseID, assetsPerPage, page)
		if err := c.metadata(ctx, repo, path, &batch); err != nil {
			return nil, err
		}
		if batch == nil || len(batch) > assetsPerPage {
			return nil, errors.New("invalid GitHub release asset listing")
		}
		for _, asset := range batch {
			if asset.ID <= 0 || seen[asset.ID] {
				return nil, errors.New("invalid or duplicate GitHub release asset ID")
			}
			seen[asset.ID] = true
			assets = append(assets, asset)
		}
		if len(batch) < assetsPerPage {
			return assets, nil
		}
	}
	return nil, errors.New("GitHub release exceeded asset page limit")
}

func exactAsset(assets []githubAsset, name string) (githubAsset, error) {
	var match githubAsset
	for _, asset := range assets {
		if asset.Name != name {
			continue
		}
		if match.ID != 0 {
			return githubAsset{}, fmt.Errorf("ambiguous GitHub release asset %q", name)
		}
		match = asset
	}
	if match.ID == 0 || match.State != "uploaded" || match.Size <= 0 || match.Size > assetLimit {
		return githubAsset{}, fmt.Errorf("GitHub release asset %q is missing, unavailable, empty, or oversized", name)
	}
	return match, nil
}

// Resolve selects exactly one uploaded asset, binds the recipe to repository,
// release, and asset identity, and establishes its expected SHA-256 digest.
func (c Client) Resolve(ctx context.Context, recipe Recipe) (Resolved, error) {
	recipe, err := recipe.Normalized()
	if err != nil {
		return Resolved{}, err
	}
	repo := recipe.Repo
	endpoint, err := repoEndpoint(repo)
	if err != nil {
		return Resolved{}, err
	}
	var repository githubRepository
	if err := c.metadata(ctx, repo, endpoint, &repository); err != nil {
		return Resolved{}, err
	}
	if repository.ID <= 0 || !strings.EqualFold(repository.FullName, repo) {
		return Resolved{}, errors.New("GitHub repository identity mismatch")
	}
	version := recipe.Version
	releaseEndpoint := endpoint + "/releases/latest"
	if version != "latest" {
		releaseEndpoint = endpoint + "/releases/tags/" + url.PathEscape(version)
	}
	var release githubRelease
	if err := c.metadata(ctx, repo, releaseEndpoint, &release); err != nil {
		return Resolved{}, err
	}
	if release.ID <= 0 || release.Tag == "" || release.Draft ||
		(version == "latest" && release.Prerelease) || (version != "latest" && release.Tag != version) {
		return Resolved{}, errors.New("GitHub release does not match the requested published version")
	}
	name, err := recipe.AssetName(release.Tag)
	if err != nil {
		return Resolved{}, err
	}
	assets, err := c.releaseAssets(ctx, repo, endpoint, release.ID)
	if err != nil {
		return Resolved{}, err
	}
	asset, err := exactAsset(assets, name)
	if err != nil {
		return Resolved{}, err
	}
	var digest string
	var evidence []string
	merge := func(value, source string) error {
		if value == "" {
			return nil
		}
		if digest != "" && value != digest {
			return errors.New("GitHub asset checksum evidence disagrees")
		}
		digest = value
		evidence = append(evidence, source)
		return nil
	}
	if recipe.SHA256 != "" {
		pin, err := parseSHA256(recipe.SHA256)
		if err != nil {
			return Resolved{}, err
		}
		if err := merge(pin, "manifest-sha256"); err != nil {
			return Resolved{}, err
		}
	}
	assetDigest, err := githubDigest(asset.Digest)
	if err != nil {
		return Resolved{}, err
	}
	if err := merge(assetDigest, "github-digest"); err != nil {
		return Resolved{}, err
	}
	var officialManifest, officialSignature []byte
	if recipe.IsSelf() {
		var err error
		if officialManifest, err = c.readOfficialAsset(ctx, repo, endpoint, assets, "release-manifest.json", 64<<10); err != nil {
			return Resolved{}, err
		}
		if officialSignature, err = c.readOfficialAsset(ctx, repo, endpoint, assets, "release-manifest.sig", 1024); err != nil {
			return Resolved{}, err
		}
		signed, err := ParseOfficial(officialManifest, officialSignature)
		if err != nil {
			return Resolved{}, err
		}
		if signed.RepositoryID != repository.ID || signed.ReleaseID != release.ID || signed.AssetID != asset.ID || signed.Tag != release.Tag || signed.Asset != asset.Name || signed.Size != asset.Size {
			return Resolved{}, errors.New("official release metadata differs from signed manifest")
		}
		if err := merge(signed.SHA256, selfEvidence); err != nil {
			return Resolved{}, err
		}
	}
	if recipe.Checksums != "" {
		checksumAsset, err := exactAsset(assets, recipe.Checksums)
		if err != nil {
			return Resolved{}, err
		}
		if checksumAsset.Size > checksumLimit || checksumAsset.ID == asset.ID {
			return Resolved{}, errors.New("GitHub checksum asset is invalid or oversized")
		}
		checksumDigest, err := githubDigest(checksumAsset.Digest)
		if err != nil {
			return Resolved{}, err
		}
		var checksum bytes.Buffer
		if err := c.stream(ctx, repo, endpoint, checksumAsset.ID, checksumAsset.Size, checksumDigest, &checksum); err != nil {
			return Resolved{}, err
		}
		listed, err := checksumFor(checksum.Bytes(), name)
		if err != nil {
			return Resolved{}, err
		}
		if err := merge(listed, "publisher-checksums"); err != nil {
			return Resolved{}, err
		}
	}
	if digest == "" {
		return Resolved{}, errors.New("GitHub release asset has no SHA-256 evidence")
	}
	fingerprint, err := recipe.Fingerprint()
	if err != nil {
		return Resolved{}, err
	}
	bins, err := recipe.ResolvedBins(release.Tag)
	if err != nil {
		return Resolved{}, err
	}
	resolved := Resolved{
		Repo: repo, RepositoryID: repository.ID,
		Tag: release.Tag, ReleaseID: release.ID,
		Asset: asset.Name, AssetID: asset.ID, Size: asset.Size,
		SHA256: digest, RecipeFingerprint: fingerprint,
		Verification: strings.Join(evidence, "+"), Bins: bins,
		OfficialManifest: officialManifest, OfficialSignature: officialSignature,
	}
	if err := resolved.Matches(recipe); err != nil {
		return Resolved{}, err
	}
	return resolved, nil
}

func (c Client) readOfficialAsset(ctx context.Context, repo, endpoint string, assets []githubAsset, name string, limit int64) ([]byte, error) {
	asset, err := exactAsset(assets, name)
	if err != nil || asset.Size > limit {
		return nil, fmt.Errorf("official release proof %q unavailable or oversized", name)
	}
	digest, err := githubDigest(asset.Digest)
	if err != nil {
		return nil, err
	}
	var output bytes.Buffer
	if err = c.stream(ctx, repo, endpoint, asset.ID, asset.Size, digest, &output); err != nil {
		return nil, err
	}
	return output.Bytes(), nil
}

// checksumFor accepts GNU-compatible SHA256SUMS entries with exactly the
// selected filename, optionally prefixed by '*' for binary mode. Duplicate
// matching lines are ambiguous, even if they list the same digest.
func checksumFor(data []byte, name string) (string, error) {
	var match string
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		line := strings.TrimSuffix(scanner.Text(), "\r")
		if len(line) <= sha256.Size*2 || (line[sha256.Size*2] != ' ' && line[sha256.Size*2] != '\t') {
			continue
		}
		filename := strings.TrimPrefix(strings.TrimLeft(line[sha256.Size*2:], " \t"), "*")
		if filename != name {
			continue
		}
		if match != "" {
			return "", errors.New("duplicate matching checksum entries")
		}
		digest, err := parseSHA256(line[:sha256.Size*2])
		if err != nil {
			return "", err
		}
		match = digest
	}
	if scanner.Err() != nil {
		return "", errors.New("invalid or oversized checksum entry")
	}
	if match == "" {
		return "", errors.New("checksum list does not contain the exact asset filename")
	}
	return match, nil
}

// Download writes the exact expected asset while verifying size and SHA-256.
// The caller must discard staging bytes if this method returns an error.
func (c Client) Download(ctx context.Context, r Resolved, out io.Writer) error {
	endpoint, err := repoEndpoint(r.Repo)
	if err != nil {
		return err
	}
	if err := r.Validate(); err != nil {
		return err
	}
	if r.Size > assetLimit || out == nil {
		return errors.New("invalid locked GitHub asset")
	}
	digest, err := parseSHA256(r.SHA256)
	if err != nil {
		return err
	}
	// Recheck the numeric repository identity before fetching a locked asset.
	// A repository with the old slug may otherwise belong to a different owner.
	var repository githubRepository
	if err := c.metadata(ctx, r.Repo, endpoint, &repository); err != nil {
		return err
	}
	if repository.ID != r.RepositoryID || !strings.EqualFold(repository.FullName, r.Repo) {
		return errors.New("locked GitHub repository identity changed")
	}
	var release githubRelease
	if err := c.metadata(ctx, r.Repo, endpoint+"/releases/tags/"+url.PathEscape(r.Tag), &release); err != nil {
		return err
	}
	if release.ID != r.ReleaseID || release.Tag != r.Tag || release.Draft {
		return errors.New("locked GitHub release identity changed")
	}
	assets, err := c.releaseAssets(ctx, r.Repo, endpoint, release.ID)
	if err != nil {
		return err
	}
	asset, err := exactAsset(assets, r.Asset)
	if err != nil || asset.ID != r.AssetID || asset.Size != r.Size {
		return errors.New("locked GitHub asset identity changed")
	}
	remoteDigest, err := githubDigest(asset.Digest)
	if err != nil || (remoteDigest != "" && remoteDigest != digest) {
		return errors.New("locked GitHub asset digest changed")
	}
	if remoteDigest == "" && containsEvidence(strings.Split(r.Verification, "+"), "github-digest") {
		return errors.New("locked GitHub asset digest is no longer available")
	}
	return c.stream(ctx, r.Repo, endpoint, r.AssetID, r.Size, digest, out)
}

func (c Client) stream(ctx context.Context, repo, endpoint string, assetID, size int64, expected string, out io.Writer) error {
	if assetID <= 0 || size <= 0 || size > assetLimit {
		return errors.New("invalid GitHub asset size or ID")
	}
	resp, err := c.open(ctx, repo, fmt.Sprintf("%s/releases/assets/%d", endpoint, assetID), true)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.ContentLength >= 0 && resp.ContentLength != size {
		return errors.New("GitHub asset length differs from expected size")
	}
	h := sha256.New()
	written, err := io.Copy(io.MultiWriter(out, h), io.LimitReader(resp.Body, size))
	if err != nil {
		return errors.New("GitHub asset transfer failed")
	}
	if written != size {
		return errors.New("GitHub asset was truncated")
	}
	var extra [1]byte
	if _, err := io.ReadFull(resp.Body, extra[:]); !errors.Is(err, io.EOF) {
		return errors.New("GitHub asset exceeded expected size or transfer failed")
	}
	actual := hex.EncodeToString(h.Sum(nil))
	if expected != "" && actual != expected {
		return errors.New("GitHub asset SHA-256 mismatch")
	}
	return nil
}

// AssetCandidate is read-only metadata for a guided explicit recipe choice.
type AssetCandidate struct {
	Name string `json:"name"`
	Tag  string `json:"tag"`
	Size int64  `json:"size"`
}

// Candidates returns bounded uploaded assets for exactly one published release.
// Selecting a candidate still requires full Resolve/Download verification.
func (c Client) Candidates(ctx context.Context, repository, version string) ([]AssetCandidate, error) {
	repo, err := CanonicalRepo(repository)
	if err != nil {
		return nil, err
	}
	if repo == SelfRepository {
		return nil, errors.New("use frmnt self install for the signed official package")
	}
	if version == "" {
		version = "latest"
	}
	if version != "latest" && !tagName.MatchString(version) {
		return nil, errors.New("invalid release tag")
	}
	endpoint, err := repoEndpoint(repo)
	if err != nil {
		return nil, err
	}
	var identity githubRepository
	if err = c.metadata(ctx, repo, endpoint, &identity); err != nil {
		return nil, err
	}
	if identity.ID <= 0 || !strings.EqualFold(identity.FullName, repo) {
		return nil, errors.New("GitHub repository identity mismatch")
	}
	releaseEndpoint := endpoint + "/releases/latest"
	if version != "latest" {
		releaseEndpoint = endpoint + "/releases/tags/" + url.PathEscape(version)
	}
	var release githubRelease
	if err = c.metadata(ctx, repo, releaseEndpoint, &release); err != nil {
		return nil, err
	}
	if release.ID <= 0 || release.Draft || !tagName.MatchString(release.Tag) || (version == "latest" && release.Prerelease) || (version != "latest" && release.Tag != version) {
		return nil, errors.New("GitHub release does not match the requested published version")
	}
	assets, err := c.releaseAssets(ctx, repo, endpoint, release.ID)
	if err != nil {
		return nil, err
	}
	candidates := []AssetCandidate{}
	seen := map[string]bool{}
	for _, asset := range assets {
		if asset.State != "uploaded" || asset.Size <= 0 || asset.Size > MaxAssetBytes || !filename.MatchString(asset.Name) {
			continue
		}
		lower := strings.ToLower(asset.Name)
		if strings.HasSuffix(lower, ".sig") || strings.HasSuffix(lower, ".txt") || strings.HasSuffix(lower, ".json") || strings.HasSuffix(lower, ".sha256") || strings.Contains(lower, "sha256sum") || strings.HasSuffix(lower, ".dmg") || strings.HasSuffix(lower, ".pkg") {
			continue
		}
		if seen[asset.Name] {
			return nil, errors.New("ambiguous release asset name")
		}
		seen[asset.Name] = true
		candidates = append(candidates, AssetCandidate{Name: asset.Name, Tag: release.Tag, Size: asset.Size})
	}
	if len(candidates) == 0 {
		return nil, errors.New("no supported uploaded release assets")
	}
	return candidates, nil
}
