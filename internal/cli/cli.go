// Package cli routes commands through the configured declarative backend.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"frmnt/internal/backend/homebrew"
	"frmnt/internal/backend/mutate"
	"frmnt/internal/config"
	"frmnt/internal/extensions"
	"frmnt/internal/githubrelease"
	"frmnt/internal/model"
	"frmnt/internal/plan"
	"frmnt/internal/reconcile"
	"frmnt/internal/verify"
)

var Version = "0.2.5"

type App struct {
	Runner      model.Runner
	In          io.Reader
	Out         io.Writer
	Err         io.Writer
	ReleaseHTTP *http.Client
}

type options struct {
	Command                                                                                string
	Backend                                                                                model.Backend
	Config                                                                                 string
	File                                                                                   string
	JSON                                                                                   bool
	DryRun                                                                                 bool
	Prune                                                                                  bool
	Args                                                                                   []string
	Kind                                                                                   model.Kind
	Formulae, Name                                                                         string
	GitHubTag, GitHubAsset, GitHubSHA256, GitHubChecksums, GitHubAuth, SelfFrom            string
	GitHubBins                                                                             []string
	Latest, KeepPackages                                                                   bool
	Yes, AllowSource, AdoptAll, Select, Cache, Ephemeral, Keep, Project, Verbose, Projects bool
}

func parse(args []string) (options, error) {
	var o options
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			o.Args = append(o.Args, args[i+1:]...)
			break
		}
		if (o.Command == "exec" || o.Command == "x" || o.Command == "run" || o.Command == "shell") && len(o.Args) > 0 {
			o.Args = append(o.Args, arg)
			continue
		}
		key, value, inline := strings.Cut(arg, "=")
		switch key {
		case "--backend", "--config", "--file", "--formulae", "--name", "--tag", "--asset", "--bin", "--sha256", "--checksums", "--github-auth", "--from":
			if !inline {
				i++
				if i == len(args) {
					return o, fmt.Errorf("%s requires a value", key)
				}
				value = args[i]
			}
			if value == "" {
				return o, fmt.Errorf("%s requires a value", key)
			}
			switch key {
			case "--backend":
				o.Backend = model.Backend(value)
			case "--config":
				o.Config = value
			case "--file":
				o.File = value
			case "--formulae":
				o.Formulae = value
			case "--name":
				o.Name = value
			case "--tag":
				o.GitHubTag = value
			case "--asset":
				o.GitHubAsset = value
			case "--bin":
				o.GitHubBins = append(o.GitHubBins, value)
			case "--sha256":
				o.GitHubSHA256 = value
			case "--checksums":
				o.GitHubChecksums = value
			case "--github-auth":
				o.GitHubAuth = value
			case "--from":
				o.SelfFrom = value
			}
		case "--no-upgrade":
			if inline {
				return o, errors.New("--no-upgrade takes no value")
			}
		case "--json", "--dry-run", "--prune", "--yes", "--allow-source", "--adopt-all", "--select", "--cache", "--ephemeral", "--keep", "--project", "--projects", "--verbose", "-v", "--latest", "--keep-packages", "--formula", "--cask", "--tap", "--mas", "--vscode", "--go", "--cargo", "--npm", "--uv", "--krew", "--github":
			if inline {
				return o, fmt.Errorf("%s does not take a value", key)
			}
			switch key {
			case "--json":
				o.JSON = true
			case "--dry-run":
				o.DryRun = true
			case "--prune":
				o.Prune = true
			case "--yes":
				o.Yes = true
			case "--allow-source":
				o.AllowSource = true
			case "--adopt-all":
				o.AdoptAll = true
			case "--select":
				o.Select = true
			case "--cache":
				if o.Command == "" {
					o.Command = "--cache"
				} else {
					o.Cache = true
				}
			case "--ephemeral":
				o.Ephemeral = true
			case "--keep":
				o.Keep = true
			case "--project":
				o.Project = true
			case "--projects":
				o.Projects = true
			case "--verbose", "-v":
				o.Verbose = true
			case "--latest":
				o.Latest = true
			case "--keep-packages":
				o.KeepPackages = true
			case "--formula", "--cask", "--tap", "--mas", "--vscode", "--go", "--cargo", "--npm", "--uv", "--krew", "--github":
				k := model.Kind(strings.TrimPrefix(key, "--"))
				if o.Kind != "" && o.Kind != k {
					return o, errors.New("package kind flags conflict")
				}
				o.Kind = k
			}
		case "-h", "--help":
			o.Command = "help"
		case "--version", "--prefix", "--cellar", "--caskroom", "--repository", "--repo":
			if o.Command != "" {
				return o, fmt.Errorf("unexpected %s", key)
			}
			o.Command = key
		default:
			if o.Command == "" && !strings.HasPrefix(arg, "-") {
				o.Command = arg
			} else {
				o.Args = append(o.Args, arg)
			}
		}
	}
	if o.Command == "" {
		o.Command = "browse"
	}
	if o.GitHubTag != "" && o.Latest {
		return o, errors.New("--tag and --latest conflict")
	}
	if o.Kind != "github" && o.Command != "self" && (o.GitHubTag != "" || o.GitHubAsset != "" || len(o.GitHubBins) > 0 || o.GitHubSHA256 != "" || o.GitHubChecksums != "" || o.Latest || o.KeepPackages || o.SelfFrom != "") {
		return o, errors.New("GitHub release flags require --github or self")
	}
	return o, nil
}

func (a App) Run(ctx context.Context, args []string) int {
	if len(args) > 0 && args[0] == "mcp" {
		return a.mcp(ctx, args[1:])
	}
	o, err := parse(args)
	if err != nil {
		return a.fail(err, 2)
	}
	switch o.Command {
	case "help":
		a.help()
		return 0
	case "version", "wrapper-version":
		st := newStyles(a.Out)
		fmt.Fprintln(a.Out, st.dim("frmnt"), st.title(Version))
		return 0
	case "__self-check":
		return a.writeJSON(selfCheck{Version: Version, PublicKey: githubrelease.OfficialPublicKeyHex, LauncherProtocol: 1, StateSchema: 1})
	}
	if o.Command == "edit" && !o.Project && !o.Projects && o.File == "" {
		return a.editDirectory(ctx, o)
	}
	cfg, err := config.Load(o.Config)
	if err != nil {
		return a.fail(err, 1)
	}
	if o.Backend != "" && !(o.Kind == "github" && !o.Project && !o.Projects || o.Command == "self" || o.Command == "env") {
		cfg.Backend = o.Backend
	}
	if o.File != "" {
		o.File, err = filepath.Abs(o.File)
		if err != nil {
			return a.fail(err, 2)
		}
	}
	if err = cfg.Validate(); err != nil {
		return a.fail(err, 2)
	}
	if o.Command == "self" {
		return a.selfCommand(ctx, cfg, o)
	}
	if o.Command == "env" || o.Kind == "github" {
		return a.releaseCommand(ctx, cfg, o)
	}
	if o.Command == "--version" {
		return a.nativeVersion(ctx, cfg)
	}
	if o.Command == "--prefix" || o.Command == "--cellar" || o.Command == "--caskroom" || o.Command == "--cache" || o.Command == "--repository" || o.Command == "--repo" {
		prefix := cfg.Malt.Prefix
		if cfg.Backend == model.Homebrew {
			prefix = cfg.Brew.Prefix
		}
		if len(o.Args) > 0 {
			if o.Command != "--prefix" || len(o.Args) != 1 {
				return a.fail(errors.New("unexpected prefix query arguments"), 2)
			}
			id, err := model.Canonical(model.ID{Kind: model.Formula, Name: o.Args[0]})
			if err != nil {
				return a.fail(err, 2)
			}
			s, err := a.inventory(ctx, cfg)
			if err != nil {
				return a.fail(err, 1)
			}
			found := false
			for _, p := range s.Packages {
				if p.ID == id {
					found = true
					break
				}
			}
			if !found {
				return a.fail(fmt.Errorf("formula not installed: %s", id.Name), 1)
			}
			prefix = filepath.Join(prefix, "opt", id.Name[strings.LastIndex(id.Name, "/")+1:])
		} else if o.Command == "--cache" {
			if cfg.Backend == model.Malt {
				prefix = filepath.Join(prefix, "cache")
			} else {
				r, err := a.Runner.Run(ctx, model.Command{Executable: cfg.Brew.Executable, Args: []string{"--cache"}})
				if err != nil {
					return a.fail(err, 1)
				}
				prefix = strings.TrimSpace(string(r.Stdout))
			}
		} else if (o.Command == "--repository" || o.Command == "--repo") && cfg.Backend == model.Homebrew {
			r, err := a.Runner.Run(ctx, model.Command{Executable: cfg.Brew.Executable, Args: []string{"--repository"}})
			if err != nil {
				return a.fail(err, 1)
			}
			prefix = strings.TrimSpace(string(r.Stdout))
		} else if o.Command == "--cellar" {
			prefix = filepath.Join(prefix, "Cellar")
		} else if o.Command == "--caskroom" {
			prefix = filepath.Join(prefix, "Caskroom")
		}
		fmt.Fprintln(a.Out, prefix)
		return 0
	}
	if a.Runner == nil {
		return a.fail(errors.New("native command runner required"), 1)
	}
	if o.Command == "adopt" {
		return a.adopt(ctx, cfg, o)
	}
	if o.Command == "store" {
		return a.store(ctx, cfg, o)
	}
	engine, err := a.makeEngine(cfg)
	if err != nil {
		return a.fail(err, 1)
	}
	if a.shouldCombineReleases(cfg, o) {
		return a.combinedReleaseCommand(ctx, cfg, engine, o)
	}
	return a.dispatch(ctx, cfg, engine, o)
}

func (a App) makeEngine(cfg config.Config) (reconcile.Engine, error) {
	extra, err := extensions.Discover(cfg, a.Runner)
	if err != nil {
		return reconcile.Engine{}, err
	}
	combined := extensions.Combined{Native: mutate.Adapter{Config: cfg, Runner: a.Runner}, Extra: extra}
	engine := reconcile.Engine{Config: cfg, Inventory: func(c context.Context) (model.Snapshot, error) {
		s, err := a.inventory(c, cfg)
		if err != nil {
			return s, err
		}
		if executable, err := os.Executable(); err == nil {
			if root, uncertain := nativeSelfOwner(s, executable); uncertain {
				s.Verified = false
				s.Warnings = append(s.Warnings, "cannot establish ownership of the running frmnt executable inside this prefix")
			} else if root != nil {
				s.ImplicitRoots = append(s.ImplicitRoots, *root)
			}
		}
		return extra.Append(c, s)
	}, Mutator: combined, CheckCask: func(c context.Context, id model.ID) error { return a.checkCask(c, cfg, id) }, ResolveID: func(c context.Context, id model.ID) (model.ID, error) { return a.resolveNativeID(c, cfg, id) }, LeaseActive: a.leaseActive,
		Dependencies: func(c context.Context, id model.ID) ([]model.ID, bool, error) {
			return a.packageDependencies(c, cfg, id)
		},
	}
	return engine, nil
}

// packageDependencies reads native metadata without installing anything. Only
// Homebrew formula metadata is currently trusted; other cases report unknown
// so active leases block concurrent mutations conservatively.
func (a App) packageDependencies(ctx context.Context, cfg config.Config, id model.ID) ([]model.ID, bool, error) {
	if a.Runner == nil {
		return nil, false, nil
	}
	if id.Kind == model.Tap {
		return nil, true, nil
	}
	if id.Kind != model.Formula || cfg.Backend != model.Homebrew {
		return nil, false, nil
	}
	brewExecutable := cfg.Brew.Executable
	if cfg.StoreSourceBrewExecutable != "" {
		brewExecutable = cfg.StoreSourceBrewExecutable
	}
	r, err := a.Runner.Run(ctx, model.Command{Executable: brewExecutable, Args: []string{"deps", "--formula", "--full-name", "--include-build", "--include-implicit", id.Name}, Env: map[string]string{"HOMEBREW_NO_AUTO_UPDATE": "1", "HOMEBREW_NO_ANALYTICS": "1"}})
	if err != nil {
		return nil, false, err
	}
	var deps []model.ID
	for _, name := range strings.Fields(string(r.Stdout)) {
		dep, err := model.Canonical(model.ID{Kind: model.Formula, Name: name})
		if err != nil {
			return nil, false, fmt.Errorf("invalid dependency metadata for %s: %w", id.Name, err)
		}
		deps = append(deps, dep)
	}
	return deps, true, nil
}

func (a App) inventory(ctx context.Context, cfg config.Config) (model.Snapshot, error) {
	v := verify.Verifier{Runner: a.Runner, BrewExecutable: cfg.Brew.Executable, MaltExecutable: cfg.Malt.Executable}
	if cfg.Backend == model.Malt {
		return v.ReadMalt(ctx, cfg.Malt.Prefix)
	}
	reader, err := homebrew.New(a.Runner, cfg.Brew.Executable, cfg.Brew.Prefix)
	if err != nil {
		return model.Snapshot{}, err
	}
	s, err := reader.Inventory(ctx)
	if err != nil {
		return s, err
	}
	return v.Verify(ctx, s)
}

func enabledKinds(cfg config.Config) map[model.Kind]bool {
	return map[model.Kind]bool{
		model.Formula: cfg.Manage.Formulae, model.Cask: cfg.Manage.Casks, model.Tap: cfg.Manage.Taps,
		"mas": cfg.Manage.AppStore, "vscode": cfg.Manage.VSCode, "go": cfg.Manage.Go, "cargo": cfg.Manage.Cargo,
		"npm": cfg.Manage.NPM, "uv": cfg.Manage.UV, "krew": cfg.Manage.Krew,
	}
}

type statusReport struct {
	Store           string          `json:"store,omitempty"`
	Backend         model.Backend   `json:"backend"`
	Manifest        string          `json:"manifest"`
	ManifestMissing bool            `json:"manifest_missing,omitempty"`
	Inventory       model.Snapshot  `json:"inventory"`
	Plan            *plan.Plan      `json:"plan,omitempty"`
	Managed         *int            `json:"managed,omitempty"`
	OtherBackend    *backendSummary `json:"other_backend,omitempty"`
}

func (a App) help() {
	st := newStyles(a.Out)
	var b strings.Builder
	fmt.Fprintln(&b, st.title("frmnt")+" "+st.dim("— declarative package management"))
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, st.bold("Usage"), st.dim("frmnt [--backend malt|brew] [--config PATH] [--file PATH] [--verbose] COMMAND"))
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, st.bold("Commands"))
	rows := [][2]string{
		{"init", "Create an empty managed Brewfile"},
		{"adopt [--dry-run]", "Import installed packages and select their backend"},
		{"status [--json]", "Installed state and drift"},
		{"plan / diff", "Preview reconciliation"},
		{"apply", "Apply the Brewfile"},
		{"edit [config]", "Open the system Brewfile directory, or the configuration directory"},
		{"browse [QUERY]", "Interactively search, install, and uninstall packages"},
		{"install / uninstall", "Declare or remove packages"},
		{"install --github", "Declare a verified GitHub release package"},
		{"self", "Install, upgrade, inspect or uninstall frmnt via its Homebrew tap"},
		{"env", "Print the release-package PATH setup"},
		{"exec / x", "Run formula tools temporarily"},
		{"run / shell", "Registered project environment"},
		{"project", "Register/list/remove projects"},
		{"store [init|status]", "Inspect or initialize the frmnt project/exec store"},
		{"gc", "Collect managed orphan packages and clear the frmnt store"},
		{"upgrade / update", "Explicit package/metadata updates"},
		{"shim", "Install/remove frmnt-owned shim"},
		{"history", "View operation journal"},
		{"mcp", "Serve project or system package tools over MCP stdio"},
		{"version", "Wrapper version"},
	}
	for _, row := range rows {
		fmt.Fprintf(&b, "  %s %s\n", st.accent(fmt.Sprintf("%-20s", row[0])), st.dim(row[1]))
	}
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, st.dim("Native-compatible path queries: --prefix, --cellar, --caskroom"))
	_, _ = io.WriteString(a.Out, b.String())
}

func planIsSynced(p *plan.Plan) bool {
	return p != nil && len(p.Install) == 0 && len(p.Remove) == 0 && len(p.Drift) == 0 && len(p.Blocked) == 0
}

func (a App) render(o options, report statusReport) int {
	if report.Inventory.Packages == nil {
		report.Inventory.Packages = []model.Package{}
	}
	if o.JSON {
		enc := json.NewEncoder(a.Out)
		enc.SetIndent("", "  ")
		if err := enc.Encode(report); err != nil {
			return a.fail(err, 1)
		}
		return 0
	}
	st := newStyles(a.Out)
	var b strings.Builder
	p := report.Plan
	synced := !report.ManifestMissing && report.Inventory.Verified && planIsSynced(p)
	switch {
	case report.ManifestMissing:
		fmt.Fprintln(&b, st.warning("! Brewfile missing"))
	case synced && report.Store != "":
		if len(report.Inventory.Packages) == 0 {
			fmt.Fprintln(&b, st.success("✓ frmnt store empty"))
		} else if p != nil && len(p.Retained) > 0 {
			fmt.Fprintln(&b, st.success("✓ frmnt store in sync"), st.dim("(nothing eligible to remove)"))
		} else {
			fmt.Fprintln(&b, st.success("✓ frmnt store in sync"))
		}
	case synced:
		fmt.Fprintln(&b, st.success("✓ All in sync"))
	case report.Plan != nil && planIsSynced(p) && !report.Inventory.Verified:
		fmt.Fprintln(&b, st.warning("! Inventory unverified"))
	case p != nil:
		var parts []string
		if len(p.Install) > 0 {
			parts = append(parts, fmt.Sprintf("%d to install", len(p.Install)))
		}
		if len(p.Remove) > 0 {
			parts = append(parts, fmt.Sprintf("%d to remove", len(p.Remove)))
		}
		if len(p.Drift) > 0 {
			parts = append(parts, fmt.Sprintf("%d drift", len(p.Drift)))
		}
		if len(p.Blocked) > 0 {
			parts = append(parts, fmt.Sprintf("%d blocked", len(p.Blocked)))
		}
		headline := st.warning("! Out of sync")
		if len(p.Blocked) > 0 {
			headline = st.danger("✗ Attention needed")
		}
		if len(parts) > 0 {
			headline += "  " + st.dim("("+strings.Join(parts, " · ")+")")
		}
		fmt.Fprintln(&b, headline)
	}
	label := string(report.Backend)
	if report.Store != "" {
		label = "frmnt store"
	}
	fmt.Fprintf(&b, "  %s %s %s\n", st.bold(label), st.dim("•"), st.accent(report.Inventory.Prefix))
	fmt.Fprintf(&b, "  %s %s\n", st.bold("Brewfile"), st.accent(report.Manifest))
	counts := []string{st.bold(fmt.Sprint(len(report.Inventory.Packages))) + " installed entries"}
	if report.Managed != nil {
		counts = append(counts, st.bold(fmt.Sprint(*report.Managed))+" managed")
	}
	verified := fmt.Sprintf("inventory verified: %t", report.Inventory.Verified)
	if report.Inventory.Verified {
		verified = st.success(verified)
	} else {
		verified = st.danger(verified)
	}
	counts = append(counts, verified)
	fmt.Fprintf(&b, "  %s\n", strings.Join(counts, " "+st.dim("•")+" "))
	if other := report.OtherBackend; other != nil {
		if other.Error != "" {
			if o.Verbose {
				fmt.Fprintf(&b, "  %s %s: %s (%s)\n", st.bold("Other backend"), st.accent(string(other.Backend)), st.dim("unavailable"), st.dim(other.Error))
			}
		} else {
			fmt.Fprintf(&b, "  %s %s (%s): %d installed entries\n", st.bold("Other backend"), st.accent(string(other.Backend)), st.dim(other.Prefix), other.Installed)
			if len(report.Inventory.Packages) == 0 && other.Installed > 0 && other.Verified {
				fmt.Fprintf(&b, "  %s\n", st.warning(fmt.Sprintf("Selected store is empty. Run frmnt --backend %s adopt --dry-run to preview adopting the existing packages.", other.Backend)))
			}
		}
	}
	if report.ManifestMissing {
		fmt.Fprintf(&b, "  %s\n", st.dim("Brewfile is missing. No reconciliation planned."))
	}
	if p != nil {
		groups := []struct {
			name    string
			marker  string
			actions []plan.Action
			paint   func(string) string
		}{
			{"Install", "+", p.Install, st.success},
			{"Remove", "-", p.Remove, st.danger},
			{"Drift", "!", p.Drift, st.warning},
			{"Blocked", "x", p.Blocked, st.danger},
		}
		for _, group := range groups {
			if len(group.actions) == 0 {
				continue
			}
			fmt.Fprintf(&b, "\n%s %s\n", group.paint(group.marker+" "+group.name), st.dim(fmt.Sprintf("(%d)", len(group.actions))))
			for _, act := range group.actions {
				fmt.Fprintf(&b, "  %s %s %s %s %s\n", group.paint(group.marker), st.kind(act.ID.Kind), st.bold(act.ID.Name), st.dim("—"), st.dim(act.Reason))
			}
		}
		if len(p.Retained) > 0 {
			if !o.Verbose {
				fmt.Fprintf(&b, "\n%s %s\n", st.dim(fmt.Sprintf("Retained: %d packages", len(p.Retained))), st.dim("(hidden; use --verbose or --json for details)"))
			} else {
				fmt.Fprintf(&b, "\n%s %s\n", st.dim("Retained"), st.dim(fmt.Sprintf("(%d)", len(p.Retained))))
				for _, act := range p.Retained {
					fmt.Fprintf(&b, "  %s %s %s %s %s\n", st.dim("·"), st.dim(string(act.ID.Kind)), st.dim(act.ID.Name), st.dim("—"), st.dim(act.Reason))
				}
			}
		}
	}
	_, _ = io.WriteString(a.Out, b.String())
	a.renderWarnings(report.Inventory.Warnings, o.Verbose)
	return 0
}

// renderWarnings keeps default diagnostics concise by grouping repetitive
// per-package inventory warnings. --verbose prints each original line.
func (a App) renderWarnings(warnings []string, verbose bool) {
	st := newStyles(a.Err)
	if verbose {
		for _, w := range warnings {
			fmt.Fprintln(a.Err, st.warning("warning:"), w)
		}
		return
	}
	type warningGroup struct {
		prefix string
		names  []string
	}
	order := []string{}
	groups := map[string]*warningGroup{}
	for _, w := range warnings {
		matched := false
		for _, prefix := range []string{
			"installed dependency metadata unavailable for cask ",
			"incomplete runtime dependencies for formula ",
			"Unknown cask dependencies: ",
			"Incomplete formula dependencies: ",
			"Unknown tap provenance for ",
		} {
			if strings.HasPrefix(w, prefix) {
				g := groups[prefix]
				if g == nil {
					g = &warningGroup{prefix: prefix}
					groups[prefix] = g
					order = append(order, prefix)
				}
				g.names = append(g.names, strings.TrimSpace(strings.TrimPrefix(w, prefix)))
				matched = true
				break
			}
		}
		if !matched {
			fmt.Fprintln(a.Err, st.warning("warning:"), w)
		}
	}
	for _, prefix := range order {
		g := groups[prefix]
		if len(g.names) == 1 {
			fmt.Fprintln(a.Err, st.warning("warning:"), strings.TrimSpace(prefix), g.names[0])
		} else {
			fmt.Fprintf(a.Err, "%s %s %s\n", st.warning("warning:"), st.bold(strings.TrimSpace(prefix)), st.dim(fmt.Sprintf("(%d packages; use --verbose or --json for details)", len(g.names))))
		}
	}
}

func (a App) fail(err error, code int) int {
	st := newStyles(a.Err)
	fmt.Fprintln(a.Err, st.danger("frmnt:"), st.danger(err.Error()))
	return code
}
