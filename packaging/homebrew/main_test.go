package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"frmnt/internal/githubrelease"
)

type responseFunc func(*http.Request) (*http.Response, error)

func (f responseFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func hash(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func response(req *http.Request, body []byte) *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(body)), ContentLength: int64(len(body)), Request: req}
}

type releaseAsset struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	State  string `json:"state"`
	Digest string `json:"digest"`
}

type fixture struct {
	manifest                                                         githubrelease.OfficialManifest
	private                                                          ed25519.PrivateKey
	draft, prerelease, badSignature, noDigest, badDigest, badArchive bool
	body                                                             []byte
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	previousKey := githubrelease.OfficialPublicKeyHex
	t.Cleanup(func() { githubrelease.OfficialPublicKeyHex = previousKey })
	githubrelease.OfficialPublicKeyHex = hex.EncodeToString(public)
	body := []byte("archive bytes fixture")
	return fixture{
		manifest: githubrelease.OfficialManifest{
			Schema: 1, Repo: githubrelease.SelfRepository, RepositoryID: repositoryID,
			ReleaseID: 200, AssetID: 300, Tag: "v0.2.3", Sequence: 4,
			Platform: "darwin/arm64", MinimumOS: "14.0",
			Asset: "frmnt_0.2.3_darwin_arm64.tar.gz", Size: int64(len(body)),
			SHA256: hash(body), LauncherProtocol: 1, StateSchemaMin: 1, StateSchemaMax: 1,
		},
		private: private, body: body,
	}
}

func (f fixture) client(t *testing.T) githubrelease.Client {
	t.Helper()
	raw, err := json.Marshal(f.manifest)
	if err != nil {
		t.Fatal(err)
	}
	sig := ed25519.Sign(f.private, raw)
	if f.badSignature {
		sig[0] ^= 1
	}
	proof := []byte(hex.EncodeToString(sig) + "\n")
	assets := []releaseAsset{
		{300, "frmnt_0.2.3_darwin_arm64.tar.gz", int64(len(f.body)), "uploaded", "sha256:" + hash(f.body)},
		{301, "release-manifest.json", int64(len(raw)), "uploaded", "sha256:" + hash(raw)},
		{302, "release-manifest.sig", int64(len(proof)), "uploaded", "sha256:" + hash(proof)},
	}
	if f.noDigest {
		assets[0].Digest = ""
	}
	if f.badDigest {
		assets[0].Digest = "sha256:" + strings.Repeat("a", 64)
	}
	payload := bytes.Clone(f.body)
	if f.badArchive {
		payload[0] ^= 1
	}
	return githubrelease.Client{HTTP: &http.Client{Transport: responseFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "api.github.com" || req.URL.Scheme != "https" || req.Method != http.MethodGet || req.Header.Get("Authorization") != "" {
			return nil, errors.New("unexpected request")
		}
		const repo = "/repos/amanse/frmnt"
		var data any
		switch req.URL.Path {
		case repo:
			data = map[string]any{"id": repositoryID, "full_name": githubrelease.SelfRepository}
		case repo + "/releases/latest", repo + "/releases/tags/v0.2.3":
			data = map[string]any{"id": 200, "tag_name": "v0.2.3", "draft": f.draft, "prerelease": f.prerelease}
		case repo + "/releases/200/assets":
			data = assets
		case repo + "/releases/assets/300":
			return response(req, payload), nil
		case repo + "/releases/assets/301":
			return response(req, raw), nil
		case repo + "/releases/assets/302":
			return response(req, proof), nil
		default:
			return nil, fmt.Errorf("unexpected request %s", req.URL.Path)
		}
		encoded, err := json.Marshal(data)
		if err != nil {
			return nil, err
		}
		return response(req, encoded), nil
	})}}
}

func TestPublishedReleaseAuthenticatesExactArchive(t *testing.T) {
	cases := []struct {
		name   string
		tag    string
		change func(*fixture)
		ok     bool
	}{
		{"valid", "v0.2.3", nil, true},
		{"expected tag", "v0.2.2", nil, false},
		{"malformed tag", "v0.2.03", nil, false},
		{"draft", "v0.2.3", func(f *fixture) { f.draft = true }, false},
		{"prerelease", "v0.2.3", func(f *fixture) { f.prerelease = true }, false},
		{"wrong signed repository", "v0.2.3", func(f *fixture) { f.manifest.RepositoryID++ }, false},
		{"wrong signed release", "v0.2.3", func(f *fixture) { f.manifest.ReleaseID++ }, false},
		{"wrong signed asset", "v0.2.3", func(f *fixture) { f.manifest.AssetID++ }, false},
		{"wrong signed digest", "v0.2.3", func(f *fixture) { f.manifest.SHA256 = strings.Repeat("a", 64) }, false},
		{"bad signature", "v0.2.3", func(f *fixture) { f.badSignature = true }, false},
		{"no GitHub digest", "v0.2.3", func(f *fixture) { f.noDigest = true }, false},
		{"bad GitHub digest", "v0.2.3", func(f *fixture) { f.badDigest = true }, false},
		{"bad downloaded bytes", "v0.2.3", func(f *fixture) { f.badArchive = true }, false},
		{"minimum OS change", "v0.2.3", func(f *fixture) { f.manifest.MinimumOS = "15.0" }, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			if tc.change != nil {
				tc.change(&f)
			}
			var out bytes.Buffer
			err := run(context.Background(), []string{"--tag", tc.tag}, &out, f.client(t))
			if tc.ok {
				expected := releaseInfo{tag: f.manifest.Tag, digest: f.manifest.SHA256, sequence: f.manifest.Sequence, releaseID: f.manifest.ReleaseID, assetID: f.manifest.AssetID}
				if err != nil || !bytes.Equal(out.Bytes(), render(expected)) {
					t.Fatalf("expected exact generated formula, got %s: %v", out.String(), err)
				}
			} else if err == nil || out.Len() != 0 {
				t.Fatalf("invalid release produced output %q, error %v", out.String(), err)
			}
		})
	}
}

func TestFormulaRejectsRollbackAndReplacement(t *testing.T) {
	old := releaseInfo{tag: "v0.2.9", digest: strings.Repeat("a", 64), sequence: 9, releaseID: 10, assetID: 20}
	newer := releaseInfo{tag: "v0.2.10", digest: strings.Repeat("b", 64), sequence: 10, releaseID: 11, assetID: 21}
	if parsed, err := parseFormula(render(old)); err != nil || parsed != old {
		t.Fatalf("formula roundtrip failed: %v", err)
	}
	modified := bytes.Replace(render(old), []byte("bin.install \"frmnt\""), []byte("system \"something\""), 1)
	if _, err := parseFormula(modified); err == nil {
		t.Fatal("accepted an edited formula")
	}
	for _, tc := range []struct {
		name  string
		input releaseInfo
		ok    bool
	}{
		{"unchanged", old, true},
		{"advance", newer, true},
		{"old version", releaseInfo{"v0.2.8", newer.digest, 10, 11, 21}, false},
		{"old sequence", releaseInfo{"v0.2.10", newer.digest, 9, 11, 21}, false},
		{"replaced archive", releaseInfo{"v0.2.9", newer.digest, 9, 10, 21}, false},
		{"replaced release", releaseInfo{"v0.2.9", old.digest, 9, 11, 20}, false},
		{"reused release id", releaseInfo{"v0.2.10", newer.digest, 10, 10, 21}, false},
		{"reused asset id", releaseInfo{"v0.2.10", newer.digest, 10, 11, 20}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateUpdate(old, tc.input)
			if (err == nil) != tc.ok {
				t.Fatalf("unexpected verdict: %v", err)
			}
		})
	}
}

func TestRunChecksExistingFormulaBeforeOutput(t *testing.T) {
	f := newFixture(t)
	next := releaseInfo{tag: f.manifest.Tag, digest: f.manifest.SHA256, sequence: f.manifest.Sequence, releaseID: f.manifest.ReleaseID, assetID: f.manifest.AssetID}
	path := filepath.Join(t.TempDir(), "frmnt.rb")
	if err := os.WriteFile(path, render(next), 0600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := run(context.Background(), []string{"--tag", next.tag, "--previous", path}, &out, f.client(t)); err != nil || !bytes.Equal(out.Bytes(), render(next)) {
		t.Fatalf("idempotent update failed: %v", err)
	}
	replaced := next
	replaced.digest = strings.Repeat("a", 64)
	if err := os.WriteFile(path, render(replaced), 0600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := run(context.Background(), []string{"--tag", next.tag, "--previous", path}, &out, f.client(t)); err == nil || out.Len() != 0 {
		t.Fatal("same-tag replacement was accepted")
	}
}

func TestInitialFormulaMatchesSignedPublishedProof(t *testing.T) {
	manifest, err := os.ReadFile("testdata/v0.2.2/release-manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	signature, err := os.ReadFile("testdata/v0.2.2/release-manifest.sig")
	if err != nil {
		t.Fatal(err)
	}
	m, err := githubrelease.ParseOfficial(manifest, signature)
	if err != nil || m.RepositoryID != repositoryID || m.MinimumOS != "14.0" {
		t.Fatalf("published proof failed validation: %v", err)
	}
	formula, err := os.ReadFile("Formula/frmnt.rb")
	if err != nil {
		t.Fatal(err)
	}
	expected := render(releaseInfo{tag: m.Tag, digest: m.SHA256, sequence: m.Sequence, releaseID: m.ReleaseID, assetID: m.AssetID})
	if !bytes.Equal(formula, expected) {
		t.Fatal("initial tap candidate differs from official signed release")
	}
}

func TestEnvironmentTokenPrefersGitHubCLI(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "fallback")
	t.Setenv("GH_TOKEN", "")
	if token, err := environmentToken(context.Background(), githubrelease.SelfRepository); err != nil || token != "fallback" {
		t.Fatalf("GITHUB_TOKEN fallback = %q, %v", token, err)
	}
	t.Setenv("GH_TOKEN", "preferred")
	if token, err := environmentToken(context.Background(), githubrelease.SelfRepository); err != nil || token != "preferred" {
		t.Fatalf("GH_TOKEN preference = %q, %v", token, err)
	}
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	if token, err := environmentToken(context.Background(), githubrelease.SelfRepository); err != nil || token != "" {
		t.Fatalf("anonymous fallback = %q, %v", token, err)
	}
}

func TestPreviousFormulaRejectsLinksAndNonRegularFiles(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "frmnt.rb")
	if err := os.WriteFile(path, []byte("formula"), 0600); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(root, "linked.rb")
	if err := os.Symlink(path, alias); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(root, "fifo.rb")
	if err := syscall.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{root, alias, fifo} {
		if _, err := readFormula(name); err == nil {
			t.Fatalf("accepted non-regular or linked previous formula %s", name)
		}
	}
}
