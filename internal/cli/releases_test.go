package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"frmnt/internal/githubrelease"
	"frmnt/internal/model"
	"frmnt/internal/releasemanifest"
)

type releaseRoundTrip func(*http.Request) (*http.Response, error)

func (fn releaseRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

type cliReleaseFixture struct {
	payload []byte
	version int
	calls   int
}

func (f *cliReleaseFixture) transport(req *http.Request) (*http.Response, error) {
	f.calls++
	if req.URL.Host != "api.github.com" {
		return nil, fmt.Errorf("unexpected host")
	}
	n := f.version
	if n == 0 {
		n = 1
	}
	tag := fmt.Sprintf("v%d", n)
	asset := fmt.Sprintf("fixture-%d", n)
	releaseID := int64(n + 10)
	assetID := int64(n + 20)
	digest := sha256.Sum256(f.payload)
	var data []byte
	var value any
	switch req.URL.Path {
	case "/repos/example/tool":
		value = map[string]any{"id": 1, "full_name": "example/tool"}
	case "/repos/example/tool/releases/latest", "/repos/example/tool/releases/tags/" + tag:
		value = map[string]any{"id": releaseID, "tag_name": tag}
	case fmt.Sprintf("/repos/example/tool/releases/%d/assets", releaseID):
		value = []any{map[string]any{"id": assetID, "name": asset, "size": len(f.payload), "state": "uploaded", "digest": "sha256:" + hex.EncodeToString(digest[:])}}
	case fmt.Sprintf("/repos/example/tool/releases/assets/%d", assetID):
		data = f.payload
	default:
		return nil, fmt.Errorf("unexpected fixture request %s", req.URL.Path)
	}
	if data == nil {
		data, _ = json.Marshal(value)
	}
	return &http.Response{StatusCode: 200, Header: make(http.Header), ContentLength: int64(len(data)), Body: io.NopCloser(bytes.NewReader(data)), Request: req}, nil
}
func newCLIReleaseFixture(t *testing.T) (*cliReleaseFixture, *http.Client) {
	t.Helper()
	if runtime.GOOS != "darwin" || runtime.GOARCH != "arm64" {
		t.Skip("native fixture requires Apple Silicon")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	payload, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	f := &cliReleaseFixture{payload: payload, version: 1}
	return f, &http.Client{Transport: releaseRoundTrip(f.transport)}
}

func TestGitHubReleaseCLIInstallUpgradeUninstall(t *testing.T) {
	f := newStoreFixture(t, nil, false)
	remote, client := newCLIReleaseFixture(t)
	var out, errOut bytes.Buffer
	// No native runner is supplied: release-only workflows do not need it.
	app := App{In: strings.NewReader(""), Out: &out, Err: &errOut, ReleaseHTTP: client}
	run := func(args ...string) {
		t.Helper()
		out.Reset()
		errOut.Reset()
		if code := app.Run(context.Background(), append([]string{"--config", f.configPath}, args...)); code != 0 {
			t.Fatalf("%v code=%d stdout=%s stderr=%s", args, code, out.String(), errOut.String())
		}
	}
	run("install", "--github", "example/tool", "--asset", "fixture-{version}", "--bin", "fixture-command=fixture-1", "--dry-run", "--json")
	if _, err := os.Lstat(f.cfg.Paths.Releases); !os.IsNotExist(err) {
		t.Fatalf("dry run provisioned store: %v", err)
	}
	// A raw asset's member name changes each version. Use the exact first tag
	// initially, then a fixed archive-member recipe in a separate test below.
	run("install", "--github", "example/tool", "--asset", "fixture-{version}", "--bin", "fixture-command=fixture-1", "--tag", "v1", "--yes")
	companion := f.cfg.Paths.Brewfile + ".frmnt"
	doc, err := releasemanifest.Load(companion)
	if err != nil || len(doc.Recipes) != 1 {
		t.Fatalf("%+v %v", doc, err)
	}
	link := filepath.Join(f.cfg.Paths.Releases, "global", "bin", "fixture-command")
	if _, err = os.Readlink(link); err != nil {
		t.Fatal(err)
	}
	beforeCalls := remote.calls
	remote.version = 2
	run("--backend", "malt", "status", "--github", "--json")
	if remote.calls != beforeCalls {
		t.Fatal("status contacted remote")
	}
	run("upgrade", "--github", "example/tool", "--json")
	if remote.calls != beforeCalls {
		t.Fatal("pinned upgrade contacted remote")
	}
	lock, err := releasemanifest.LoadLock(releasemanifest.LockPath(companion))
	if err != nil || lock.Packages[0].Tag != "v1" {
		t.Fatalf("%+v %v", lock, err)
	}
	run("uninstall", "--github", "example/tool", "--yes", "--json")
	if _, err = os.Lstat(link); !os.IsNotExist(err) {
		t.Fatalf("export remained: %v", err)
	}
	doc, err = releasemanifest.Load(companion)
	if err != nil || len(doc.Recipes) != 0 {
		t.Fatalf("recipe not removed %+v %v", doc, err)
	}
	digest := sha256.Sum256(remote.payload)
	archive := filepath.Join(f.cfg.Paths.Releases, "archives", "sha256", hex.EncodeToString(digest[:]))
	run("gc", "--github", "--cache", "--dry-run", "--json")
	if _, err = os.Stat(archive); err != nil {
		t.Fatalf("preview removed archive: %v", err)
	}
	run("gc", "--github", "--cache", "--yes", "--json")
	if _, err = os.Lstat(archive); !os.IsNotExist(err) {
		t.Fatalf("unreferenced archive remained: %v", err)
	}
}

func TestRunningNativeSelfCanonicalCaseAlias(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	prefix := filepath.Join(root, "NativePrefix")
	exe := filepath.Join(prefix, "Cellar", "frmnt", "1.0", "bin", "frmnt")
	if err = os.MkdirAll(filepath.Dir(exe), 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(exe, []byte("fixture"), 0700); err != nil {
		t.Fatal(err)
	}
	alternate := filepath.Join(root, "nativeprefix")
	if _, err = os.Stat(alternate); os.IsNotExist(err) {
		t.Skip("case-sensitive filesystem")
	} else if err != nil {
		t.Fatal(err)
	}
	id := model.ID{Kind: model.Formula, Name: "frmnt"}
	owner, uncertain := nativeSelfOwner(model.Snapshot{Prefix: alternate, Packages: []model.Package{{ID: id, Versions: []string{"1.0"}}}}, exe)
	if uncertain || owner == nil || *owner != id {
		t.Fatalf("owner=%v uncertain=%v", owner, uncertain)
	}
}

func TestReleaseCommandFlagsCannotSilentlyChangePin(t *testing.T) {
	o, err := parse([]string{"upgrade", "--github", "example/tool", "--tag", "v1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = releaseRecipe(o, "example/tool"); err == nil {
		t.Fatal("partial recipe accepted")
	}
	if _, err = githubrelease.SelfRecipe("latest").Normalized(); err != nil {
		t.Fatal(err)
	}
}

func TestFloatingGitHubReleaseUpgradeAndProjectScope(t *testing.T) {
	f := newStoreFixture(t, nil, false)
	remote, client := newCLIReleaseFixture(t)
	var out, errOut bytes.Buffer
	app := App{Runner: f.runner, In: strings.NewReader(""), Out: &out, Err: &errOut, ReleaseHTTP: client}
	run := func(args ...string) {
		t.Helper()
		out.Reset()
		errOut.Reset()
		if code := app.Run(context.Background(), append([]string{"--config", f.configPath}, args...)); code != 0 {
			t.Fatalf("%v code=%d stdout=%s stderr=%s", args, code, out.String(), errOut.String())
		}
	}
	run("install", "--github", "example/tool", "--asset", "fixture-{version}", "--bin", "fixture-command={asset}", "--yes")
	remote.version = 2
	calls := remote.calls
	run("apply", "--github", "--json")
	if remote.calls != calls {
		t.Fatal("locked apply contacted remote")
	}
	run("upgrade", "--github", "example/tool", "--yes", "--json")
	companion := f.cfg.Paths.Brewfile + ".frmnt"
	lock, err := releasemanifest.LoadLock(releasemanifest.LockPath(companion))
	if err != nil || lock.Packages[0].Tag != "v2" || lock.Packages[0].Bins["fixture-command"] != "fixture-2" {
		t.Fatalf("%+v %v", lock, err)
	}
	project := filepath.Join(f.root, "project")
	if err = os.Mkdir(project, 0700); err != nil {
		t.Fatal(err)
	}
	brewfile := filepath.Join(project, "Brewfile")
	if err = os.WriteFile(brewfile, []byte{}, 0600); err != nil {
		t.Fatal(err)
	}
	run("project", "add", project)
	run("--project", "--file", project, "install", "--github", "example/tool", "--asset", "fixture-{version}", "--bin", "fixture-command={asset}", "--tag", "v2", "--yes")
	if _, err = os.Stat(brewfile + ".frmnt"); err != nil {
		t.Fatal(err)
	}
	run("run", "--file", project, "--yes", "--", "/bin/echo", "release-project-ok")
	if !strings.Contains(out.String(), "release-project-ok") {
		t.Fatalf("release-only project did not run: %s", out.String())
	}
	run("--github", "gc", "--projects", "--yes", "--json")
	if _, err = os.Readlink(filepath.Join(f.cfg.Paths.Releases, "global", "bin", "fixture-command")); err != nil {
		t.Fatalf("project gc affected global release: %v", err)
	}
	if _, err = os.Stat(brewfile + ".frmnt"); err != nil {
		t.Fatalf("project gc removed declarative companion: %v", err)
	}
}
