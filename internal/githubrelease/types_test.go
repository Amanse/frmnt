package githubrelease

import (
	"strings"
	"testing"
)

func TestRecipeIdentityAndAssetResolution(t *testing.T) {
	r := Recipe{Repo: "Example/Tool", Asset: "tool_{version}_{os}_{arch}.tar.gz", Bins: map[string]string{"tool": "tool"}}
	n, err := r.Normalized()
	if err != nil {
		t.Fatal(err)
	}
	if n.Repo != "example/tool" || n.Version != "latest" {
		t.Fatalf("%+v", n)
	}
	a, err := n.AssetName("v1.2.3")
	if err != nil || a != "tool_1.2.3_darwin_arm64.tar.gz" {
		t.Fatalf("%q %v", a, err)
	}
	f1, err := r.Fingerprint()
	if err != nil {
		t.Fatal(err)
	}
	f2, err := n.Fingerprint()
	if err != nil || f1 != f2 {
		t.Fatalf("fingerprints %q %q %v", f1, f2, err)
	}
}

func TestRecipeRejectsUnsafeInputs(t *testing.T) {
	base := Recipe{Repo: "example/tool", Version: "v1", Asset: "tool", Bins: map[string]string{"tool": "tool"}}
	cases := []Recipe{
		{Repo: "../tool", Version: "v1", Asset: "tool", Bins: base.Bins},
		{Repo: base.Repo, Version: "v1", Asset: "../tool", Bins: base.Bins},
		{Repo: base.Repo, Version: "v1", Asset: "{unknown}", Bins: base.Bins},
		{Repo: base.Repo, Version: "v1", Asset: "tool", Bins: map[string]string{"tool": "../../tool"}},
		{Repo: base.Repo, Version: "v1", Asset: "tool", Bins: map[string]string{"tool": "tool", "Tool": "other"}},
		{Repo: base.Repo, Version: "latest", Asset: "tool", Bins: base.Bins, SHA256: strings.Repeat("a", 64)},
		{Repo: base.Repo, Version: "v1", Asset: "tool", Bins: map[string]string{"frmnt": "tool"}},
		{Repo: "Amanse/frmnt", Version: "v1", Asset: "tool", Bins: base.Bins},
	}
	for _, r := range cases {
		if err := r.Validate(); err == nil {
			t.Errorf("accepted %+v", r)
		}
	}
}

func TestResolvedMustMatchRecipe(t *testing.T) {
	r := Recipe{Repo: "example/tool", Version: "v1", Asset: "tool", SHA256: strings.Repeat("a", 64), Bins: map[string]string{"tool": "tool"}}
	fingerprint, err := r.Fingerprint()
	if err != nil {
		t.Fatal(err)
	}
	resolved := Resolved{Repo: r.Repo, Tag: r.Version, Asset: r.Asset, SHA256: r.SHA256, RepositoryID: 1, ReleaseID: 2, AssetID: 3, Size: 1, RecipeFingerprint: fingerprint, Verification: "manifest-sha256", Bins: r.Bins}
	if err = resolved.Matches(r); err != nil {
		t.Fatal(err)
	}
	resolved.SHA256 = strings.Repeat("b", 64)
	if err = resolved.Matches(r); err == nil {
		t.Fatal("mismatched digest accepted")
	}
	resolved.SHA256 = r.SHA256
	resolved.Verification = "github-digest"
	if err = resolved.Matches(r); err == nil {
		t.Fatal("weaker verification evidence accepted")
	}
}
