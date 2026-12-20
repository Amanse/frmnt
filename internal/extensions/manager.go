// Package extensions combines explicitly enabled, separately discovered native
// ecosystem tools without sending unsupported commands through Brew or Malt.
package extensions

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"frmnt/internal/backend/mutate"
	"frmnt/internal/config"
	"frmnt/internal/extensions/gotools"
	"frmnt/internal/extensions/registry"
	"frmnt/internal/model"
)

type Manager struct {
	Runner model.Runner
	Tools  map[model.Kind]string
}

var names = map[model.Kind]string{"mas": "mas", "vscode": "code", "go": "go", "cargo": "cargo", "npm": "npm", "uv": "uv", "krew": "kubectl-krew"}

func Enabled(c config.Config) map[model.Kind]bool {
	return map[model.Kind]bool{"mas": c.Manage.AppStore, "vscode": c.Manage.VSCode, "go": c.Manage.Go, "cargo": c.Manage.Cargo, "npm": c.Manage.NPM, "uv": c.Manage.UV, "krew": c.Manage.Krew}
}
func Discover(c config.Config, r model.Runner) (Manager, error) {
	m := Manager{Runner: r, Tools: map[model.Kind]string{}}
	for k, on := range Enabled(c) {
		if !on {
			continue
		}
		p, err := exec.LookPath(names[k])
		if err != nil {
			return m, fmt.Errorf("%s management enabled but %s unavailable; install the tool before enabling the ecosystem", k, names[k])
		}
		p, err = filepath.Abs(p)
		if err != nil {
			return m, err
		}
		real, err := filepath.EvalSymlinks(p)
		if err != nil {
			return m, err
		}
		st, err := os.Stat(real)
		if err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0111 == 0 {
			return m, fmt.Errorf("invalid executable for %s", k)
		}
		m.Tools[k] = p
	}
	return m, nil
}
func (m Manager) kinds() []model.Kind {
	var out []model.Kind
	for k := range m.Tools {
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}
func (m Manager) registry() registry.Adapter {
	return registry.Adapter{Runner: m.Runner, Tools: m.Tools}
}
func (m Manager) goTools() gotools.Adapter {
	return gotools.Adapter{Runner: m.Runner, Executable: m.Tools["go"]}
}
func (m Manager) check(id model.ID) error {
	if _, ok := m.Tools[id.Kind]; !ok {
		return fmt.Errorf("%s management is disabled", id.Kind)
	}
	return nil
}
func (m Manager) Install(ctx context.Context, id model.ID) error {
	if err := m.check(id); err != nil {
		return err
	}
	if id.Kind == "go" {
		return m.goTools().Install(ctx, id)
	}
	return m.registry().Install(ctx, id)
}
func (m Manager) Remove(ctx context.Context, id model.ID) error {
	if err := m.check(id); err != nil {
		return err
	}
	if id.Kind == "go" {
		return m.goTools().Remove(ctx, id)
	}
	return m.registry().Remove(ctx, id)
}
func (m Manager) Upgrade(ctx context.Context, id model.ID) error {
	if err := m.check(id); err != nil {
		return err
	}
	if id.Kind == "go" {
		return m.goTools().Upgrade(ctx, id)
	}
	return m.registry().Upgrade(ctx, id)
}
func (m Manager) Append(ctx context.Context, s model.Snapshot) (model.Snapshot, error) {
	for _, k := range m.kinds() {
		var p []model.Package
		var err error
		if k == "go" {
			p, err = m.goTools().Inventory(ctx, k)
		} else {
			p, err = m.registry().Inventory(ctx, k)
		}
		if err != nil {
			return s, err
		}
		owners, complete := owner(s, k, m.Tools[k])
		s.ImplicitRoots = append(s.ImplicitRoots, owners...)
		if !complete {
			s.Verified = false
			s.Warnings = append(s.Warnings, "cannot establish native ownership of enabled tool: "+string(k))
		}
		for i := range p {
			p[i].Dependencies = owners
			p[i].DependenciesComplete = complete
			requested := true
			p[i].Requested = &requested
			pin := k == "npm" && (p[i].ID.Name == "npm" || p[i].ID.Name == "corepack") || k == "krew" && p[i].ID.Name == "krew"
			p[i].Pinned = &pin
		}
		s.Packages = append(s.Packages, p...)
	}
	return s, nil
}
func owner(s model.Snapshot, k model.Kind, path string) ([]model.ID, bool) {
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, false
	}
	var out []model.ID
	cellar := filepath.Join(s.Prefix, "Cellar") + string(filepath.Separator)
	if strings.HasPrefix(real, cellar) {
		short := strings.Split(strings.TrimPrefix(real, cellar), "/")[0]
		for _, p := range s.Packages {
			if p.ID.Kind == model.Formula && base(p.ID.Name) == short {
				out = append(out, p.ID)
			}
		}
		return out, len(out) == 1
	}
	candidate := map[model.Kind][]string{"mas": {"mas"}, "vscode": {"visual-studio-code", "visual-studio-code@insiders"}, "go": {"go"}, "cargo": {"rust", "rustup", "cargo"}, "npm": {"node", "npm", "corepack"}, "uv": {"uv"}, "krew": {"krew", "kubernetes-cli", "kubectl"}}
	for _, p := range s.Packages {
		if p.ID.Kind != model.Formula && p.ID.Kind != model.Cask {
			continue
		}
		short := base(p.ID.Name)
		for _, n := range candidate[k] {
			if short == n || strings.HasPrefix(short, n+"@") {
				out = append(out, p.ID)
				break
			}
		}
	}
	if strings.HasPrefix(real, s.Prefix+string(filepath.Separator)) && len(out) == 0 {
		return nil, false
	}
	return out, true
}
func base(n string) string { return n[strings.LastIndex(n, "/")+1:] }

type Combined struct {
	Native mutate.Adapter
	Extra  Manager
}

func core(id model.ID) bool {
	return id.Kind == model.Formula || id.Kind == model.Cask || id.Kind == model.Tap
}
func (c Combined) Install(ctx context.Context, id model.ID, o mutate.Options) error {
	if core(id) {
		return c.Native.Install(ctx, id, o)
	}
	if o.Temporary || o.NoLink || o.Trusted || o.TapURL != "" {
		return fmt.Errorf("unsupported ecosystem install options for %s", id.Name)
	}
	return c.Extra.Install(ctx, id)
}
func (c Combined) Remove(ctx context.Context, id model.ID) error {
	if core(id) {
		return c.Native.Remove(ctx, id)
	}
	return c.Extra.Remove(ctx, id)
}
func (c Combined) Upgrade(ctx context.Context, id model.ID, source bool) error {
	if core(id) {
		return c.Native.Upgrade(ctx, id, source)
	}
	return c.Extra.Upgrade(ctx, id)
}
func (c Combined) RemoveStore(ctx context.Context, id model.ID) error {
	if core(id) {
		return c.Native.RemoveStore(ctx, id)
	}
	return c.Extra.Remove(ctx, id)
}
func (c Combined) Service(ctx context.Context, id model.ID, action string) error {
	return c.Native.Service(ctx, id, action)
}
func (c Combined) Promote(ctx context.Context, id model.ID, noLink bool) error {
	return c.Native.Promote(ctx, id, noLink)
}
func (c Combined) Zap(ctx context.Context, id model.ID) error { return c.Native.Zap(ctx, id) }
