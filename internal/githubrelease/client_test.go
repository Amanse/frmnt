package githubrelease

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func testHash(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

func response(req *http.Request, status int, body []byte) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(body)), ContentLength: int64(len(body)), Request: req}
}

func jsonResponse(req *http.Request, value any) *http.Response {
	body, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return response(req, http.StatusOK, body)
}

type releaseFixture struct {
	repository githubRepository
	release    githubRelease
	assets     []githubAsset
	payloads   map[int64][]byte
}

func newReleaseFixture() releaseFixture {
	body := []byte("official executable fixture")
	return releaseFixture{
		repository: githubRepository{ID: 101, FullName: "Example/Tool"},
		release:    githubRelease{ID: 205, Tag: "v1.2.3"},
		assets:     []githubAsset{{ID: 302, Name: "tool_1.2.3_darwin_arm64.tar.gz", Size: int64(len(body)), State: "uploaded", Digest: "sha256:" + testHash(body)}},
		payloads:   map[int64][]byte{302: body},
	}
}

func (f releaseFixture) transport(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" || req.URL.Host != "api.github.com" || req.Method != http.MethodGet {
		return nil, errors.New("unexpected fixture request destination")
	}
	switch req.URL.Path {
	case "/repos/example/tool":
		return jsonResponse(req, f.repository), nil
	case "/repos/example/tool/releases/latest", "/repos/example/tool/releases/tags/v1.2.3":
		return jsonResponse(req, f.release), nil
	case "/repos/example/tool/releases/205/assets":
		switch req.URL.Query().Get("page") {
		case "1":
			return jsonResponse(req, f.assets[:min(len(f.assets), assetsPerPage)]), nil
		case "2":
			return jsonResponse(req, f.assets[assetsPerPage:]), nil
		default:
			return nil, errors.New("unexpected page")
		}
	}
	for id, body := range f.payloads {
		if req.URL.Path == fmt.Sprintf("/repos/example/tool/releases/assets/%d", id) {
			if req.Header.Get("Accept") != "application/octet-stream" {
				return nil, errors.New("wrong asset Accept header")
			}
			return response(req, http.StatusOK, body), nil
		}
	}
	return nil, errors.New("unexpected fixture request path")
}

func testRecipe() Recipe {
	return Recipe{Repo: "Example/Tool", Version: "latest", Asset: "tool_{version}_darwin_arm64.tar.gz", Bins: map[string]string{"tool": "tool"}}
}

func (f releaseFixture) client() Client {
	return Client{HTTP: &http.Client{Transport: roundTripFunc(f.transport)}}
}

func TestResolveLatestAndDownload(t *testing.T) {
	f := newReleaseFixture()
	c := f.client()
	r, err := c.Resolve(context.Background(), testRecipe())
	if err != nil {
		t.Fatal(err)
	}
	if r.Repo != "example/tool" || r.RepositoryID != 101 || r.ReleaseID != 205 || r.AssetID != 302 || r.Tag != "v1.2.3" || r.SHA256 != testHash(f.payloads[302]) || r.Verification != "github-digest" {
		t.Fatalf("unexpected resolution: %#v", r)
	}
	var output bytes.Buffer
	if err := c.Download(context.Background(), r, &output); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(output.Bytes(), f.payloads[302]) {
		t.Fatalf("wrong payload: %q", output.Bytes())
	}
}

func TestChecksumPolicies(t *testing.T) {
	for _, tc := range []struct {
		name, digest, pin, checksums, listing string
		wantErr                               bool
	}{
		{name: "manifest pin alone", pin: "correct"},
		{name: "publisher list alone", checksums: "SHA256SUMS", listing: "correct"},
		{name: "all agree", digest: "correct", pin: "correct", checksums: "SHA256SUMS", listing: "correct"},
		{name: "conflicting pin", digest: "correct", pin: "wrong", wantErr: true},
		{name: "conflicting list", digest: "correct", checksums: "SHA256SUMS", listing: "wrong", wantErr: true},
		{name: "missing evidence", wantErr: true},
		{name: "different filename", checksums: "SHA256SUMS", listing: "different", wantErr: true},
		{name: "duplicate filename", checksums: "SHA256SUMS", listing: "duplicate", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReleaseFixture()
			recipe := testRecipe()
			recipe.Version = "v1.2.3"
			correct := testHash(f.payloads[302])
			wrong := strings.Repeat("0", 64)
			digest := func(which string) string {
				if which == "correct" {
					return correct
				}
				if which == "wrong" {
					return wrong
				}
				return ""
			}
			f.assets[0].Digest = ""
			if tc.digest != "" {
				f.assets[0].Digest = "sha256:" + digest(tc.digest)
			}
			recipe.SHA256 = digest(tc.pin)
			recipe.Checksums = tc.checksums
			if tc.checksums != "" {
				assetName := f.assets[0].Name
				listing := correct + " *" + assetName + "\n"
				switch tc.listing {
				case "wrong":
					listing = wrong + "  " + assetName + "\n"
				case "different":
					listing = correct + "  other.tar.gz\n"
				case "duplicate":
					listing += listing
				}
				body := []byte(listing)
				f.assets = append(f.assets, githubAsset{ID: 303, Name: tc.checksums, State: "uploaded", Size: int64(len(body)), Digest: "sha256:" + testHash(body)})
				f.payloads[303] = body
			}
			r, err := f.client().Resolve(context.Background(), recipe)
			if (err != nil) != tc.wantErr {
				t.Fatalf("resolve error = %v, want error %v", err, tc.wantErr)
			}
			if err == nil && r.SHA256 != correct {
				t.Fatalf("wrong digest %q", r.SHA256)
			}
		})
	}
}

func TestReleaseAndAssetIdentityFailures(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*releaseFixture)
	}{
		{"different repository", func(f *releaseFixture) { f.repository.FullName = "Another/Tool" }},
		{"draft", func(f *releaseFixture) { f.release.Draft = true }},
		{"latest prerelease", func(f *releaseFixture) { f.release.Prerelease = true }},
		{"missing asset", func(f *releaseFixture) { f.assets[0].Name = "other.tar.gz" }},
		{"duplicate asset", func(f *releaseFixture) {
			duplicate := f.assets[0]
			duplicate.ID++
			f.assets = append(f.assets, duplicate)
		}},
		{"unuploaded asset", func(f *releaseFixture) { f.assets[0].State = "open" }},
		{"oversized asset", func(f *releaseFixture) { f.assets[0].Size = assetLimit + 1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReleaseFixture()
			tc.mutate(&f)
			if _, err := f.client().Resolve(context.Background(), testRecipe()); err == nil {
				t.Fatal("unsafe release resolved successfully")
			}
		})
	}
}

func TestResolvePaginatedAssetListing(t *testing.T) {
	f := newReleaseFixture()
	wanted := f.assets[0]
	f.assets = nil
	for i := 0; i < assetsPerPage; i++ {
		f.assets = append(f.assets, githubAsset{ID: int64(1000 + i), Name: fmt.Sprintf("other-%d", i)})
	}
	f.assets = append(f.assets, wanted)
	r, err := f.client().Resolve(context.Background(), testRecipe())
	if err != nil || r.AssetID != wanted.ID {
		t.Fatalf("asset on following page: %v %#v", err, r)
	}
}

func TestDownloadDetectsChangedRepositoryAndPayload(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*releaseFixture)
	}{
		{"repository ID changed", func(f *releaseFixture) { f.repository.ID++ }},
		{"release ID changed", func(f *releaseFixture) { f.release.ID++ }},
		{"release tag changed", func(f *releaseFixture) { f.release.Tag = "v1.2.4" }},
		{"asset renamed", func(f *releaseFixture) { f.assets[0].Name = "different.tar.gz" }},
		{"asset ID changed", func(f *releaseFixture) { f.assets[0].ID++ }},
		{"asset digest changed", func(f *releaseFixture) { f.assets[0].Digest = "sha256:" + strings.Repeat("0", 64) }},
		{"same length altered content", func(f *releaseFixture) { f.payloads[302] = bytes.Repeat([]byte{'x'}, len(f.payloads[302])) }},
		{"truncated", func(f *releaseFixture) { f.payloads[302] = f.payloads[302][:1] }},
		{"oversized", func(f *releaseFixture) { f.payloads[302] = append(f.payloads[302], 'x') }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReleaseFixture()
			r, err := f.client().Resolve(context.Background(), testRecipe())
			if err != nil {
				t.Fatal(err)
			}
			tc.mutate(&f)
			if err := f.client().Download(context.Background(), r, io.Discard); err == nil {
				t.Fatal("changed asset accepted")
			}
		})
	}
}

func TestPrivateAssetRedirectStripsCredentials(t *testing.T) {
	f := newReleaseFixture()
	r, err := f.client().Resolve(context.Background(), testRecipe())
	if err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{"release-assets.githubusercontent.com", "example.net", "objects.githubusercontent.com.evil.example", "objects.githubusercontent.com:8443"} {
		t.Run(host, func(t *testing.T) {
			deliveryRequests := 0
			c := Client{
				Token: func(_ context.Context, repo string) (string, error) {
					if repo != "example/tool" {
						t.Fatalf("unexpected credential repo %q", repo)
					}
					return "secret-token", nil
				},
				HTTP: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					if req.URL.Host == "api.github.com" {
						if req.Header.Get("Authorization") != "Bearer secret-token" {
							t.Fatal("private API request omitted credentials")
						}
						if req.URL.Path == "/repos/example/tool/releases/assets/302" {
							redirect := response(req, http.StatusFound, nil)
							redirect.Header.Set("Location", "https://"+host+"/asset?secret=signed-query")
							return redirect, nil
						}
						return f.transport(req)
					}
					deliveryRequests++
					if req.Header.Get("Authorization") != "" || req.Header.Get("Referer") != "" || req.Header.Get("Cookie") != "" {
						t.Fatal("API credentials or referer sent to asset host")
					}
					return response(req, http.StatusOK, f.payloads[302]), nil
				})},
			}
			err := c.Download(context.Background(), r, io.Discard)
			if host == "release-assets.githubusercontent.com" {
				if err != nil || deliveryRequests != 1 {
					t.Fatalf("valid redirect failed: %v, requests=%d", err, deliveryRequests)
				}
			} else {
				if err == nil || deliveryRequests != 0 || strings.Contains(err.Error(), "signed-query") || strings.Contains(err.Error(), "secret-token") {
					t.Fatalf("invalid redirect accepted or leaked: %v, requests=%d", err, deliveryRequests)
				}
			}
		})
	}
}

func TestMetadataRedirectAndErrorsAreSafe(t *testing.T) {
	for _, status := range []int{http.StatusFound, http.StatusNotFound, http.StatusTooManyRequests} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			requests := 0
			c := Client{HTTP: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				requests++
				res := response(req, status, []byte("secret server response"))
				res.Header.Set("Location", "https://api.github.com/repos/other/tool?secret=redirect")
				return res, nil
			})}}
			_, err := c.Resolve(context.Background(), testRecipe())
			if err == nil || requests != 1 || strings.Contains(err.Error(), "secret") {
				t.Fatalf("unexpected error or redirect: %v, requests=%d", err, requests)
			}
		})
	}
}
