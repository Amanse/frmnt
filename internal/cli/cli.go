// Package cli routes commands through the configured declarative backend.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"frmnt/internal/backend/homebrew"
	"frmnt/internal/backend/mutate"
	"frmnt/internal/config"
	"frmnt/internal/extensions"
	"frmnt/internal/model"
	"frmnt/internal/plan"
	"frmnt/internal/reconcile"
	"frmnt/internal/verify"
)

const Version = "0.1.1-dev"

type App struct {
	Runner model.Runner
	In     io.Reader
	Out    io.Writer
	Err    io.Writer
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
		case "--backend", "--config", "--file", "--formulae", "--name":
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
			}
		case "--no-upgrade":
			if inline {
				return o, errors.New("--no-upgrade takes no value")
			}
		case "--json", "--dry-run", "--prune", "--yes", "--allow-source", "--adopt-all", "--select", "--cache", "--ephemeral", "--keep", "--project", "--projects", "--verbose", "-v", "--formula", "--cask", "--tap", "--mas", "--vscode", "--go", "--cargo", "--npm", "--uv", "--krew":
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
			case "--formula", "--cask", "--tap", "--mas", "--vscode", "--go", "--cargo", "--npm", "--uv", "--krew":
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
		o.Command = "help"
	}
	return o, nil
}

func (a App) Run(ctx context.Context, args []string) int {
	o, err := parse(args)
	if err != nil {
		return a.fail(err, 2)
	}
	switch o.Command {
	case "help":
		fmt.Fprintln(a.Out, "frmnt — declarative package management\n\nUsage: frmnt [--backend malt|brew] [--config PATH] [--file PATH] [--verbose] COMMAND\n\n  init                 Create an empty managed Brewfile\n  adopt [--dry-run]    Import installed packages and select their backend\n  status [--json]      Installed state and drift\n  plan / diff          Preview reconciliation\n  apply                Apply the Brewfile\n  install / uninstall  Declare or remove packages\n  exec / x             Run formula tools temporarily\n  run / shell          Registered project environment\n  project              Register/list/remove projects\n  gc                   Collect managed orphan packages\n  upgrade / update     Explicit package/metadata updates\n  shim                 Install/remove frmnt-owned shim\n  history              View operation journal\n  version              Wrapper version\n\nNative-compatible path queries: --prefix, --cellar, --caskroom")
		return 0
	case "version", "wrapper-version":
		fmt.Fprintln(a.Out, "frmnt", Version)
		return 0
	}
	cfg, err := config.Load(o.Config)
	if err != nil {
		return a.fail(err, 1)
	}
	if o.Backend != "" {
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
	engine, err := a.makeEngine(cfg)
	if err != nil {
		return a.fail(err, 1)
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
		return extra.Append(c, s)
	}, Mutator: combined, CheckCask: func(c context.Context, id model.ID) error { return a.checkCask(c, cfg, id) }, ResolveID: func(c context.Context, id model.ID) (model.ID, error) { return a.resolveNativeID(c, cfg, id) }}
	return engine, nil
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
	Backend         model.Backend   `json:"backend"`
	Manifest        string          `json:"manifest"`
	ManifestMissing bool            `json:"manifest_missing,omitempty"`
	Inventory       model.Snapshot  `json:"inventory"`
	Plan            *plan.Plan      `json:"plan,omitempty"`
	Managed         *int            `json:"managed,omitempty"`
	OtherBackend    *backendSummary `json:"other_backend,omitempty"`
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
	fmt.Fprintf(a.Out, "%s • %s\nBrewfile %s\n", report.Backend, report.Inventory.Prefix, report.Manifest)
	fmt.Fprintf(a.Out, "%d installed entries", len(report.Inventory.Packages))
	if report.Managed != nil {
		fmt.Fprintf(a.Out, " • %d managed", *report.Managed)
	}
	fmt.Fprintf(a.Out, " • inventory verified: %t\n", report.Inventory.Verified)
	if other := report.OtherBackend; other != nil {
		if other.Error != "" {
			if o.Verbose {
				fmt.Fprintf(a.Out, "Other backend %s: unavailable (%s)\n", other.Backend, other.Error)
			}
		} else {
			fmt.Fprintf(a.Out, "Other backend %s (%s): %d installed entries\n", other.Backend, other.Prefix, other.Installed)
			if len(report.Inventory.Packages) == 0 && other.Installed > 0 && other.Verified {
				fmt.Fprintf(a.Out, "Selected store is empty. Run frmnt --backend %s adopt --dry-run to preview adopting the existing packages.\n", other.Backend)
			}
		}
	}
	if report.ManifestMissing {
		fmt.Fprintln(a.Out, "Brewfile is missing. No reconciliation planned.")
	}
	a.renderWarnings(report.Inventory.Warnings, o.Verbose)
	if report.Plan != nil {
		p := report.Plan
		for _, group := range []struct {
			name    string
			actions []plan.Action
		}{
			{"Install", p.Install}, {"Remove", p.Remove}, {"Drift", p.Drift}, {"Blocked", p.Blocked},
		} {
			if len(group.actions) == 0 {
				continue
			}
			fmt.Fprintln(a.Out, group.name)
			for _, act := range group.actions {
				fmt.Fprintf(a.Out, "  %s %s — %s\n", act.ID.Kind, act.ID.Name, act.Reason)
			}
		}
		if len(p.Retained) > 0 {
			if !o.Verbose {
				fmt.Fprintf(a.Out, "Retained: %d packages (hidden; use --verbose or --json for details)\n", len(p.Retained))
			} else {
				fmt.Fprintln(a.Out, "Retained")
				for _, act := range p.Retained {
					fmt.Fprintf(a.Out, "  %s %s — %s\n", act.ID.Kind, act.ID.Name, act.Reason)
				}
			}
		}
	}
	return 0
}

// renderWarnings keeps default diagnostics concise by grouping repetitive
// per-package inventory warnings. --verbose prints each original line.
func (a App) renderWarnings(warnings []string, verbose bool) {
	if verbose {
		for _, w := range warnings {
			fmt.Fprintln(a.Err, "warning:", w)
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
			fmt.Fprintln(a.Err, "warning:", w)
		}
	}
	for _, prefix := range order {
		g := groups[prefix]
		if len(g.names) == 1 {
			fmt.Fprintln(a.Err, "warning:", strings.TrimSpace(prefix), g.names[0])
		} else {
			fmt.Fprintf(a.Err, "warning: %s (%d packages; use --verbose or --json for details)\n", strings.TrimSpace(prefix), len(g.names))
		}
	}
}

func (a App) fail(err error, code int) int {
	fmt.Fprintln(a.Err, "frmnt:", err)
	return code
}
