package registry

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	"frmnt/internal/model"
)

type Adapter struct {
	Runner model.Runner
	Tools  map[model.Kind]string
}

var patterns = map[model.Kind]*regexp.Regexp{
	"mas":    regexp.MustCompile(`^[1-9][0-9]*$`),
	"vscode": regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*\.[A-Za-z0-9][A-Za-z0-9-]*$`),
	"cargo":  regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`),
	"npm":    regexp.MustCompile(`^(@[a-z0-9][a-z0-9._-]*/)?[a-z0-9][a-z0-9._-]*$`),
	"uv":     regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`),
	"krew":   regexp.MustCompile(`^[a-z][a-z0-9-]*$`),
}

func validate(id model.ID) error {
	if !model.IsCanonical(id) || patterns[id.Kind] == nil || !patterns[id.Kind].MatchString(id.Name) {
		return fmt.Errorf("invalid registry package %s %q", id.Kind, id.Name)
	}
	return nil
}
func (a Adapter) run(ctx context.Context, k model.Kind, args ...string) (model.Result, error) {
	p := a.Tools[k]
	if a.Runner == nil || !filepath.IsAbs(p) || filepath.Clean(p) != p {
		return model.Result{}, fmt.Errorf("configure an absolute executable path for %s", k)
	}
	r, e := a.Runner.Run(ctx, model.Command{Executable: p, Args: args})
	if e != nil {
		return r, fmt.Errorf("%s: %w", k, e)
	}
	return r, nil
}
func (a Adapter) Inventory(ctx context.Context, k model.Kind) ([]model.Package, error) {
	lists := map[model.Kind][]string{"mas": {"list"}, "vscode": {"--list-extensions", "--show-versions"}, "cargo": {"install", "--list"}, "npm": {"list", "--global", "--depth=0", "--json"}, "uv": {"tool", "list"}, "krew": {"list"}}
	args, ok := lists[k]
	if !ok {
		return nil, fmt.Errorf("unsupported registry %s", k)
	}
	r, e := a.run(ctx, k, args...)
	if e != nil {
		return nil, e
	}
	var out []model.Package
	seen := map[string]bool{}
	add := func(n, v string) error {
		id := model.ID{Kind: k, Name: n}
		if err := validate(id); err != nil {
			return err
		}
		if (v == "" && k != "krew") || strings.ContainsAny(v, " \t\r\n") || seen[n] {
			return fmt.Errorf("invalid or duplicate %s entry %q", k, n)
		}
		seen[n] = true
		pkg := model.Package{ID: id}
		if v != "" {
			pkg.Versions = []string{v}
		}
		out = append(out, pkg)
		return nil
	}
	bad := func() ([]model.Package, error) { return nil, fmt.Errorf("malformed %s inventory", k) }
	s := strings.TrimSpace(string(r.Stdout))
	if k == "npm" {
		var doc struct {
			Dependencies map[string]struct {
				Version string `json:"version"`
			} `json:"dependencies"`
		}
		if !json.Valid(r.Stdout) || !strings.HasPrefix(s, "{") || json.Unmarshal(r.Stdout, &doc) != nil || doc.Dependencies == nil {
			return bad()
		}
		for n, d := range doc.Dependencies {
			if e := add(n, d.Version); e != nil {
				return nil, e
			}
		}
		return out, nil
	}
	if s == "" {
		return out, nil
	}
	root := false
	for _, line := range strings.Split(strings.TrimSuffix(string(r.Stdout), "\n"), "\n") {
		if line == "" {
			continue
		}
		switch k {
		case "mas":
			m := masLine.FindStringSubmatch(line)
			if m == nil {
				return bad()
			}
			if e := add(m[1], m[2]); e != nil {
				return nil, e
			}
		case "vscode":
			i := strings.LastIndex(line, "@")
			if i <= 0 {
				return bad()
			}
			if e := add(line[:i], line[i+1:]); e != nil {
				return nil, e
			}
		case "cargo":
			if strings.HasPrefix(line, " ") {
				if !root || !cargoBin.MatchString(line) {
					return bad()
				}
				continue
			}
			m := cargoLine.FindStringSubmatch(line)
			root = m != nil
			if m == nil {
				return bad()
			}
			if e := add(m[1], m[2]); e != nil {
				return nil, e
			}
		case "uv":
			if strings.HasPrefix(line, "- ") {
				if !root || !uvBin.MatchString(line) {
					return bad()
				}
				continue
			}
			m := uvLine.FindStringSubmatch(line)
			root = m != nil
			if m == nil {
				return bad()
			}
			if e := add(m[1], m[2]); e != nil {
				return nil, e
			}
		case "krew":
			f := strings.Fields(line)
			if len(f) == 0 {
				return bad()
			}
			if len(f) == 2 && (f[0] == "PLUGIN" || f[0] == "NAME") && f[1] == "VERSION" && len(out) == 0 {
				continue
			}
			if len(f) > 2 {
				return bad()
			}
			v := ""
			if len(f) == 2 {
				v = f[1]
			}
			if e := add(f[0], v); e != nil {
				return nil, e
			}
		}
	}
	return out, nil
}

var cargoBin = regexp.MustCompile(`^    [A-Za-z0-9_+.-]+$`)
var uvBin = regexp.MustCompile(`^- [A-Za-z0-9_+.-]+$`)
var masLine = regexp.MustCompile(`^([0-9]+)\s+.+\s+\(([^()[:space:]]+)\)$`)
var cargoLine = regexp.MustCompile(`^([A-Za-z0-9_-]+) v([^ :]+)(?: \([^)]*\))?:$`)
var uvLine = regexp.MustCompile(`^([A-Za-z0-9._-]+) v([^ ]+)$`)

func (a Adapter) mutate(ctx context.Context, id model.ID, op string) error {
	if err := validate(id); err != nil {
		return err
	}
	if id.Kind == "npm" && (id.Name == "npm" || id.Name == "corepack") {
		return fmt.Errorf("refusing to modify npm manager package %s", id.Name)
	}
	n := id.Name
	var args []string
	switch id.Kind {
	case "mas":
		switch op {
		case "install":
			args = []string{"install", n}
		case "remove":
			args = []string{"uninstall", n}
		case "upgrade":
			args = []string{"upgrade", n}
		}
	case "vscode":
		switch op {
		case "install":
			args = []string{"--install-extension", n}
		case "remove":
			args = []string{"--uninstall-extension", n}
		case "upgrade":
			args = []string{"--install-extension", n, "--force"}
		}
	case "cargo":
		switch op {
		case "install":
			args = []string{"install", n}
		case "remove":
			args = []string{"uninstall", n}
		case "upgrade":
			args = []string{"install", n, "--force"}
		}
	case "npm":
		switch op {
		case "install":
			args = []string{"install", "--global", n}
		case "remove":
			args = []string{"uninstall", "--global", n}
		case "upgrade":
			args = []string{"update", "--global", n}
		}
	case "uv":
		args = []string{"tool", map[string]string{"install": "install", "remove": "uninstall", "upgrade": "upgrade"}[op], n}
	case "krew":
		args = []string{map[string]string{"install": "install", "remove": "uninstall", "upgrade": "upgrade"}[op], n}
	}
	if len(args) == 0 {
		return fmt.Errorf("unsupported operation %s", op)
	}
	_, err := a.run(ctx, id.Kind, args...)
	return err
}
func (a Adapter) Install(ctx context.Context, id model.ID) error { return a.mutate(ctx, id, "install") }
func (a Adapter) Remove(ctx context.Context, id model.ID) error  { return a.mutate(ctx, id, "remove") }
func (a Adapter) Upgrade(ctx context.Context, id model.ID) error { return a.mutate(ctx, id, "upgrade") }
