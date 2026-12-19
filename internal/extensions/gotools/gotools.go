// Package gotools manages Go-installed command binaries in the selected toolchain's bin directory.
package gotools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"frmnt/internal/model"
)

const Kind model.Kind = "go"

type Adapter struct {
	Runner     model.Runner
	Executable string
}

var importPath = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._~+/-]*$`)

func validID(id model.ID) error {
	if id.Kind != Kind || !model.IsCanonical(id) || !importPath.MatchString(id.Name) || strings.Contains(id.Name, "...") || !strings.Contains(strings.Split(id.Name, "/")[0], ".") {
		return fmt.Errorf("invalid Go command package %q", id.Name)
	}
	for _, part := range strings.Split(id.Name, "/") {
		if part == "" || part == "." || part == ".." || strings.HasPrefix(part, "-") {
			return fmt.Errorf("invalid Go command package %q", id.Name)
		}
	}
	return nil
}

func (a Adapter) run(ctx context.Context, args ...string) (model.Result, error) {
	if a.Runner == nil || !filepath.IsAbs(a.Executable) || filepath.Clean(a.Executable) != a.Executable {
		return model.Result{}, fmt.Errorf("an absolute Go executable and runner are required")
	}
	return a.Runner.Run(ctx, model.Command{Executable: a.Executable, Args: args})
}

// safeDir rejects symlinked path components, including for a not-yet-created bin directory.
func safeDir(path string) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || path == string(filepath.Separator) {
		return fmt.Errorf("unsafe Go bin directory %q", path)
	}
	for p := path; p != string(filepath.Separator); p = filepath.Dir(p) {
		st, err := os.Lstat(p)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		if !st.IsDir() || st.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("unsafe Go bin directory component %q", p)
		}
	}
	return nil
}

func (a Adapter) binDir(ctx context.Context) (string, error) {
	r, err := a.run(ctx, "env", "-json", "GOBIN", "GOPATH")
	if err != nil {
		return "", fmt.Errorf("go env: %w", err)
	}
	var env map[string]string
	if err = json.Unmarshal(r.Stdout, &env); err != nil {
		return "", fmt.Errorf("invalid go env: %w", err)
	}
	bin, ok := env["GOBIN"]
	if !ok {
		return "", fmt.Errorf("go env missing GOBIN")
	}
	gp, ok := env["GOPATH"]
	if !ok {
		return "", fmt.Errorf("go env missing GOPATH")
	}
	if bin == "" {
		first := filepath.SplitList(gp)
		if len(first) == 0 || first[0] == "" || !filepath.IsAbs(first[0]) {
			return "", fmt.Errorf("go env has no absolute GOPATH")
		}
		bin = filepath.Join(first[0], "bin")
	}
	if err = safeDir(bin); err != nil {
		return "", err
	}
	return bin, nil
}

type entry struct {
	pkg  model.Package
	path string
	info os.FileInfo
}

func parseBuildInfo(data []byte, path string) (string, string, error) {
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	if len(lines) < 2 || !strings.HasPrefix(lines[0], path+": go") {
		return "", "", fmt.Errorf("unrecognized build info for %q", path)
	}
	var name, version string
	for _, line := range lines[1:] {
		fields := strings.Split(strings.TrimPrefix(line, "\t"), "\t")
		if len(fields) == 0 {
			continue
		}
		switch fields[0] {
		case "path":
			if len(fields) != 2 || name != "" {
				return "", "", fmt.Errorf("invalid package path metadata for %q", path)
			}
			name = fields[1]
		case "mod":
			if len(fields) < 3 || version != "" {
				return "", "", fmt.Errorf("invalid module metadata for %q", path)
			}
			version = fields[2]
		}
	}
	if err := validID(model.ID{Kind: Kind, Name: name}); err != nil || version == "" || version == "(devel)" {
		return "", "", fmt.Errorf("missing or unsupported module identity for %q", path)
	}
	return name, version, nil
}

func (a Adapter) entries(ctx context.Context) ([]entry, error) {
	dir, err := a.binDir(ctx)
	if err != nil {
		return nil, err
	}
	files, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return []entry{}, nil
	}
	if err != nil {
		return nil, err
	}
	var entries []entry
	seen := map[string]bool{}
	for _, file := range files {
		path := filepath.Join(dir, file.Name())
		st, err := os.Lstat(path)
		if err != nil {
			return nil, err
		}
		if st.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("symlink in Go bin directory: %q", path)
		}
		if !st.Mode().IsRegular() || st.Mode().Perm()&0111 == 0 {
			continue
		}
		r, err := a.run(ctx, "version", "-m", path)
		if err != nil {
			return nil, fmt.Errorf("inspect %q: %w", path, err)
		}
		name, version, err := parseBuildInfo(r.Stdout, path)
		if err != nil {
			return nil, err
		}
		if seen[name] {
			return nil, fmt.Errorf("multiple Go binaries for %q", name)
		}
		seen[name] = true
		entries = append(entries, entry{model.Package{ID: model.ID{Kind: Kind, Name: name}, Versions: []string{version}}, path, st})
	}
	return entries, nil
}

func (a Adapter) Inventory(ctx context.Context, kind model.Kind) ([]model.Package, error) {
	if kind != Kind {
		return nil, fmt.Errorf("unsupported kind %q", kind)
	}
	entries, err := a.entries(ctx)
	if err != nil {
		return nil, err
	}
	packages := make([]model.Package, 0, len(entries))
	for _, e := range entries {
		packages = append(packages, e.pkg)
	}
	return packages, nil
}

func (a Adapter) Install(ctx context.Context, id model.ID) error {
	if err := validID(id); err != nil {
		return err
	}
	_, err := a.run(ctx, "install", id.Name+"@latest")
	return err
}

func (a Adapter) Upgrade(ctx context.Context, id model.ID) error { return a.Install(ctx, id) }

func (a Adapter) Remove(ctx context.Context, id model.ID) error {
	if err := validID(id); err != nil {
		return err
	}
	entries, err := a.entries(ctx)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.pkg.ID != id {
			continue
		}
		if err = safeDir(filepath.Dir(e.path)); err != nil {
			return err
		}
		st, err := os.Lstat(e.path)
		if err != nil {
			return err
		}
		if !st.Mode().IsRegular() || !os.SameFile(e.info, st) || st.Size() != e.info.Size() || !st.ModTime().Equal(e.info.ModTime()) || st.Mode() != e.info.Mode() {
			return fmt.Errorf("Go binary changed during inspection: %q", e.path)
		}
		return os.Remove(e.path)
	}
	return fmt.Errorf("Go command not found: %q", id.Name)
}
