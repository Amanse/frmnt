// Package homebrew reads the installed inventory of one explicitly selected Homebrew.
package homebrew

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"frmnt/internal/model"
)

type Reader struct {
	runner     model.Runner
	executable string
	prefix     string
}

var _ model.Reader = (*Reader)(nil)

// New selects the native executable within prefix. It never searches PATH.
func New(runner model.Runner, executable, prefix string) (*Reader, error) {
	if runner == nil || !filepath.IsAbs(prefix) || !filepath.IsAbs(executable) ||
		filepath.Clean(prefix) != prefix || filepath.Clean(executable) != executable ||
		executable != filepath.Join(prefix, "bin", "brew") {
		return nil, fmt.Errorf("homebrew requires a runner and absolute native prefix/bin/brew")
	}
	return &Reader{runner: runner, executable: executable, prefix: prefix}, nil
}

type formula struct {
	Name      string   `json:"name"`
	FullName  string   `json:"full_name"`
	Tap       string   `json:"tap"`
	OldNames  []string `json:"oldnames"`
	Aliases   []string `json:"aliases"`
	Installed []keg    `json:"installed"`
	Pinned    *bool    `json:"pinned"`
}
type keg struct {
	Version   string `json:"version"`
	Requested *bool  `json:"installed_on_request"`
	Runtime   []struct {
		FullName string `json:"full_name"`
	} `json:"runtime_dependencies"`
}
type cask struct {
	Token     string   `json:"token"`
	FullToken string   `json:"full_token"`
	Tap       string   `json:"tap"`
	OldTokens []string `json:"old_tokens"`
	Installed *string  `json:"installed"`
	Pinned    *bool    `json:"pinned"`
}

var component = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9+_.@-]*$`)

func validName(s string) bool {
	parts := strings.Split(s, "/")
	if len(parts) != 1 && len(parts) != 3 {
		return false
	}
	for _, p := range parts {
		if !component.MatchString(p) {
			return false
		}
	}
	return true
}

func canonical(short, full, tap, core string) (string, error) {
	if !validName(short) || strings.Contains(short, "/") || !validName(full) {
		return "", fmt.Errorf("invalid package name %q / %q", short, full)
	}
	if tap == "" {
		return "", fmt.Errorf("missing tap for %q", short)
	}
	parts := strings.Split(tap, "/")
	if len(parts) != 2 || !component.MatchString(parts[0]) || !component.MatchString(parts[1]) {
		return "", fmt.Errorf("invalid tap %q", tap)
	}
	qualified := tap + "/" + short
	if full != short && full != qualified {
		return "", fmt.Errorf("inconsistent package identity %q for %q", full, qualified)
	}
	if tap == core {
		return short, nil
	}
	return qualified, nil
}

// CanonicalPackageID validates package metadata using the same identity rules
// as inventory. A short third-party name never aliases a core package.
func CanonicalPackageID(kind model.Kind, short, full, tap string) (model.ID, error) {
	var core string
	switch kind {
	case model.Formula:
		core = "homebrew/core"
	case model.Cask:
		core = "homebrew/cask"
	default:
		return model.ID{}, fmt.Errorf("unsupported Homebrew metadata kind %q", kind)
	}
	name, err := canonical(short, full, tap, core)
	if err != nil {
		return model.ID{}, err
	}
	return model.Canonical(model.ID{Kind: kind, Name: name})
}

// checkListing compares native listing names with JSON names. Qualified names
// are reduced to their last component; collisions are rejected as ambiguous.
func checkListing(kind string, listing []byte, jsonNames []string) error {
	expected := make(map[string]bool, len(jsonNames))
	for _, name := range jsonNames {
		if !component.MatchString(name) || expected[name] {
			return fmt.Errorf("invalid or duplicate homebrew %s short name %q", kind, name)
		}
		expected[name] = true
	}
	observed := make(map[string]bool)
	for _, line := range strings.Split(string(listing), "\n") {
		name := strings.TrimSpace(line)
		if name == "" {
			continue
		}
		if !validName(name) {
			return fmt.Errorf("invalid homebrew %s listing name %q", kind, name)
		}
		parts := strings.Split(name, "/")
		short := parts[len(parts)-1]
		if observed[short] {
			return fmt.Errorf("duplicate homebrew %s listing name %q", kind, short)
		}
		observed[short] = true
	}
	if len(expected) != len(observed) {
		return fmt.Errorf("homebrew %s listing disagrees with JSON inventory", kind)
	}
	for name := range expected {
		if !observed[name] {
			return fmt.Errorf("homebrew %s listing disagrees with JSON inventory: missing %q", kind, name)
		}
	}
	return nil
}

func (r *Reader) Inventory(ctx context.Context) (model.Snapshot, error) {
	run := func(args ...string) ([]byte, error) {
		result, err := r.runner.Run(ctx, model.Command{Executable: r.executable, Args: args, Env: map[string]string{
			"HOMEBREW_NO_AUTO_UPDATE": "1", "HOMEBREW_NO_ANALYTICS": "1", "HOMEBREW_NO_ENV_HINTS": "1",
		}})
		if err != nil {
			return nil, fmt.Errorf("homebrew %s: %w", strings.Join(args, " "), err)
		}
		return result.Stdout, nil
	}
	prefix, err := run("--prefix")
	if err != nil {
		return model.Snapshot{}, err
	}
	// Homebrew resolves its own prefix. Refuse aliases and other stores.
	if actual := strings.TrimSpace(string(prefix)); actual != r.prefix {
		return model.Snapshot{}, fmt.Errorf("homebrew prefix mismatch: configured %q, native %q", r.prefix, actual)
	}
	data, err := run("info", "--json=v2", "--installed")
	if err != nil {
		return model.Snapshot{}, err
	}
	var inventory struct {
		Formulae []formula `json:"formulae"`
		Casks    []cask    `json:"casks"`
	}
	if err = json.Unmarshal(data, &inventory); err != nil {
		return model.Snapshot{}, fmt.Errorf("homebrew inventory JSON: %w", err)
	}
	if inventory.Formulae == nil || inventory.Casks == nil {
		return model.Snapshot{}, fmt.Errorf("homebrew inventory missing formulae or casks")
	}
	// The JSON inventory can silently omit unloadable racks or casks.
	// Independently corroborate both kinds using native typed listings.
	formulaNames, err := run("list", "--formula")
	if err != nil {
		return model.Snapshot{}, err
	}
	caskNames, err := run("list", "--cask")
	if err != nil {
		return model.Snapshot{}, err
	}
	if err = checkListing("formula", formulaNames, func() []string {
		names := make([]string, 0, len(inventory.Formulae))
		for _, f := range inventory.Formulae {
			names = append(names, f.Name)
		}
		return names
	}()); err != nil {
		return model.Snapshot{}, err
	}
	if err = checkListing("cask", caskNames, func() []string {
		names := make([]string, 0, len(inventory.Casks))
		for _, c := range inventory.Casks {
			names = append(names, c.Token)
		}
		return names
	}()); err != nil {
		return model.Snapshot{}, err
	}
	taps, err := run("tap")
	if err != nil {
		return model.Snapshot{}, err
	}
	s := model.Snapshot{Backend: model.Homebrew, Prefix: r.prefix, Packages: []model.Package{}, Warnings: []string{"Homebrew JSON and typed listings can both omit unloadable installations; native false intent may be unverified. Independent receipt validation is required before destructive actions"}}
	seen := map[model.ID]bool{}
	add := func(p model.Package) error {
		if seen[p.ID] {
			return fmt.Errorf("duplicate homebrew ID %s %q", p.ID.Kind, p.ID.Name)
		}
		seen[p.ID] = true
		s.Packages = append(s.Packages, p)
		return nil
	}
	aliases := map[string]string{}
	ambiguous := map[string]bool{}
	register := func(alias, name string) {
		if alias == "" {
			return
		}
		if old, ok := aliases[alias]; ok && old != name {
			ambiguous[alias] = true
			return
		}
		aliases[alias] = name
	}
	for _, f := range inventory.Formulae {
		name, e := canonical(f.Name, f.FullName, f.Tap, "homebrew/core")
		if e != nil {
			return model.Snapshot{}, e
		}
		register(name, name)
		register(f.Tap+"/"+f.Name, name)
		// Native runtime receipt names are bare only for core formulae.
		// A third-party short name must never satisfy a missing core edge.
		if f.Tap == "homebrew/core" {
			register(f.Name, name)
		}
		for _, a := range append(append([]string{}, f.Aliases...), f.OldNames...) {
			if !validName(a) {
				continue
			}
			if !strings.Contains(a, "/") {
				if f.Tap == "homebrew/core" {
					register(a, name)
				}
				register(f.Tap+"/"+a, name)
			} else if strings.HasPrefix(a, f.Tap+"/") {
				register(a, name)
			}
		}
	}
	for _, f := range inventory.Formulae {
		name, e := canonical(f.Name, f.FullName, f.Tap, "homebrew/core")
		if e != nil {
			return model.Snapshot{}, e
		}
		if len(f.Installed) == 0 {
			return model.Snapshot{}, fmt.Errorf("formula %q has no installed kegs", name)
		}
		p := model.Package{ID: model.ID{Kind: model.Formula, Name: name}, Pinned: f.Pinned, DependenciesComplete: true}
		deps := map[model.ID]bool{}
		versions := map[string]bool{}
		requestedKnown := true
		requested := false
		for _, k := range f.Installed {
			if k.Version == "" || versions[k.Version] {
				return model.Snapshot{}, fmt.Errorf("invalid or duplicate keg version for %q", name)
			}
			versions[k.Version] = true
			p.Versions = append(p.Versions, k.Version)
			if k.Requested == nil {
				requestedKnown = false
			} else if *k.Requested {
				requested = true
			}
			if k.Runtime == nil {
				p.DependenciesComplete = false
				// Native false can be a default when receipt data is absent.
				if k.Requested != nil && !*k.Requested {
					requestedKnown = false
				}
			}
			for _, d := range k.Runtime {
				if !validName(d.FullName) {
					p.DependenciesComplete = false
					continue
				}
				dep := d.FullName
				if ambiguous[dep] {
					p.DependenciesComplete = false
					continue
				}
				if resolved, ok := aliases[dep]; ok {
					dep = resolved
				} else {
					p.DependenciesComplete = false
				}
				deps[model.ID{Kind: model.Formula, Name: dep}] = true
			}
		}
		if requested || requestedKnown {
			p.Requested = &requested
		}
		for d := range deps {
			p.Dependencies = append(p.Dependencies, d)
		}
		sort.Slice(p.Dependencies, func(i, j int) bool { return p.Dependencies[i].Name < p.Dependencies[j].Name })
		sort.Strings(p.Versions)
		if !p.DependenciesComplete {
			s.Warnings = append(s.Warnings, "incomplete runtime dependencies for formula "+name)
		}
		if e = add(p); e != nil {
			return model.Snapshot{}, e
		}
	}
	for _, c := range inventory.Casks {
		name, e := canonical(c.Token, c.FullToken, c.Tap, "homebrew/cask")
		if e != nil {
			return model.Snapshot{}, e
		}
		if c.Installed == nil || *c.Installed == "" {
			return model.Snapshot{}, fmt.Errorf("cask %q has no installed version", name)
		}
		// The recipe's depends_on describes the current recipe, not necessarily
		// the installed cask. Homebrew does not report receipt edges here.
		p := model.Package{ID: model.ID{Kind: model.Cask, Name: name}, Versions: []string{*c.Installed}, Pinned: c.Pinned}
		if e = add(p); e != nil {
			return model.Snapshot{}, e
		}
		s.Warnings = append(s.Warnings, "installed dependency metadata unavailable for cask "+name)
	}
	for _, line := range strings.Split(string(taps), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.Split(line, "/")
		if len(parts) != 2 || !component.MatchString(parts[0]) || !component.MatchString(parts[1]) {
			return model.Snapshot{}, fmt.Errorf("invalid homebrew tap %q", line)
		}
		if err = add(model.Package{ID: model.ID{Kind: model.Tap, Name: line}}); err != nil {
			return model.Snapshot{}, err
		}
	}
	sort.Slice(s.Packages, func(i, j int) bool {
		a, b := s.Packages[i].ID, s.Packages[j].ID
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		return a.Name < b.Name
	})
	sort.Strings(s.Warnings)
	return s, nil
}
