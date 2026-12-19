// Package execenv resolves commands against verified installed formulae.
package execenv

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"frmnt/internal/model"
)

func within(base, path string) bool {
	rel, err := filepath.Rel(base, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func executable(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.Mode().IsRegular() && st.Mode().Perm()&0111 != 0
}

// Resolve builds a deterministic environment from the selected installed roots
// and their runtime dependencies. No package manager is invoked.
func Resolve(s model.Snapshot, roots []model.ID, command string, ambientPath string, explicit bool) (string, string, error) {
	if !s.Verified || (s.Backend != model.Homebrew && s.Backend != model.Malt) || !filepath.IsAbs(s.Prefix) || filepath.Clean(s.Prefix) != s.Prefix || s.Prefix == "/" {
		return "", "", fmt.Errorf("verified backend and absolute prefix required")
	}
	prefix, err := filepath.EvalSymlinks(s.Prefix)
	if err != nil || prefix != s.Prefix {
		return "", "", fmt.Errorf("prefix must resolve to itself")
	}
	if len(roots) == 0 || command == "" {
		return "", "", fmt.Errorf("formula roots and command required")
	}
	packages := make(map[model.ID]model.Package)
	for _, p := range s.Packages {
		if _, ok := packages[p.ID]; ok {
			return "", "", fmt.Errorf("duplicate package %v", p.ID)
		}
		packages[p.ID] = p
	}
	type dirs struct{ bin, sbin, keg string }
	resolveDirs := func(p model.Package) (dirs, error) {
		var d dirs
		parts := strings.Split(p.ID.Name, "/")
		short := parts[len(parts)-1]
		if p.ID.Kind != model.Formula || short == "" || short == "." || short == ".." || strings.ContainsAny(short, `\:`) || len(p.Versions) == 0 {
			return d, fmt.Errorf("invalid formula %v", p.ID)
		}
		cellar := filepath.Join(prefix, "Cellar", short)
		for _, v := range p.Versions {
			if v == "" || v == "." || v == ".." || strings.ContainsAny(v, `/\:`) {
				return d, fmt.Errorf("invalid version for %s", short)
			}
		}
		opt := filepath.Join(prefix, "opt", short)
		resolved, e := filepath.EvalSymlinks(opt)
		valid := func(k string) bool {
			for _, v := range p.Versions {
				if k == filepath.Join(cellar, v) {
					return true
				}
			}
			return false
		}
		if e != nil || !valid(resolved) {
			if len(p.Versions) != 1 {
				return d, fmt.Errorf("cannot identify active keg for %s", short)
			}
			resolved = filepath.Join(cellar, p.Versions[0])
			actual, e := filepath.EvalSymlinks(resolved)
			if e != nil || actual != resolved {
				return d, fmt.Errorf("invalid keg for %s", short)
			}
			// An existing but invalid opt link must never be silently ignored.
			if _, e = os.Lstat(opt); e == nil {
				return d, fmt.Errorf("invalid opt link for %s", short)
			} else if !os.IsNotExist(e) {
				return d, e
			}
			opt = resolved
		}
		d.keg = resolved
		for i, sub := range []string{"bin", "sbin"} {
			path := filepath.Join(opt, sub)
			actual, e := filepath.EvalSymlinks(path)
			if os.IsNotExist(e) {
				continue
			}
			if e != nil || !within(resolved, actual) {
				return d, fmt.Errorf("invalid %s directory for %s", sub, short)
			}
			st, e := os.Stat(actual)
			if e != nil || !st.IsDir() {
				return d, fmt.Errorf("invalid directory %s", path)
			}
			if i == 0 {
				d.bin = actual
			} else {
				d.sbin = actual
			}
		}
		return d, nil
	}
	seen := map[model.ID]bool{}
	rootDirs := []dirs{}
	all := []dirs{}
	queue := append([]model.ID(nil), roots...)
	rootSet := map[model.ID]bool{}
	for _, id := range roots {
		rootSet[id] = true
	}
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		if seen[id] {
			continue
		}
		seen[id] = true
		p, ok := packages[id]
		if !ok || id.Kind != model.Formula || !p.DependenciesComplete {
			return "", "", fmt.Errorf("missing or incomplete formula %v", id)
		}
		d, e := resolveDirs(p)
		if e != nil {
			return "", "", e
		}
		all = append(all, d)
		if rootSet[id] {
			rootDirs = append(rootDirs, d)
		}
		queue = append(queue, p.Dependencies...)
	}
	paths := []string{}
	for _, d := range all {
		for _, dir := range []string{d.bin, d.sbin} {
			if dir != "" {
				paths = append(paths, dir)
			}
		}
	}
	path := strings.Join(paths, string(os.PathListSeparator))
	if ambientPath != "" {
		if path != "" {
			path += string(os.PathListSeparator)
		}
		path += ambientPath
	}
	find := func(d dirs) string {
		for _, dir := range []string{d.bin, d.sbin} {
			if dir == "" {
				continue
			}
			candidate := filepath.Join(dir, command)
			actual, e := filepath.EvalSymlinks(candidate)
			if e == nil && within(d.keg, actual) && executable(candidate) {
				return actual
			}
		}
		return ""
	}
	if !explicit {
		if filepath.Base(command) != command || command == "." || command == ".." {
			return "", "", fmt.Errorf("implicit command must be a name")
		}
		found := ""
		for _, d := range rootDirs {
			if candidate := find(d); candidate != "" {
				if found != "" {
					return "", "", fmt.Errorf("ambiguous command %s", command)
				}
				found = candidate
			}
		}
		if found == "" {
			return "", "", fmt.Errorf("no selected formula provides %s", command)
		}
		return found, path, nil
	}
	if strings.ContainsRune(command, filepath.Separator) {
		p, e := filepath.Abs(command)
		if e != nil || !executable(p) {
			return "", "", fmt.Errorf("command is not executable: %s", command)
		}
		return p, path, nil
	}
	for _, d := range all {
		if p := find(d); p != "" {
			return p, path, nil
		}
	}
	for _, dir := range filepath.SplitList(ambientPath) {
		// Avoid resolving commands through the current directory implicitly.
		if !filepath.IsAbs(dir) {
			continue
		}
		p := filepath.Join(dir, command)
		if executable(p) {
			return p, path, nil
		}
	}
	return "", "", fmt.Errorf("command not found: %s", command)
}

// Run executes a resolved command and forwards streams.
func Run(ctx context.Context, executable, path string, args []string, in io.Reader, out, errOut io.Writer) (int, error) {
	code, _, err := RunTracked(ctx, executable, path, args, in, out, errOut)
	return code, err
}

// RunTracked reports whether descendants may remain after the child exits.
// Noninteractive children get their own process group. Interactive commands
// retain the foreground terminal group and are always considered uncertain.
// A descendant can detach from the process group, so group checks cannot
// establish that all descendants have exited.
func RunTracked(ctx context.Context, executable, path string, args []string, in io.Reader, out, errOut io.Writer) (int, bool, error) {
	if !filepath.IsAbs(executable) {
		return 0, false, fmt.Errorf("absolute executable required")
	}
	if err := ctx.Err(); err != nil {
		return 0, false, err
	}
	terminal := func(v any) bool {
		f, ok := v.(*os.File)
		if !ok {
			return false
		}
		st, err := f.Stat()
		return err == nil && st.Mode()&os.ModeCharDevice != 0
	}
	interactive := terminal(in) || terminal(out) || terminal(errOut)
	cmd := exec.Command(executable, args...)
	if !interactive {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	}
	// Bound waiting for inherited pipes held open by background children.
	cmd.WaitDelay = 200 * time.Millisecond
	cmd.Env = make([]string, 0, len(os.Environ())+1)
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "PATH=") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	cmd.Env = append(cmd.Env, "PATH="+path)
	cmd.Stdin = in
	cmd.Stdout = out
	cmd.Stderr = errOut
	if err := cmd.Start(); err != nil {
		return 0, false, err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var err error
	select {
	case err = <-done:
	case <-ctx.Done():
		select {
		case err = <-done:
		default:
			if interactive {
				_ = cmd.Process.Kill()
			} else {
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			}
			<-done
			return 0, true, ctx.Err()
		}
	}
	uncertain := interactive
	if !interactive {
		// ESRCH is the only result that establishes the group is absent.
		probe := syscall.Kill(-cmd.Process.Pid, 0)
		uncertain = probe != syscall.ESRCH
	}
	if errors.Is(err, exec.ErrWaitDelay) {
		return 0, true, err
	}
	if err == nil {
		return 0, uncertain, nil
	}
	if exit, ok := err.(*exec.ExitError); ok {
		if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			return 128 + int(status.Signal()), uncertain, nil
		}
		return exit.ExitCode(), uncertain, nil
	}
	return 0, true, err
}
