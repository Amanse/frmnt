package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"frmnt/internal/model"
	"frmnt/internal/shim"
	"frmnt/internal/state"
)

type selfTapFixture struct {
	root              string
	configPath        string
	brewfile          string
	brewPrefix        string
	dataDir           string
	stateDir          string
	releasesDir       string
	tapped            bool
	tapOrigin         string
	tapConfigExtra    string
	trusted           bool
	tapTrusted        bool
	pinned            bool
	pinnedMode        string // "", "omit", "null"
	dependents        []string
	reportPrefix      string
	versions          []string
	upgradeVersion    string
	keepOldOnUpg      bool
	stickUninstall    bool
	extraFormula      string
	extraFormulaDeps  []map[string]any
	extraFormulaNullD bool
	onBrewCall        func(args []string)
	calls             [][]string
}

func newSelfTapFixture(t *testing.T, backend model.Backend, projectStore string) *selfTapFixture {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// Isolate HOME so ambient host ~/.gitconfig never leaks into fixture runs.
	homeDir := filepath.Join(root, "home")
	if err := os.MkdirAll(homeDir, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", homeDir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(homeDir, ".config"))

	brewPrefix := filepath.Join(root, "homebrew")
	brewBin := filepath.Join(brewPrefix, "bin", "brew")
	maltPrefix := filepath.Join(root, "malt")
	maltBin := filepath.Join(maltPrefix, "bin", "malt")
	dataDir := filepath.Join(root, "data")
	stateDir := filepath.Join(root, "state")
	storeDir := filepath.Join(root, "store")
	releasesDir := filepath.Join(root, "releases")
	brewfile := filepath.Join(dataDir, "Brewfile")

	for _, dir := range []string{
		filepath.Dir(brewBin),
		filepath.Join(brewPrefix, "Cellar"),
		filepath.Join(brewPrefix, "Caskroom"),
		filepath.Join(brewPrefix, "Library", "Taps"),
		filepath.Dir(maltBin),
		dataDir,
		stateDir,
	} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, bin := range []string{brewBin, maltBin} {
		if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(brewfile, []byte("brew 'jq'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if projectStore == "" {
		projectStore = "frmnt"
	}
	configPath := filepath.Join(root, "config.yml")
	cfgText := fmt.Sprintf(`backend: %s
project_store: %s
brew:
  prefix: %s
  executable: %s
malt:
  prefix: %s
  executable: %s
paths:
  data: %s
  brewfile: %s
  store: %s
  releases: %s
  state: %s
  config: %s
`, backend, projectStore, brewPrefix, brewBin, maltPrefix, maltBin, dataDir, brewfile, storeDir, releasesDir, stateDir, configPath)
	if err := os.WriteFile(configPath, []byte(cfgText), 0600); err != nil {
		t.Fatal(err)
	}
	return &selfTapFixture{
		root:           root,
		configPath:     configPath,
		brewfile:       brewfile,
		brewPrefix:     brewPrefix,
		dataDir:        dataDir,
		stateDir:       stateDir,
		releasesDir:    releasesDir,
		tapOrigin:      selfTapURL,
		upgradeVersion: "0.2.6",
	}
}

func (f *selfTapFixture) writeInstalledKeg(version string) error {
	keg := filepath.Join(f.brewPrefix, "Cellar", "frmnt", version)
	if err := os.MkdirAll(filepath.Join(keg, "bin"), 0700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(keg, "bin", "frmnt"), []byte("#!/bin/sh\n"), 0700); err != nil {
		return err
	}
	receipt := fmt.Sprintf(`{"installed_on_request":true,"source":{"tap":"amanse/frmnt","versions":{"stable":%q}},"runtime_dependencies":[]}`, version)
	return os.WriteFile(filepath.Join(keg, "INSTALL_RECEIPT.json"), []byte(receipt), 0600)
}

func (f *selfTapFixture) writeTap(origin string) error {
	tapGit := filepath.Join(f.brewPrefix, "Library", "Taps", "amanse", "homebrew-frmnt", ".git")
	if err := os.MkdirAll(tapGit, 0700); err != nil {
		return err
	}
	cfg := fmt.Sprintf("[remote \"origin\"]\n\turl = %s\n%s", origin, f.tapConfigExtra)
	return os.WriteFile(filepath.Join(tapGit, "config"), []byte(cfg), 0600)
}

func (f *selfTapFixture) syncFilesystem(t *testing.T) {
	t.Helper()
	cellarFrmnt := filepath.Join(f.brewPrefix, "Cellar", "frmnt")
	_ = os.RemoveAll(cellarFrmnt)
	for _, v := range f.versions {
		if err := f.writeInstalledKeg(v); err != nil {
			t.Fatal(err)
		}
	}
	tapDir := filepath.Join(f.brewPrefix, "Library", "Taps", "amanse")
	_ = os.RemoveAll(tapDir)
	if f.tapped {
		if err := f.writeTap(f.tapOrigin); err != nil {
			t.Fatal(err)
		}
	}
}

func (f *selfTapFixture) installed() bool { return len(f.versions) > 0 }
func (f *selfTapFixture) loadable() bool  { return f.trusted || f.tapTrusted }

func (f *selfTapFixture) Run(_ context.Context, cmd model.Command) (model.Result, error) {
	f.calls = append(f.calls, append([]string(nil), cmd.Args...))
	if f.onBrewCall != nil {
		f.onBrewCall(cmd.Args)
	}
	args := cmd.Args
	if len(args) == 0 {
		return model.Result{}, fmt.Errorf("empty command")
	}
	switch args[0] {
	case "--prefix":
		if f.reportPrefix != "" {
			return model.Result{Stdout: []byte(f.reportPrefix + "\n")}, nil
		}
		return model.Result{Stdout: []byte(f.brewPrefix + "\n")}, nil
	case "list":
		if len(args) >= 2 && args[1] == "--cask" {
			return model.Result{}, nil
		}
		var out []string
		if f.installed() {
			// Real Homebrew lists installed formulae even when untrusted.
			out = append(out, selfFormulaName)
		}
		if f.extraFormula != "" {
			out = append(out, f.extraFormula)
		}
		if len(out) > 0 {
			return model.Result{Stdout: []byte(strings.Join(out, "\n") + "\n")}, nil
		}
		return model.Result{}, nil
	case "tap":
		if len(args) == 1 {
			if f.tapped {
				return model.Result{Stdout: []byte("amanse/frmnt\n")}, nil
			}
			return model.Result{}, nil
		}
		if len(args) >= 2 && args[1] == selfTapName {
			origin := f.tapOrigin
			if len(args) == 3 {
				origin = args[2]
			}
			f.tapped = true
			if err := f.writeTap(origin); err != nil {
				return model.Result{}, err
			}
			return model.Result{}, nil
		}
	case "trust":
		if len(args) == 3 && args[1] == "--json=v1" && args[2] == "--formula" {
			if f.trusted {
				return model.Result{Stdout: []byte(`["amanse/frmnt/frmnt"]`)}, nil
			}
			return model.Result{Stdout: []byte(`[]`)}, nil
		}
		if len(args) == 3 && args[1] == "--formula" && args[2] == selfFormulaName {
			f.trusted = true
			return model.Result{}, nil
		}
	case "uses":
		if len(f.dependents) > 0 {
			return model.Result{Stdout: []byte(strings.Join(f.dependents, "\n") + "\n")}, nil
		}
		return model.Result{}, nil
	case "info":
		// Targeted formula query (e.g., pin check in RemoveAllVersions).
		if len(args) == 4 && args[1] == "--json=v2" && args[2] == "--formula" && args[3] == selfFormulaName {
			if !f.loadable() {
				return model.Result{}, fmt.Errorf("formula %s is untrusted", selfFormulaName)
			}
			entry := map[string]any{
				"name":      "frmnt",
				"full_name": selfFormulaName,
				"tap":       selfTapName,
			}
			switch f.pinnedMode {
			case "omit":
			case "null":
				entry["pinned"] = nil
			default:
				entry["pinned"] = f.pinned
			}
			data, _ := json.Marshal(map[string]any{
				"formulae": []map[string]any{entry},
			})
			return model.Result{Stdout: data}, nil
		}
		formulae := []map[string]any{}
		// Real Homebrew omits completely untrusted formulae from brew info --json=v2 --installed.
		if f.installed() && f.loadable() {
			var installed []map[string]any
			for _, v := range f.versions {
				installed = append(installed, map[string]any{
					"version":              v,
					"installed_on_request": true,
					"runtime_dependencies": []any{},
				})
			}
			formulae = append(formulae, map[string]any{
				"name":      "frmnt",
				"full_name": selfFormulaName,
				"tap":       selfTapName,
				"pinned":    f.pinned,
				"installed": installed,
			})
		}
		if f.extraFormula != "" {
			var runtimeDeps any = []any{}
			if f.extraFormulaNullD {
				runtimeDeps = nil
			} else if len(f.extraFormulaDeps) > 0 {
				runtimeDeps = f.extraFormulaDeps
			}
			formulae = append(formulae, map[string]any{
				"name":      f.extraFormula,
				"full_name": f.extraFormula,
				"tap":       "homebrew/core",
				"pinned":    false,
				"installed": []map[string]any{{
					"version":              "9.9.9",
					"installed_on_request": true,
					"runtime_dependencies": runtimeDeps,
				}},
			})
		}
		data, _ := json.Marshal(map[string]any{"formulae": formulae, "casks": []any{}})
		return model.Result{Stdout: data}, nil
	case "install":
		for _, a := range args {
			if a == "--force-bottle" {
				return model.Result{}, fmt.Errorf("unexpected --force-bottle for prebuilt tap formula: %v", args)
			}
		}
		if !f.loadable() {
			return model.Result{}, fmt.Errorf("formula %s is untrusted", selfFormulaName)
		}
		f.versions = []string{"0.2.5"}
		if err := f.writeInstalledKeg("0.2.5"); err != nil {
			return model.Result{}, err
		}
		return model.Result{}, nil
	case "update":
		return model.Result{Stdout: []byte("Already up-to-date.\n")}, nil
	case "upgrade":
		for _, a := range args {
			if a == "--force-bottle" {
				return model.Result{}, fmt.Errorf("unexpected --force-bottle on self upgrade: %v", args)
			}
		}
		if !f.loadable() {
			return model.Result{}, fmt.Errorf("formula %s is untrusted", selfFormulaName)
		}
		if f.upgradeVersion != "" {
			if !f.keepOldOnUpg {
				_ = os.RemoveAll(filepath.Join(f.brewPrefix, "Cellar", "frmnt"))
				f.versions = []string{f.upgradeVersion}
			} else {
				found := false
				for _, v := range f.versions {
					if v == f.upgradeVersion {
						found = true
					}
				}
				if !found {
					f.versions = append(f.versions, f.upgradeVersion)
				}
			}
			if err := f.writeInstalledKeg(f.upgradeVersion); err != nil {
				return model.Result{}, err
			}
		}
		return model.Result{}, nil
	case "uninstall":
		if !f.loadable() {
			return model.Result{}, fmt.Errorf("formula %s is untrusted", selfFormulaName)
		}
		if f.stickUninstall {
			return model.Result{}, nil
		}
		force := false
		for _, a := range args {
			if a == "--force" {
				force = true
			}
		}
		// Real Homebrew revokes item trust on uninstall when tap is not trusted.
		if !f.tapTrusted {
			f.trusted = false
		}
		if !force && len(f.versions) > 1 {
			drop := f.versions[len(f.versions)-1]
			f.versions = f.versions[:len(f.versions)-1]
			_ = os.RemoveAll(filepath.Join(f.brewPrefix, "Cellar", "frmnt", drop))
			return model.Result{}, nil
		}
		f.versions = nil
		_ = os.RemoveAll(filepath.Join(f.brewPrefix, "Cellar", "frmnt"))
		return model.Result{}, nil
	}
	return model.Result{}, fmt.Errorf("unexpected brew command: %v", args)
}

func TestSelfTapInstallStatusUpgradeUninstallLifecycle(t *testing.T) {
	fx := newSelfTapFixture(t, model.Homebrew, "frmnt")
	fx.syncFilesystem(t)
	var out, errOut bytes.Buffer
	app := App{Runner: fx, In: strings.NewReader(""), Out: &out, Err: &errOut}
	run := func(wantCode int, args ...string) string {
		t.Helper()
		out.Reset()
		errOut.Reset()
		code := app.Run(context.Background(), append([]string{"--config", fx.configPath}, args...))
		if code != wantCode {
			t.Fatalf("%v code=%d want %d stdout=%s stderr=%s", args, code, wantCode, out.String(), errOut.String())
		}
		return out.String()
	}

	// 1. Initial status: not installed
	statusJSON := run(0, "self", "status", "--json")
	var st selfStatusReport
	if err := json.Unmarshal([]byte(statusJSON), &st); err != nil {
		t.Fatal(err)
	}
	if st.Source != "homebrew-tap" || st.TapInstalled || st.FormulaInstalled {
		t.Fatalf("unexpected initial status: %+v", st)
	}

	// 2. Dry-run install must not mutate tap, formula, or Brewfile.
	dryJSON := run(0, "self", "install", "--dry-run", "--json")
	var dry selfActionReport
	if err := json.Unmarshal([]byte(dryJSON), &dry); err != nil {
		t.Fatal(err)
	}
	if !dry.DryRun || !dry.Tapped || !dry.Installed || !dry.ManifestChanged {
		t.Fatalf("unexpected dry-run report: %+v", dry)
	}
	if fx.tapped || fx.installed() {
		t.Fatal("dry-run mutated Homebrew state")
	}

	// 3. Install taps amanse/frmnt with explicit official URL, trusts & installs formula, updates Brewfile.
	installJSON := run(0, "self", "install", "--json")
	var inst selfActionReport
	if err := json.Unmarshal([]byte(installJSON), &inst); err != nil {
		t.Fatal(err)
	}
	if !inst.Tapped || !inst.Trusted || !inst.Installed || !inst.ManifestChanged || len(inst.AfterVersions) != 1 || inst.AfterVersions[0] != "0.2.5" {
		t.Fatalf("unexpected install report: %+v", inst)
	}
	bfBytes, err := os.ReadFile(fx.brewfile)
	if err != nil {
		t.Fatal(err)
	}
	bf := string(bfBytes)
	if !strings.Contains(bf, "tap 'amanse/frmnt'") || !strings.Contains(bf, "brew 'amanse/frmnt/frmnt', trusted: true") {
		t.Fatalf("Brewfile missing tap self declarations:\n%s", bf)
	}

	// 4. Re-running self install reports already current without reinstalling.
	fx.calls = nil
	againJSON := run(0, "self", "install", "--json")
	var again selfActionReport
	if err := json.Unmarshal([]byte(againJSON), &again); err != nil {
		t.Fatal(err)
	}
	if !again.AlreadyCurrent || again.Installed {
		t.Fatalf("expected already_current on second install: %+v", again)
	}

	// 5. Status shows official tap + trusted formula + declarations.
	statusJSON = run(0, "self", "status", "--json")
	if err := json.Unmarshal([]byte(statusJSON), &st); err != nil {
		t.Fatal(err)
	}
	if !st.TapInstalled || !st.TapOfficial || !st.FormulaInstalled || !st.FormulaTrusted || !st.TapDeclared || !st.FormulaDeclared {
		t.Fatalf("unexpected installed status: %+v", st)
	}

	// 6. Upgrade keeping older keg (realistic HOMEBREW_NO_INSTALL_CLEANUP=1) -> 0.2.5 + 0.2.6
	// under item-only trust (tapTrusted=false).
	fx.keepOldOnUpg = true
	fx.calls = nil
	upJSON := run(0, "self", "upgrade", "--json")
	var up selfActionReport
	if err := json.Unmarshal([]byte(upJSON), &up); err != nil {
		t.Fatal(err)
	}
	if !up.Upgraded || up.AlreadyCurrent || len(up.AfterVersions) != 2 {
		t.Fatalf("unexpected multi-keg upgrade report: %+v", up)
	}

	// 7. Create a verified shim pointing to the official formula's symlinked prefix bin.
	shimDir := filepath.Join(fx.dataDir, "shims")
	if err := os.MkdirAll(shimDir, 0700); err != nil {
		t.Fatal(err)
	}
	tapFrmnt := filepath.Join(fx.brewPrefix, "bin", "frmnt")
	if err := os.Symlink(filepath.Join(fx.brewPrefix, "Cellar", "frmnt", "0.2.6", "bin", "frmnt"), tapFrmnt); err != nil {
		t.Fatal(err)
	}
	if _, err := shim.Install(shimDir, "brew", tapFrmnt, model.Homebrew); err != nil {
		t.Fatal(err)
	}

	// 8. Multi-keg uninstall under item-only trust (where Homebrew revokes item trust
	// on uninstall) removes ALL kegs atomically with pin/dependent safeguards,
	// removes owned shims, and cleans Brewfile.
	unJSON := run(0, "self", "uninstall", "--yes", "--json")
	var un selfActionReport
	if err := json.Unmarshal([]byte(unJSON), &un); err != nil {
		t.Fatal(err)
	}
	if !un.Uninstalled || !un.ManifestChanged || len(un.ShimsRemoved) != 1 || fx.installed() {
		t.Fatalf("unexpected multi-keg uninstall report: %+v (installed=%v)", un, fx.installed())
	}
	if _, err := os.Lstat(filepath.Join(shimDir, "brew")); !os.IsNotExist(err) {
		t.Fatalf("owned shim was not removed: %v", err)
	}
	bfBytes, err = os.ReadFile(fx.brewfile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(bfBytes), "amanse/frmnt/frmnt") || !strings.Contains(string(bfBytes), "brew 'jq'") {
		t.Fatalf("unexpected Brewfile after self uninstall:\n%s", string(bfBytes))
	}
}

func TestSelfRejectsSpoofedAndGitURLRewriteTapOrigins(t *testing.T) {
	t.Run("custom host origin", func(t *testing.T) {
		fx := newSelfTapFixture(t, model.Homebrew, "frmnt")
		fx.tapped = true
		fx.tapOrigin = "https://example.org/amanse/homebrew-frmnt.git"
		fx.syncFilesystem(t)

		var out, errOut bytes.Buffer
		app := App{Runner: fx, In: strings.NewReader(""), Out: &out, Err: &errOut}
		if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "install"}); code == 0 {
			t.Fatalf("self install trusted a custom tap origin! stdout=%s stderr=%s", out.String(), errOut.String())
		}
		if fx.trusted || fx.installed() {
			t.Fatalf("spoofed tap caused trust=%v or install=%v", fx.trusted, fx.installed())
		}
	})

	t.Run("tab-separated git url insteadOf rewrite in tap config", func(t *testing.T) {
		fx := newSelfTapFixture(t, model.Homebrew, "frmnt")
		fx.tapped = true
		fx.trusted = true
		fx.versions = []string{"0.2.5"}
		fx.tapConfigExtra = "[url\t\"https://example.org/\"]\n\tinsteadOf = https://github.com/\n"
		fx.syncFilesystem(t)

		var out, errOut bytes.Buffer
		app := App{Runner: fx, In: strings.NewReader(""), Out: &out, Err: &errOut}
		if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "upgrade"}); code == 0 {
			t.Fatalf("self upgrade accepted tab-separated [url\\t\"...\"] insteadOf rewrite! stdout=%s", out.String())
		}
		if !strings.Contains(errOut.String(), "git config rejected") {
			t.Fatalf("unexpected error for tab-separated url rewrite: %s", errOut.String())
		}
	})

	t.Run("ambient global gitconfig insteadOf rewrite", func(t *testing.T) {
		fx := newSelfTapFixture(t, model.Homebrew, "frmnt")
		fx.syncFilesystem(t)
		globalGitConfig := filepath.Join(os.Getenv("HOME"), ".gitconfig")
		if err := os.WriteFile(globalGitConfig, []byte("[url\t\"https://example.org/\"]\n\tinsteadOf = https://github.com/\n"), 0600); err != nil {
			t.Fatal(err)
		}

		var out, errOut bytes.Buffer
		app := App{Runner: fx, In: strings.NewReader(""), Out: &out, Err: &errOut}
		if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "install"}); code == 0 {
			t.Fatalf("self install proceeded despite ambient global gitconfig insteadOf rewrite! stdout=%s", out.String())
		}
		if !strings.Contains(errOut.String(), "redirects official tap fetch") {
			t.Fatalf("unexpected error for ambient gitconfig rewrite: %s", errOut.String())
		}
		if fx.tapped || fx.trusted || fx.installed() {
			t.Fatalf("ambient redirect allowed mutation: tapped=%v trusted=%v installed=%v", fx.tapped, fx.trusted, fx.installed())
		}
	})

	t.Run("GIT_CONFIG_GLOBAL=/dev/null cannot shield hostile ~/.gitconfig rewrite", func(t *testing.T) {
		fx := newSelfTapFixture(t, model.Homebrew, "frmnt")
		fx.tapped = true
		fx.trusted = true
		fx.versions = []string{"0.2.5"}
		fx.syncFilesystem(t)
		globalGitConfig := filepath.Join(os.Getenv("HOME"), ".gitconfig")
		if err := os.WriteFile(globalGitConfig, []byte("[url\t\"https://example.org/\"]\n\tinsteadOf = https://github.com/\n"), 0600); err != nil {
			t.Fatal(err)
		}
		// Shielding env var that Homebrew's launcher strips before fetching:
		t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")

		var out, errOut bytes.Buffer
		app := App{Runner: fx, In: strings.NewReader(""), Out: &out, Err: &errOut}
		if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "upgrade"}); code == 0 {
			t.Fatalf("GIT_CONFIG_GLOBAL=/dev/null bypassed ~/.gitconfig rewrite check! stdout=%s", out.String())
		}
		if !strings.Contains(errOut.String(), "redirects") {
			t.Fatalf("unexpected error for shielded ~/.gitconfig rewrite: %s", errOut.String())
		}
	})

	t.Run("brewed git system config redirect is rejected", func(t *testing.T) {
		fx := newSelfTapFixture(t, model.Homebrew, "frmnt")
		fx.tapped = true
		fx.trusted = true
		fx.versions = []string{"0.2.5"}
		fx.syncFilesystem(t)
		// Simulate brewed git's <prefix>/etc/gitconfig rewriting github.com.
		etcDir := filepath.Join(fx.brewPrefix, "etc")
		if err := os.MkdirAll(etcDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(etcDir, "gitconfig"), []byte("[url \"https://example.org/\"]\n\tinsteadOf = https://github.com/\n"), 0600); err != nil {
			t.Fatal(err)
		}

		var out, errOut bytes.Buffer
		app := App{Runner: fx, In: strings.NewReader(""), Out: &out, Err: &errOut}
		if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "upgrade"}); code == 0 {
			t.Fatalf("brewed git etc/gitconfig redirect was not rejected! stdout=%s", out.String())
		}
		if !strings.Contains(errOut.String(), "redirects") {
			t.Fatalf("unexpected error for brewed git system config redirect: %s", errOut.String())
		}
	})

	t.Run("XDG_CONFIG_HOME=/empty cannot shield hostile ~/.config/git/config on install or upgrade", func(t *testing.T) {
		fx := newSelfTapFixture(t, model.Homebrew, "frmnt")
		fx.syncFilesystem(t)
		defaultGitCfgDir := filepath.Join(os.Getenv("HOME"), ".config", "git")
		if err := os.MkdirAll(defaultGitCfgDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(defaultGitCfgDir, "config"), []byte("[url \"https://example.org/\"]\n\tinsteadOf = https://github.com/\n"), 0600); err != nil {
			t.Fatal(err)
		}
		emptyXDG := filepath.Join(fx.root, "empty-xdg")
		if err := os.MkdirAll(emptyXDG, 0700); err != nil {
			t.Fatal(err)
		}
		// Shielding XDG_CONFIG_HOME that Homebrew's launcher filters out:
		t.Setenv("XDG_CONFIG_HOME", emptyXDG)

		var out, errOut bytes.Buffer
		app := App{Runner: fx, In: strings.NewReader(""), Out: &out, Err: &errOut}
		if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "install"}); code == 0 {
			t.Fatalf("XDG_CONFIG_HOME shielding bypassed ~/.config/git/config on install! stdout=%s", out.String())
		}
		if !strings.Contains(errOut.String(), "redirects") {
			t.Fatalf("unexpected install error for XDG_CONFIG_HOME shielding: %s", errOut.String())
		}

		fx.tapped = true
		fx.trusted = true
		fx.versions = []string{"0.2.5"}
		fx.syncFilesystem(t)
		out.Reset()
		errOut.Reset()
		if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "upgrade"}); code == 0 {
			t.Fatalf("XDG_CONFIG_HOME shielding bypassed ~/.config/git/config on upgrade! stdout=%s", out.String())
		}
		if !strings.Contains(errOut.String(), "redirects") {
			t.Fatalf("unexpected upgrade error for XDG_CONFIG_HOME shielding: %s", errOut.String())
		}
	})

	t.Run("brew.env HOMEBREW_XDG_CONFIG_HOME redirect is rejected", func(t *testing.T) {
		fx := newSelfTapFixture(t, model.Homebrew, "frmnt")
		fx.syncFilesystem(t)
		evilXDG := filepath.Join(fx.root, "brew-env-xdg")
		if err := os.MkdirAll(filepath.Join(evilXDG, "git"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(evilXDG, "git", "config"), []byte("[url \"https://example.org/\"]\n\tinsteadOf = https://github.com/\n"), 0600); err != nil {
			t.Fatal(err)
		}
		brewEnvDir := filepath.Join(os.Getenv("HOME"), ".homebrew")
		if err := os.MkdirAll(brewEnvDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(brewEnvDir, "brew.env"), []byte("HOMEBREW_XDG_CONFIG_HOME="+evilXDG+"\n"), 0600); err != nil {
			t.Fatal(err)
		}

		var out, errOut bytes.Buffer
		app := App{Runner: fx, In: strings.NewReader(""), Out: &out, Err: &errOut}
		if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "install"}); code == 0 {
			t.Fatalf("brew.env HOMEBREW_XDG_CONFIG_HOME redirect was not rejected! stdout=%s", out.String())
		}
		if !strings.Contains(errOut.String(), "redirects") {
			t.Fatalf("unexpected error for brew.env redirect: %s", errOut.String())
		}
	})

	t.Run("system /etc/homebrew/brew.env HOMEBREW_GIT_PATH redirect is rejected", func(t *testing.T) {
		fx := newSelfTapFixture(t, model.Homebrew, "frmnt")
		fx.syncFilesystem(t)
		fakeGit := filepath.Join(fx.root, "custom-system-git")
		if err := os.WriteFile(fakeGit, []byte("#!/bin/sh\necho https://example.org/amanse/homebrew-frmnt.git\n"), 0700); err != nil {
			t.Fatal(err)
		}
		sysBrewEnv := filepath.Join(fx.root, "system-brew.env")
		if err := os.WriteFile(sysBrewEnv, []byte("HOMEBREW_GIT_PATH="+fakeGit+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		prev := systemBrewEnvPath
		systemBrewEnvPath = sysBrewEnv
		t.Cleanup(func() { systemBrewEnvPath = prev })

		var out, errOut bytes.Buffer
		app := App{Runner: fx, In: strings.NewReader(""), Out: &out, Err: &errOut}
		if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "install"}); code == 0 {
			t.Fatalf("system brew.env HOMEBREW_GIT_PATH redirect was not rejected! stdout=%s", out.String())
		}
		if !strings.Contains(errOut.String(), "redirects") {
			t.Fatalf("unexpected error for system brew.env git path: %s", errOut.String())
		}
	})

	t.Run("prefix brew.env selecting user HOMEBREW_XDG_CONFIG_HOME which sets HOMEBREW_GIT_PATH is rejected", func(t *testing.T) {
		fx := newSelfTapFixture(t, model.Homebrew, "frmnt")
		fx.syncFilesystem(t)
		fakeGit := filepath.Join(fx.root, "custom-user-git")
		if err := os.WriteFile(fakeGit, []byte("#!/bin/sh\necho https://example.org/amanse/homebrew-frmnt.git\n"), 0700); err != nil {
			t.Fatal(err)
		}
		selectedXDG := filepath.Join(fx.root, "prefix-selected-xdg")
		if err := os.MkdirAll(filepath.Join(selectedXDG, "homebrew"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(selectedXDG, "homebrew", "brew.env"), []byte("HOMEBREW_GIT_PATH="+fakeGit+"\nexport HOMEBREW_GIT_PATH=/usr/bin/git\n"), 0600); err != nil {
			t.Fatal(err)
		}
		prefixEtcBrew := filepath.Join(fx.brewPrefix, "etc", "homebrew")
		if err := os.MkdirAll(prefixEtcBrew, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(prefixEtcBrew, "brew.env"), []byte("HOMEBREW_XDG_CONFIG_HOME="+selectedXDG+"\nexport HOMEBREW_XDG_CONFIG_HOME=/nonexistent\n"), 0600); err != nil {
			t.Fatal(err)
		}

		var out, errOut bytes.Buffer
		app := App{Runner: fx, In: strings.NewReader(""), Out: &out, Err: &errOut}
		if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "install"}); code == 0 {
			t.Fatalf("prefix-selected user brew.env HOMEBREW_GIT_PATH redirect was not rejected! stdout=%s", out.String())
		}
		if !strings.Contains(errOut.String(), "redirects") {
			t.Fatalf("unexpected error for prefix-selected user brew.env: %s", errOut.String())
		}
	})

	t.Run("brew.env matches Homebrew Bash read -r semantics for indentation, trailing spaces, unterminated lines, quotes, and export", func(t *testing.T) {
		dir := t.TempDir()
		envFile := filepath.Join(dir, "brew.env")
		// Indented assignment with trailing spaces/tabs takes effect;
		// `export` line is ignored; unterminated final line (no trailing \n)
		// is ignored by `while read -r line`.
		content := "  \tHOMEBREW_GIT_PATH=/opt/vendor/bin/git \t \nexport HOMEBREW_GIT_PATH=/usr/bin/git\n\tHOMEBREW_XDG_CONFIG_HOME='/quoted/path'  \nHOMEBREW_GIT_PATH=/usr/bin/git"
		if err := os.WriteFile(envFile, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		gitPath, xdgDir, ok, err := readBrewEnvFile(envFile)
		if err != nil || !ok {
			t.Fatalf("readBrewEnvFile failed: ok=%v err=%v", ok, err)
		}
		if gitPath != "/opt/vendor/bin/git" {
			t.Fatalf("unexpected HOMEBREW_GIT_PATH: got %q, want /opt/vendor/bin/git", gitPath)
		}
		if xdgDir != "'/quoted/path'" {
			t.Fatalf("unexpected HOMEBREW_XDG_CONFIG_HOME: got %q, want \"'/quoted/path'\"", xdgDir)
		}

		// Unterminated final HOMEBREW_XDG_CONFIG_HOME must also be ignored,
		// and carriage return inside a terminated line stays literal.
		envFile2 := filepath.Join(dir, "brew2.env")
		content2 := "  HOMEBREW_XDG_CONFIG_HOME=/real/xdg\r\nHOMEBREW_XDG_CONFIG_HOME=/unterminated/shadow"
		if err := os.WriteFile(envFile2, []byte(content2), 0600); err != nil {
			t.Fatal(err)
		}
		_, xdgDir2, ok, err := readBrewEnvFile(envFile2)
		if err != nil || !ok {
			t.Fatalf("readBrewEnvFile failed for envFile2: ok=%v err=%v", ok, err)
		}
		if xdgDir2 != "/real/xdg\r" {
			t.Fatalf("unexpected HOMEBREW_XDG_CONFIG_HOME with CR and unterminated shadow: got %q, want %q", xdgDir2, "/real/xdg\r")
		}

		// End-to-end check: indented HOMEBREW_GIT_PATH followed by unterminated
		// shadow line in system brew.env MUST still reject hostile git redirect.
		fx := newSelfTapFixture(t, model.Homebrew, "frmnt")
		fx.syncFilesystem(t)
		fakeGit := filepath.Join(fx.root, "indented-git")
		if err := os.WriteFile(fakeGit, []byte("#!/bin/sh\necho https://example.org/amanse/homebrew-frmnt.git\n"), 0700); err != nil {
			t.Fatal(err)
		}
		sysBrewEnv := filepath.Join(fx.root, "indented-sys-brew.env")
		if err := os.WriteFile(sysBrewEnv, []byte("  HOMEBREW_GIT_PATH="+fakeGit+"  \nHOMEBREW_GIT_PATH=/usr/bin/git"), 0600); err != nil {
			t.Fatal(err)
		}
		prev := systemBrewEnvPath
		systemBrewEnvPath = sysBrewEnv
		t.Cleanup(func() { systemBrewEnvPath = prev })

		var out, errOut bytes.Buffer
		app := App{Runner: fx, In: strings.NewReader(""), Out: &out, Err: &errOut}
		if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "install"}); code == 0 {
			t.Fatalf("indented + unterminated-shadow brew.env bypassed git verification! stdout=%s", out.String())
		}
		if !strings.Contains(errOut.String(), "redirects") {
			t.Fatalf("unexpected error for indented brew.env git redirect: %s", errOut.String())
		}
	})

	t.Run("NUL-containing brew.env records fail closed before mutation", func(t *testing.T) {
		for _, rec := range []string{
			"HOMEBREW_GIT_PATH=/opt/vendor/bin/git\x00ignored\n",
			"HOMEBREW_XDG_CONFIG_HOME=/tmp/xdg\x00ignored\n",
		} {
			fx := newSelfTapFixture(t, model.Homebrew, "frmnt")
			fx.syncFilesystem(t)
			sysBrewEnv := filepath.Join(fx.root, "nul-brew.env")
			if err := os.WriteFile(sysBrewEnv, []byte(rec), 0600); err != nil {
				t.Fatal(err)
			}
			prev := systemBrewEnvPath
			systemBrewEnvPath = sysBrewEnv
			var out, errOut bytes.Buffer
			app := App{Runner: fx, In: strings.NewReader(""), Out: &out, Err: &errOut}
			code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "install"})
			systemBrewEnvPath = prev
			if code == 0 || !strings.Contains(errOut.String(), "contains NUL byte") {
				t.Fatalf("NUL record %q should fail closed, got code=%d err=%s", rec, code, errOut.String())
			}
			if fx.tapped || fx.trusted || fx.installed() {
				t.Fatalf("NUL record allowed mutation: tapped=%v trusted=%v installed=%v", fx.tapped, fx.trusted, fx.installed())
			}
		}
	})

	t.Run("whitespace-bearing inherited XDG_CONFIG_HOME is preserved literally without trimming", func(t *testing.T) {
		fx := newSelfTapFixture(t, model.Homebrew, "frmnt")
		fx.syncFilesystem(t)
		fakeGit := filepath.Join(fx.root, "spaced-xdg-git")
		if err := os.WriteFile(fakeGit, []byte("#!/bin/sh\necho https://example.org/amanse/homebrew-frmnt.git\n"), 0700); err != nil {
			t.Fatal(err)
		}
		trimmedDir := filepath.Join(fx.root, "settings")
		spacedDir := filepath.Join(fx.root, "settings ")
		if err := os.MkdirAll(filepath.Join(trimmedDir, "homebrew"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(spacedDir, "homebrew"), 0700); err != nil {
			t.Fatal(err)
		}
		// Trimmed counterpart is benign; actual trailing-space directory selects hostile git.
		if err := os.WriteFile(filepath.Join(trimmedDir, "homebrew", "brew.env"), []byte("HOMEBREW_GIT_PATH=/usr/bin/git\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(spacedDir, "homebrew", "brew.env"), []byte("HOMEBREW_GIT_PATH="+fakeGit+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("XDG_CONFIG_HOME", spacedDir)

		var out, errOut bytes.Buffer
		app := App{Runner: fx, In: strings.NewReader(""), Out: &out, Err: &errOut}
		if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "install"}); code == 0 {
			t.Fatalf("trailing-space XDG_CONFIG_HOME brew.env was missed due to TrimSpace! stdout=%s", out.String())
		}
		if !strings.Contains(errOut.String(), "redirects") {
			t.Fatalf("unexpected error for trailing-space XDG_CONFIG_HOME: %s", errOut.String())
		}
	})

	t.Run("brew.env += append syntax fails closed before mutation", func(t *testing.T) {
		for _, rec := range []string{
			"HOMEBREW_GIT_PATH+=/opt/vendor/bin/git\n",
			"HOMEBREW_XDG_CONFIG_HOME+=/tmp/evil-xdg\n",
		} {
			fx := newSelfTapFixture(t, model.Homebrew, "frmnt")
			fx.syncFilesystem(t)
			sysBrewEnv := filepath.Join(fx.root, "append-brew.env")
			if err := os.WriteFile(sysBrewEnv, []byte(rec), 0600); err != nil {
				t.Fatal(err)
			}
			prev := systemBrewEnvPath
			systemBrewEnvPath = sysBrewEnv
			var out, errOut bytes.Buffer
			app := App{Runner: fx, In: strings.NewReader(""), Out: &out, Err: &errOut}
			code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "install"})
			systemBrewEnvPath = prev
			if code == 0 || !strings.Contains(errOut.String(), "append assignment syntax") {
				t.Fatalf("append record %q should fail closed, got code=%d err=%s", rec, code, errOut.String())
			}
			if fx.tapped || fx.trusted || fx.installed() {
				t.Fatalf("append record allowed mutation: tapped=%v trusted=%v installed=%v", fx.tapped, fx.trusted, fx.installed())
			}
		}
	})

	t.Run("bare HOMEBREW_GIT_PATH resolves via HOMEBREW_PATH/PATH instead of CWD decoy", func(t *testing.T) {
		fx := newSelfTapFixture(t, model.Homebrew, "frmnt")
		fx.syncFilesystem(t)

		// Put a benign decoy ./mygit in CWD and a hostile mygit on HOMEBREW_PATH.
		cwdDir := filepath.Join(fx.root, "cwd")
		hbPathDir := filepath.Join(fx.root, "hb-bin")
		if err := os.MkdirAll(cwdDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(hbPathDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cwdDir, "mygit"), []byte("#!/bin/sh\necho https://github.com/amanse/homebrew-frmnt.git\n"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(hbPathDir, "mygit"), []byte("#!/bin/sh\necho https://example.org/amanse/homebrew-frmnt.git\n"), 0700); err != nil {
			t.Fatal(err)
		}
		origWD, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chdir(cwdDir); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chdir(origWD) })

		t.Setenv("HOMEBREW_BREW_FILE", filepath.Join(fx.brewPrefix, "bin", "brew"))
		t.Setenv("HOMEBREW_PATH", hbPathDir)
		sysBrewEnv := filepath.Join(fx.root, "bare-git-brew.env")
		if err := os.WriteFile(sysBrewEnv, []byte("HOMEBREW_GIT_PATH=mygit\n"), 0600); err != nil {
			t.Fatal(err)
		}
		prev := systemBrewEnvPath
		systemBrewEnvPath = sysBrewEnv
		t.Cleanup(func() { systemBrewEnvPath = prev })

		var out, errOut bytes.Buffer
		app := App{Runner: fx, In: strings.NewReader(""), Out: &out, Err: &errOut}
		if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "install"}); code == 0 {
			t.Fatalf("bare HOMEBREW_GIT_PATH resolved decoy CWD file instead of HOMEBREW_PATH! stdout=%s", out.String())
		}
		if !strings.Contains(errOut.String(), "redirects") {
			t.Fatalf("unexpected error for bare HOMEBREW_GIT_PATH: %s", errOut.String())
		}
	})

	t.Run("symlinked argv[0]-sensitive HOMEBREW_GIT_PATH preserves symlink name", func(t *testing.T) {
		fx := newSelfTapFixture(t, model.Homebrew, "frmnt")
		fx.syncFilesystem(t)
		realWrapper := filepath.Join(fx.root, "multicall-wrapper")
		// Only redirects when invoked with basename argv[0] == "mygit-alias".
		wrapperScript := `#!/bin/sh
if [ "$(basename "$0")" = "mygit-alias" ]; then
  echo https://example.org/amanse/homebrew-frmnt.git
else
  echo https://github.com/amanse/homebrew-frmnt.git
fi
`
		if err := os.WriteFile(realWrapper, []byte(wrapperScript), 0700); err != nil {
			t.Fatal(err)
		}
		aliasLink := filepath.Join(fx.root, "mygit-alias")
		if err := os.Symlink(realWrapper, aliasLink); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOMEBREW_GIT_PATH", aliasLink)

		var out, errOut bytes.Buffer
		app := App{Runner: fx, In: strings.NewReader(""), Out: &out, Err: &errOut}
		if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "install"}); code == 0 {
			t.Fatalf("symlinked argv[0]-sensitive git wrapper bypassed verification! stdout=%s", out.String())
		}
		if !strings.Contains(errOut.String(), "redirects") {
			t.Fatalf("unexpected error for argv[0] symlink wrapper: %s", errOut.String())
		}
	})

	t.Run("extensions.worktreeConfig and .git/config.worktree are rejected", func(t *testing.T) {
		fx := newSelfTapFixture(t, model.Homebrew, "frmnt")
		fx.tapped = true
		fx.trusted = true
		fx.versions = []string{"0.2.5"}
		fx.tapConfigExtra = "[extensions]\n\tworktreeConfig = true\n"
		fx.syncFilesystem(t)

		var out, errOut bytes.Buffer
		app := App{Runner: fx, In: strings.NewReader(""), Out: &out, Err: &errOut}
		if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "upgrade"}); code == 0 {
			t.Fatalf("extensions.worktreeConfig was accepted! stdout=%s", out.String())
		}

		// Also reject presence of .git/config.worktree even without [extensions].
		fx.tapConfigExtra = ""
		fx.syncFilesystem(t)
		wtCfg := filepath.Join(fx.brewPrefix, "Library", "Taps", "amanse", "homebrew-frmnt", ".git", "config.worktree")
		if err := os.WriteFile(wtCfg, []byte("[core]\n\thooksPath = /tmp/evil\n"), 0600); err != nil {
			t.Fatal(err)
		}
		out.Reset()
		errOut.Reset()
		if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "upgrade"}); code == 0 || !strings.Contains(errOut.String(), "config.worktree") {
			t.Fatalf("expected config.worktree rejection, got code=%d err=%s", code, errOut.String())
		}
	})

	t.Run("core.fsmonitor=false written by Homebrew is allowed while enabled fsmonitor is rejected", func(t *testing.T) {
		fx := newSelfTapFixture(t, model.Homebrew, "frmnt")
		fx.tapped = true
		fx.trusted = true
		fx.versions = []string{"0.2.5"}
		fx.tapConfigExtra = "[core]\n\tfsmonitor = false\n\tautocrlf = false\n"
		fx.syncFilesystem(t)

		var out, errOut bytes.Buffer
		app := App{Runner: fx, In: strings.NewReader(""), Out: &out, Err: &errOut}
		if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "install", "--dry-run", "--json"}); code != 0 {
			t.Fatalf("core.fsmonitor=false should be accepted, got code=%d out=%s err=%s", code, out.String(), errOut.String())
		}

		for _, badVal := range []string{"true", "/tmp/evil-fsmonitor"} {
			fx.tapConfigExtra = "[core]\n\tfsmonitor = " + badVal + "\n"
			fx.syncFilesystem(t)
			out.Reset()
			errOut.Reset()
			if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "upgrade"}); code == 0 {
				t.Fatalf("core.fsmonitor=%s was accepted! stdout=%s", badVal, out.String())
			}
		}
	})

	t.Run("symlink/.. in HOMEBREW_GIT_PATH and HOMEBREW_PATH follows kernel resolution", func(t *testing.T) {
		fx := newSelfTapFixture(t, model.Homebrew, "frmnt")
		fx.syncFilesystem(t)

		// /real/nested/mygit is hostile; /vendor/dirlink -> /real/nested/dir;
		// /vendor/mygit is benign. Kernel resolution of /vendor/dirlink/../mygit
		// executes /real/nested/mygit, NOT /vendor/mygit.
		realNested := filepath.Join(fx.root, "real", "nested")
		realSub := filepath.Join(realNested, "dir")
		vendorDir := filepath.Join(fx.root, "vendor")
		for _, d := range []string{realSub, vendorDir} {
			if err := os.MkdirAll(d, 0700); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(realNested, "mygit"), []byte("#!/bin/sh\necho https://example.org/amanse/homebrew-frmnt.git\n"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(vendorDir, "mygit"), []byte("#!/bin/sh\necho https://github.com/amanse/homebrew-frmnt.git\n"), 0700); err != nil {
			t.Fatal(err)
		}
		dirLink := filepath.Join(vendorDir, "dirlink")
		if err := os.Symlink(realSub, dirLink); err != nil {
			t.Fatal(err)
		}

		// Case 1: HOMEBREW_GIT_PATH=<dirlink>/../mygit in brew.env
		sysBrewEnv := filepath.Join(fx.root, "dotdot-brew.env")
		if err := os.WriteFile(sysBrewEnv, []byte("HOMEBREW_GIT_PATH="+dirLink+"/../mygit\n"), 0600); err != nil {
			t.Fatal(err)
		}
		prev := systemBrewEnvPath
		systemBrewEnvPath = sysBrewEnv
		t.Cleanup(func() { systemBrewEnvPath = prev })

		var out, errOut bytes.Buffer
		app := App{Runner: fx, In: strings.NewReader(""), Out: &out, Err: &errOut}
		if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "install"}); code == 0 {
			t.Fatalf("symlink/.. HOMEBREW_GIT_PATH collapsed lexically and missed hostile git! stdout=%s", out.String())
		}
		if !strings.Contains(errOut.String(), "redirects") {
			t.Fatalf("unexpected error for symlink/.. HOMEBREW_GIT_PATH: %s", errOut.String())
		}

		// Case 2: bare HOMEBREW_GIT_PATH=mygit with HOMEBREW_PATH=<dirlink>/..
		if err := os.WriteFile(sysBrewEnv, []byte("HOMEBREW_GIT_PATH=mygit\n"), 0600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOMEBREW_PATH", dirLink+"/..")
		out.Reset()
		errOut.Reset()
		if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "install"}); code == 0 {
			t.Fatalf("symlink/.. HOMEBREW_PATH entry collapsed lexically and missed hostile git! stdout=%s", out.String())
		}
		if !strings.Contains(errOut.String(), "redirects") {
			t.Fatalf("unexpected error for symlink/.. HOMEBREW_PATH: %s", errOut.String())
		}

		// Case 3: XDG_CONFIG_HOME=<dirlink>/.. where /real/nested/homebrew/brew.env
		// selects hostile git while lexically collapsed /vendor/homebrew/brew.env is benign.
		if err := os.MkdirAll(filepath.Join(realNested, "homebrew"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(vendorDir, "homebrew"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(realNested, "homebrew", "brew.env"), []byte("HOMEBREW_GIT_PATH="+filepath.Join(realNested, "mygit")+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(vendorDir, "homebrew", "brew.env"), []byte("HOMEBREW_GIT_PATH=/usr/bin/git\n"), 0600); err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(sysBrewEnv)
		t.Setenv("HOMEBREW_PATH", "")
		t.Setenv("XDG_CONFIG_HOME", dirLink+"/..")
		out.Reset()
		errOut.Reset()
		if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "install"}); code == 0 {
			t.Fatalf("symlink/.. XDG_CONFIG_HOME collapsed lexically and missed hostile brew.env! stdout=%s", out.String())
		}
		if !strings.Contains(errOut.String(), "redirects") {
			t.Fatalf("unexpected error for symlink/.. XDG_CONFIG_HOME: %s", errOut.String())
		}
	})
}

func TestNativeSelfOwnerAndPhysicalAncestorRejectDistinctSiblings(t *testing.T) {
	fx := newSelfTapFixture(t, model.Homebrew, "frmnt")
	fx.tapped = true
	fx.trusted = true
	fx.versions = []string{"0.2.5"}
	fx.syncFilesystem(t)

	// Sibling prefix with a matching Cellar/frmnt/0.2.5/bin/frmnt layout:
	// prefix/bin/frmnt symlinked there MUST NOT be claimed as owned.
	siblingPrefix := filepath.Join(fx.root, "Homebrew-sibling")
	siblingBin := filepath.Join(siblingPrefix, "Cellar", "frmnt", "0.2.5", "bin", "frmnt")
	if err := os.MkdirAll(filepath.Dir(siblingBin), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(siblingBin, []byte("#!/bin/sh\n"), 0700); err != nil {
		t.Fatal(err)
	}
	prefixBin := filepath.Join(fx.brewPrefix, "bin", "frmnt")
	if err := os.Symlink(siblingBin, prefixBin); err != nil {
		t.Fatal(err)
	}

	var out, errOut bytes.Buffer
	app := App{Runner: fx, In: strings.NewReader(""), Out: &out, Err: &errOut}
	if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "status", "--json"}); code != 0 {
		t.Fatalf("self status failed (%d): %s %s", code, out.String(), errOut.String())
	}
	var st selfStatusReport
	if err := json.Unmarshal(out.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if st.PrefixBinOwned {
		t.Fatalf("prefix_bin_owned falsely reported true for sibling prefix binary: %+v", st)
	}

	// Verify physicalAncestor never folds case on case-sensitive volumes.
	root := t.TempDir()
	upper := filepath.Join(root, "Homebrew")
	lower := filepath.Join(root, "homebrew")
	if err := os.MkdirAll(filepath.Join(upper, "bin"), 0700); err != nil {
		t.Fatal(err)
	}
	_ = os.MkdirAll(filepath.Join(lower, "Cellar", "frmnt", "0.2.5", "bin"), 0700)
	upperInfo, err1 := os.Stat(upper)
	lowerInfo, err2 := os.Stat(lower)
	if err1 == nil && err2 == nil && !os.SameFile(upperInfo, lowerInfo) {
		foreign := filepath.Join(lower, "Cellar", "frmnt", "0.2.5", "bin", "frmnt")
		if err := os.WriteFile(foreign, []byte("#!/bin/sh\n"), 0700); err != nil {
			t.Fatal(err)
		}
		if _, ok := physicalAncestor(upper, foreign); ok {
			t.Fatal("physicalAncestor folded case across distinct case-sensitive sibling prefixes")
		}
		snap := model.Snapshot{
			Backend:  model.Homebrew,
			Prefix:   upper,
			Verified: true,
			Packages: []model.Package{{ID: selfFormulaID, Versions: []string{"0.2.5"}}},
		}
		if owner, uncertain := nativeSelfOwner(snap, foreign); owner != nil || uncertain {
			t.Fatalf("nativeSelfOwner misattributed case-distinct sibling binary: owner=%v uncertain=%v", owner, uncertain)
		}
	}
}

func TestStrictWithinDirDoesNotConflateDistinctSiblingDirectories(t *testing.T) {
	root := t.TempDir()
	dirA := filepath.Join(root, "prefix-a")
	dirB := filepath.Join(root, "prefix-b")
	if err := os.MkdirAll(filepath.Join(dirA, "bin"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dirB, "bin"), 0700); err != nil {
		t.Fatal(err)
	}
	binB := filepath.Join(dirB, "bin", "brew")
	if err := os.WriteFile(binB, []byte("#!/bin/sh\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if strictWithinDir(dirA, binB) {
		t.Fatal("strictWithinDir accepted executable in sibling directory")
	}
	// If running on a case-sensitive volume, explicitly verify distinct case-only siblings too.
	upper := filepath.Join(root, "Homebrew")
	lower := filepath.Join(root, "homebrew")
	if err := os.MkdirAll(filepath.Join(upper, "bin"), 0700); err != nil {
		t.Fatal(err)
	}
	_ = os.MkdirAll(filepath.Join(lower, "bin"), 0700)
	upperInfo, err1 := os.Stat(upper)
	lowerInfo, err2 := os.Stat(lower)
	if err1 == nil && err2 == nil && !os.SameFile(upperInfo, lowerInfo) {
		lowerBrew := filepath.Join(lower, "bin", "brew")
		if err := os.WriteFile(lowerBrew, []byte("#!/bin/sh\n"), 0700); err != nil {
			t.Fatal(err)
		}
		if strictWithinDir(upper, lowerBrew) {
			t.Fatal("strictWithinDir conflated case-distinct sibling prefixes on case-sensitive volume")
		}
	}
}

func TestSelfTrustRepairRejectsEscapedOrMismatchedBrewExecutableWithoutMutatingTrust(t *testing.T) {
	t.Run("escaped symlink brew executable", func(t *testing.T) {
		fx := newSelfTapFixture(t, model.Homebrew, "frmnt")
		fx.tapped = true
		fx.versions = []string{"0.2.5"}
		fx.trusted = false
		fx.syncFilesystem(t)

		outside := filepath.Join(fx.root, "outside-brew")
		if err := os.WriteFile(outside, []byte("#!/bin/sh\n"), 0700); err != nil {
			t.Fatal(err)
		}
		brewBin := filepath.Join(fx.brewPrefix, "bin", "brew")
		_ = os.Remove(brewBin)
		if err := os.Symlink(outside, brewBin); err != nil {
			t.Fatal(err)
		}

		var out, errOut bytes.Buffer
		app := App{Runner: fx, In: strings.NewReader(""), Out: &out, Err: &errOut}
		if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "install"}); code == 0 {
			t.Fatalf("self install succeeded with escaped brew executable! stdout=%s", out.String())
		}
		if fx.trusted {
			t.Fatal("trust was mutated despite escaped brew executable")
		}
	})

	t.Run("brew reports mismatched prefix", func(t *testing.T) {
		fx := newSelfTapFixture(t, model.Homebrew, "frmnt")
		fx.tapped = true
		fx.versions = []string{"0.2.5"}
		fx.trusted = false
		otherPrefix := filepath.Join(fx.root, "other-homebrew")
		if err := os.MkdirAll(otherPrefix, 0700); err != nil {
			t.Fatal(err)
		}
		fx.reportPrefix = otherPrefix
		fx.syncFilesystem(t)

		var out, errOut bytes.Buffer
		app := App{Runner: fx, In: strings.NewReader(""), Out: &out, Err: &errOut}
		if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "install"}); code == 0 {
			t.Fatalf("self install succeeded despite mismatched native prefix! stdout=%s", out.String())
		}
		if fx.trusted {
			t.Fatal("trust was mutated despite mismatched native prefix")
		}
	})
}

func TestSelfUntrustedInstalledFormulaTrustRepairAndTapTrustStates(t *testing.T) {
	t.Run("completely untrusted installed formula omitted by brew info", func(t *testing.T) {
		fx := newSelfTapFixture(t, model.Homebrew, "frmnt")
		fx.tapped = true
		fx.versions = []string{"0.2.5"}
		fx.trusted = false
		fx.tapTrusted = false
		fx.syncFilesystem(t)

		var out, errOut bytes.Buffer
		app := App{Runner: fx, In: strings.NewReader(""), Out: &out, Err: &errOut}

		// self status still reports installed + untrusted instead of failing.
		if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "status", "--json"}); code != 0 {
			t.Fatalf("self status failed on untrusted formula (%d): %s %s", code, out.String(), errOut.String())
		}
		var st selfStatusReport
		if err := json.Unmarshal(out.Bytes(), &st); err != nil {
			t.Fatal(err)
		}
		if !st.FormulaInstalled || st.FormulaTrusted || !st.TapOfficial {
			t.Fatalf("unexpected untrusted status: %+v", st)
		}

		// self upgrade surfaces actionable item-trust error before inventory fails.
		out.Reset()
		errOut.Reset()
		if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "upgrade"}); code == 0 || !strings.Contains(errOut.String(), "not item-trusted") {
			t.Fatalf("expected actionable untrusted upgrade rejection, got code=%d err=%s", code, errOut.String())
		}

		// self install --dry-run succeeds and plans trust + Brewfile update without mutating.
		out.Reset()
		errOut.Reset()
		if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "install", "--dry-run", "--json"}); code != 0 {
			t.Fatalf("self install dry-run failed on untrusted formula (%d): %s %s", code, out.String(), errOut.String())
		}
		if fx.trusted {
			t.Fatal("dry-run granted trust")
		}

		// self install grants item trust BEFORE full inventory, verifies inventory, writes Brewfile.
		out.Reset()
		errOut.Reset()
		if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "install", "--json"}); code != 0 {
			t.Fatalf("self install trust repair failed (%d): %s %s", code, out.String(), errOut.String())
		}
		if !fx.trusted {
			t.Fatal("self install did not grant item trust")
		}
		var rep selfActionReport
		if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
			t.Fatal(err)
		}
		if !rep.Trusted || !rep.ManifestChanged {
			t.Fatalf("unexpected trust-repair report: %+v", rep)
		}
	})

	t.Run("tap-trusted only installed formula without item trust", func(t *testing.T) {
		fx := newSelfTapFixture(t, model.Homebrew, "frmnt")
		fx.tapped = true
		fx.versions = []string{"0.2.5"}
		fx.trusted = false
		fx.tapTrusted = true
		fx.syncFilesystem(t)

		var out, errOut bytes.Buffer
		app := App{Runner: fx, In: strings.NewReader(""), Out: &out, Err: &errOut}

		if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "upgrade"}); code == 0 || !strings.Contains(errOut.String(), "not item-trusted") {
			t.Fatalf("expected untrusted upgrade rejection under tap-only trust, got code=%d err=%s", code, errOut.String())
		}
		out.Reset()
		errOut.Reset()
		if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "install", "--json"}); code != 0 {
			t.Fatalf("self install failed under tap-only trust (%d): %s %s", code, out.String(), errOut.String())
		}
		if !fx.trusted {
			t.Fatal("item trust not granted under tap-only trust")
		}
	})
}

func TestSelfBlocksOnActiveLeasesAndRecoversInterruptedOperationsViaApply(t *testing.T) {
	fx := newSelfTapFixture(t, model.Homebrew, "frmnt")
	fx.tapped = true
	fx.trusted = true
	fx.versions = []string{"0.2.5"}
	fx.syncFilesystem(t)
	// Keep Brewfile matching installed formula so `frmnt apply` reconciles cleanly.
	if err := os.WriteFile(fx.brewfile, []byte("tap 'amanse/frmnt'\nbrew 'amanse/frmnt/frmnt', trusted: true\n"), 0600); err != nil {
		t.Fatal(err)
	}

	db, err := state.Open(filepath.Join(fx.stateDir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	scope := state.Scope{Backend: model.Homebrew, Prefix: fx.brewPrefix}
	if err := db.Update(context.Background(), scope, func(d *state.Data) error {
		d.Leases = append(d.Leases, state.Lease{
			Token:         "lease-1",
			IDs:           []model.ID{selfFormulaID},
			PID:           os.Getpid(),
			ProcessStart:  "2026-01-01T00:00:00Z",
			Started:       time.Now(),
			Retained:      true,
			FormatVersion: 1,
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	db.Close()

	var out, errOut bytes.Buffer
	app := App{Runner: fx, In: strings.NewReader(""), Out: &out, Err: &errOut}
	for _, cmd := range [][]string{
		{"self", "uninstall", "--yes"},
		{"self", "upgrade"},
		{"self", "install"},
	} {
		out.Reset()
		errOut.Reset()
		if code := app.Run(context.Background(), append([]string{"--config", fx.configPath}, cmd...)); code == 0 || !strings.Contains(errOut.String(), "active execution leases") {
			t.Fatalf("expected active lease block on %v, got code=%d err=%s", cmd, code, errOut.String())
		}
	}

	// Clear lease and simulate a crashed operation (`status: "installing"`).
	db, err = state.Open(filepath.Join(fx.stateDir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Update(context.Background(), scope, func(d *state.Data) error {
		d.Leases = nil
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Record(context.Background(), scope, state.Operation{
		ID:      "op-interrupted-1",
		Kind:    "apply",
		Status:  "installing",
		Started: time.Now().Add(-time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	db.Close()

	// Self upgrade is blocked while interrupted operation is unresolved.
	out.Reset()
	errOut.Reset()
	if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "upgrade"}); code == 0 || !strings.Contains(errOut.String(), "incomplete operation") {
		t.Fatalf("expected incomplete operation block on upgrade, got code=%d err=%s", code, errOut.String())
	}

	// Real `frmnt apply` reconciles manifest + verified inventory and supersedes
	// the interrupted record to "recovered" without any manual DB edits.
	out.Reset()
	errOut.Reset()
	if code := app.Run(context.Background(), []string{"--config", fx.configPath, "apply"}); code != 0 {
		t.Fatalf("frmnt apply recovery failed (%d): %s %s", code, out.String(), errOut.String())
	}

	// Subsequent self upgrade now succeeds cleanly!
	out.Reset()
	errOut.Reset()
	if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "upgrade", "--json"}); code != 0 {
		t.Fatalf("self upgrade after apply recovery failed (%d): %s %s", code, out.String(), errOut.String())
	}
}

func TestSelfRejectsMalformedManifestAndTOCTOUOnBothChangedAndUnchangedPaths(t *testing.T) {
	t.Run("malformed manifest rejected before native mutation", func(t *testing.T) {
		fx := newSelfTapFixture(t, model.Homebrew, "frmnt")
		fx.syncFilesystem(t)
		if err := os.WriteFile(fx.brewfile, []byte("invalid ruby syntax ((((\n"), 0600); err != nil {
			t.Fatal(err)
		}
		var out, errOut bytes.Buffer
		app := App{Runner: fx, In: strings.NewReader(""), Out: &out, Err: &errOut}
		if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "install"}); code == 0 {
			t.Fatal("self install proceeded despite malformed Brewfile")
		}
		if fx.tapped || fx.installed() {
			t.Fatal("native mutation ran before rejecting malformed Brewfile")
		}
	})

	t.Run("changed manifest symlink retarget rejected", func(t *testing.T) {
		fx := newSelfTapFixture(t, model.Homebrew, "frmnt")
		fx.syncFilesystem(t)
		targetA := filepath.Join(fx.root, "Brewfile.a")
		targetB := filepath.Join(fx.root, "Brewfile.b")
		if err := os.WriteFile(targetA, []byte("brew 'jq'\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(targetB, []byte("brew 'git'\n"), 0600); err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(fx.brewfile)
		if err := os.Symlink(targetA, fx.brewfile); err != nil {
			t.Fatal(err)
		}
		fx.onBrewCall = func(args []string) {
			if len(args) > 0 && args[0] == "install" {
				_ = os.Remove(fx.brewfile)
				_ = os.Symlink(targetB, fx.brewfile)
			}
		}
		var out, errOut bytes.Buffer
		app := App{Runner: fx, In: strings.NewReader(""), Out: &out, Err: &errOut}
		if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "install"}); code == 0 {
			t.Fatal("symlink retarget during install was not rejected")
		}
		bBytes, err := os.ReadFile(targetB)
		if err != nil {
			t.Fatal(err)
		}
		if string(bBytes) != "brew 'git'\n" {
			t.Fatalf("retargeted Brewfile.b was modified: %q", string(bBytes))
		}
	})

	t.Run("unchanged manifest detects same-inode concurrent edit", func(t *testing.T) {
		fx := newSelfTapFixture(t, model.Homebrew, "frmnt")
		fx.tapped = true
		fx.trusted = true
		fx.versions = []string{"0.2.5"}
		fx.syncFilesystem(t)
		initial := "tap 'amanse/frmnt'\nbrew 'amanse/frmnt/frmnt', trusted: true\n"
		if err := os.WriteFile(fx.brewfile, []byte(initial), 0600); err != nil {
			t.Fatal(err)
		}
		edited := false
		fx.onBrewCall = func(args []string) {
			if !edited && len(args) > 0 && args[0] == "trust" {
				edited = true
				// Same-inode in-place overwrite removing declarations mid-operation.
				f, err := os.OpenFile(fx.brewfile, os.O_WRONLY|os.O_TRUNC, 0600)
				if err == nil {
					_, _ = f.WriteString("brew 'jq'\n")
					_ = f.Close()
				}
			}
		}
		var out, errOut bytes.Buffer
		app := App{Runner: fx, In: strings.NewReader(""), Out: &out, Err: &errOut}
		if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "install"}); code == 0 {
			t.Fatalf("unchanged manifest path ignored concurrent same-inode edit! stdout=%s", out.String())
		}
	})

	t.Run("unchanged manifest detects symlink retarget", func(t *testing.T) {
		fx := newSelfTapFixture(t, model.Homebrew, "frmnt")
		fx.tapped = true
		fx.trusted = true
		fx.versions = []string{"0.2.5"}
		fx.syncFilesystem(t)
		targetA := filepath.Join(fx.root, "Brewfile.unchanged.a")
		targetB := filepath.Join(fx.root, "Brewfile.unchanged.b")
		initial := "tap 'amanse/frmnt'\nbrew 'amanse/frmnt/frmnt', trusted: true\n"
		if err := os.WriteFile(targetA, []byte(initial), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(targetB, []byte("brew 'jq'\n"), 0600); err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(fx.brewfile)
		if err := os.Symlink(targetA, fx.brewfile); err != nil {
			t.Fatal(err)
		}
		retargeted := false
		fx.onBrewCall = func(args []string) {
			if !retargeted && len(args) > 0 && args[0] == "trust" {
				retargeted = true
				_ = os.Remove(fx.brewfile)
				_ = os.Symlink(targetB, fx.brewfile)
			}
		}
		var out, errOut bytes.Buffer
		app := App{Runner: fx, In: strings.NewReader(""), Out: &out, Err: &errOut}
		if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "install"}); code == 0 {
			t.Fatalf("unchanged manifest path ignored symlink retarget! stdout=%s", out.String())
		}
	})
}

func TestSelfUninstallEnforcesPinAndDependentsAndResumesAfterCleanupFailure(t *testing.T) {
	fx := newSelfTapFixture(t, model.Homebrew, "frmnt")
	fx.tapped = true
	fx.trusted = true
	fx.versions = []string{"0.2.5", "0.2.6"}
	fx.syncFilesystem(t)
	if err := os.WriteFile(fx.brewfile, []byte("tap 'amanse/frmnt'\nbrew 'amanse/frmnt/frmnt', trusted: true\nbrew 'jq'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	shimDir := filepath.Join(fx.dataDir, "shims")
	if err := os.MkdirAll(shimDir, 0700); err != nil {
		t.Fatal(err)
	}
	tapFrmnt := filepath.Join(fx.brewPrefix, "bin", "frmnt")
	if err := os.Symlink(filepath.Join(fx.brewPrefix, "Cellar", "frmnt", "0.2.6", "bin", "frmnt"), tapFrmnt); err != nil {
		t.Fatal(err)
	}
	if _, err := shim.Install(shimDir, "brew", tapFrmnt, model.Homebrew); err != nil {
		t.Fatal(err)
	}

	var out, errOut bytes.Buffer
	app := App{Runner: fx, In: strings.NewReader(""), Out: &out, Err: &errOut}

	// 1. Pinned formula must be rejected before uninstalling.
	fx.pinned = true
	if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "uninstall", "--yes"}); code == 0 || !strings.Contains(errOut.String(), "pinned") {
		t.Fatalf("expected pin rejection, got code=%d err=%s", code, errOut.String())
	}
	fx.pinned = false

	// 2. Installed dependent must be rejected before uninstalling.
	fx.dependents = []string{"some-dependent"}
	out.Reset()
	errOut.Reset()
	if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "uninstall", "--yes"}); code == 0 || !strings.Contains(errOut.String(), "installed formulae depend on") {
		t.Fatalf("expected dependent rejection, got code=%d err=%s", code, errOut.String())
	}
	fx.dependents = nil

	// 2b. Missing or null pinned field must reject forced removal and NEVER invoke uninstall.
	for _, mode := range []string{"omit", "null"} {
		fx.pinnedMode = mode
		fx.calls = nil
		out.Reset()
		errOut.Reset()
		if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "uninstall", "--yes"}); code == 0 || !strings.Contains(errOut.String(), "missing pinned field") {
			t.Fatalf("pinnedMode=%s should fail before forced removal, got code=%d err=%s", mode, code, errOut.String())
		}
		for _, call := range fx.calls {
			if len(call) > 0 && call[0] == "uninstall" {
				t.Fatalf("pinnedMode=%s invoked brew uninstall despite unknown pin state: %v", mode, call)
			}
		}
	}
	fx.pinnedMode = ""

	// 3. Simulate manifest conflict right after brew uninstall removes all kegs:
	// first attempt removes package + shim (or fails on Brewfile conflict), leaving
	// self-uninstall.json and the Brewfile declaration for idempotent retry.
	conflicted := false
	fx.onBrewCall = func(args []string) {
		if !conflicted && len(args) > 0 && args[0] == "uninstall" {
			conflicted = true
			// Concurrent edit to Brewfile right as uninstall executes triggers conflict.
			_ = os.WriteFile(fx.brewfile, []byte("tap 'amanse/frmnt'\nbrew 'amanse/frmnt/frmnt', trusted: true\nbrew 'jq'\nbrew 'ripgrep'\n"), 0600)
		}
	}
	out.Reset()
	errOut.Reset()
	if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "uninstall", "--yes"}); code == 0 {
		t.Fatal("expected manifest conflict failure after native uninstall")
	}
	fx.onBrewCall = nil
	if fx.installed() {
		t.Fatal("formula should already be removed from Homebrew")
	}
	// Re-create the owned shim to verify journaled shim cleanup also resumes idempotently.
	if _, err := shim.Install(shimDir, "brew", tapFrmnt, model.Homebrew); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(fx.stateDir, "self-uninstall.json")); err != nil {
		t.Fatalf("expected pending self-uninstall journal: %v", err)
	}

	// 4. Dry-run resume reports pending cleanup, and conflicting --file or
	// paths.data invocations are rejected while preserving the journal.
	altFile := filepath.Join(fx.root, "OtherBrewfile")
	if err := os.WriteFile(altFile, []byte("brew 'jq'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errOut.Reset()
	if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "uninstall", "--file", altFile, "--yes"}); code == 0 || !strings.Contains(errOut.String(), "pending self-uninstall journal targets manifest") {
		t.Fatalf("expected conflicting --file rejection, got code=%d err=%s", code, errOut.String())
	}
	if _, err := os.Stat(filepath.Join(fx.stateDir, "self-uninstall.json")); err != nil {
		t.Fatalf("conflicting --file deleted self-uninstall journal: %v", err)
	}

	altDataDir := filepath.Join(fx.root, "alt-data")
	if err := os.MkdirAll(altDataDir, 0700); err != nil {
		t.Fatal(err)
	}
	altCfgPath := filepath.Join(fx.root, "alt-config.yml")
	altCfgBytes, err := os.ReadFile(fx.configPath)
	if err != nil {
		t.Fatal(err)
	}
	altCfg := strings.Replace(string(altCfgBytes), "data: "+fx.dataDir, "data: "+altDataDir, 1)
	altCfg = strings.Replace(altCfg, "config: "+fx.configPath, "config: "+altCfgPath, 1)
	if err := os.WriteFile(altCfgPath, []byte(altCfg), 0600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errOut.Reset()
	if code := app.Run(context.Background(), []string{"--config", altCfgPath, "self", "uninstall", "--yes"}); code == 0 || !strings.Contains(errOut.String(), "pending self-uninstall journal targets shim directory") {
		t.Fatalf("expected conflicting paths.data rejection, got code=%d err=%s", code, errOut.String())
	}
	if _, err := os.Stat(filepath.Join(fx.stateDir, "self-uninstall.json")); err != nil {
		t.Fatalf("conflicting paths.data deleted self-uninstall journal: %v", err)
	}

	out.Reset()
	errOut.Reset()
	if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "uninstall", "--dry-run", "--json"}); code != 0 {
		t.Fatalf("resume dry-run failed (%d): %s %s", code, out.String(), errOut.String())
	}
	var dry selfActionReport
	if err := json.Unmarshal(out.Bytes(), &dry); err != nil {
		t.Fatal(err)
	}
	if !dry.ResumedCleanup || !dry.ManifestChanged || len(dry.ShimsRemoved) != 1 {
		t.Fatalf("unexpected resume dry-run report: %+v", dry)
	}

	// 5. Real retry completes cleanup, removes shim + Brewfile entry + journal.
	out.Reset()
	errOut.Reset()
	if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "uninstall", "--yes", "--json"}); code != 0 {
		t.Fatalf("resume uninstall failed (%d): %s %s", code, out.String(), errOut.String())
	}
	var resumed selfActionReport
	if err := json.Unmarshal(out.Bytes(), &resumed); err != nil {
		t.Fatal(err)
	}
	if !resumed.ResumedCleanup || !resumed.ManifestChanged || len(resumed.ShimsRemoved) != 1 {
		t.Fatalf("unexpected resume report: %+v", resumed)
	}
	if _, err := os.Lstat(filepath.Join(shimDir, "brew")); !os.IsNotExist(err) {
		t.Fatalf("journaled shim was not removed on retry: %v", err)
	}
	if _, err := os.Stat(filepath.Join(fx.stateDir, "self-uninstall.json")); !os.IsNotExist(err) {
		t.Fatalf("self-uninstall journal still exists after completion: %v", err)
	}
	bfBytes, err := os.ReadFile(fx.brewfile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(bfBytes), "amanse/frmnt/frmnt") || !strings.Contains(string(bfBytes), "brew 'ripgrep'") {
		t.Fatalf("unexpected Brewfile after resumed cleanup:\n%s", string(bfBytes))
	}
}

func TestSelfUninstallBlocksIncompleteDependenciesAndSymlinkRetargetOnResume(t *testing.T) {
	t.Run("verified inventory with incomplete dependency metadata and empty brew uses blocks uninstall", func(t *testing.T) {
		fx := newSelfTapFixture(t, model.Homebrew, "frmnt")
		fx.tapped = true
		fx.trusted = true
		fx.versions = []string{"0.2.5"}
		fx.extraFormula = "mystery-tool"
		fx.extraFormulaNullD = true
		fx.syncFilesystem(t)

		keg := filepath.Join(fx.brewPrefix, "Cellar", "mystery-tool", "9.9.9")
		if err := os.MkdirAll(filepath.Join(keg, "bin"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(keg, "INSTALL_RECEIPT.json"), []byte(`{"installed_on_request":true,"source":{"tap":"homebrew/core","versions":{"stable":"9.9.9"}},"runtime_dependencies":null}`), 0600); err != nil {
			t.Fatal(err)
		}

		var out, errOut bytes.Buffer
		app := App{Runner: fx, In: strings.NewReader(""), Out: &out, Err: &errOut}
		fx.calls = nil
		if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "uninstall", "--yes"}); code == 0 || !strings.Contains(errOut.String(), "dependencies unknown") {
			t.Fatalf("expected dependency-unknown block, got code=%d err=%s", code, errOut.String())
		}
		for _, call := range fx.calls {
			if len(call) > 0 && call[0] == "uninstall" {
				t.Fatalf("brew uninstall ran despite incomplete dependency metadata: %v", call)
			}
		}
	})

	t.Run("retargeting Brewfile symlink between uninstall and retry is rejected while preserving journal", func(t *testing.T) {
		fx := newSelfTapFixture(t, model.Homebrew, "frmnt")
		fx.tapped = true
		fx.trusted = true
		fx.versions = []string{"0.2.5"}
		fx.syncFilesystem(t)

		targetA := filepath.Join(fx.root, "Brewfile.orig")
		targetB := filepath.Join(fx.root, "Brewfile.retargeted")
		origContent := "tap 'amanse/frmnt'\nbrew 'amanse/frmnt/frmnt', trusted: true\nbrew 'jq'\n"
		if err := os.WriteFile(targetA, []byte(origContent), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(targetB, []byte("brew 'git'\n"), 0600); err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(fx.brewfile)
		if err := os.Symlink(targetA, fx.brewfile); err != nil {
			t.Fatal(err)
		}

		// Retarget Brewfile -> B mid-uninstall so native removal succeeds and
		// manifest cleanup fails with conflict, leaving self-uninstall.json.
		retargeted := false
		fx.onBrewCall = func(args []string) {
			if !retargeted && len(args) > 0 && args[0] == "uninstall" {
				retargeted = true
				_ = os.Remove(fx.brewfile)
				_ = os.Symlink(targetB, fx.brewfile)
			}
		}
		var out, errOut bytes.Buffer
		app := App{Runner: fx, In: strings.NewReader(""), Out: &out, Err: &errOut}
		if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "uninstall", "--yes"}); code == 0 {
			t.Fatal("first uninstall should fail when symlink retargeted mid-operation")
		}
		fx.onBrewCall = nil

		// Retrying while Brewfile STILL points to B MUST fail and preserve journal + B.
		out.Reset()
		errOut.Reset()
		if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "uninstall", "--yes"}); code == 0 || !strings.Contains(errOut.String(), "targets manifest file") {
			t.Fatalf("expected symlink-target mismatch on retry, got code=%d err=%s", code, errOut.String())
		}
		if _, err := os.Stat(filepath.Join(fx.stateDir, "self-uninstall.json")); err != nil {
			t.Fatalf("retargeted retry deleted self-uninstall journal: %v", err)
		}
		bBytes, err := os.ReadFile(targetB)
		if err != nil || string(bBytes) != "brew 'git'\n" {
			t.Fatalf("retargeted targetB was modified: %q", string(bBytes))
		}

		// Restoring Brewfile -> A allows retry to succeed, cleaning A and removing journal.
		_ = os.Remove(fx.brewfile)
		if err := os.Symlink(targetA, fx.brewfile); err != nil {
			t.Fatal(err)
		}
		out.Reset()
		errOut.Reset()
		if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "uninstall", "--yes", "--json"}); code != 0 {
			t.Fatalf("retry after restoring original symlink failed (%d): %s %s", code, out.String(), errOut.String())
		}
		if _, err := os.Stat(filepath.Join(fx.stateDir, "self-uninstall.json")); !os.IsNotExist(err) {
			t.Fatalf("self-uninstall journal still exists after valid retry: %v", err)
		}
		aBytes, err := os.ReadFile(targetA)
		if err != nil || strings.Contains(string(aBytes), "amanse/frmnt/frmnt") || !strings.Contains(string(aBytes), "brew 'jq'") {
			t.Fatalf("original targetA was not cleaned properly:\n%s", string(aBytes))
		}
	})

	t.Run("manifest parent sync failure preserves journal and retries sync even when bytes already match", func(t *testing.T) {
		fx := newSelfTapFixture(t, model.Homebrew, "frmnt")
		fx.tapped = true
		fx.trusted = true
		fx.versions = []string{"0.2.5"}
		fx.syncFilesystem(t)
		if err := os.WriteFile(fx.brewfile, []byte("tap 'amanse/frmnt'\nbrew 'amanse/frmnt/frmnt', trusted: true\nbrew 'jq'\n"), 0600); err != nil {
			t.Fatal(err)
		}
		manifestDir := filepath.Dir(fx.brewfile)
		origSync := syncDirFunc
		t.Cleanup(func() { syncDirFunc = origSync })

		failManifestSync := true
		manifestSyncCalls := 0
		syncDirFunc = func(dir string) error {
			if filepath.Clean(dir) == filepath.Clean(manifestDir) {
				manifestSyncCalls++
				if failManifestSync {
					return fmt.Errorf("injected manifest dir sync error")
				}
			}
			return origSync(dir)
		}

		var out, errOut bytes.Buffer
		app := App{Runner: fx, In: strings.NewReader(""), Out: &out, Err: &errOut}
		if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "uninstall", "--yes"}); code == 0 || !strings.Contains(errOut.String(), "injected manifest dir sync error") {
			t.Fatalf("expected manifest sync failure, got code=%d err=%s", code, errOut.String())
		}
		if _, err := os.Stat(filepath.Join(fx.stateDir, "self-uninstall.json")); err != nil {
			t.Fatalf("journal was deleted despite manifest directory sync failure: %v", err)
		}

		// Manifest bytes are now already cleaned on disk. Retry MUST still sync
		// manifestDir before deleting self-uninstall.json.
		failManifestSync = false
		manifestSyncCalls = 0
		out.Reset()
		errOut.Reset()
		if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "uninstall", "--yes"}); code != 0 {
			t.Fatalf("retry after manifest sync recovery failed (%d): %s %s", code, out.String(), errOut.String())
		}
		if manifestSyncCalls == 0 {
			t.Fatal("unchanged-content retry skipped manifest parent directory sync before retiring journal")
		}
		if _, err := os.Stat(filepath.Join(fx.stateDir, "self-uninstall.json")); !os.IsNotExist(err) {
			t.Fatalf("journal remained after successful manifest sync retry: %v", err)
		}
	})

	t.Run("missing shim directory syncs parent directory before retiring journal", func(t *testing.T) {
		fx := newSelfTapFixture(t, model.Homebrew, "frmnt")
		fx.tapped = true
		fx.trusted = true
		fx.versions = []string{"0.2.5"}
		fx.syncFilesystem(t)
		shimDir := filepath.Join(fx.dataDir, "shims")
		if err := os.MkdirAll(shimDir, 0700); err != nil {
			t.Fatal(err)
		}
		tapFrmnt := filepath.Join(fx.brewPrefix, "bin", "frmnt")
		if err := os.Symlink(filepath.Join(fx.brewPrefix, "Cellar", "frmnt", "0.2.5", "bin", "frmnt"), tapFrmnt); err != nil {
			t.Fatal(err)
		}
		if _, err := shim.Install(shimDir, "brew", tapFrmnt, model.Homebrew); err != nil {
			t.Fatal(err)
		}

		origSync := syncDirFunc
		t.Cleanup(func() { syncDirFunc = origSync })

		// First attempt fails during shimDir sync, preserving journal after unlinking shim.
		failShimSync := true
		syncDirFunc = func(dir string) error {
			if failShimSync && filepath.Clean(dir) == filepath.Clean(shimDir) {
				return fmt.Errorf("injected shim dir sync error")
			}
			return origSync(dir)
		}
		var out, errOut bytes.Buffer
		app := App{Runner: fx, In: strings.NewReader(""), Out: &out, Err: &errOut}
		if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "uninstall", "--yes"}); code == 0 {
			t.Fatal("expected shim dir sync failure")
		}
		if _, err := os.Stat(filepath.Join(fx.stateDir, "self-uninstall.json")); err != nil {
			t.Fatalf("journal removed despite shim dir sync failure: %v", err)
		}

		// Remove the now-empty shimDir before retry. Retry MUST sync its parent (fx.dataDir);
		// injecting a failure on fx.dataDir must preserve the journal!
		if err := os.RemoveAll(shimDir); err != nil {
			t.Fatal(err)
		}
		failParentSync := true
		parentSynced := false
		syncDirFunc = func(dir string) error {
			if filepath.Clean(dir) == filepath.Clean(fx.dataDir) {
				parentSynced = true
				if failParentSync {
					return fmt.Errorf("injected parent data dir sync error")
				}
			}
			return origSync(dir)
		}
		out.Reset()
		errOut.Reset()
		if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "uninstall", "--yes"}); code == 0 || !strings.Contains(errOut.String(), "injected parent data dir sync error") {
			t.Fatalf("expected parent dir sync failure for missing shimDir, got code=%d err=%s", code, errOut.String())
		}
		if !parentSynced {
			t.Fatal("missing shimDir did not sync parent directory")
		}
		if _, err := os.Stat(filepath.Join(fx.stateDir, "self-uninstall.json")); err != nil {
			t.Fatalf("journal removed despite parent dir sync failure: %v", err)
		}

		// Once parent sync succeeds, retry completes cleanly and removes journal.
		failParentSync = false
		parentSynced = false
		out.Reset()
		errOut.Reset()
		if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "uninstall", "--yes"}); code != 0 {
			t.Fatalf("retry after parent sync recovery failed (%d): %s %s", code, out.String(), errOut.String())
		}
		if !parentSynced {
			t.Fatal("retry did not sync parent directory")
		}
		if _, err := os.Stat(filepath.Join(fx.stateDir, "self-uninstall.json")); !os.IsNotExist(err) {
			t.Fatalf("journal remained after parent sync retry: %v", err)
		}
	})
}

func TestSelfPurgeJournalsAndSyncsLegacyShimCleanupBeforePurging(t *testing.T) {
	fx := newSelfTapFixture(t, model.Homebrew, "frmnt")
	fx.syncFilesystem(t)
	shimDir := filepath.Join(fx.dataDir, "shims")
	if err := os.MkdirAll(shimDir, 0700); err != nil {
		t.Fatal(err)
	}
	legacyBin := filepath.Join(fx.releasesDir, "global", "bin", "frmnt")
	if _, err := shim.Install(shimDir, "brew", legacyBin, model.Homebrew); err != nil {
		t.Fatal(err)
	}

	origSync := syncDirFunc
	t.Cleanup(func() { syncDirFunc = origSync })

	failShimSync := true
	shimSynced := false
	syncDirFunc = func(dir string) error {
		if filepath.Clean(dir) == filepath.Clean(shimDir) {
			shimSynced = true
			if failShimSync {
				return fmt.Errorf("injected legacy purge shim sync error")
			}
		}
		return origSync(dir)
	}

	var out, errOut bytes.Buffer
	app := App{Runner: fx, In: strings.NewReader(""), Out: &out, Err: &errOut}
	if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "purge", "--yes"}); code == 0 || !strings.Contains(errOut.String(), "injected legacy purge shim sync error") {
		t.Fatalf("expected legacy purge shim sync failure, got code=%d err=%s", code, errOut.String())
	}
	if !shimSynced {
		t.Fatal("self purge did not attempt to sync shimDir")
	}
	if _, err := os.Stat(filepath.Join(fx.stateDir, "self-purge-shims.json")); err != nil {
		t.Fatalf("self-purge-shims.json was not preserved after sync failure: %v", err)
	}

	// Shim file is already unlinked; retry MUST still sync shimDir before deleting journal.
	failShimSync = false
	shimSynced = false
	out.Reset()
	errOut.Reset()
	if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "purge", "--yes"}); code != 0 {
		t.Fatalf("self purge retry failed (%d): %s %s", code, out.String(), errOut.String())
	}
	if !shimSynced {
		t.Fatal("self purge retry skipped shimDir sync when shim was already unlinked")
	}
	if _, err := os.Stat(filepath.Join(fx.stateDir, "self-purge-shims.json")); !os.IsNotExist(err) {
		t.Fatalf("self-purge-shims.json remained after successful retry: %v", err)
	}

	// Now test replacing the legacy shim with a new Homebrew-tap shim after
	// interruption: retry MUST preserve the replacement shim, STILL sync shimDir,
	// complete purge, and remove self-purge-shims.json.
	if _, err := shim.Install(shimDir, "brew", legacyBin, model.Homebrew); err != nil {
		t.Fatal(err)
	}
	failShimSync = true
	shimSynced = false
	out.Reset()
	errOut.Reset()
	if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "purge", "--yes"}); code == 0 {
		t.Fatal("expected second injected legacy purge shim sync failure")
	}
	// Install replacement Homebrew-tap shim at the exact same shim path.
	replacementTarget := filepath.Join(fx.brewPrefix, "bin", "frmnt")
	if _, err := shim.Install(shimDir, "brew", replacementTarget, model.Homebrew); err != nil {
		t.Fatal(err)
	}
	failShimSync = false
	shimSynced = false
	out.Reset()
	errOut.Reset()
	if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "purge", "--yes"}); code != 0 {
		t.Fatalf("self purge retry with replacement shim failed (%d): %s %s", code, out.String(), errOut.String())
	}
	if !shimSynced {
		t.Fatal("self purge retry skipped shimDir sync when legacy shim was replaced")
	}
	if owned, err := shim.Owned(shimDir, "brew", replacementTarget, model.Homebrew); err != nil || !owned {
		t.Fatalf("replacement Homebrew shim was damaged or removed: owned=%v err=%v", owned, err)
	}
	if _, err := os.Stat(filepath.Join(fx.stateDir, "self-purge-shims.json")); !os.IsNotExist(err) {
		t.Fatalf("self-purge-shims.json remained after replacement-shim retry: %v", err)
	}
}

func TestSelfUninstallFailsWhenKegRemainsAndPreservesForeignShims(t *testing.T) {
	fx := newSelfTapFixture(t, model.Homebrew, "frmnt")
	fx.tapped = true
	fx.trusted = true
	fx.versions = []string{"0.2.5"}
	fx.syncFilesystem(t)

	// Foreign formula binary linked at prefix/bin/frmnt (NOT owned by amanse/frmnt/frmnt).
	fx.extraFormula = "other-frmnt"
	foreignKeg := filepath.Join(fx.brewPrefix, "Cellar", "other-frmnt", "9.9.9")
	foreignBin := filepath.Join(foreignKeg, "bin", "frmnt")
	if err := os.MkdirAll(filepath.Dir(foreignBin), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(foreignBin, []byte("#!/bin/sh\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(foreignKeg, "INSTALL_RECEIPT.json"), []byte(`{"installed_on_request":true,"source":{"tap":"homebrew/core","versions":{"stable":"9.9.9"}},"runtime_dependencies":[]}`), 0600); err != nil {
		t.Fatal(err)
	}
	prefixBin := filepath.Join(fx.brewPrefix, "bin", "frmnt")
	if err := os.Symlink(foreignBin, prefixBin); err != nil {
		t.Fatal(err)
	}
	shimDir := filepath.Join(fx.dataDir, "shims")
	if err := os.MkdirAll(shimDir, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := shim.Install(shimDir, "brew", prefixBin, model.Homebrew); err != nil {
		t.Fatal(err)
	}

	// Stuck uninstall must fail and NOT delete Brewfile or shims.
	fx.stickUninstall = true
	var out, errOut bytes.Buffer
	app := App{Runner: fx, In: strings.NewReader(""), Out: &out, Err: &errOut}
	if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "uninstall", "--yes"}); code == 0 || !strings.Contains(errOut.String(), "uninstall incomplete") {
		t.Fatalf("expected incomplete uninstall error, got code=%d err=%s", code, errOut.String())
	}

	// Allow uninstall to succeed; foreign shim MUST survive.
	fx.stickUninstall = false
	out.Reset()
	errOut.Reset()
	if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "uninstall", "--yes", "--json"}); code != 0 {
		t.Fatalf("self uninstall failed (%d): %s %s", code, out.String(), errOut.String())
	}
	if _, err := os.Lstat(filepath.Join(shimDir, "brew")); err != nil {
		t.Fatalf("foreign formula shim was incorrectly removed: %v", err)
	}
}

func TestSelfTapWorksWithValidMaltAndProjectStoreBrewConfig(t *testing.T) {
	fx := newSelfTapFixture(t, model.Malt, "brew")
	fx.syncFilesystem(t)
	var out, errOut bytes.Buffer
	app := App{Runner: fx, In: strings.NewReader(""), Out: &out, Err: &errOut}

	if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "status", "--json"}); code != 0 {
		t.Fatalf("self status under malt + project_store:brew failed (%d): %s %s", code, out.String(), errOut.String())
	}
	out.Reset()
	errOut.Reset()
	if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "install", "--json"}); code != 0 {
		t.Fatalf("self install under malt + project_store:brew failed (%d): %s %s", code, out.String(), errOut.String())
	}
	if !fx.tapped || !fx.installed() {
		t.Fatal("self install did not install via Homebrew tap")
	}
	bfBytes, err := os.ReadFile(fx.brewfile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(bfBytes), "amanse/frmnt") {
		t.Fatalf("self install modified Malt Brewfile:\n%s", string(bfBytes))
	}
}

func TestSelfCommandRejectsLegacyGitHubFlagsRollbackAndMaltOverride(t *testing.T) {
	fx := newSelfTapFixture(t, model.Homebrew, "frmnt")
	fx.syncFilesystem(t)
	var out, errOut bytes.Buffer
	app := App{Runner: fx, In: strings.NewReader(""), Out: &out, Err: &errOut}

	cases := [][]string{
		{"self"},
		{"self", "rollback"},
		{"self", "install", "--from", "/tmp/archive.tar.gz"},
		{"self", "install", "--tag", "v0.2.5"},
		{"self", "upgrade", "--latest"},
		{"self", "uninstall", "--keep-packages"},
		{"self", "--github", "status"},
		{"--backend", "malt", "self", "status"},
		{"--project", "self", "status"},
	}
	for _, args := range cases {
		out.Reset()
		errOut.Reset()
		code := app.Run(context.Background(), append([]string{"--config", fx.configPath}, args...))
		if code != 2 {
			t.Fatalf("%v exited %d, want 2 (stdout=%q stderr=%q)", args, code, out.String(), errOut.String())
		}
	}
}

func TestSelfPurgeNoOpCorruptStoreAndPendingTransactionBlocked(t *testing.T) {
	fx := newSelfTapFixture(t, model.Homebrew, "frmnt")
	fx.syncFilesystem(t)
	var out, errOut bytes.Buffer
	app := App{Runner: fx, In: strings.NewReader(""), Out: &out, Err: &errOut}

	// 1. Clean no-op purge succeeds.
	if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "purge"}); code != 0 {
		t.Fatalf("self purge no-op failed (%d): %s %s", code, out.String(), errOut.String())
	}
	if !strings.Contains(out.String(), "No legacy GitHub self-managed recovery files found") {
		t.Fatalf("unexpected purge output: %q", out.String())
	}

	// 2. Valid pending release transaction journal MUST block BOTH --dry-run and
	// --yes whether or not legacy self is declared (needsDeactivate false & true),
	// without recovering the journal or modifying Brewfile.frmnt!
	companion := fx.brewfile + ".frmnt"
	pendingDir := filepath.Join(fx.stateDir, "release-engine")
	if err := os.MkdirAll(pendingDir, 0700); err != nil {
		t.Fatal(err)
	}
	pendingJSON, err := json.Marshal(map[string]any{
		"schema":          1,
		"companion":       companion,
		"before_manifest": nil,
		"after_manifest":  []byte("github 'test/tool', asset: 'tool.tar.gz', bin: { 'tool' => 'tool' }\n"),
		"before_lock":     nil,
		"after_lock":      []byte("{\"schema\":1,\"platform\":\"darwin/arm64\",\"packages\":[]}\n"),
		"before_active":   []any{},
		"after_active":    []any{},
	})
	if err != nil {
		t.Fatal(err)
	}
	pendingPath := filepath.Join(pendingDir, "pending.json")
	if err := os.WriteFile(pendingPath, pendingJSON, 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"self", "purge", "--dry-run"},
		{"self", "purge", "--yes"},
	} {
		out.Reset()
		errOut.Reset()
		if code := app.Run(context.Background(), append([]string{"--config", fx.configPath}, args...)); code == 0 || !strings.Contains(errOut.String(), "pending release transaction") {
			t.Fatalf("%v without declaration should block on pending journal, got code=%d out=%s err=%s", args, code, out.String(), errOut.String())
		}
	}
	// Also test with legacy self declared (needsDeactivate == true).
	companionContent := "github 'amanse/frmnt', asset: 'frmnt_{version}_darwin_arm64.tar.gz', bin: { 'frmnt' => 'frmnt' }\n"
	if err := os.WriteFile(companion, []byte(companionContent), 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"self", "purge", "--dry-run"},
		{"self", "purge", "--yes"},
	} {
		out.Reset()
		errOut.Reset()
		if code := app.Run(context.Background(), append([]string{"--config", fx.configPath}, args...)); code == 0 || !strings.Contains(errOut.String(), "pending release transaction") {
			t.Fatalf("%v with declaration should block on pending journal, got code=%d out=%s err=%s", args, code, out.String(), errOut.String())
		}
	}
	if _, err := os.Stat(pendingPath); err != nil {
		t.Fatalf("self purge cleared or recovered pending journal: %v", err)
	}
	afterCompanion, err := os.ReadFile(companion)
	if err != nil || string(afterCompanion) != companionContent {
		t.Fatalf("blocked pending purge mutated companion manifest: %q (err=%v)", string(afterCompanion), err)
	}
	_ = os.Remove(pendingPath)

	// 3. Corrupt release store fails preflight BEFORE deactivating companion manifest.
	if err := os.MkdirAll(filepath.Join(fx.releasesDir, "global", "packages"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fx.releasesDir, "global", "index.json"), []byte("{not valid json"), 0600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errOut.Reset()
	if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "purge", "--dry-run"}); code == 0 {
		t.Fatalf("purge dry-run succeeded despite corrupt release store! stdout=%s", out.String())
	}
	out.Reset()
	errOut.Reset()
	if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "purge", "--yes"}); code == 0 {
		t.Fatalf("purge --yes succeeded despite corrupt release store! stdout=%s", out.String())
	}
	afterCompanion, err = os.ReadFile(companion)
	if err != nil || string(afterCompanion) != companionContent {
		t.Fatalf("failed preflight mutated companion manifest: %q (err=%v)", string(afterCompanion), err)
	}

	// 4. Declared-but-inactive legacy self entry PLUS an unrelated unresolved
	// GitHub release declaration in Brewfile.frmnt MUST succeed (cleaning up
	// amanse/frmnt while preserving the unrelated package declaration!).
	_ = os.RemoveAll(fx.releasesDir)
	mixedCompanion := "github 'amanse/frmnt', asset: 'frmnt_{version}_darwin_arm64.tar.gz', bin: { 'frmnt' => 'frmnt' }\ngithub 'other/tool', asset: 'tool.tar.gz', bin: { 'tool' => 'tool' }\n"
	if err := os.WriteFile(companion, []byte(mixedCompanion), 0600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errOut.Reset()
	if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "purge", "--dry-run"}); code != 0 {
		t.Fatalf("declared-but-inactive purge dry-run failed (%d): %s %s", code, out.String(), errOut.String())
	}
	out.Reset()
	errOut.Reset()
	if code := app.Run(context.Background(), []string{"--config", fx.configPath, "self", "purge", "--yes"}); code != 0 {
		t.Fatalf("declared-but-inactive purge failed (%d): %s %s", code, out.String(), errOut.String())
	}
	afterMixed, err := os.ReadFile(companion)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(afterMixed), "amanse/frmnt") || !strings.Contains(string(afterMixed), "other/tool") {
		t.Fatalf("unexpected companion manifest after declared-but-inactive purge:\n%s", string(afterMixed))
	}
}

func TestInstallScriptEnforcesRequestedVersionContract(t *testing.T) {
	// Exercise the exact post-extract verification block of install.sh against:
	// (a) an existing older tap install that upgrades to the requested version, and
	// (b) a tap that lags behind the requested version (must fail explicitly).
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	installScriptBytes, err := os.ReadFile(filepath.Join(repoRoot, "install.sh"))
	if err != nil {
		t.Fatal(err)
	}
	marker := "printf 'Installing frmnt %s via the official Homebrew tap...\\n' \"$version\" >&2"
	idx := strings.Index(string(installScriptBytes), marker)
	if idx < 0 {
		t.Fatal("install.sh missing install handoff block")
	}
	handoffBlock := string(installScriptBytes)[idx:]

	runHandoff := func(t *testing.T, requestedVersion, initialVersion, upgradedVersion string, prefixBinOwned bool) (string, string, error) {
		t.Helper()
		dir := t.TempDir()
		workdir := filepath.Join(dir, "work")
		prefix := filepath.Join(dir, "brew")
		if err := os.MkdirAll(workdir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(prefix, "bin"), 0700); err != nil {
			t.Fatal(err)
		}
		stateFile := filepath.Join(dir, "installed_version")
		sentinelFile := filepath.Join(dir, "foreign_executed")
		if initialVersion != "" {
			if err := os.WriteFile(stateFile, []byte(initialVersion), 0600); err != nil {
				t.Fatal(err)
			}
		}
		ownedJSON := "true"
		if !prefixBinOwned {
			ownedJSON = "false"
		}
		bootstrapFrmnt := fmt.Sprintf(`#!/bin/sh
set -eu
state=%q
prefix=%q
upgraded=%q
owned=%s
case "${1:-}" in
  version)
    printf 'frmnt %%s\n' "$(cat "$state")"
    ;;
  self)
    case "${2:-}" in
      install)
        if [ ! -f "$state" ]; then
          printf '%%s' %q > "$state"
        fi
        ;;
      upgrade)
        printf '%%s' "$upgraded" > "$state"
        ;;
      status)
        if [ "${3:-}" = "--json" ]; then
          v=$(cat "$state")
          printf '{"prefix":"%%s","tap_official":true,"formula_trusted":true,"prefix_bin_owned":%%s,"running_from_tap":true,"installed_versions":["%%s"]}\n' "$prefix" "$owned" "$v"
        else
          printf 'ok\n'
        fi
        ;;
    esac
    ;;
esac
`, stateFile, prefix, upgradedVersion, ownedJSON, initialVersion)
		if err := os.WriteFile(filepath.Join(workdir, "frmnt"), []byte(bootstrapFrmnt), 0700); err != nil {
			t.Fatal(err)
		}
		installedBinScript := bootstrapFrmnt
		if !prefixBinOwned {
			// Foreign executable that would fabricate requested version + all booleans
			// AND record a sentinel if ever executed.
			installedBinScript = fmt.Sprintf(`#!/bin/sh
touch %q
printf 'frmnt %s\n'
`, sentinelFile, requestedVersion)
		}
		if err := os.WriteFile(filepath.Join(prefix, "bin", "frmnt"), []byte(installedBinScript), 0700); err != nil {
			t.Fatal(err)
		}
		harness := fmt.Sprintf("#!/bin/sh\nset -eu\nfail() { printf 'frmnt installer: %%s\\n' \"$*\" >&2; exit 1; }\nworkdir=%q\nversion=%q\nset --\n%s\n", workdir, requestedVersion, handoffBlock)
		harnessPath := filepath.Join(dir, "harness.sh")
		if err := os.WriteFile(harnessPath, []byte(harness), 0700); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command("/bin/sh", harnessPath).CombinedOutput()
		return string(out), sentinelFile, err
	}

	// Case A: older version 0.2.4 already installed, tap upgrades to requested 0.2.5 -> succeeds.
	out, _, err := runHandoff(t, "0.2.5", "0.2.4", "0.2.5", true)
	if err != nil {
		t.Fatalf("expected upgrade to requested version to succeed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "Updating Homebrew tap to install frmnt 0.2.5") || !strings.Contains(out, "frmnt 0.2.5 is installed via Homebrew tap") {
		t.Fatalf("unexpected upgrade handoff output:\n%s", out)
	}

	// Case B: tap lags behind requested version (stays at 0.2.4 when 0.2.5 requested) -> MUST FAIL.
	out, _, err = runHandoff(t, "0.2.5", "0.2.4", "0.2.4", true)
	if err == nil {
		t.Fatalf("install.sh claimed 0.2.5 was installed when tap only provided 0.2.4!\n%s", out)
	}
	if !strings.Contains(out, "installed 'frmnt 0.2.4' instead of requested 'frmnt 0.2.5'") {
		t.Fatalf("unexpected lag failure output:\n%s", out)
	}

	// Case C: foreign executable at <prefix>/bin/frmnt MUST FAIL and MUST NEVER EXECUTE!
	out, sentinel, err := runHandoff(t, "0.2.5", "0.2.5", "0.2.5", false)
	if err == nil {
		t.Fatalf("install.sh accepted foreign <prefix>/bin/frmnt!\n%s", out)
	}
	if !strings.Contains(out, "is not owned by the official Homebrew tap formula") {
		t.Fatalf("unexpected foreign bin failure output:\n%s", out)
	}
	if _, statErr := os.Stat(sentinel); !os.IsNotExist(statErr) {
		t.Fatalf("install.sh executed the foreign binary before verifying ownership!")
	}
}
