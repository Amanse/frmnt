package cli

import (
	"context"
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"

	"frmnt/internal/command"
	"frmnt/internal/config"
	"frmnt/internal/manifest"
	"frmnt/internal/model"
	"frmnt/internal/packages"
	"frmnt/internal/reconcile"
	"frmnt/internal/state"

	frmcp "frmnt/internal/mcp"
)

func (a App) mcp(ctx context.Context, args []string) int {
	flags := flag.NewFlagSet("mcp", flag.ContinueOnError)
	flags.SetOutput(a.Err)
	system := flags.Bool("system", false, "Use the configured system manifest")
	projectWrite := flags.Bool("allow-project-write", false, "Enable approved project package changes")
	systemWrite := flags.Bool("allow-system-write", false, "Enable approved system package changes")
	root := flags.String("project-root", "", "Use a registered project directory")
	configPath := flags.String("config", "", "Use this absolute user configuration path")
	flags.Usage = func() {
		io.WriteString(a.Err, "Usage: frmnt mcp (--system | --project-root /absolute/project) [--config /absolute/config] [--allow-system-write | --allow-project-write]\n")
	}
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if flags.NArg() != 0 || *system == (*root != "") || (*root != "" && !filepath.IsAbs(*root)) || (*system && *projectWrite) || (!*system && *systemWrite) {
		flags.Usage()
		return 2
	}
	if a.Runner == nil || a.In == nil || a.Out == nil {
		return a.fail(errors.New("mcp requires a native runner and stdio"), 1)
	}
	cfg, err := config.Load(*configPath)
	if err != nil {
		return a.fail(err, 1)
	}
	svc, closeScope, err := a.mcpService(ctx, cfg, *configPath, *root)
	if err != nil {
		return a.fail(err, 1)
	}
	defer closeScope()
	if err := frmcp.Serve(ctx, a.In, a.Out, Version, svc, *projectWrite || *systemWrite); err != nil && ctx.Err() == nil {
		return a.fail(err, 1)
	}
	return 0
}

func (a App) mcpService(ctx context.Context, cfg config.Config, configPath, projectRoot string) (packages.Service, func(), error) {
	if runner, ok := a.Runner.(command.ExecRunner); ok {
		runner.Dir = "/"
		a.Runner = runner
	}
	a.Runner = mcpRunner{a.Runner}
	s := packages.Service{
		Target:        packages.Target{Project: projectRoot != "", Manifest: cfg.Paths.Brewfile},
		Catalog:       packages.Catalog{Runner: a.Runner, Strict: true, Public: packages.NewPublicCatalog()},
		CatalogConfig: cfg,
		StoreStatus:   func() string { return "available" },
	}
	configGuard := func() error {
		current, err := config.Load(configPath)
		if err != nil || !reflect.DeepEqual(cfg, current) {
			return packages.Fail("scope_changed", "The frmnt configuration changed. Restart this MCP server.")
		}
		return nil
	}
	setEngine := func(e reconcile.Engine) {
		nativeDeps := e.Dependencies
		e.Dependencies = func(ctx context.Context, id model.ID) ([]model.ID, bool, error) {
			if e.Config.Backend == model.Malt || id.Kind == model.Cask {
				return s.Catalog.Public.RuntimeDependencies(ctx, id)
			}
			return nativeDeps(ctx, id)
		}
		if e.Config.Backend == model.Malt {
			e.ResolveID = func(ctx context.Context, id model.ID) (model.ID, error) {
				detail, err := s.Catalog.Describe(ctx, e.Config, id, false)
				if detail.ID != (model.ID{}) {
					return detail.ID, err
				}
				return id, err
			}
		}
		s.CheckNativeWrite = func(kind string) error {
			if err := checkMCPNativeWrite(e.Config, kind); err != nil {
				var fault *packages.Fault
				if errors.As(err, &fault) {
					return err
				}
				return packages.Fail("native_environment_unavailable", "Homebrew configuration prevents a scoped MCP package change. Use the frmnt CLI.")
			}
			return nil
		}
		s.Engine = e
		s.Backend, s.Prefix = e.Scope().Backend, e.Scope().Prefix
		s.Executable, _ = native(e.Config)
	}
	if projectRoot == "" {
		physical, err := resolvePhysicalPath(s.Manifest)
		if err != nil {
			return s, nil, err
		}
		e, err := a.makeEngine(cfg)
		if err != nil {
			return s, nil, err
		}
		setEngine(e)
		path := s.Manifest
		s.CheckTarget = func(ctx context.Context) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := configGuard(); err != nil {
				return err
			}
			current, err := resolvePhysicalPath(path)
			if err != nil || current != physical {
				return packages.Fail("scope_changed", "The configured system Brewfile changed location. Restart this MCP server.")
			}
			return nil
		}
		s.Validate = s.CheckTarget
		s.ReadManifest = func() (manifest.Document, error) { return manifest.Load(physical) }
		return pinMCPBackend(s), func() {}, nil
	}

	root, err := filepath.EvalSymlinks(projectRoot)
	if err != nil {
		return s, nil, packages.Fail("project_unregistered", "Open a registered project directory.")
	}
	dir, err := os.OpenRoot(root)
	if err != nil {
		return s, nil, err
	}
	ok := false
	defer func() {
		if !ok {
			dir.Close()
		}
	}()
	rootInfo, err := dir.Stat(".")
	if err != nil {
		return s, nil, err
	}
	registry := reconcile.Engine{Config: cfg}
	registered := func(ctx context.Context) (state.Project, error) {
		data, err := registry.ReadState(ctx)
		if err != nil {
			return state.Project{}, packages.Fail("registry_unavailable", "The project registry is temporarily unavailable.")
		}
		var selected state.Project
		for _, p := range data.Projects {
			info, err := os.Stat(filepath.Dir(p.Path))
			if err != nil || !os.SameFile(info, rootInfo) {
				continue
			}
			if selected.Path != "" {
				return state.Project{}, packages.Fail("project_ambiguous", "This directory has multiple registered Brewfiles.")
			}
			selected = p
		}
		if selected.Path == "" {
			return state.Project{}, packages.Fail("project_unregistered", "Register the project directory with frmnt before starting its MCP server.")
		}
		return selected, nil
	}
	p, err := registered(ctx)
	if err != nil {
		return s, nil, err
	}
	s.Manifest = p.Path

	projectManifest := func() (string, error) {
		physical, err := filepath.EvalSymlinks(p.Path)
		if err != nil {
			return "", err
		}
		relative, err := filepath.Rel(root, physical)
		if err != nil || !filepath.IsLocal(relative) || relative == "." {
			return "", packages.Fail("scope_changed", "The registered Brewfile must stay within the project directory.")
		}
		return relative, nil
	}
	relative, err := projectManifest()
	if err != nil {
		return s, nil, err
	}
	readProject := func() (*os.File, error) {
		f, err := dir.OpenFile(relative, os.O_RDONLY|syscall.O_NONBLOCK, 0)
		if err != nil {
			return nil, err
		}
		own, e1 := f.Stat()
		global, e2 := os.Stat(cfg.Paths.Brewfile)
		if e1 != nil || !own.Mode().IsRegular() || e2 == nil && os.SameFile(own, global) || e2 != nil && !os.IsNotExist(e2) {
			f.Close()
			return nil, packages.Fail("scope_changed", "The project Brewfile is not a separate regular file.")
		}
		return f, nil
	}
	s.CheckTarget = func(ctx context.Context) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := configGuard(); err != nil {
			return err
		}
		info, err := os.Stat(root)
		if err != nil || !os.SameFile(info, rootInfo) {
			return packages.Fail("scope_changed", "The registered project changed. Restart this MCP server.")
		}
		resolved, err := projectManifest()
		if err != nil || resolved != relative {
			return packages.Fail("scope_changed", "The registered Brewfile changed location. Restart this MCP server.")
		}
		f, err := readProject()
		if err != nil {
			return err
		}
		return f.Close()
	}
	s.Validate = func(ctx context.Context) error {
		current, err := registered(ctx)
		if err != nil {
			return err
		}
		if current.Path != p.Path {
			return packages.Fail("scope_changed", "The registered project changed. Restart this MCP server.")
		}
		return s.CheckTarget(ctx)
	}
	registryScope := registry.Scope()
	s.ProjectRegistry = &registryScope
	s.ReadManifest = func() (manifest.Document, error) {
		f, err := readProject()
		if err != nil {
			return manifest.Document{}, err
		}
		defer f.Close()
		return manifest.ReadFile(f)
	}
	if err := s.Validate(ctx); err != nil {
		return s, nil, err
	}
	// Even legacy separate stores may not expose system casks or any of the
	// optional ecosystems backed by globally shared tools.
	projectCfg := cfg
	projectCfg.Manage.Casks = false
	projectCfg.Manage.AppStore = false
	projectCfg.Manage.VSCode = false
	projectCfg.Manage.Go = false
	projectCfg.Manage.Cargo = false
	projectCfg.Manage.NPM = false
	projectCfg.Manage.UV = false
	projectCfg.Manage.Krew = false
	pc, separate, err := a.projectStoreConfig(projectCfg)
	if err != nil {
		return s, nil, err
	}
	s.CatalogConfig = pc
	switch {
	case !separate:
		s.StoreStatus = func() string { return "ephemeral" }
	case pc.StoreSourceBrewExecutable != "":
		_, e, _, err := a.makeProjectEngine(projectCfg)
		if err != nil {
			return s, nil, err
		}
		setEngine(e)
		s.StoreStatus = func() string {
			_, condition, err := inspectFrmntStore(cfg)
			if err != nil {
				return "unavailable"
			}
			return strings.ReplaceAll(condition, " ", "_")
		}
	default:
		e, err := a.makeEngine(pc)
		if err != nil {
			return s, nil, err
		}
		e.IsolatedProjectStore = true
		setEngine(e)
		s.StoreStatus = func() string {
			other := registry.Scope().Prefix
			overlap, err := pathsOverlap(s.Prefix, other)
			if err != nil || overlap {
				return "unavailable"
			}
			return "available"
		}
	}
	ok = true
	return pinMCPBackend(s), func() { dir.Close() }, nil
}

func pinMCPBackend(s packages.Service) packages.Service {
	type binding struct {
		path, physical string
		info           os.FileInfo
		executable     bool
	}
	var bindings []binding
	catalog := s.CatalogConfig.StoreSourceBrewExecutable
	if catalog == "" && s.CatalogConfig.Backend == model.Homebrew {
		catalog = s.CatalogConfig.Brew.Executable
	}
	seen := map[string]bool{}
	for _, path := range []string{s.Prefix, s.Executable, catalog} {
		if path == "" || seen[path] {
			continue
		}
		seen[path] = true
		physical, _ := resolvePhysicalPath(path)
		info, _ := os.Stat(path)
		bindings = append(bindings, binding{path, physical, info, path != s.Prefix})
	}
	validate := s.Validate
	checkTarget := s.CheckTarget
	checkBindings := func() error {
		for _, b := range bindings {
			resolved, err := resolvePhysicalPath(b.path)
			if err != nil || resolved != b.physical {
				return packages.Fail("scope_changed", "A configured package backend changed location. Restart this MCP server.")
			}
			if b.executable || b.info != nil {
				info, err := os.Stat(b.path)
				if b.info == nil && errors.Is(err, os.ErrNotExist) {
					continue
				}
				if err != nil || b.info == nil || !os.SameFile(b.info, info) {
					return packages.Fail("scope_changed", "A configured package backend executable changed. Restart this MCP server.")
				}
			}
		}
		return nil
	}
	s.Validate = func(ctx context.Context) error {
		if err := validate(ctx); err != nil {
			return err
		}
		return checkBindings()
	}
	s.CheckTarget = func(ctx context.Context) error {
		if err := checkTarget(ctx); err != nil {
			return err
		}
		return checkBindings()
	}
	return s
}

type mcpRunner struct{ model.Runner }

func (r mcpRunner) Run(ctx context.Context, cmd model.Command) (model.Result, error) {
	env := map[string]string{"HOMEBREW_NO_REQUIRE_TAP_TRUST": "", "HOMEBREW_NO_AUTO_UPDATE": "1", "NO_COLOR": "1"}
	for k, v := range cmd.Env {
		if _, fixed := env[k]; !fixed {
			env[k] = v
		}
	}
	cmd.Env = env
	switch filepath.Base(cmd.Executable) {
	case "brew":
		if err := checkMCPBrewEnvironment(cmd); err != nil {
			return model.Result{}, err
		}
	case "malt":
		if len(cmd.Args) > 0 && cmd.Args[0] == "install" {
			if err := checkMaltInstallSource(); err != nil {
				return model.Result{}, err
			}
			// A warm cache can contain an earlier recipe even in online mode.
			// Use a private cache for this approved invocation.
			cache, err := os.MkdirTemp("", "frmnt-mcp-malt-")
			if err != nil {
				return model.Result{}, err
			}
			defer os.RemoveAll(cache)
			cmd.Env["MALT_CACHE"] = cache
		}
	}
	return r.Runner.Run(ctx, cmd)
}
