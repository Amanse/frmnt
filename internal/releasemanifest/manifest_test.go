package releasemanifest

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"frmnt/internal/githubrelease"
	"frmnt/internal/manifest"
)

const sample = "# keep this comment\r\ngithub('Example/TOOL',\r\n  version: 'v1.2.3', asset: 'tool_{version}_darwin_arm64.tar.gz',\r\n  bin: { 'tool' => 'tool', 'other' => 'bin/other' }) # note\r\n"

func TestLiteralCompanionAndEdits(t *testing.T) {
	d, err := Parse([]byte(sample))
	if err != nil || len(d.Recipes) != 1 || d.Recipes[0].Repo != "example/tool" || d.Recipes[0].Version != "v1.2.3" || d.Recipes[0].Bins["other"] != "bin/other" || string(d.Source) != sample {
		t.Fatalf("%+v %v", d, err)
	}
	if _, err := manifest.Parse([]byte(sample)); err == nil {
		t.Fatal("ordinary Brewfile accepted a GitHub directive")
	}
	after, err := d.Add(d.Recipes[0])
	if err != nil || !bytes.Equal(after, d.Source) {
		t.Fatalf("idempotent add changed source: %s %v", after, err)
	}
	r := githubrelease.Recipe{Repo: "owner/other", Asset: "tool_{version}", Bins: map[string]string{"tool2": "tool"}}
	after, err = d.Add(r)
	if err != nil || !strings.HasPrefix(string(after), sample) || !bytes.HasSuffix(after, []byte("\r\n")) {
		t.Fatalf("add rewrote original: %s %v", after, err)
	}
	next, err := Parse(after)
	if err != nil || len(next.Recipes) != 2 || next.Recipes[1].Version != "latest" {
		t.Fatalf("%+v %v", next, err)
	}
	after, err = next.Remove("Example/TOOL")
	if err != nil || !strings.Contains(string(after), "# keep this comment") || !strings.Contains(string(after), "# note") {
		t.Fatalf("removal lost comments: %s %v", after, err)
	}
	next, err = Parse(after)
	if err != nil || len(next.Recipes) != 1 || next.Recipes[0].Repo != "owner/other" {
		t.Fatalf("%+v %v", next, err)
	}
}

func TestCompanionRejectsMalformedRecipes(t *testing.T) {
	for _, source := range []string{
		"brew 'jq'\n", "github 'tool'\n", "github 'owner/repo', asset: 'tool'\n",
		"github 'owner/repo', version: true, asset: 'tool', bin: { 'tool' => 'tool' }",
		"github 'owner/repo', asset: 'tool', bin: { 'tool' => false }",
		"github 'owner/repo', asset: 'tool', bin: 'tool'",
		"github 'owner/repo', asset: 'tool', bin: { 'tool' => '../tool' }",
		"github 'owner/repo', asset: 'tool', bin: { 'Tool' => 'tool', 'tool' => 'tool' }",
		"github 'owner/repo', asset: 'tool', bin: { 'tool' => 'tool' }, hook: 'x'",
		"github 'owner/repo', asset: \"#{danger}\", bin: { 'tool' => 'tool' }",
		sample + sample,
	} {
		if _, err := Parse([]byte(source)); err == nil {
			t.Errorf("accepted %q", source)
		}
	}
}

func TestCompanionPathAndGuardedWrite(t *testing.T) {
	root := t.TempDir()
	dotfiles := filepath.Join(root, "dotfiles")
	if err := os.Mkdir(dotfiles, 0700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dotfiles, "Brewfile")
	if err := os.WriteFile(target, []byte("brew 'jq'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "Brewfile")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	want, err := filepath.EvalSymlinks(target)
	if err != nil {
		t.Fatal(err)
	}
	companion, err := CompanionPath(link, "")
	if err != nil || companion != want+".frmnt" {
		t.Fatalf("%q %v", companion, err)
	}
	if err := Write(companion, nil, []byte(sample)); err != nil {
		t.Fatal(err)
	}
	if err := Write(companion, []byte("stale"), []byte(sample)); err == nil {
		t.Fatal("accepted stale manifest")
	}
	if err := os.Remove(target); err != nil {
		t.Fatal(err)
	}
	if _, err := CompanionPath(link, ""); err == nil {
		t.Fatal("accepted dangling Brewfile symlink")
	}
	if err := os.Symlink(dotfiles, filepath.Join(root, "alias")); err != nil {
		t.Fatal(err)
	}
	companion, err = CompanionPath(filepath.Join(root, "alias", "nested", "Brewfile"), "")
	if err != nil || companion != filepath.Join(filepath.Dir(want), "nested", "Brewfile.frmnt") {
		t.Fatalf("missing ancestor symlink path: %q %v", companion, err)
	}
}

func TestLockRoundTripAndGuardedWrite(t *testing.T) {
	resolved := func(repo string) githubrelease.Resolved {
		return githubrelease.Resolved{Repo: repo, RepositoryID: 1, ReleaseID: 2, AssetID: 3, Size: 4, Tag: "v1.2.3", Asset: "tool", SHA256: strings.Repeat("a", 64), RecipeFingerprint: "sha256:" + strings.Repeat("b", 64), Verification: "github-digest", Bins: map[string]string{"tool": "tool"}}
	}
	var lock Lock
	if err := lock.Set(resolved("z/tool")); err != nil {
		t.Fatal(err)
	}
	if err := lock.Set(resolved("a/tool")); err != nil {
		t.Fatal(err)
	}
	b, err := lock.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := ParseLock(b)
	if err != nil || decoded.Packages[0].Repo != "a/tool" {
		t.Fatalf("%+v %v", decoded, err)
	}
	if _, ok := decoded.Find("Z/TOOL"); !ok {
		t.Fatal("lookup lost lock record")
	}
	encoded, err := decoded.Bytes()
	if err != nil || !bytes.Equal(b, encoded) {
		t.Fatal("lock serialization changed")
	}
	path := LockPath(filepath.Join(t.TempDir(), "Brewfile.frmnt"))
	if err := WriteLock(path, nil, b); err != nil {
		t.Fatal(err)
	}
	decoded.Remove("a/tool")
	after, err := decoded.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteLock(path, []byte("stale"), after); err == nil {
		t.Fatal("stale lock write accepted")
	}
	if err := WriteLock(path, b, after); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadLock(path)
	if err != nil || len(loaded.Packages) != 1 || loaded.Packages[0].Repo != "z/tool" {
		t.Fatalf("%+v %v", loaded, err)
	}
	for _, bad := range []string{
		`{"schema":1,"schema":1,"platform":"darwin/arm64","packages":[]}`,
		`{"schema":1,"SCHEMA":1,"platform":"darwin/arm64","packages":[]}`,
		`{"schema":2,"platform":"darwin/arm64","packages":[]}`,
		`{"schema":1,"platform":"darwin/amd64","packages":[]}`,
		`{"schema":1,"platform":"darwin/arm64","packages":null}`,
		`{"schema":1,"platform":"darwin/arm64","packages":[],"extra":0}`,
		`{"schema":1,"platform":"darwin/arm64","packages":[]} {}`,
	} {
		if _, err := ParseLock([]byte(bad)); err == nil {
			t.Errorf("accepted invalid lock %s", bad)
		}
	}
}

func TestConflictingExportsAcrossRepositories(t *testing.T) {
	_, err := Parse([]byte("github 'one/tool', version: 'v1', asset: 'tool', bin: { 'tool' => 'tool' }\ngithub 'two/tool', version: 'v2', asset: 'tool', bin: { 'Tool' => 'tool' }\n"))
	if err == nil {
		t.Fatal("cross-repository command collision accepted")
	}
}
