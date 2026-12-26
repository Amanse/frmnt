package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"frmnt/internal/backend/mutate"
	"frmnt/internal/config"
	"frmnt/internal/manifest"
	"frmnt/internal/model"
	"frmnt/internal/plan"
	"frmnt/internal/progress"
	"frmnt/internal/releasemanifest"
	"frmnt/internal/shim"
	"frmnt/internal/state"
)

const (
	selfTapName     = "amanse/frmnt"
	selfFormulaName = "amanse/frmnt/frmnt"
	selfTapURL      = "https://github.com/amanse/homebrew-frmnt.git"
)

var (
	selfTapID         = model.ID{Kind: model.Tap, Name: selfTapName}
	selfFormulaID     = model.ID{Kind: model.Formula, Name: selfFormulaName}
	systemBrewEnvPath = "/etc/homebrew/brew.env"
	syncDirFunc       = syncDirPath
)

type selfStatusReport struct {
	Running           string   `json:"running"`
	Resolved          string   `json:"resolved,omitempty"`
	Version           string   `json:"version"`
	Source            string   `json:"source"`
	Tap               string   `json:"tap"`
	Formula           string   `json:"formula"`
	Prefix            string   `json:"prefix"`
	Verified          bool     `json:"verified"`
	TapInstalled      bool     `json:"tap_installed"`
	TapOfficial       bool     `json:"tap_official,omitempty"`
	FormulaInstalled  bool     `json:"formula_installed"`
	FormulaTrusted    bool     `json:"formula_trusted,omitempty"`
	InstalledVersions []string `json:"installed_versions,omitempty"`
	RunningFromTap    bool     `json:"running_from_tap"`
	PrefixBinOwned    bool     `json:"prefix_bin_owned,omitempty"`
	BrewfilePath      string   `json:"brewfile,omitempty"`
	TapDeclared       bool     `json:"tap_declared,omitempty"`
	FormulaDeclared   bool     `json:"formula_declared,omitempty"`
	LegacyGitHub      bool     `json:"legacy_github_present,omitempty"`
}

type selfActionReport struct {
	Action           string   `json:"action"`
	DryRun           bool     `json:"dry_run,omitempty"`
	Tap              string   `json:"tap"`
	Formula          string   `json:"formula"`
	Prefix           string   `json:"prefix"`
	Tapped           bool     `json:"tapped,omitempty"`
	Trusted          bool     `json:"trusted,omitempty"`
	Installed        bool     `json:"installed,omitempty"`
	Upgraded         bool     `json:"upgraded,omitempty"`
	Uninstalled      bool     `json:"uninstalled,omitempty"`
	ResumedCleanup   bool     `json:"resumed_cleanup,omitempty"`
	AlreadyCurrent   bool     `json:"already_current,omitempty"`
	BeforeVersions   []string `json:"before_versions,omitempty"`
	AfterVersions    []string `json:"after_versions,omitempty"`
	RetainedVersions []string `json:"retained_versions,omitempty"`
	ManifestChanged  bool     `json:"manifest_changed,omitempty"`
	ShimsRemoved     []string `json:"shims_removed,omitempty"`
}

type selfShimRecord struct {
	Name    string        `json:"name"`
	Path    string        `json:"path"`
	Backend model.Backend `json:"backend"`
}

type selfUninstallJournal struct {
	Schema         int              `json:"schema"`
	Prefix         string           `json:"prefix"`
	Brewfile       string           `json:"brewfile,omitempty"`
	BrewfileTarget string           `json:"brewfile_target,omitempty"`
	ShimDir        string           `json:"shim_dir"`
	Shims          []selfShimRecord `json:"shims,omitempty"`
}

// selfBrewConfig derives an operation-scoped Homebrew configuration targeting
// the configured system Homebrew prefix even when Malt manages regular packages
// (including valid configs with backend: malt and project_store: brew).
func selfBrewConfig(cfg config.Config) (config.Config, error) {
	brewCfg := cfg
	brewCfg.Backend = model.Homebrew
	brewCfg.StoreSourceBrewExecutable = ""
	if brewCfg.ProjectStore == string(model.Homebrew) {
		brewCfg.ProjectStore = "frmnt"
	}
	if err := brewCfg.Validate(); err != nil {
		return config.Config{}, err
	}
	return brewCfg, nil
}

func (a App) selfCommand(ctx context.Context, cfg config.Config, o options) int {
	if o.Project || o.Projects {
		return a.fail(errors.New("self management is global-only"), 2)
	}
	if o.Kind == "github" {
		return a.fail(errors.New("frmnt self manages the official Homebrew tap formula (amanse/frmnt/frmnt) and does not use --github"), 2)
	}
	if o.Backend != "" && o.Backend != model.Homebrew {
		return a.fail(errors.New("frmnt self manages the official Homebrew tap formula (amanse/frmnt/frmnt) and requires the Homebrew backend"), 2)
	}
	if len(o.Args) != 1 {
		return a.fail(errors.New("self requires status, install, upgrade, uninstall or purge"), 2)
	}
	if o.SelfFrom != "" || o.GitHubTag != "" || o.Latest || o.KeepPackages || o.GitHubAsset != "" || len(o.GitHubBins) > 0 || o.GitHubSHA256 != "" || o.GitHubChecksums != "" {
		return a.fail(errors.New("frmnt self manages the official Homebrew tap formula (amanse/frmnt/frmnt) and does not accept GitHub release flags"), 2)
	}
	action := o.Args[0]
	switch action {
	case "rollback":
		return a.fail(errors.New("frmnt self uses the Homebrew tap (amanse/frmnt/frmnt), which does not support automatic rollback"), 2)
	case "purge":
		return a.purgeLegacySelf(ctx, cfg, o)
	case "status", "install", "upgrade", "uninstall":
	default:
		return a.fail(fmt.Errorf("unsupported self command %s", action), 2)
	}
	if a.Runner == nil {
		return a.fail(errors.New("native command runner required"), 1)
	}
	brewCfg, err := selfBrewConfig(cfg)
	if err != nil {
		return a.fail(err, 2)
	}
	switch action {
	case "status":
		return a.selfStatus(ctx, cfg, brewCfg, o)
	case "install":
		return a.selfInstall(ctx, cfg, brewCfg, o)
	case "upgrade":
		return a.selfUpgrade(ctx, cfg, brewCfg, o)
	case "uninstall":
		return a.selfUninstall(ctx, cfg, brewCfg, o)
	default:
		return a.fail(fmt.Errorf("unsupported self command %s", action), 2)
	}
}

func findSelfInventory(snapshot model.Snapshot) (tapInstalled bool, formulaInstalled bool, versions []string) {
	for _, pkg := range snapshot.Packages {
		switch pkg.ID {
		case selfTapID:
			tapInstalled = true
		case selfFormulaID:
			formulaInstalled = true
			versions = append([]string(nil), pkg.Versions...)
		}
	}
	return tapInstalled, formulaInstalled, versions
}

func selfBrewfilePath(cfg config.Config, o options) string {
	if o.File != "" {
		return o.File
	}
	if cfg.Backend == model.Homebrew {
		return cfg.Paths.Brewfile
	}
	return ""
}

// ambientGitEnv returns the inherited environment with only repository-path
// variables stripped so an enclosing workspace repo does not interfere.
func ambientGitEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		switch k {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_INDEX_FILE":
			continue
		}
		env = append(env, kv)
	}
	return env
}

// homebrewGitEnv mirrors Homebrew's filtered environment allowlist, stripping
// both GIT_CONFIG_* and XDG_CONFIG_HOME (as well as other unwhitelisted vars)
// so neither GIT_CONFIG_GLOBAL=/dev/null nor XDG_CONFIG_HOME=/empty can hide
// hostile rules in ~/.gitconfig or ~/.config/git/config.
func homebrewGitEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		switch {
		case k == "HOME", k == "PATH", k == "USER", k == "LOGNAME",
			k == "TMPDIR", k == "SHELL", k == "TERM", k == "LANG", k == "TZ",
			strings.HasPrefix(k, "LC_"):
			env = append(env, kv)
		}
	}
	return env
}

// readBrewEnvFile parses one Homebrew brew.env file matching Homebrew's Bash
// `while read -r line` loader:
//   - Any NUL byte in the file causes fail-closed rejection (macOS /bin/bash
//     truncates `read -r` at NUL, which could otherwise conceal an executable).
//   - Only newline-terminated lines are processed (an unterminated final line
//     is ignored by `while read -r`).
//   - Leading and trailing default-IFS horizontal whitespace (' ' and '\t') is
//     trimmed from each line, while carriage returns and quotes stay literal.
//   - Only lines starting with HOMEBREW_GIT_PATH= or HOMEBREW_XDG_CONFIG_HOME=
//     are accepted (ignoring comments and `export ...` lines).
func readBrewEnvFile(path string) (gitPath string, xdgDir string, ok bool, err error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", "", false, nil
		}
		return "", "", false, fmt.Errorf("read brew.env %s: %w", path, err)
	}
	if bytes.IndexByte(raw, 0) >= 0 {
		return "", "", false, fmt.Errorf("brew.env %s contains NUL byte", path)
	}
	text := string(raw)
	lastNL := strings.LastIndexByte(text, '\n')
	if lastNL < 0 {
		return "", "", true, nil
	}
	for _, line := range strings.Split(text[:lastNL], "\n") {
		line = strings.Trim(line, " \t")
		if strings.HasPrefix(line, "HOMEBREW_GIT_PATH+=") || strings.HasPrefix(line, "HOMEBREW_XDG_CONFIG_HOME+=") {
			return "", "", false, fmt.Errorf("brew.env %s uses unsupported append assignment syntax", path)
		}
		if v, found := strings.CutPrefix(line, "HOMEBREW_GIT_PATH="); found {
			gitPath = v
		} else if v, found := strings.CutPrefix(line, "HOMEBREW_XDG_CONFIG_HOME="); found {
			xdgDir = v
		}
	}
	return gitPath, xdgDir, true, nil
}

// parseBrewEnvFiles mirrors Homebrew's brew.env loading order:
//  1. system /etc/homebrew/brew.env
//  2. prefix <brewPrefix>/etc/homebrew/brew.env
//  3. dynamically selected user brew.env files (~/.homebrew/brew.env,
//     ~/.config/homebrew/brew.env, and <dir>/homebrew/brew.env for every
//     HOMEBREW_XDG_CONFIG_HOME / XDG_CONFIG_HOME observed in env, system,
//     or prefix configuration).
//
// Inherited path environment variables are preserved byte-for-byte without
// whitespace trimming, matching Homebrew's literal path lookup.
func parseBrewEnvFiles(brewPrefix string) (gitPaths []string, xdgDirs []string, err error) {
	seenGit := map[string]bool{}
	seenXDG := map[string]bool{}
	seenFile := map[string]bool{}
	addGit := func(p string) {
		if p != "" && !seenGit[p] {
			seenGit[p] = true
			gitPaths = append(gitPaths, p)
		}
	}
	addXDG := func(d string) {
		if d != "" && !seenXDG[d] {
			seenXDG[d] = true
			xdgDirs = append(xdgDirs, d)
		}
	}
	inspectFile := func(path string) error {
		if path == "" || seenFile[path] {
			return nil
		}
		seenFile[path] = true
		g, x, ok, readErr := readBrewEnvFile(path)
		if readErr != nil {
			return readErr
		}
		if !ok {
			return nil
		}
		addGit(g)
		addXDG(x)
		return nil
	}

	if hxdg := os.Getenv("HOMEBREW_XDG_CONFIG_HOME"); hxdg != "" {
		addXDG(hxdg)
	}
	// 1. System brew.env
	if err := inspectFile(systemBrewEnvPath); err != nil {
		return nil, nil, err
	}
	// 2. Prefix brew.env
	if brewPrefix != "" {
		if prefix, err := filepath.EvalSymlinks(brewPrefix); err == nil {
			if err := inspectFile(filepath.Join(prefix, "etc", "homebrew", "brew.env")); err != nil {
				return nil, nil, err
			}
		} else {
			if err := inspectFile(filepath.Join(brewPrefix, "etc", "homebrew", "brew.env")); err != nil {
				return nil, nil, err
			}
		}
	}
	// 3. Dynamically selected user brew.env files (fixed-point loop up to 4
	// rounds so prefix/system HOMEBREW_XDG_CONFIG_HOME selections are parsed).
	// Use rawJoinPath rather than filepath.Join so symlink/.. segments match
	// Homebrew's literal string concatenation and kernel path resolution.
	if home := os.Getenv("HOME"); home != "" {
		if err := inspectFile(rawJoinPath(home, ".homebrew/brew.env")); err != nil {
			return nil, nil, err
		}
		if err := inspectFile(rawJoinPath(home, ".config/homebrew/brew.env")); err != nil {
			return nil, nil, err
		}
	}
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		if err := inspectFile(rawJoinPath(xdg, "homebrew/brew.env")); err != nil {
			return nil, nil, err
		}
	}
	for round := 0; round < 4; round++ {
		before := len(seenFile)
		currentXDG := append([]string(nil), xdgDirs...)
		for _, dir := range currentXDG {
			if err := inspectFile(rawJoinPath(dir, "homebrew/brew.env")); err != nil {
				return nil, nil, err
			}
		}
		if len(seenFile) == before {
			break
		}
	}
	return gitPaths, xdgDirs, nil
}

// homebrewGitEnvs returns every Git environment Homebrew may actually run
// under: Homebrew's strictly filtered environment (no GIT_CONFIG_*, no
// XDG_CONFIG_HOME), the ambient environment (if unfiltered), and any
// HOMEBREW_XDG_CONFIG_HOME override from env or brew.env.
func homebrewGitEnvs(brewPrefix string) ([][]string, error) {
	base := homebrewGitEnv()
	envs := [][]string{base, ambientGitEnv()}
	_, xdgDirs, err := parseBrewEnvFiles(brewPrefix)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, dir := range xdgDirs {
		if dir == "" || seen[dir] {
			continue
		}
		seen[dir] = true
		e := append([]string(nil), base...)
		e = append(e, "XDG_CONFIG_HOME="+dir)
		envs = append(envs, e)
	}
	return envs, nil
}

// cleanGitEnv isolates git config parsing to an explicit --file path.
func cleanGitEnv() []string {
	env := homebrewGitEnv()
	env = append(env,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_COUNT=0",
		"GIT_CONFIG_PARAMETERS=",
	)
	return env
}

func rawJoinPath(dir, name string) string {
	if dir == "" {
		return name
	}
	if strings.HasSuffix(dir, "/") {
		return dir + name
	}
	return dir + "/" + name
}

// rawAbsPath anchors a relative path to the current working directory without
// calling filepath.Clean, preserving symlink/.. components for kernel lookup.
func rawAbsPath(p string) (string, error) {
	if filepath.IsAbs(p) {
		return p, nil
	}
	wd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	return rawJoinPath(wd, p), nil
}

// lookupExecutableInPath mirrors Bash `type -P` for a bare command name,
// scanning literal colon-separated PATH entries without trimming whitespace
// or lexically collapsing symlink/.. segments.
func lookupExecutableInPath(name, pathEnv string) (string, bool) {
	if name == "" || pathEnv == "" {
		return "", false
	}
	for _, dir := range strings.Split(pathEnv, ":") {
		candidate := rawJoinPath(dir, name)
		info, err := os.Stat(candidate)
		if err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0111 != 0 {
			if abs, absErr := rawAbsPath(candidate); absErr == nil {
				return abs, true
			}
			return candidate, true
		}
	}
	return "", false
}

// resolveHomebrewGitPaths resolves a HOMEBREW_GIT_PATH value the same way
// Homebrew's select_tool does: bare names (no '/') are looked up in
// HOMEBREW_PATH (when set) and PATH via literal `type -P` search rather than
// CWD, while path-containing values preserve their raw path segments and
// symlink path so kernel resolution and argv[0] match Homebrew's invocation.
func resolveHomebrewGitPaths(p string) []string {
	if p == "" {
		return nil
	}
	if strings.ContainsRune(p, '/') {
		if abs, err := rawAbsPath(p); err == nil {
			return []string{abs}
		}
		return []string{p}
	}
	var out []string
	seen := map[string]bool{}
	for _, search := range []string{os.Getenv("HOMEBREW_PATH"), os.Getenv("PATH")} {
		if found, ok := lookupExecutableInPath(p, search); ok && !seen[found] {
			seen[found] = true
			out = append(out, found)
		}
	}
	return out
}

// homebrewGitCandidates returns every Git executable Homebrew may select for
// fetching (HOMEBREW_GIT_PATH from env or brew.env, brewed Git under the
// configured prefix, and /usr/bin/git), preserving each configured path so
// kernel symlink/.. resolution and argv[0]-sensitive wrappers match Homebrew.
func homebrewGitCandidates(brewPrefix string) ([]string, error) {
	var candidates []string
	seen := map[string]bool{}
	addPath := func(p string, required bool) error {
		if p == "" {
			return nil
		}
		resolved, err := filepath.EvalSymlinks(p)
		if err != nil {
			if required {
				return fmt.Errorf("resolve git executable %s: %w", p, err)
			}
			return nil
		}
		info, err := os.Stat(resolved)
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
			if required {
				return fmt.Errorf("git executable %s is not executable", p)
			}
			return nil
		}
		execPath := p
		if abs, absErr := rawAbsPath(p); absErr == nil {
			execPath = abs
		}
		if !seen[execPath] {
			seen[execPath] = true
			candidates = append(candidates, execPath)
		}
		return nil
	}
	addConfigured := func(p string, required bool) error {
		if p == "" {
			return nil
		}
		resolvedPaths := resolveHomebrewGitPaths(p)
		if len(resolvedPaths) == 0 {
			if required {
				return fmt.Errorf("git executable %s not found in PATH", p)
			}
			return nil
		}
		for _, rp := range resolvedPaths {
			if err := addPath(rp, required); err != nil {
				return err
			}
		}
		return nil
	}
	if envGit := os.Getenv("HOMEBREW_GIT_PATH"); envGit != "" {
		if err := addConfigured(envGit, true); err != nil {
			return nil, err
		}
	}
	brewEnvGitPaths, _, err := parseBrewEnvFiles(brewPrefix)
	if err != nil {
		return nil, err
	}
	for _, p := range brewEnvGitPaths {
		// Homebrew treats brew.env values literally (quotes are not stripped)
		// and only uses HOMEBREW_GIT_PATH when that literal path/command is executable.
		_ = addConfigured(p, false)
	}
	if brewPrefix != "" {
		_ = addPath(filepath.Join(brewPrefix, "opt", "git", "bin", "git"), false)
		_ = addPath(filepath.Join(brewPrefix, "bin", "git"), false)
	}
	if err := addPath("/usr/bin/git", true); err != nil {
		return nil, err
	}
	return candidates, nil
}

func runGitURLCheck(gitBin string, env []string, dir string, args ...string) (string, error) {
	cmd := exec.Command(gitBin, args...)
	cmd.Dir = dir
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%s %s: %w (%s)", gitBin, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}

// verifyOfficialTapFetchEnv verifies that neither Homebrew's filtered Git
// environment (with GIT_CONFIG_* stripped), the ambient environment, brewed
// Git executables, nor prefix-scoped etc/gitconfig redirects official tap URLs.
func verifyOfficialTapFetchEnv(brewPrefix string) error {
	candidates, err := homebrewGitCandidates(brewPrefix)
	if err != nil {
		return err
	}
	var prefixEtcArgs []string
	if brewPrefix != "" {
		if prefix, err := filepath.EvalSymlinks(brewPrefix); err == nil {
			etcCfg := filepath.Join(prefix, "etc", "gitconfig")
			if info, err := os.Stat(etcCfg); err == nil && info.Mode().IsRegular() {
				prefixEtcArgs = []string{"-c", "include.path=" + etcCfg}
			}
		}
	}
	envs, err := homebrewGitEnvs(brewPrefix)
	if err != nil {
		return err
	}
	for _, gitBin := range candidates {
		for _, env := range envs {
			args := append([]string{}, prefixEtcArgs...)
			args = append(args, "ls-remote", "--get-url", selfTapURL)
			effective, err := runGitURLCheck(gitBin, env, os.TempDir(), args...)
			if err != nil {
				return fmt.Errorf("verify effective git fetch URL: %w", err)
			}
			if err := validateOfficialTapURL(effective); err != nil {
				return fmt.Errorf("git configuration redirects official tap fetch (%s -> %s): %w", selfTapURL, effective, err)
			}
		}
	}
	return nil
}

// strictWithinDir verifies that resolved path lies physically inside resolved
// root using filesystem identity (os.SameFile) and exact lexical relative path
// without unconditional case folding, so distinct case-sensitive sibling
// directories (e.g. /vol/Homebrew vs /vol/homebrew) never conflate.
func strictWithinDir(root, path string) bool {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	if !filepath.IsAbs(root) || !filepath.IsAbs(path) {
		return false
	}
	rootInfo, err := os.Stat(root)
	if err != nil || !rootInfo.IsDir() {
		return false
	}
	for at := path; ; at = filepath.Dir(at) {
		if info, err := os.Stat(at); err == nil && os.SameFile(rootInfo, info) {
			return true
		}
		parent := filepath.Dir(at)
		if parent == at {
			return false
		}
	}
}

// verifyNativeBrewIdentity establishes formula-independent native backend
// identity before any trust grant or receipt fallback: the configured brew
// executable must physically reside at <prefix>/bin/brew and report the exact
// configured prefix.
func verifyNativeBrewIdentity(ctx context.Context, brewCfg config.Config, runner model.Runner) error {
	prefix, err := filepath.EvalSymlinks(brewCfg.Brew.Prefix)
	if err != nil {
		return fmt.Errorf("resolve Homebrew prefix: %w", err)
	}
	prefixInfo, err := os.Stat(prefix)
	if err != nil || !prefixInfo.IsDir() {
		return fmt.Errorf("Homebrew prefix %s is not a directory", brewCfg.Brew.Prefix)
	}
	exe, err := filepath.EvalSymlinks(brewCfg.Brew.Executable)
	if err != nil {
		return fmt.Errorf("resolve Homebrew executable: %w", err)
	}
	exeInfo, err := os.Stat(exe)
	if err != nil || !exeInfo.Mode().IsRegular() || exeInfo.Mode().Perm()&0111 == 0 {
		return fmt.Errorf("Homebrew executable %s is not an executable file", brewCfg.Brew.Executable)
	}
	expected, err := filepath.EvalSymlinks(filepath.Join(brewCfg.Brew.Prefix, "bin", "brew"))
	if err != nil {
		return fmt.Errorf("resolve prefix brew executable: %w", err)
	}
	if !strictWithinDir(prefix, exe) || exe != expected || filepath.Base(exe) != "brew" {
		return errors.New("Homebrew executable does not belong to configured prefix")
	}
	r, err := runner.Run(ctx, model.Command{
		Executable: brewCfg.Brew.Executable,
		Args:       []string{"--prefix"},
		Env:        brewSelfEnv(),
	})
	if err != nil {
		return fmt.Errorf("query Homebrew prefix: %w", err)
	}
	nativePrefix, err := filepath.EvalSymlinks(strings.TrimSpace(string(r.Stdout)))
	if err != nil {
		return fmt.Errorf("Homebrew reports invalid prefix %q: %w", strings.TrimSpace(string(r.Stdout)), err)
	}
	nativeInfo, err := os.Stat(nativePrefix)
	if err != nil || !os.SameFile(prefixInfo, nativeInfo) {
		return fmt.Errorf("Homebrew reports prefix %q, expected %q", strings.TrimSpace(string(r.Stdout)), brewCfg.Brew.Prefix)
	}
	return nil
}

// verifyOfficialTapOrigin proves that the on-disk Homebrew tap at
// Library/Taps/amanse/homebrew-frmnt is a physical git checkout whose local
// git config and effective fetch URL under Homebrew's environment both point
// to the exact official https://github.com/amanse/homebrew-frmnt repository.
func verifyOfficialTapOrigin(brewPrefix string) error {
	prefix, err := filepath.EvalSymlinks(brewPrefix)
	if err != nil {
		return fmt.Errorf("resolve Homebrew prefix: %w", err)
	}
	cur := prefix
	for _, segment := range []string{"Library", "Taps", "amanse", "homebrew-frmnt", ".git"} {
		cur = filepath.Join(cur, segment)
		info, err := os.Lstat(cur)
		if err != nil {
			return fmt.Errorf("inspect official tap %s: %w", selfTapName, err)
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("official tap %s traverses non-directory or symlink at %s", selfTapName, segment)
		}
	}
	tapDir := filepath.Dir(cur)
	if _, err := os.Lstat(filepath.Join(cur, "config.worktree")); err == nil {
		return fmt.Errorf("official tap %s contains unsupported .git/config.worktree", selfTapName)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect official tap worktree config: %w", err)
	}
	cfgPath := filepath.Join(cur, "config")
	info, err := os.Lstat(cfgPath)
	if err != nil {
		return fmt.Errorf("read official tap git config: %w", err)
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("official tap %s git config is not a regular file", selfTapName)
	}
	resolved, err := filepath.EvalSymlinks(cfgPath)
	if err != nil || resolved != cfgPath {
		return fmt.Errorf("official tap %s git config traverses symlink", selfTapName)
	}
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		return err
	}
	origin, err := parseGitOriginURL(string(raw))
	if err != nil {
		return fmt.Errorf("tap %s git config rejected: %w", selfTapName, err)
	}
	if origin == "" {
		return fmt.Errorf("official tap %s is missing an origin remote", selfTapName)
	}
	if err := validateOfficialTapURL(origin); err != nil {
		return fmt.Errorf("tap %s does not point to the official repository (%s): %w", selfTapName, origin, err)
	}
	if err := verifyGitConfigEntries(cfgPath, origin); err != nil {
		return fmt.Errorf("tap %s git config rejected: %w", selfTapName, err)
	}
	if err := verifyEffectiveTapFetchURL(prefix, tapDir, cfgPath, origin); err != nil {
		return fmt.Errorf("tap %s effective fetch URL rejected: %w", selfTapName, err)
	}
	return nil
}

// parseGitSectionHeader parses a Git config section header such as [section]
// or [section<any-whitespace>"subsection"] per Git's config grammar.
func parseGitSectionHeader(line string) (section, subsection string, ok bool, err error) {
	if !strings.HasPrefix(line, "[") {
		return "", "", false, nil
	}
	i := 1
	start := i
	for i < len(line) {
		c := line[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '.' {
			i++
			continue
		}
		break
	}
	if i == start {
		return "", "", false, errors.New("malformed git config section header")
	}
	section = strings.ToLower(line[start:i])
	if i < len(line) && line[i] == ']' {
		return section, "", true, nil
	}
	// Git allows any horizontal whitespace (spaces, tabs, etc.) between the
	// section name and quoted subsection name, or legacy dot syntax.
	wsStart := i
	for i < len(line) && (line[i] == ' ' || line[i] == '\t' || line[i] == '\f' || line[i] == '\v') {
		i++
	}
	if i == wsStart || i >= len(line) || line[i] != '"' {
		return "", "", false, fmt.Errorf("malformed git config section header %s", line)
	}
	i++ // opening quote
	var sub strings.Builder
	closed := false
	for i < len(line) {
		c := line[i]
		if c == '\\' && i+1 < len(line) {
			i++
			sub.WriteByte(line[i])
			i++
			continue
		}
		if c == '"' {
			i++
			closed = true
			break
		}
		sub.WriteByte(c)
		i++
	}
	if !closed || i >= len(line) || line[i] != ']' {
		return "", "", false, fmt.Errorf("unterminated git config section header %s", line)
	}
	return section, sub.String(), true, nil
}

func parseGitOriginURL(configText string) (string, error) {
	section := ""
	subsection := ""
	origin := ""
	for _, line := range strings.Split(configText, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") {
			sec, sub, ok, err := parseGitSectionHeader(line)
			if err != nil {
				return "", err
			}
			if !ok {
				return "", fmt.Errorf("invalid git config header %s", line)
			}
			section, subsection = sec, sub
			// Reject legacy dot-separated forms like [url.https://...] as well.
			baseSection, _, _ := strings.Cut(section, ".")
			switch baseSection {
			case "url", "include", "includeif", "http", "credential", "extensions":
				return "", fmt.Errorf("unsupported git config section [%s]", section)
			}
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		keyLower := strings.ToLower(strings.TrimSpace(k))
		switch keyLower {
		case "insteadof", "pushinsteadof", "pushurl", "hookspath", "sshcommand", "gitproxy", "worktreeconfig":
			return "", fmt.Errorf("unsupported git config key %s", keyLower)
		case "fsmonitor":
			// Homebrew's `brew tap` writes `core.fsmonitor = false` to disable
			// fsmonitor hooks; allow only an explicit `false` under [core].
			if section != "core" || !strings.EqualFold(strings.TrimSpace(v), "false") {
				return "", fmt.Errorf("unsupported git config key %s", keyLower)
			}
		}
		if section == "remote" && subsection == "origin" && keyLower == "url" {
			if origin != "" {
				return "", errors.New("multiple origin remote URLs configured")
			}
			origin = strings.TrimSpace(v)
		}
	}
	return origin, nil
}

// verifyGitConfigEntries validates the tap's .git/config using Git's own
// parser so no valid Git syntax (tabs, continuations, includes, rewrites) can
// bypass the static checks.
func verifyGitConfigEntries(cfgPath, expectedOrigin string) error {
	cmd := exec.Command("/usr/bin/git", "config", "--file", cfgPath, "--includes", "--null", "--list")
	cmd.Dir = os.TempDir()
	cmd.Env = cleanGitEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("git config parse failed: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	originCount := 0
	for _, entry := range bytes.Split(out, []byte{0}) {
		if len(entry) == 0 {
			continue
		}
		kBytes, vBytes, hasVal := bytes.Cut(entry, []byte{'\n'})
		key := string(kBytes)
		val := string(vBytes)
		lowerKey := strings.ToLower(key)
		for _, forbiddenPrefix := range []string{"url.", "include.", "includeif.", "http.", "credential.", "extensions."} {
			if strings.HasPrefix(lowerKey, forbiddenPrefix) {
				return fmt.Errorf("forbidden git config entry %q", key)
			}
		}
		switch lowerKey {
		case "remote.origin.pushurl", "core.hookspath", "core.sshcommand", "core.gitproxy":
			return fmt.Errorf("forbidden git config entry %q", key)
		case "core.fsmonitor":
			if !hasVal || !strings.EqualFold(strings.TrimSpace(val), "false") {
				return fmt.Errorf("forbidden git config entry %q", key)
			}
		case "remote.origin.url":
			if !hasVal {
				return errors.New("remote.origin.url missing value")
			}
			originCount++
			if strings.TrimSpace(val) != expectedOrigin {
				return fmt.Errorf("git remote.origin.url mismatch (%q vs %q)", val, expectedOrigin)
			}
			if err := validateOfficialTapURL(strings.TrimSpace(val)); err != nil {
				return err
			}
		}
	}
	if originCount != 1 {
		return fmt.Errorf("expected exactly one remote.origin.url entry, found %d", originCount)
	}
	return nil
}

// verifyEffectiveTapFetchURL evaluates the actual fetch URL across every
// candidate Homebrew Git executable under both Homebrew's filtered environment
// (with GIT_CONFIG_* stripped) and the ambient environment, plus any prefix
// etc/gitconfig, without network traffic.
func verifyEffectiveTapFetchURL(brewPrefix, tapDir, cfgPath, origin string) error {
	candidates, err := homebrewGitCandidates(brewPrefix)
	if err != nil {
		return err
	}
	baseArgs := []string{"-c", "include.path=" + cfgPath}
	if brewPrefix != "" {
		etcCfg := filepath.Join(brewPrefix, "etc", "gitconfig")
		if info, err := os.Stat(etcCfg); err == nil && info.Mode().IsRegular() {
			baseArgs = append(baseArgs, "-c", "include.path="+etcCfg)
		}
	}
	hasRepoHead := false
	if _, err := os.Lstat(filepath.Join(tapDir, ".git", "HEAD")); err == nil {
		hasRepoHead = true
	}
	envs, err := homebrewGitEnvs(brewPrefix)
	if err != nil {
		return err
	}
	for _, gitBin := range candidates {
		for _, env := range envs {
			args := append([]string{}, baseArgs...)
			args = append(args, "ls-remote", "--get-url", origin)
			effective, err := runGitURLCheck(gitBin, env, os.TempDir(), args...)
			if err != nil {
				return fmt.Errorf("evaluate effective git fetch URL: %w", err)
			}
			if err := validateOfficialTapURL(effective); err != nil {
				return fmt.Errorf("git fetch redirects %s to %s: %w", origin, effective, err)
			}
			if hasRepoHead {
				repoEffective, err := runGitURLCheck(gitBin, env, tapDir, "ls-remote", "--get-url", "origin")
				if err != nil {
					return fmt.Errorf("evaluate tap repository origin URL: %w", err)
				}
				if err := validateOfficialTapURL(repoEffective); err != nil {
					return fmt.Errorf("tap repository origin redirects to %s: %w", repoEffective, err)
				}
			}
		}
	}
	return nil
}

func validateOfficialTapURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	if !strings.EqualFold(u.Scheme, "https") || !strings.EqualFold(u.Hostname(), "github.com") || u.Port() != "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return errors.New("expected https://github.com/amanse/homebrew-frmnt")
	}
	cleanPath := strings.TrimSuffix(strings.TrimSuffix(strings.ToLower(u.Path), "/"), ".git")
	if cleanPath != "/amanse/homebrew-frmnt" {
		return errors.New("expected repository path /amanse/homebrew-frmnt")
	}
	return nil
}

func brewSelfEnv() map[string]string {
	return map[string]string{
		"HOMEBREW_NO_AUTO_UPDATE":                "1",
		"HOMEBREW_NO_INSTALL_CLEANUP":            "1",
		"HOMEBREW_NO_AUTOREMOVE":                 "1",
		"HOMEBREW_NO_INSTALL_UPGRADE":            "1",
		"HOMEBREW_NO_INSTALLED_DEPENDENTS_CHECK": "",
		"HOMEBREW_NO_REQUIRE_TAP_TRUST":          "",
		"HOMEBREW_NO_VERIFY_ATTESTATIONS":        "",
		"HOMEBREW_NO_SANDBOX_CASK":               "",
		"HOMEBREW_CASK_OPTS":                     "",
	}
}

func brewTapInstalled(ctx context.Context, brewCfg config.Config, runner model.Runner) (bool, error) {
	r, err := runner.Run(ctx, model.Command{
		Executable: brewCfg.Brew.Executable,
		Args:       []string{"tap"},
		Env:        brewSelfEnv(),
	})
	if err != nil {
		return false, fmt.Errorf("list Homebrew taps: %w", err)
	}
	for _, line := range strings.Split(string(r.Stdout), "\n") {
		if strings.EqualFold(strings.TrimSpace(line), selfTapName) {
			return true, nil
		}
	}
	return false, nil
}

// inspectSelfTapReceipt physically inspects Cellar/frmnt/*/INSTALL_RECEIPT.json
// without asking Homebrew to evaluate untrusted Ruby formula definitions. This
// lets self install repair item trust and lets self upgrade/status report clear
// trust errors even when Homebrew omits an untrusted formula from brew info.
func inspectSelfTapReceipt(brewPrefix string) (bool, []string, error) {
	prefix, err := filepath.EvalSymlinks(brewPrefix)
	if err != nil {
		return false, nil, fmt.Errorf("resolve Homebrew prefix: %w", err)
	}
	cellar := filepath.Join(prefix, "Cellar")
	info, err := os.Lstat(cellar)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil, nil
	}
	if err != nil {
		return false, nil, err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return false, nil, errors.New("Homebrew Cellar is not a physical directory")
	}
	rack := filepath.Join(cellar, "frmnt")
	rackInfo, err := os.Lstat(rack)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil, nil
	}
	if err != nil {
		return false, nil, err
	}
	if !rackInfo.IsDir() || rackInfo.Mode()&os.ModeSymlink != 0 {
		return false, nil, errors.New("Homebrew Cellar/frmnt is not a physical directory")
	}
	entries, err := os.ReadDir(rack)
	if err != nil {
		return false, nil, err
	}
	var versions []string
	for _, entry := range entries {
		kegDir := filepath.Join(rack, entry.Name())
		kegInfo, err := os.Lstat(kegDir)
		if err != nil {
			return false, nil, err
		}
		if !kegInfo.IsDir() || kegInfo.Mode()&os.ModeSymlink != 0 {
			continue
		}
		receiptPath := filepath.Join(kegDir, "INSTALL_RECEIPT.json")
		rInfo, err := os.Lstat(receiptPath)
		if err != nil {
			return false, nil, fmt.Errorf("inspect receipt for frmnt %s: %w", entry.Name(), err)
		}
		if !rInfo.Mode().IsRegular() || rInfo.Mode()&os.ModeSymlink != 0 {
			return false, nil, fmt.Errorf("receipt for frmnt %s is not a regular file", entry.Name())
		}
		raw, err := os.ReadFile(receiptPath)
		if err != nil {
			return false, nil, err
		}
		var receipt struct {
			Source struct {
				Tap string `json:"tap"`
			} `json:"source"`
		}
		if err := json.Unmarshal(raw, &receipt); err != nil {
			return false, nil, fmt.Errorf("parse receipt for frmnt %s: %w", entry.Name(), err)
		}
		if strings.EqualFold(receipt.Source.Tap, selfTapName) {
			versions = append(versions, entry.Name())
		}
	}
	sort.Strings(versions)
	return len(versions) > 0, versions, nil
}

func brewFormulaTrusted(ctx context.Context, brewCfg config.Config, runner model.Runner, id model.ID) (bool, error) {
	r, err := runner.Run(ctx, model.Command{
		Executable: brewCfg.Brew.Executable,
		Args:       []string{"trust", "--json=v1", "--formula"},
		Env:        brewSelfEnv(),
	})
	if err != nil {
		return false, fmt.Errorf("inspect Homebrew formula trust: %w", err)
	}
	var entries []string
	if err := json.Unmarshal(bytes.TrimSpace(r.Stdout), &entries); err != nil || entries == nil {
		return false, errors.New("invalid Homebrew formula trust listing")
	}
	for _, entry := range entries {
		if strings.EqualFold(entry, id.Name) {
			return true, nil
		}
	}
	return false, nil
}

func grantBrewFormulaTrust(ctx context.Context, brewCfg config.Config, runner model.Runner, id model.ID) error {
	_, err := runner.Run(ctx, model.Command{
		Executable: brewCfg.Brew.Executable,
		Args:       []string{"trust", "--formula", id.Name},
		Env:        brewSelfEnv(),
	})
	if err != nil {
		return fmt.Errorf("grant Homebrew trust for %s: %w", id.Name, err)
	}
	trusted, err := brewFormulaTrusted(ctx, brewCfg, runner, id)
	if err != nil {
		return err
	}
	if !trusted {
		return fmt.Errorf("Homebrew trust grant for %s was not observed", id.Name)
	}
	return nil
}

// selfManifestSnapshot captures the Brewfile's resolved identity and exact
// bytes before native mutations so symlink retargets or concurrent edits are
// rejected instead of silently editing or accepting an unexpected target.
type selfManifestSnapshot struct {
	path            string
	exists          bool
	linkInfo        os.FileInfo
	resolvedTarget  string
	targetInfo      os.FileInfo
	doc             manifest.Document
	tapDeclared     bool
	formulaDeclared bool
}

func loadSelfManifestSnapshot(path string, explicit bool) (selfManifestSnapshot, error) {
	if path == "" {
		return selfManifestSnapshot{}, nil
	}
	linkInfo, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		if explicit {
			return selfManifestSnapshot{}, fmt.Errorf("manifest not found: %s", path)
		}
		return selfManifestSnapshot{path: path, exists: false}, nil
	}
	if err != nil {
		return selfManifestSnapshot{}, fmt.Errorf("inspect manifest %s: %w", path, err)
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return selfManifestSnapshot{}, fmt.Errorf("resolve manifest %s: %w", path, err)
	}
	targetInfo, err := os.Stat(resolved)
	if err != nil {
		return selfManifestSnapshot{}, fmt.Errorf("stat manifest %s: %w", path, err)
	}
	if !targetInfo.Mode().IsRegular() {
		return selfManifestSnapshot{}, fmt.Errorf("manifest %s is not a regular file", path)
	}
	doc, err := manifest.Load(path)
	if err != nil {
		return selfManifestSnapshot{}, fmt.Errorf("load manifest %s: %w", path, err)
	}
	snap := selfManifestSnapshot{
		path:           path,
		exists:         true,
		linkInfo:       linkInfo,
		resolvedTarget: resolved,
		targetInfo:     targetInfo,
		doc:            doc,
	}
	for _, entry := range doc.Entries {
		switch entry.ID {
		case selfTapID:
			snap.tapDeclared = true
		case selfFormulaID:
			snap.formulaDeclared = true
		}
	}
	return snap, nil
}

// writeSelfManifestSnapshot always verifies path identity, symlink target,
// file identity, and pre-mutation contents—even when no edit is planned—so a
// concurrent edit or symlink retarget cannot pass silently on an unchanged plan.
func writeSelfManifestSnapshot(snap selfManifestSnapshot, updated []byte) (bool, error) {
	if !snap.exists {
		return false, nil
	}
	curLink, err := os.Lstat(snap.path)
	if err != nil || !os.SameFile(snap.linkInfo, curLink) {
		return false, fmt.Errorf("manifest path changed during self operation: %s", snap.path)
	}
	curResolved, err := filepath.EvalSymlinks(snap.path)
	if err != nil || curResolved != snap.resolvedTarget {
		return false, fmt.Errorf("manifest symlink target changed during self operation: %s", snap.path)
	}
	curTarget, err := os.Stat(curResolved)
	if err != nil || !os.SameFile(snap.targetInfo, curTarget) {
		return false, fmt.Errorf("manifest file identity changed during self operation: %s", snap.path)
	}
	changed := !bytes.Equal(snap.doc.Source, updated)
	if err := manifest.Write(snap.path, snap.doc.Source, updated); err != nil {
		return false, err
	}
	return changed, nil
}

func planSelfManifestAdd(snap selfManifestSnapshot) ([]byte, error) {
	if !snap.exists {
		return nil, nil
	}
	updated, err := snap.doc.Add(selfTapID)
	if err != nil {
		return nil, err
	}
	parsed, err := manifest.Parse(updated)
	if err != nil {
		return nil, err
	}
	return parsed.AddTrusted(selfFormulaID)
}

func planSelfManifestRemove(snap selfManifestSnapshot) ([]byte, error) {
	if !snap.exists {
		return nil, nil
	}
	return snap.doc.Remove(selfFormulaID)
}

func selfUninstallJournalPath(cfg config.Config) string {
	return filepath.Join(cfg.Paths.State, "self-uninstall.json")
}

func syncDirPath(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	syncErr := f.Sync()
	closeErr := f.Close()
	if syncErr != nil {
		return syncErr
	}
	return closeErr
}

// syncPathOrParentDir durably synchronizes dir, or—if dir was removed—walks up
// to synchronize its nearest existing parent directory so the directory's
// absence is durably committed on disk before retiring recovery journals.
func syncPathOrParentDir(dir string) error {
	clean := filepath.Clean(dir)
	for at := clean; ; at = filepath.Dir(at) {
		err := syncDirFunc(at)
		if err == nil {
			return nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		parent := filepath.Dir(at)
		if parent == at {
			return err
		}
	}
}

func normalizeJournalPath(p string) string {
	if p == "" {
		return ""
	}
	if abs, err := filepath.Abs(p); err == nil {
		return filepath.Clean(abs)
	}
	return filepath.Clean(p)
}

func loadSelfUninstallJournal(path, expectedPrefix, expectedBrewfile, expectedBrewfileTarget, expectedShimDir string) (selfUninstallJournal, bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return selfUninstallJournal{}, false, nil
	}
	if err != nil {
		return selfUninstallJournal{}, false, fmt.Errorf("inspect self-uninstall journal: %w", err)
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return selfUninstallJournal{}, false, errors.New("self-uninstall journal is not a regular file")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return selfUninstallJournal{}, false, err
	}
	var j selfUninstallJournal
	if err := json.Unmarshal(raw, &j); err != nil {
		return selfUninstallJournal{}, false, fmt.Errorf("parse self-uninstall journal: %w", err)
	}
	if j.Schema != 1 || j.Prefix == "" || j.ShimDir == "" {
		return selfUninstallJournal{}, false, errors.New("invalid self-uninstall journal")
	}
	if expectedPrefix != "" && j.Prefix != expectedPrefix {
		return selfUninstallJournal{}, false, fmt.Errorf("self-uninstall journal prefix %q disagrees with configured Homebrew prefix %q", j.Prefix, expectedPrefix)
	}
	normBrewfile := normalizeJournalPath(expectedBrewfile)
	if normalizeJournalPath(j.Brewfile) != normBrewfile {
		return selfUninstallJournal{}, false, fmt.Errorf("pending self-uninstall journal targets manifest %q, not %q; rerun with the original --file/config to complete cleanup", j.Brewfile, expectedBrewfile)
	}
	if j.BrewfileTarget != "" && normalizeJournalPath(expectedBrewfileTarget) != normalizeJournalPath(j.BrewfileTarget) {
		return selfUninstallJournal{}, false, fmt.Errorf("pending self-uninstall journal targets manifest file %q, not %q; restore the original Brewfile symlink target to complete cleanup", j.BrewfileTarget, expectedBrewfileTarget)
	}
	normShimDir := normalizeJournalPath(expectedShimDir)
	if normalizeJournalPath(j.ShimDir) != normShimDir {
		return selfUninstallJournal{}, false, fmt.Errorf("pending self-uninstall journal targets shim directory %q, not %q; rerun with the original paths.data to complete cleanup", j.ShimDir, expectedShimDir)
	}
	return j, true, nil
}

// checkSelfRemovalPlan uses frmnt's dependency planner against the
// independently verified inventory, retaining all other installed packages and
// blocking removal if any retained package or candidate has unknown dependency
// edges, unknown pin status, or depends on amanse/frmnt/frmnt.
func checkSelfRemovalPlan(snap model.Snapshot) error {
	desired := make([]model.ID, 0, len(snap.Packages))
	for _, pkg := range snap.Packages {
		if pkg.ID == selfFormulaID {
			continue
		}
		desired = append(desired, pkg.ID)
	}
	p, err := plan.Build(plan.Input{
		Desired:  desired,
		Managed:  []model.ID{selfFormulaID},
		Remove:   []model.ID{selfFormulaID},
		Enabled:  map[model.Kind]bool{model.Formula: true, model.Cask: true, model.Tap: true},
		Snapshot: snap,
	})
	if err != nil {
		return fmt.Errorf("cannot safely uninstall %s: %w", selfFormulaName, err)
	}
	for _, b := range p.Blocked {
		if b.ID == selfFormulaID {
			return fmt.Errorf("cannot safely uninstall %s: %s", selfFormulaName, b.Reason)
		}
	}
	for _, r := range p.Retained {
		if r.ID == selfFormulaID {
			return fmt.Errorf("cannot safely uninstall %s: %s", selfFormulaName, r.Reason)
		}
	}
	for _, rem := range p.Remove {
		if rem.ID == selfFormulaID {
			return nil
		}
	}
	return fmt.Errorf("cannot safely uninstall %s: removal was not authorized by dependency planner", selfFormulaName)
}

func saveSelfUninstallJournal(path string, j selfUninstallJournal) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	if info, err := os.Lstat(path); err == nil {
		if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
			return errors.New("self-uninstall journal path is not a regular file")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	data, err := json.Marshal(j)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".self-uninstall-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	if err := syncDirFunc(dir); err != nil {
		return fmt.Errorf("sync self-uninstall journal directory: %w", err)
	}
	return nil
}

func removeSelfUninstallJournal(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("self-uninstall journal path is not a regular file")
	}
	if err := os.Remove(path); err != nil {
		return err
	}
	if err := syncDirFunc(filepath.Dir(path)); err != nil {
		return fmt.Errorf("sync self-uninstall journal deletion: %w", err)
	}
	return nil
}

func mergeSelfShims(current []selfShim, recorded []selfShimRecord) []selfShim {
	var merged []selfShim
	seen := map[selfShim]bool{}
	add := func(s selfShim) {
		if s.name == "" || s.path == "" || seen[s] {
			return
		}
		seen[s] = true
		merged = append(merged, s)
	}
	for _, s := range current {
		add(s)
	}
	for _, r := range recorded {
		add(selfShim{name: r.Name, path: r.Path, backend: r.Backend})
	}
	return merged
}

func filterExistingOwnedShims(cfg config.Config, candidates []selfShim) ([]selfShim, error) {
	dir := filepath.Join(cfg.Paths.Data, "shims")
	var existing []selfShim
	for _, candidate := range candidates {
		shimPath := filepath.Join(dir, candidate.name)
		if _, err := os.Lstat(shimPath); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return nil, err
		}
		owned, err := shim.Owned(dir, candidate.name, candidate.path, candidate.backend)
		if err != nil {
			return nil, fmt.Errorf("inspect frmnt shim: %w", err)
		}
		if owned {
			existing = append(existing, candidate)
		}
	}
	return existing, nil
}

func checkStateReadyForSelf(ctx context.Context, db *state.Store, scope state.Scope, requireNoLeases bool) error {
	ops, err := db.History(ctx, scope)
	if err != nil {
		return err
	}
	for _, op := range ops {
		switch op.Status {
		case "complete", "failed", "error", "recovered":
		default:
			return fmt.Errorf("incomplete operation %s (%s) prevents self mutation; run frmnt apply to reconcile and recover it first", op.ID, op.Status)
		}
	}
	if requireNoLeases {
		data, err := db.Load(ctx, scope)
		if err != nil {
			return err
		}
		if len(data.Leases) > 0 {
			return errors.New("active execution leases prevent self mutation")
		}
	}
	return nil
}

func legacyGitHubSelfPresent(ctx context.Context, cfg config.Config) bool {
	companion, err := releasemanifest.CompanionPath(cfg.Paths.Brewfile, cfg.Paths.GithubManifest)
	if err != nil {
		return false
	}
	if doc, err := releasemanifest.Load(companion); err == nil {
		for _, r := range doc.Recipes {
			if r.IsSelf() {
				return true
			}
		}
	}
	if lock, err := releasemanifest.LoadLock(releasemanifest.LockPath(companion)); err == nil {
		for _, pkg := range lock.Packages {
			if pkg.IsSelf() {
				return true
			}
		}
	}
	store := releaseStore(cfg, companion)
	if versions, err := store.SelfVersions(ctx); err == nil && len(versions) > 0 {
		return true
	}
	if active, err := store.Active(ctx); err == nil {
		for _, r := range active {
			if r.IsSelf() {
				return true
			}
		}
	}
	return false
}

func (a App) selfStatus(ctx context.Context, cfg, brewCfg config.Config, o options) int {
	brewfile := selfBrewfilePath(cfg, o)
	manifestSnap, err := loadSelfManifestSnapshot(brewfile, o.File != "")
	if err != nil {
		return a.fail(err, 1)
	}

	var tapInstalled, formulaInstalled, verified bool
	var versions []string
	prefix := brewCfg.Brew.Prefix
	snapshot, invErr := a.inventory(ctx, brewCfg)
	if invErr == nil {
		prefix = snapshot.Prefix
		verified = snapshot.Verified
		tapInstalled, formulaInstalled, versions = findSelfInventory(snapshot)
	} else {
		// Homebrew omits completely untrusted installed formulae from brew info,
		// causing Reader.Inventory to reject the listing mismatch. Verify native
		// brew identity first, then fall back to physical receipt evidence when
		// the formula is installed but untrusted.
		if idErr := verifyNativeBrewIdentity(ctx, brewCfg, a.Runner); idErr != nil {
			return a.fail(idErr, 1)
		}
		tapped, tapErr := brewTapInstalled(ctx, brewCfg, a.Runner)
		receiptInstalled, receiptVersions, receiptErr := inspectSelfTapReceipt(brewCfg.Brew.Prefix)
		trusted, trustErr := brewFormulaTrusted(ctx, brewCfg, a.Runner, selfFormulaID)
		if tapErr == nil && receiptErr == nil && trustErr == nil && tapped && receiptInstalled && !trusted {
			tapInstalled = true
			formulaInstalled = true
			versions = receiptVersions
			verified = false
		} else {
			return a.fail(invErr, 1)
		}
	}

	tapOfficial := false
	if tapInstalled {
		tapOfficial = verifyOfficialTapOrigin(prefix) == nil
	}
	formulaTrusted := false
	if formulaInstalled {
		if trusted, err := brewFormulaTrusted(ctx, brewCfg, a.Runner, selfFormulaID); err == nil {
			formulaTrusted = trusted
		}
	}
	running, _ := os.Executable()
	resolved := ""
	if running != "" {
		if r, err := filepath.EvalSymlinks(running); err == nil && r != running {
			resolved = r
		}
	}
	runningFromTap := false
	if running != "" && invErr == nil {
		if owner, uncertain := nativeSelfOwner(snapshot, running); !uncertain && owner != nil && *owner == selfFormulaID {
			runningFromTap = true
		}
	}
	prefixBinOwned := false
	if invErr == nil && verified && tapOfficial && formulaTrusted {
		prefixBin := filepath.Join(prefix, "bin", "frmnt")
		if owner, uncertain := nativeSelfOwner(snapshot, prefixBin); !uncertain && owner != nil && *owner == selfFormulaID {
			prefixBinOwned = true
		}
	}
	legacy := legacyGitHubSelfPresent(ctx, cfg)

	report := selfStatusReport{
		Running:           running,
		Resolved:          resolved,
		Version:           Version,
		Source:            "homebrew-tap",
		Tap:               selfTapName,
		Formula:           selfFormulaName,
		Prefix:            prefix,
		Verified:          verified,
		TapInstalled:      tapInstalled,
		TapOfficial:       tapOfficial,
		FormulaInstalled:  formulaInstalled,
		FormulaTrusted:    formulaTrusted,
		InstalledVersions: versions,
		RunningFromTap:    runningFromTap,
		PrefixBinOwned:    prefixBinOwned,
		BrewfilePath:      brewfile,
		TapDeclared:       manifestSnap.tapDeclared,
		FormulaDeclared:   manifestSnap.formulaDeclared,
		LegacyGitHub:      legacy,
	}
	if o.JSON {
		return a.writeJSON(report)
	}
	st := newStyles(a.Out)
	fmt.Fprintf(a.Out, "%s  %s %s\n", st.dim("Running"), running, st.dim("("+Version+")"))
	fmt.Fprintf(a.Out, "%s   %s\n", st.dim("Source"), st.accent("Homebrew tap "+selfFormulaName))
	fmt.Fprintf(a.Out, "%s   %s\n", st.dim("Prefix"), prefix)
	if tapInstalled {
		if tapOfficial {
			fmt.Fprintf(a.Out, "%s      %s %s\n", st.dim("Tap"), st.success("installed"), st.dim("("+selfTapName+")"))
		} else {
			fmt.Fprintf(a.Out, "%s      %s %s\n", st.dim("Tap"), st.warning("custom origin"), st.dim("("+selfTapName+")"))
		}
	} else {
		fmt.Fprintf(a.Out, "%s      %s\n", st.dim("Tap"), st.warning("not installed"))
	}
	if formulaInstalled {
		verText := strings.Join(versions, ", ")
		if verText != "" {
			verText = " (" + verText + ")"
		}
		if formulaTrusted {
			fmt.Fprintf(a.Out, "%s  %s%s\n", st.dim("Formula"), st.success("installed"), st.dim(verText))
		} else {
			fmt.Fprintf(a.Out, "%s  %s%s\n", st.dim("Formula"), st.warning("installed (not item-trusted)"), st.dim(verText))
		}
	} else {
		fmt.Fprintf(a.Out, "%s  %s\n", st.dim("Formula"), st.warning("not installed"))
	}
	if manifestSnap.exists {
		if manifestSnap.formulaDeclared {
			fmt.Fprintf(a.Out, "%s %s\n", st.dim("Manifest"), st.success("declared in "+brewfile))
		} else {
			fmt.Fprintf(a.Out, "%s %s\n", st.dim("Manifest"), st.dim("not declared in "+brewfile))
		}
	}
	if formulaInstalled && !formulaTrusted {
		fmt.Fprintln(a.Out, st.warning("! Formula amanse/frmnt/frmnt is not item-trusted; run frmnt self install"))
	}
	if legacy {
		fmt.Fprintln(a.Out, st.warning("! Legacy GitHub self-managed files detected; run frmnt self purge to clean up"))
	}
	return 0
}

func (a App) selfInstall(ctx context.Context, cfg, brewCfg config.Config, o options) int {
	brewfile := selfBrewfilePath(cfg, o)
	if o.DryRun {
		if err := verifyNativeBrewIdentity(ctx, brewCfg, a.Runner); err != nil {
			return a.fail(err, 1)
		}
		if err := verifyOfficialTapFetchEnv(brewCfg.Brew.Prefix); err != nil {
			return a.fail(err, 1)
		}
		manifestSnap, err := loadSelfManifestSnapshot(brewfile, o.File != "")
		if err != nil {
			return a.fail(err, 1)
		}
		plannedManifest, err := planSelfManifestAdd(manifestSnap)
		if err != nil {
			return a.fail(err, 1)
		}
		needManifest := manifestSnap.exists && !bytes.Equal(manifestSnap.doc.Source, plannedManifest)

		// Detect an already-installed untrusted formula via physical receipts
		// before requiring full Homebrew JSON inventory (which omits untrusted
		// third-party formulae).
		tapped, err := brewTapInstalled(ctx, brewCfg, a.Runner)
		if err != nil {
			return a.fail(err, 1)
		}
		receiptInstalled, receiptVersions, err := inspectSelfTapReceipt(brewCfg.Brew.Prefix)
		if err != nil {
			return a.fail(err, 1)
		}
		if tapped && receiptInstalled {
			if err := verifyOfficialTapOrigin(brewCfg.Brew.Prefix); err != nil {
				return a.fail(err, 1)
			}
			trusted, err := brewFormulaTrusted(ctx, brewCfg, a.Runner, selfFormulaID)
			if err != nil {
				return a.fail(err, 1)
			}
			if !trusted {
				report := selfActionReport{
					Action:          "install",
					DryRun:          true,
					Tap:             selfTapName,
					Formula:         selfFormulaName,
					Prefix:          brewCfg.Brew.Prefix,
					Trusted:         true,
					BeforeVersions:  receiptVersions,
					AfterVersions:   receiptVersions,
					ManifestChanged: needManifest,
				}
				if o.JSON {
					return a.writeJSON(report)
				}
				st := newStyles(a.Out)
				fmt.Fprintln(a.Out, st.warning("Would trust"), st.accent(selfFormulaName))
				if report.ManifestChanged {
					fmt.Fprintln(a.Out, st.warning("Would declare"), st.accent(selfFormulaName), st.dim("in "+brewfile))
				}
				return 0
			}
		}

		snapshot, err := a.inventory(ctx, brewCfg)
		if err != nil {
			return a.fail(err, 1)
		}
		if !snapshot.Verified {
			return a.fail(fmt.Errorf("Homebrew inventory is not independently verified: %s", strings.Join(snapshot.Warnings, "; ")), 1)
		}
		tapInstalled, formulaInstalled, beforeVersions := findSelfInventory(snapshot)
		if tapInstalled {
			if err := verifyOfficialTapOrigin(snapshot.Prefix); err != nil {
				return a.fail(err, 1)
			}
		}
		report := selfActionReport{
			Action:          "install",
			DryRun:          true,
			Tap:             selfTapName,
			Formula:         selfFormulaName,
			Prefix:          snapshot.Prefix,
			BeforeVersions:  beforeVersions,
			AfterVersions:   beforeVersions,
			ManifestChanged: needManifest,
		}
		if formulaInstalled {
			if !tapInstalled {
				return a.fail(errors.New("Homebrew tap amanse/frmnt is not installed; cannot verify installed formula"), 1)
			}
			trusted, err := brewFormulaTrusted(ctx, brewCfg, a.Runner, selfFormulaID)
			if err != nil {
				return a.fail(err, 1)
			}
			report.Trusted = !trusted
			report.AlreadyCurrent = trusted && !needManifest
		} else {
			report.Tapped = !tapInstalled
			report.Trusted = true
			report.Installed = true
		}
		if o.JSON {
			return a.writeJSON(report)
		}
		st := newStyles(a.Out)
		if report.AlreadyCurrent {
			fmt.Fprintf(a.Out, "%s %s %s\n", st.success("✓"), st.bold("frmnt is already installed via Homebrew tap"), st.dim("("+strings.Join(beforeVersions, ", ")+")"))
			return 0
		}
		if report.Tapped {
			fmt.Fprintln(a.Out, st.warning("Would tap"), st.accent(selfTapName))
		}
		if report.Trusted && !report.Installed {
			fmt.Fprintln(a.Out, st.warning("Would trust"), st.accent(selfFormulaName))
		}
		if report.Installed {
			fmt.Fprintln(a.Out, st.warning("Would install"), st.accent(selfFormulaName), st.dim("(Homebrew tap)"))
		}
		if report.ManifestChanged {
			fmt.Fprintln(a.Out, st.warning("Would declare"), st.accent(selfFormulaName), st.dim("in "+brewfile))
		}
		return 0
	}

	engine, err := a.makeEngine(brewCfg)
	if err != nil {
		return a.fail(err, 1)
	}
	var report selfActionReport
	err = engine.WithState(ctx, func(db *state.Store, scope state.Scope) error {
		if err := checkStateReadyForSelf(ctx, db, scope, true); err != nil {
			return err
		}
		if err := verifyNativeBrewIdentity(ctx, brewCfg, a.Runner); err != nil {
			return err
		}
		if err := verifyOfficialTapFetchEnv(brewCfg.Brew.Prefix); err != nil {
			return err
		}
		manifestSnap, err := loadSelfManifestSnapshot(brewfile, o.File != "")
		if err != nil {
			return err
		}
		plannedManifest, err := planSelfManifestAdd(manifestSnap)
		if err != nil {
			return err
		}

		// If the official tap formula is already physically installed in Cellar
		// but lacks item trust (so Homebrew's brew info omits it), verify the
		// official tap origin first and grant item trust BEFORE full inventory.
		tappedBefore, err := brewTapInstalled(ctx, brewCfg, a.Runner)
		if err != nil {
			return err
		}
		receiptInstalled, _, err := inspectSelfTapReceipt(brewCfg.Brew.Prefix)
		if err != nil {
			return err
		}
		repairedTrust := false
		if tappedBefore && receiptInstalled {
			if err := verifyOfficialTapOrigin(brewCfg.Brew.Prefix); err != nil {
				return err
			}
			trusted, err := brewFormulaTrusted(ctx, brewCfg, a.Runner, selfFormulaID)
			if err != nil {
				return err
			}
			if !trusted {
				if err := grantBrewFormulaTrust(ctx, brewCfg, a.Runner, selfFormulaID); err != nil {
					return err
				}
				repairedTrust = true
			}
		}

		snapshot, err := a.inventory(ctx, brewCfg)
		if err != nil {
			return err
		}
		if !snapshot.Verified {
			return fmt.Errorf("Homebrew inventory is not independently verified: %s", strings.Join(snapshot.Warnings, "; "))
		}
		tapInstalled, formulaInstalled, beforeVersions := findSelfInventory(snapshot)
		if tapInstalled {
			if err := verifyOfficialTapOrigin(snapshot.Prefix); err != nil {
				return err
			}
		}

		report = selfActionReport{
			Action:         "install",
			Tap:            selfTapName,
			Formula:        selfFormulaName,
			Prefix:         snapshot.Prefix,
			Trusted:        repairedTrust,
			BeforeVersions: beforeVersions,
			AfterVersions:  beforeVersions,
		}

		if formulaInstalled {
			if !tapInstalled {
				return errors.New("Homebrew tap amanse/frmnt is not installed; cannot verify installed formula")
			}
			trusted, err := brewFormulaTrusted(ctx, brewCfg, a.Runner, selfFormulaID)
			if err != nil {
				return err
			}
			if !trusted {
				if err := grantBrewFormulaTrust(ctx, brewCfg, a.Runner, selfFormulaID); err != nil {
					return err
				}
				report.Trusted = true
			}
			if manifestSnap.exists {
				changed, err := writeSelfManifestSnapshot(manifestSnap, plannedManifest)
				if err != nil {
					return err
				}
				report.ManifestChanged = changed
			}
			report.AlreadyCurrent = !report.Trusted && !report.ManifestChanged
			return nil
		}

		adapter := mutate.Adapter{Config: brewCfg, Runner: a.Runner}
		runCtx, stopProgress := a.withProgress(ctx, o)
		totalSteps := 1
		step := 0
		if !tapInstalled {
			totalSteps = 2
		}
		if !tapInstalled {
			step++
			progress.Emit(runCtx, progress.Event{Action: "Tapping", ID: selfTapID, Index: step, Total: totalSteps})
			if err := adapter.Install(runCtx, selfTapID, mutate.Options{TapURL: selfTapURL}); err != nil {
				stopProgress()
				return err
			}
			if err := verifyOfficialTapOrigin(snapshot.Prefix); err != nil {
				stopProgress()
				return err
			}
			progress.Emit(runCtx, progress.Event{Action: "Tapping", ID: selfTapID, Index: step, Total: totalSteps, Done: true})
			report.Tapped = true
		}
		step++
		progress.Emit(runCtx, progress.Event{Action: "Installing", ID: selfFormulaID, Index: step, Total: totalSteps})
		// The official tap formula installs a prebuilt signed archive without a
		// Homebrew bottle stanza, so AllowSource skips bottle preflight while
		// Trusted grants explicit item trust after official-origin verification.
		if err := adapter.Install(runCtx, selfFormulaID, mutate.Options{Trusted: true, AllowSource: true}); err != nil {
			stopProgress()
			return err
		}
		progress.Emit(runCtx, progress.Event{Action: "Installing", ID: selfFormulaID, Index: step, Total: totalSteps, Done: true})
		stopProgress()

		after, err := a.inventory(ctx, brewCfg)
		if err != nil {
			return err
		}
		if !after.Verified {
			return fmt.Errorf("install verification failed: %s", strings.Join(after.Warnings, "; "))
		}
		_, installedAfter, afterVersions := findSelfInventory(after)
		if !installedAfter {
			return fmt.Errorf("install verification failed: %s absent after install", selfFormulaName)
		}
		trustedAfter, err := brewFormulaTrusted(ctx, brewCfg, a.Runner, selfFormulaID)
		if err != nil {
			return err
		}
		if !trustedAfter {
			return fmt.Errorf("install verification failed: item trust for %s not observed", selfFormulaName)
		}
		report.Trusted = true
		report.Installed = true
		report.AfterVersions = afterVersions

		if manifestSnap.exists {
			changed, err := writeSelfManifestSnapshot(manifestSnap, plannedManifest)
			if err != nil {
				return err
			}
			report.ManifestChanged = changed
		}
		return nil
	})
	if err != nil {
		return a.fail(err, 1)
	}
	if o.JSON {
		return a.writeJSON(report)
	}
	st := newStyles(a.Out)
	if report.Installed {
		fmt.Fprintf(a.Out, "%s %s %s\n", st.success("✓ Installed"), st.bold(selfFormulaName), st.dim("("+strings.Join(report.AfterVersions, ", ")+")"))
	} else {
		fmt.Fprintf(a.Out, "%s %s %s\n", st.success("✓"), st.bold("frmnt is already installed via Homebrew tap"), st.dim("("+strings.Join(report.AfterVersions, ", ")+")"))
		if report.Trusted {
			fmt.Fprintln(a.Out, st.success("✓ Granted item trust for"), st.accent(selfFormulaName))
		}
	}
	if report.ManifestChanged {
		fmt.Fprintln(a.Out, st.dim("Declared in "+brewfile))
	}
	return 0
}

// checkInstalledSelfTrusted surfaces a clear actionable trust error before
// calling Homebrew's full JSON inventory (which omits completely untrusted
// installed formulae).
func checkInstalledSelfTrusted(ctx context.Context, brewCfg config.Config, runner model.Runner) error {
	if err := verifyNativeBrewIdentity(ctx, brewCfg, runner); err != nil {
		return err
	}
	tapped, err := brewTapInstalled(ctx, brewCfg, runner)
	if err != nil {
		return err
	}
	receiptInstalled, _, err := inspectSelfTapReceipt(brewCfg.Brew.Prefix)
	if err != nil {
		return err
	}
	if tapped && receiptInstalled {
		trusted, err := brewFormulaTrusted(ctx, brewCfg, runner, selfFormulaID)
		if err != nil {
			return err
		}
		if !trusted {
			return errors.New("formula amanse/frmnt/frmnt is not item-trusted in Homebrew; run frmnt self install to establish item trust")
		}
	}
	return nil
}

func (a App) selfUpgrade(ctx context.Context, cfg, brewCfg config.Config, o options) int {
	if o.DryRun {
		if err := checkInstalledSelfTrusted(ctx, brewCfg, a.Runner); err != nil {
			return a.fail(err, 1)
		}
		snapshot, err := a.inventory(ctx, brewCfg)
		if err != nil {
			return a.fail(err, 1)
		}
		if !snapshot.Verified {
			return a.fail(fmt.Errorf("Homebrew inventory is not independently verified: %s", strings.Join(snapshot.Warnings, "; ")), 1)
		}
		tapInstalled, formulaInstalled, beforeVersions := findSelfInventory(snapshot)
		if !formulaInstalled {
			return a.fail(errors.New("frmnt is not installed via Homebrew tap amanse/frmnt/frmnt; run frmnt self install"), 1)
		}
		if !tapInstalled {
			return a.fail(errors.New("Homebrew tap amanse/frmnt is not installed; run frmnt self install"), 1)
		}
		if err := verifyOfficialTapOrigin(snapshot.Prefix); err != nil {
			return a.fail(err, 1)
		}
		trusted, err := brewFormulaTrusted(ctx, brewCfg, a.Runner, selfFormulaID)
		if err != nil {
			return a.fail(err, 1)
		}
		if !trusted {
			return a.fail(errors.New("formula amanse/frmnt/frmnt is not item-trusted in Homebrew; run frmnt self install to establish item trust"), 1)
		}
		report := selfActionReport{
			Action:         "upgrade",
			DryRun:         true,
			Tap:            selfTapName,
			Formula:        selfFormulaName,
			Prefix:         snapshot.Prefix,
			BeforeVersions: beforeVersions,
		}
		if o.JSON {
			return a.writeJSON(report)
		}
		st := newStyles(a.Out)
		fmt.Fprintln(a.Out, st.warning("Would update Homebrew tap metadata and upgrade"), st.accent(selfFormulaName), st.dim("(current: "+strings.Join(beforeVersions, ", ")+")"))
		return 0
	}

	engine, err := a.makeEngine(brewCfg)
	if err != nil {
		return a.fail(err, 1)
	}
	var report selfActionReport
	err = engine.WithState(ctx, func(db *state.Store, scope state.Scope) error {
		if err := checkStateReadyForSelf(ctx, db, scope, true); err != nil {
			return err
		}
		if err := checkInstalledSelfTrusted(ctx, brewCfg, a.Runner); err != nil {
			return err
		}
		snapshot, err := a.inventory(ctx, brewCfg)
		if err != nil {
			return err
		}
		if !snapshot.Verified {
			return fmt.Errorf("Homebrew inventory is not independently verified: %s", strings.Join(snapshot.Warnings, "; "))
		}
		tapInstalled, formulaInstalled, beforeVersions := findSelfInventory(snapshot)
		if !formulaInstalled {
			return errors.New("frmnt is not installed via Homebrew tap amanse/frmnt/frmnt; run frmnt self install")
		}
		if !tapInstalled {
			return errors.New("Homebrew tap amanse/frmnt is not installed; run frmnt self install")
		}
		if err := verifyOfficialTapOrigin(snapshot.Prefix); err != nil {
			return err
		}
		trusted, err := brewFormulaTrusted(ctx, brewCfg, a.Runner, selfFormulaID)
		if err != nil {
			return err
		}
		if !trusted {
			return errors.New("formula amanse/frmnt/frmnt is not item-trusted in Homebrew; run frmnt self install to establish item trust")
		}

		report = selfActionReport{
			Action:         "upgrade",
			Tap:            selfTapName,
			Formula:        selfFormulaName,
			Prefix:         snapshot.Prefix,
			BeforeVersions: beforeVersions,
		}

		adapter := mutate.Adapter{Config: brewCfg, Runner: a.Runner}
		runCtx, stopProgress := a.withProgress(ctx, o)
		progress.Emit(runCtx, progress.Event{Action: "Updating metadata"})
		if err := adapter.Update(runCtx); err != nil {
			stopProgress()
			return err
		}
		if err := verifyOfficialTapOrigin(snapshot.Prefix); err != nil {
			stopProgress()
			return err
		}
		progress.Emit(runCtx, progress.Event{Action: "Updating metadata", Done: true})

		progress.Emit(runCtx, progress.Event{Action: "Upgrading", ID: selfFormulaID, Index: 1, Total: 1})
		if err := adapter.Upgrade(runCtx, selfFormulaID, true); err != nil {
			stopProgress()
			return err
		}
		progress.Emit(runCtx, progress.Event{Action: "Upgrading", ID: selfFormulaID, Index: 1, Total: 1, Done: true})
		stopProgress()

		after, err := a.inventory(ctx, brewCfg)
		if err != nil {
			return err
		}
		if !after.Verified {
			return fmt.Errorf("upgrade verification failed: %s", strings.Join(after.Warnings, "; "))
		}
		_, present, afterVersions := findSelfInventory(after)
		if !present {
			return fmt.Errorf("upgrade verification failed: %s absent after upgrade", selfFormulaName)
		}
		report.AfterVersions = afterVersions
		if strings.Join(beforeVersions, ",") == strings.Join(afterVersions, ",") {
			report.AlreadyCurrent = true
		} else {
			report.Upgraded = true
		}
		return nil
	})
	if err != nil {
		return a.fail(err, 1)
	}
	if o.JSON {
		return a.writeJSON(report)
	}
	st := newStyles(a.Out)
	if report.AlreadyCurrent {
		fmt.Fprintf(a.Out, "%s %s %s\n", st.success("✓"), st.bold("frmnt is already up to date"), st.dim("("+strings.Join(report.AfterVersions, ", ")+")"))
	} else {
		fmt.Fprintf(a.Out, "%s %s %s %s %s\n",
			st.success("✓ Upgraded"),
			st.bold(selfFormulaName),
			st.dim(strings.Join(report.BeforeVersions, ", ")),
			st.dim("→"),
			st.title(strings.Join(report.AfterVersions, ", ")),
		)
	}
	return 0
}

func (a App) selfUninstall(ctx context.Context, cfg, brewCfg config.Config, o options) int {
	brewfile := selfBrewfilePath(cfg, o)
	journalPath := selfUninstallJournalPath(cfg)
	running, _ := os.Executable()

	// Surface clear item-trust errors before full inventory fails on untrusted formulae.
	if err := checkInstalledSelfTrusted(ctx, brewCfg, a.Runner); err != nil {
		return a.fail(err, 1)
	}

	// Preview read-only before confirmation (or return immediately on --dry-run).
	snapshot, err := a.inventory(ctx, brewCfg)
	if err != nil {
		return a.fail(err, 1)
	}
	if !snapshot.Verified {
		return a.fail(fmt.Errorf("Homebrew inventory is not independently verified: %s", strings.Join(snapshot.Warnings, "; ")), 1)
	}
	tapInstalled, formulaInstalled, beforeVersions := findSelfInventory(snapshot)
	shimDir := filepath.Join(cfg.Paths.Data, "shims")
	manifestSnap, err := loadSelfManifestSnapshot(brewfile, o.File != "")
	if err != nil {
		return a.fail(err, 1)
	}
	journal, hasJournal, err := loadSelfUninstallJournal(journalPath, snapshot.Prefix, brewfile, manifestSnap.resolvedTarget, shimDir)
	if err != nil {
		return a.fail(err, 1)
	}

	resumingCleanup := !formulaInstalled && (hasJournal || (manifestSnap.exists && manifestSnap.formulaDeclared))
	if !formulaInstalled && !resumingCleanup {
		return a.fail(errors.New("frmnt is not installed via Homebrew tap amanse/frmnt/frmnt"), 1)
	}
	if formulaInstalled {
		if tapInstalled {
			if err := verifyOfficialTapOrigin(snapshot.Prefix); err != nil {
				return a.fail(err, 1)
			}
		}
		if err := checkSelfRemovalPlan(snapshot); err != nil {
			return a.fail(err, 1)
		}
	}

	var currentShims []selfShim
	if formulaInstalled {
		currentShims, err = tapSelfShims(cfg, snapshot, running)
		if err != nil {
			return a.fail(err, 1)
		}
	}
	ownedShims, err := filterExistingOwnedShims(cfg, mergeSelfShims(currentShims, journal.Shims))
	if err != nil {
		return a.fail(err, 1)
	}

	preview := selfActionReport{
		Action:          "uninstall",
		DryRun:          o.DryRun,
		Tap:             selfTapName,
		Formula:         selfFormulaName,
		Prefix:          snapshot.Prefix,
		Uninstalled:     formulaInstalled,
		ResumedCleanup:  resumingCleanup,
		BeforeVersions:  beforeVersions,
		ManifestChanged: manifestSnap.exists && manifestSnap.formulaDeclared,
	}
	for _, s := range ownedShims {
		preview.ShimsRemoved = append(preview.ShimsRemoved, filepath.Join(cfg.Paths.Data, "shims", s.name))
	}

	if o.DryRun {
		if o.JSON {
			return a.writeJSON(preview)
		}
		st := newStyles(a.Out)
		for _, p := range preview.ShimsRemoved {
			fmt.Fprintln(a.Out, st.warning("Would remove owned shim"), p)
		}
		if formulaInstalled {
			fmt.Fprintln(a.Out, st.warning("Would uninstall"), st.accent(selfFormulaName), st.dim("("+strings.Join(beforeVersions, ", ")+")"))
		} else if resumingCleanup {
			fmt.Fprintln(a.Out, st.warning("Would complete pending self-uninstall cleanup for"), st.accent(selfFormulaName))
		}
		if preview.ManifestChanged {
			fmt.Fprintln(a.Out, st.warning("Would remove declaration"), st.accent(selfFormulaName), st.dim("from "+brewfile))
		}
		return 0
	}

	for _, p := range preview.ShimsRemoved {
		fmt.Fprintln(a.Err, "Remove owned shim", p)
	}
	prompt := "Uninstall frmnt (" + selfFormulaName + ") from Homebrew?"
	if resumingCleanup {
		prompt = "Complete pending frmnt (" + selfFormulaName + ") uninstall cleanup?"
	}
	if !o.Yes && !a.confirm(prompt) {
		return a.fail(errors.New("self uninstall declined"), 1)
	}

	engine, err := a.makeEngine(brewCfg)
	if err != nil {
		return a.fail(err, 1)
	}
	var report selfActionReport
	err = engine.WithState(ctx, func(db *state.Store, scope state.Scope) error {
		if err := checkStateReadyForSelf(ctx, db, scope, true); err != nil {
			return err
		}
		if err := checkInstalledSelfTrusted(ctx, brewCfg, a.Runner); err != nil {
			return err
		}
		snap, err := a.inventory(ctx, brewCfg)
		if err != nil {
			return err
		}
		if !snap.Verified {
			return fmt.Errorf("Homebrew inventory is not independently verified: %s", strings.Join(snap.Warnings, "; "))
		}
		tapNow, formulaNow, curVersions := findSelfInventory(snap)
		lockedManifest, err := loadSelfManifestSnapshot(brewfile, o.File != "")
		if err != nil {
			return err
		}
		lockedJournal, hasLockedJournal, err := loadSelfUninstallJournal(journalPath, snap.Prefix, brewfile, lockedManifest.resolvedTarget, shimDir)
		if err != nil {
			return err
		}
		plannedManifest, err := planSelfManifestRemove(lockedManifest)
		if err != nil {
			return err
		}

		resuming := !formulaNow && (hasLockedJournal || (lockedManifest.exists && lockedManifest.formulaDeclared))
		if !formulaNow && !resuming {
			return errors.New("frmnt is not installed via Homebrew tap amanse/frmnt/frmnt")
		}
		if formulaNow {
			if tapNow {
				if err := verifyOfficialTapOrigin(snap.Prefix); err != nil {
					return err
				}
			}
			if err := checkSelfRemovalPlan(snap); err != nil {
				return err
			}
		}

		var liveShims []selfShim
		if formulaNow {
			liveShims, err = tapSelfShims(cfg, snap, running)
			if err != nil {
				return err
			}
		}
		lockedShims, err := filterExistingOwnedShims(cfg, mergeSelfShims(liveShims, lockedJournal.Shims))
		if err != nil {
			return err
		}

		report = selfActionReport{
			Action:         "uninstall",
			Tap:            selfTapName,
			Formula:        selfFormulaName,
			Prefix:         snap.Prefix,
			ResumedCleanup: resuming,
			BeforeVersions: curVersions,
		}

		if formulaNow {
			// Journal uninstall intent and verified owned shim targets BEFORE
			// native removal so any crash, shim failure, or manifest conflict
			// can be resumed idempotently once the formula is absent.
			j := selfUninstallJournal{
				Schema:         1,
				Prefix:         snap.Prefix,
				Brewfile:       normalizeJournalPath(brewfile),
				BrewfileTarget: normalizeJournalPath(lockedManifest.resolvedTarget),
				ShimDir:        normalizeJournalPath(shimDir),
			}
			for _, s := range lockedShims {
				j.Shims = append(j.Shims, selfShimRecord{Name: s.name, Path: s.path, Backend: s.backend})
			}
			if err := saveSelfUninstallJournal(journalPath, j); err != nil {
				return err
			}

			adapter := mutate.Adapter{Config: brewCfg, Runner: a.Runner}
			runCtx, stopProgress := a.withProgress(ctx, o)
			progress.Emit(runCtx, progress.Event{Action: "Removing", ID: selfFormulaID, Index: 1, Total: 1})
			if err := adapter.RemoveAllVersions(runCtx, selfFormulaID); err != nil {
				stopProgress()
				return err
			}
			progress.Emit(runCtx, progress.Event{Action: "Removing", ID: selfFormulaID, Index: 1, Total: 1, Done: true})
			stopProgress()

			// Independently verify complete absence across both Cellar receipts
			// and full Homebrew inventory before cleaning up shims or Brewfile.
			receiptStillPresent, receiptVersions, err := inspectSelfTapReceipt(brewCfg.Brew.Prefix)
			if err != nil {
				return fmt.Errorf("uninstall receipt verification failed: %w", err)
			}
			if receiptStillPresent {
				report.RetainedVersions = receiptVersions
				return fmt.Errorf("uninstall incomplete; versions still installed: %s", strings.Join(receiptVersions, ", "))
			}
			after, err := a.inventory(ctx, brewCfg)
			if err != nil {
				return err
			}
			if !after.Verified {
				return fmt.Errorf("uninstall verification failed: %s", strings.Join(after.Warnings, "; "))
			}
			_, stillInstalled, nextVersions := findSelfInventory(after)
			if stillInstalled {
				report.RetainedVersions = nextVersions
				return fmt.Errorf("uninstall incomplete; versions still installed: %s", strings.Join(nextVersions, ", "))
			}
			report.Uninstalled = true
		}

		for _, owned := range lockedShims {
			shimPath := filepath.Join(shimDir, owned.name)
			if _, err := os.Lstat(shimPath); errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err := shim.Remove(shimDir, owned.name, owned.path, owned.backend); err != nil {
				return fmt.Errorf("frmnt uninstalled; shim cleanup pending: %w", err)
			}
			report.ShimsRemoved = append(report.ShimsRemoved, shimPath)
		}
		if len(lockedShims) > 0 || len(lockedJournal.Shims) > 0 {
			if err := syncPathOrParentDir(shimDir); err != nil {
				return fmt.Errorf("sync shim directory after cleanup: %w", err)
			}
		}
		if lockedManifest.exists {
			changed, err := writeSelfManifestSnapshot(lockedManifest, plannedManifest)
			if err != nil {
				return err
			}
			// Always synchronize the resolved manifest's parent directory before
			// retiring the journal—even on unchanged-content retries where a
			// prior attempt renamed the file before directory sync completed.
			if err := syncDirFunc(filepath.Dir(lockedManifest.resolvedTarget)); err != nil {
				return fmt.Errorf("sync manifest directory after cleanup: %w", err)
			}
			report.ManifestChanged = changed
		}
		if err := removeSelfUninstallJournal(journalPath); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return a.fail(err, 1)
	}
	if o.JSON {
		return a.writeJSON(report)
	}
	st := newStyles(a.Out)
	if report.Uninstalled {
		fmt.Fprintf(a.Out, "%s %s\n", st.success("✓ Uninstalled"), st.bold(selfFormulaName))
	} else {
		fmt.Fprintf(a.Out, "%s %s\n", st.success("✓ Completed uninstall cleanup for"), st.bold(selfFormulaName))
	}
	if report.ManifestChanged {
		fmt.Fprintln(a.Out, st.dim("Removed declaration from "+brewfile))
	}
	return 0
}
