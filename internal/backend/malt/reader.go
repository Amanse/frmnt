// Package malt observes a single Malt prefix through its native read commands.
package malt

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"frmnt/internal/model"
)

// Reader never dispatches through PATH or invokes Homebrew. Malt may delegate
// unknown commands to Homebrew, so commands are constructed only at the call sites.
type Reader struct {
	executable, prefix, brewPath string
	runner                       model.Runner
}

var _ model.Reader = (*Reader)(nil)

// New constructs a reader for one explicitly selected Malt installation.
func New(executable, prefix, brewPath string, runner model.Runner) (*Reader, error) {
	for _, p := range []string{executable, prefix, brewPath} {
		if !filepath.IsAbs(p) || filepath.Clean(p) != p {
			return nil, fmt.Errorf("malt paths must be clean and absolute: %q", p)
		}
	}
	if executable == brewPath || prefix == "/" || runner == nil {
		return nil, fmt.Errorf("distinct Malt and Homebrew paths, a non-root prefix and a runner are required")
	}
	return &Reader{executable: executable, prefix: prefix, brewPath: brewPath, runner: runner}, nil
}

func (r *Reader) run(ctx context.Context, args ...string) ([]byte, error) {
	result, err := r.runner.Run(ctx, model.Command{
		Executable: r.executable,
		Args:       args,
		Env:        map[string]string{"MALT_PREFIX": r.prefix, "MALT_BREW_PATH": r.brewPath},
	})
	if err != nil {
		return nil, fmt.Errorf("malt %s: %w", strings.Join(args, " "), err)
	}
	return bytes.TrimSpace(result.Stdout), nil
}

type listing struct {
	Installed json.RawMessage `json:"installed"`
	Formulae  json.RawMessage `json:"formulae"`
	Casks     json.RawMessage `json:"casks"`
}
type row struct {
	Type      model.Kind `json:"type"`
	Name      string     `json:"name"`
	Token     string     `json:"token"`
	Version   string     `json:"version"`
	Tap       string     `json:"tap"`
	Pinned    *bool      `json:"pinned"`
	Requested *bool      `json:"installed_on_request"`
}

var component = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9+_.@-]*$`)

func validName(s string, parts int) bool {
	p := strings.Split(s, "/")
	if len(p) != parts {
		return false
	}
	for _, v := range p {
		if !component.MatchString(v) || v == "." || v == ".." {
			return false
		}
	}
	return true
}

func packageName(name, tap string, kind model.Kind) (string, error) {
	if validName(name, 3) {
		if tap != "" && strings.Join(strings.Split(name, "/")[:2], "/") != tap {
			return "", fmt.Errorf("conflicting tap for %q", name)
		}
		return name, nil
	}
	if !validName(name, 1) {
		return "", fmt.Errorf("invalid package name %q", name)
	}
	if tap == "" || (kind == model.Formula && tap == "homebrew/core") || (kind == model.Cask && tap == "homebrew/cask") {
		return name, nil
	}
	if !validName(tap, 2) {
		return "", fmt.Errorf("invalid tap %q", tap)
	}
	return tap + "/" + name, nil
}

func decodeRows(raw json.RawMessage, kind model.Kind) ([]model.Package, error) {
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, fmt.Errorf("missing %s listing", kind)
	}
	var rows []row
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil, fmt.Errorf("%s listing: %w", kind, err)
	}
	out := make([]model.Package, 0, len(rows))
	for _, v := range rows {
		name := v.Name
		if kind == model.Cask && v.Token != "" {
			if name != "" && name != v.Token {
				return nil, fmt.Errorf("conflicting cask name and token")
			}
			name = v.Token
		}
		name, err := packageName(name, v.Tap, kind)
		if err != nil {
			return nil, err
		}
		p := model.Package{ID: model.ID{Kind: kind, Name: name}, Pinned: v.Pinned, Requested: v.Requested}
		if v.Version != "" {
			p.Versions = []string{v.Version}
		}
		out = append(out, p)
	}
	return out, nil
}

// parseListing requires both kinds in an ordinary list, or the selected kind
// in a typed list. A successful empty stdout is handled separately.
func parseListing(data []byte, kind model.Kind) ([]model.Package, error) {
	var l listing
	if err := json.Unmarshal(data, &l); err != nil {
		return nil, fmt.Errorf("invalid list JSON: %w", err)
	}
	if len(l.Installed) != 0 {
		if bytes.Equal(bytes.TrimSpace(l.Installed), []byte("null")) {
			return nil, fmt.Errorf("null installed listing")
		}
		var rows []row
		if err := json.Unmarshal(l.Installed, &rows); err != nil {
			return nil, fmt.Errorf("invalid installed listing: %w", err)
		}
		var out []model.Package
		for _, v := range rows {
			if v.Type != model.Formula && v.Type != model.Cask {
				return nil, fmt.Errorf("invalid installed type %q", v.Type)
			}
			if kind != "" && v.Type != kind {
				return nil, fmt.Errorf("unexpected %s in typed listing", v.Type)
			}
			raw, err := json.Marshal([]row{v})
			if err != nil {
				return nil, err
			}
			p, err := decodeRows(raw, v.Type)
			if err != nil {
				return nil, err
			}
			out = append(out, p...)
		}
		// Malt independently emits legacy arrays. They must agree with the
		// installed array, including when the latter is empty.
		for _, k := range []model.Kind{model.Formula, model.Cask} {
			if kind != "" && kind != k {
				continue
			}
			raw := l.Formulae
			if k == model.Cask {
				raw = l.Casks
			}
			legacy, err := decodeRows(raw, k)
			if err != nil {
				return nil, err
			}
			current := make(map[string]model.Package)
			for _, p := range out {
				if p.ID.Kind != k {
					continue
				}
				name := p.ID.Name[strings.LastIndex(p.ID.Name, "/")+1:]
				if _, exists := current[name]; exists {
					return nil, fmt.Errorf("duplicate installed %s %q", k, name)
				}
				current[name] = p
			}
			for _, p := range legacy {
				name := p.ID.Name[strings.LastIndex(p.ID.Name, "/")+1:]
				match, ok := current[name]
				if !ok || (strings.Contains(match.ID.Name, "/") && strings.Contains(p.ID.Name, "/") && match.ID.Name != p.ID.Name) ||
					strings.Join(match.Versions, "\x00") != strings.Join(p.Versions, "\x00") ||
					(match.Pinned != nil && p.Pinned != nil && *match.Pinned != *p.Pinned) {
					return nil, fmt.Errorf("%s installed and legacy listings disagree for %q", k, name)
				}
				delete(current, name)
			}
			if len(current) != 0 {
				return nil, fmt.Errorf("%s legacy listing missing installed entries", k)
			}
		}
		return out, nil
	}
	// Older output may contain only the separate legacy arrays.
	var out []model.Package
	for _, k := range []model.Kind{model.Formula, model.Cask} {
		if kind != "" && kind != k {
			continue
		}
		raw := l.Formulae
		if k == model.Cask {
			raw = l.Casks
		}
		p, err := decodeRows(raw, k)
		if err != nil {
			return nil, err
		}
		out = append(out, p...)
	}
	return out, nil
}

func (r *Reader) packages(ctx context.Context) ([]model.Package, error) {
	data, err := r.run(ctx, "list", "--json")
	if err != nil {
		return nil, err
	}
	if len(data) != 0 {
		return parseListing(data, "")
	}
	// Malt 0.25.9 emits no stdout for an empty local database. Independently
	// corroborate both kinds before accepting that observation.
	for _, k := range []model.Kind{model.Formula, model.Cask} {
		flag := "--formula"
		if k == model.Cask {
			flag = "--cask"
		}
		typed, err := r.run(ctx, "list", flag, "--json")
		if err != nil {
			return nil, err
		}
		if len(typed) == 0 {
			continue
		}
		rows, err := parseListing(typed, k)
		if err != nil {
			return nil, err
		}
		if len(rows) != 0 {
			return nil, fmt.Errorf("empty list contradicted by %s listing", k)
		}
	}
	return nil, nil
}

// The JSON and quiet encoders both read the local database. Compare their
// results to catch truncated or silently omitted rows where possible.
func (r *Reader) verifyNames(ctx context.Context, packages []model.Package) error {
	for _, k := range []model.Kind{model.Formula, model.Cask} {
		flag := "--formula"
		if k == model.Cask {
			flag = "--cask"
		}
		data, err := r.run(ctx, "list", flag, "--quiet")
		if err != nil {
			return err
		}
		want := map[string]int{}
		for _, p := range packages {
			if p.ID.Kind == k {
				name := p.ID.Name[strings.LastIndex(p.ID.Name, "/")+1:]
				want[name]++
			}
		}
		if len(data) > 0 {
			for _, name := range strings.Split(string(data), "\n") {
				if !validName(name, 1) || want[name] == 0 {
					return fmt.Errorf("%s quiet listing disagrees with JSON: %q", k, name)
				}
				want[name]--
			}
		}
		for name, count := range want {
			if count != 0 {
				return fmt.Errorf("%s quiet listing missing %q", k, name)
			}
		}
	}
	return nil
}

// Malt's installed rows omit tap attribution. Its supported --tap filter
// supplies attribution for registered taps without querying Homebrew.
func (r *Reader) attribute(ctx context.Context, packages []model.Package, taps []model.Package, proven map[model.ID]bool) error {
	claimed := map[model.ID]string{}
	for _, tap := range taps {
		data, err := r.run(ctx, "list", "--tap", tap.ID.Name, "--json")
		if err != nil {
			return err
		}
		if len(data) == 0 {
			// A missing installation database produces no stdout even when
			// taps exist. Accept this only after both package kinds have been
			// corroborated empty by verifyNames and the global listing.
			if len(packages) == 0 {
				continue
			}
			return fmt.Errorf("empty filtered listing for %s", tap.ID.Name)
		}
		rows, err := parseListing(data, "")
		if err != nil {
			return err
		}
		for _, row := range rows {
			short := row.ID.Name[strings.LastIndex(row.ID.Name, "/")+1:]
			id := model.ID{Kind: row.ID.Kind, Name: short}
			if previous, ok := claimed[id]; ok {
				return fmt.Errorf("duplicate tap attribution for %s: %s and %s", short, previous, tap.ID.Name)
			}
			claimed[id] = tap.ID.Name
		}
	}
	found := map[model.ID]bool{}
	for i := range packages {
		p := &packages[i]
		short := p.ID.Name[strings.LastIndex(p.ID.Name, "/")+1:]
		key := model.ID{Kind: p.ID.Kind, Name: short}
		if tap, ok := claimed[key]; ok {
			name, err := packageName(short, tap, p.ID.Kind)
			if err != nil {
				return err
			}
			if p.ID.Name != short && p.ID.Name != name {
				return fmt.Errorf("conflicting tap attribution for %s", p.ID.Name)
			}
			p.ID.Name = name
			proven[p.ID] = true
			found[key] = true
		}
	}
	for key := range claimed {
		if !found[key] {
			return fmt.Errorf("tap-filtered package absent from inventory: %s", key.Name)
		}
	}
	return nil
}

func parseTaps(data []byte) ([]model.Package, error) {
	var entries []json.RawMessage
	if err := json.Unmarshal(data, &entries); err != nil || entries == nil {
		return nil, fmt.Errorf("invalid tap listing")
	}
	out := make([]model.Package, 0, len(entries))
	for _, raw := range entries {
		var name string
		if err := json.Unmarshal(raw, &name); err != nil {
			var t struct {
				Name string `json:"name"`
				Tap  string `json:"tap"`
			}
			if err := json.Unmarshal(raw, &t); err != nil {
				return nil, fmt.Errorf("invalid tap entry: %w", err)
			}
			name = t.Name
			if name == "" {
				name = t.Tap
			} else if t.Tap != "" && t.Tap != name {
				return nil, fmt.Errorf("conflicting tap names")
			}
		}
		if !validName(name, 2) {
			return nil, fmt.Errorf("invalid tap name %q", name)
		}
		out = append(out, model.Package{ID: model.ID{Kind: model.Tap, Name: name}, DependenciesComplete: true})
	}
	return out, nil
}

type depRow struct {
	Formula   string   `json:"formula"`
	DependsOn []string `json:"depends_on"`
}

func parseDeps(data []byte, name string, byName map[string][]model.ID) ([]model.ID, bool) {
	var rows []depRow
	if err := json.Unmarshal(data, &rows); err != nil || len(rows) != 1 || rows[0].DependsOn == nil {
		return nil, false
	}
	// Malt may report the short name for a qualified formula.
	short := name[strings.LastIndex(name, "/")+1:]
	if rows[0].Formula != name && rows[0].Formula != short {
		return nil, false
	}
	if name != short && rows[0].Formula == short && len(byName[short]) != 1 {
		return nil, false
	}
	var deps []model.ID
	complete := true
	seen := make(map[model.ID]bool)
	for _, dep := range rows[0].DependsOn {
		matches := byName[dep]
		if len(matches) != 1 {
			complete = false
			continue
		}
		if !seen[matches[0]] {
			deps = append(deps, matches[0])
			seen[matches[0]] = true
		}
	}
	return deps, complete
}

// Inventory reads local package, tap and formula dependency metadata.
func (r *Reader) Inventory(ctx context.Context) (model.Snapshot, error) {
	s := model.Snapshot{
		Backend:  model.Malt,
		Prefix:   r.prefix,
		Warnings: []string{"Malt listing can silently omit rows on database errors; even matching JSON and quiet listings cannot certify completeness. Verify receipts independently before any deletion."},
	}
	packages, err := r.packages(ctx)
	if err != nil {
		return s, err
	}
	tapsData, err := r.run(ctx, "tap", "--json")
	if err != nil {
		return s, err
	}
	taps, err := parseTaps(tapsData)
	if err != nil {
		return s, err
	}
	if err := r.verifyNames(ctx, packages); err != nil {
		return s, err
	}
	proven := make(map[model.ID]bool)
	for _, p := range packages {
		if strings.Contains(p.ID.Name, "/") {
			proven[p.ID] = true
		}
	}
	if err := r.attribute(ctx, packages, taps, proven); err != nil {
		return s, err
	}
	packages = append(packages, taps...)
	seen := make(map[model.ID]bool)
	byName := make(map[string][]model.ID)
	for _, p := range packages {
		if seen[p.ID] {
			return s, fmt.Errorf("duplicate %s %q", p.ID.Kind, p.ID.Name)
		}
		seen[p.ID] = true
		if p.ID.Kind == model.Formula {
			byName[p.ID.Name] = append(byName[p.ID.Name], p.ID)
			short := p.ID.Name[strings.LastIndex(p.ID.Name, "/")+1:]
			if short != p.ID.Name {
				byName[short] = append(byName[short], p.ID)
			}
		}
	}
	for i := range packages {
		p := &packages[i]
		if p.ID.Kind != model.Tap && !proven[p.ID] {
			s.Warnings = append(s.Warnings, "Unknown tap provenance for "+string(p.ID.Kind)+": "+p.ID.Name)
		}
		switch p.ID.Kind {
		case model.Formula:
			// Malt's database lookup uses the bare keg name, even for
			// packages attributed to a tap. Never query an ambiguous name.
			short := p.ID.Name[strings.LastIndex(p.ID.Name, "/")+1:]
			if len(byName[short]) == 1 {
				data, err := r.run(ctx, "deps", short, "--installed", "--json")
				if ctx.Err() != nil {
					return s, ctx.Err()
				}
				if err == nil {
					p.Dependencies, p.DependenciesComplete = parseDeps(data, short, byName)
				}
			}
			if !p.DependenciesComplete {
				s.Warnings = append(s.Warnings, "Incomplete formula dependencies: "+p.ID.Name)
			}
		case model.Cask:
			s.Warnings = append(s.Warnings, "Unknown cask dependencies: "+p.ID.Name)
		}
	}
	sort.Slice(packages, func(i, j int) bool {
		if packages[i].ID.Kind != packages[j].ID.Kind {
			return packages[i].ID.Kind < packages[j].ID.Kind
		}
		return packages[i].ID.Name < packages[j].ID.Name
	})
	sort.Strings(s.Warnings)
	s.Packages = packages
	return s, nil
}
